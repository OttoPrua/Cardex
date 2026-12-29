package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	hostIdentityName       = "host.identity"
	executorIdentityName   = "executor.identity"
	executorExitedName     = "executor-exited.json"
	deadlineRefusedLogName = "deadline-kill-refused.log"
)

// errProcessNotFound reports that no OS process currently holds the queried PID.
var errProcessNotFound = errors.New("process not found")

// readProcessStartID may be set by tests to simulate PID reuse, cross-boot
// identities, or OS query failures deterministically. When nil, the native
// OS helper osProcessStartID is used.
var readProcessStartID func(int) (string, error)

func queryProcessStartID(pid int) (string, error) {
	if readProcessStartID != nil {
		return readProcessStartID(pid)
	}
	return osProcessStartID(pid)
}

// processIdentity records a process's PID paired with its OS-level start
// identity so later liveness checks and deadline kills can distinguish the
// original process from an unrelated process that reused the same PID.
type processIdentity struct {
	PID     int    `json:"pid"`
	StartID string `json:"start_id"`
	// JobName records the Windows identity-scoped Job Object name when the
	// executor was assigned to a dedicated job. Empty on Unix or when no
	// dedicated job was created.
	JobName string `json:"job_name,omitempty"`
	// WindowsUptime is the system uptime sampled when recording a Windows
	// executor. A lower later reading proves the original kernel is gone.
	WindowsUptime time.Duration `json:"windows_uptime_ns,omitempty"`
}

func executorFromPreviousWindowsBoot(id processIdentity) bool {
	if id.WindowsUptime <= 0 || !strings.HasPrefix(id.StartID, "windows:") {
		return false
	}
	current := osWindowsUptime()
	return current > 0 && current < id.WindowsUptime
}

// Only the host that observed an empty Job publishes this file. Its name
// alone says nothing about a subsequent executor in the same attempt.
func hasExecutorExitProof(dir string, id processIdentity) bool {
	if dir == "" || id.JobName == "" {
		return false
	}
	proof, state, _ := loadRecordedIdentity(filepath.Join(dir, executorExitedName), id.PID)
	return state == identityFileValid && *proof == id
}

// windowsExecutorJobName returns a Windows object-namespace-safe Job Object
// name uniquely bound to (PID, StartID) so a recycled PID can never collide
// with or hijack an older attempt's Job Object.
func windowsExecutorJobName(id processIdentity) string {
	if id.PID <= 1 {
		return ""
	}
	ticks, ok := strings.CutPrefix(id.StartID, "windows:")
	value, err := strconv.ParseUint(ticks, 10, 64)
	if !ok || err != nil || value == 0 || strconv.FormatUint(value, 10) != ticks {
		return ""
	}
	return fmt.Sprintf(`Local\cardex-exec-id-%d-windows-%s`, id.PID, ticks)
}

// executorJobIdentityError is checked before opening a job by its persisted name.
func executorJobIdentityError(id processIdentity) error {
	if id.JobName != "" {
		if id.JobName != windowsExecutorJobName(id) {
			return fmt.Errorf("job %q does not match recorded process identity", id.JobName)
		}
	} else if strings.HasPrefix(id.StartID, "windows:") {
		return errors.New("executor has no identity-scoped Windows job; descendants may still be running")
	}
	return nil
}

type ownedJobState int

// Losing the last handle can remove a Job's name while members still run.
var errOwnedJobNameMissing = errors.New("owned Windows job name is unavailable")

const (
	// ownedJobNotApplicable means this OS does not use Windows Job Objects.
	ownedJobNotApplicable ownedJobState = iota
	// ownedJobGone means the Job Object has no active processes or was
	// successfully terminated.
	ownedJobGone
	// ownedJobAlive means the Job Object exists and has active processes.
	ownedJobAlive
	// ownedJobUnverifiable means querying or terminating the Job Object failed
	// (e.g. its name disappeared or access was denied).
	ownedJobUnverifiable
)

// A leader check can show that the root survived loss of the Job name.
// Even a gone or recycled leader cannot establish that descendants exited.
func inspectMissingOwnedJob(id processIdentity) (leaderAlive bool, diagnostic string) {
	handle, status, currentID, err := bindVerifiedProcess(id)
	if handle != nil {
		defer handle.Close()
	}
	prefix := fmt.Sprintf("owned job %q cannot be opened; executor %d", id.JobName, id.PID)
	switch status {
	case identityMatch:
		return true, prefix + " still matches its recorded process identity"
	case identityMismatch:
		return false, fmt.Sprintf("%s PID was recycled (current start_id %q); descendant exit unconfirmed", prefix, currentID)
	case identityExited:
		return false, prefix + " exited; descendant exit unconfirmed"
	default:
		return false, fmt.Sprintf("%s identity could not be verified (%v); descendant exit unconfirmed", prefix, err)
	}
}

var (
	queryOwnedJobHook     func(jobName string) (ownedJobState, error)
	terminateOwnedJobHook func(jobName string) (ownedJobState, error)
)

func queryOwnedJob(jobName string) (ownedJobState, error) {
	if strings.TrimSpace(jobName) == "" {
		return ownedJobGone, nil
	}
	if queryOwnedJobHook != nil {
		return queryOwnedJobHook(jobName)
	}
	return osQueryOwnedJob(jobName)
}

func terminateOwnedJob(jobName string) (ownedJobState, error) {
	if strings.TrimSpace(jobName) == "" {
		return ownedJobGone, nil
	}
	if terminateOwnedJobHook != nil {
		return terminateOwnedJobHook(jobName)
	}
	return osTerminateOwnedJob(jobName)
}

type groupConfirmState int

const (
	groupConfirmLeaderMatch groupConfirmState = iota
	groupConfirmRecycled
	groupConfirmExited
	groupConfirmLeaderLeftGroup
	groupConfirmOrphanUnverified
	groupConfirmUnverifiable
)

type groupKillStatus int

const (
	groupKillUnsupported groupKillStatus = iota
	groupKillSent
	groupKillRecycled
	groupKillUnverifiable
)

type identityStatus int

const (
	// identityUnrecorded means no valid start identity was recorded for this
	// PID (for example, a legacy attempt created before CX-16).
	identityUnrecorded identityStatus = iota
	// identityMatch means the OS process currently holding PID has the exact
	// start identity recorded when the attempt launched.
	identityMatch
	// identityMismatch means a live OS process currently holds PID, but its
	// start identity differs from the recorded identity (PID was recycled or
	// the host rebooted on Linux).
	identityMismatch
	// identityExited means no OS process currently holds PID.
	identityExited
	// identityUnverifiable means a recorded identity exists, but querying the
	// OS for PID failed with an error other than not-found (such as EPERM).
	identityUnverifiable
)

type identityLoadState int

const (
	// identityFileMissing means the identity file is genuinely absent (ENOENT).
	// Only this state (without newer CX-16 markers) qualifies for the
	// documented legacy fallback path.
	identityFileMissing identityLoadState = iota
	// identityFileValid means the identity file was read, parsed, has a
	// non-empty StartID, and matches expectedPID.
	identityFileValid
	// identityFileInvalid means the identity file exists (or failed to open
	// with a non-ENOENT error), is corrupt/unparseable, has an empty StartID,
	// or records a different PID than expectedPID. Callers must NOT treat
	// this as a legacy attempt or fall back to raw PID/PGID signals.
	identityFileInvalid
)

// verifiedProcessHandle binds a verified OS process instance so termination
// cannot hit a newly recycled PID or process group.
type verifiedProcessHandle interface {
	SignalGroupVerified(sig syscall.Signal) (status groupKillStatus, currentID string, err error)
	Close()
}

func confirmGroupForSignal(recorded processIdentity) (groupConfirmState, string, error) {
	if recorded.PID <= 1 || strings.TrimSpace(recorded.StartID) == "" {
		return groupConfirmUnverifiable, "", errors.New("missing recorded process identity")
	}
	if readProcessStartID != nil {
		return confirmGroupForSignalViaVerify(recorded)
	}
	return osConfirmGroupForSignal(recorded)
}

func confirmGroupForSignalViaVerify(recorded processIdentity) (groupConfirmState, string, error) {
	status, curID, err := verifyProcessIdentity(recorded)
	switch status {
	case identityMatch:
		if osLeaderInGroup(recorded.PID) {
			return groupConfirmLeaderMatch, curID, nil
		}
		return groupConfirmLeaderLeftGroup, curID, nil
	case identityMismatch:
		return groupConfirmRecycled, curID, nil
	case identityExited:
		if !processGroupAlive(recorded.PID) {
			return groupConfirmExited, "", nil
		}
		// Re-check in case PID was recycled between identityExited and processGroupAlive.
		reStatus, reCurID, reErr := verifyProcessIdentity(recorded)
		switch reStatus {
		case identityMismatch:
			return groupConfirmRecycled, reCurID, nil
		case identityUnverifiable:
			return groupConfirmUnverifiable, "", reErr
		case identityMatch:
			if osLeaderInGroup(recorded.PID) {
				return groupConfirmLeaderMatch, reCurID, nil
			}
			return groupConfirmLeaderLeftGroup, reCurID, nil
		default:
			return groupConfirmOrphanUnverified, "", nil
		}
	default:
		return groupConfirmUnverifiable, "", err
	}
}

func classifyLeaderGoneAfterVerify(recorded processIdentity) (groupKillStatus, string, error) {
	status, curID, err := verifyProcessIdentity(recorded)
	switch status {
	case identityMismatch:
		return groupKillRecycled, curID, nil
	case identityExited:
		if !processGroupAlive(recorded.PID) {
			return groupKillSent, "", nil
		}
		reStatus, reCurID, reErr := verifyProcessIdentity(recorded)
		if reStatus == identityMismatch {
			return groupKillRecycled, reCurID, nil
		}
		if reStatus == identityUnverifiable {
			return groupKillUnverifiable, "", reErr
		}
		return groupKillUnverifiable, "", errors.New("leader exited leaving unverified process group")
	case identityUnverifiable:
		return groupKillUnverifiable, "", err
	default:
		return groupKillUnverifiable, "", errors.New("verified process handle no longer active")
	}
}

func bindVerifiedProcess(recorded processIdentity) (verifiedProcessHandle, identityStatus, string, error) {
	if recorded.PID <= 1 || strings.TrimSpace(recorded.StartID) == "" {
		return nil, identityUnrecorded, "", nil
	}
	if readProcessStartID != nil {
		status, cur, err := verifyProcessIdentity(recorded)
		return nil, status, cur, err
	}
	return osBindVerifiedProcess(recorded)
}

func captureProcessIdentity(pid int) (processIdentity, error) {
	if pid <= 1 {
		return processIdentity{}, errProcessNotFound
	}
	startID, err := queryProcessStartID(pid)
	if err != nil {
		return processIdentity{}, err
	}
	if strings.TrimSpace(startID) == "" {
		return processIdentity{}, errors.New("empty process start identity")
	}
	return processIdentity{PID: pid, StartID: startID}, nil
}

func persistHostIdentity(attemptDir string, pid int) error {
	id, err := captureProcessIdentity(pid)
	if err != nil {
		return fmt.Errorf("capture host process identity for pid %d: %w", pid, err)
	}
	path := filepath.Join(attemptDir, hostIdentityName)
	// The normal launch paths already wrote this identity before claiming
	// the attempt. Avoid a second sync between Start and Windows Job attach.
	existing, state, _ := loadRecordedIdentity(path, pid)
	if state == identityFileValid && *existing == id {
		return nil
	}
	return persistProcessIdentityFile(path, id)
}

func stagedHostIdentityPath(attemptDir string, pid int) string {
	return filepath.Join(attemptDir, hostIdentityName+"."+strconv.Itoa(pid))
}

// loadHostIdentity reads the canonical host.identity file for expectedPID,
// falling back to a PID-scoped staged identity file written prior to an
// atomic store claim (such as ClaimSingleShotHost) so a crash between claim
// commit and canonical file promotion never downgrades to legacy bare-PID checks.
func loadHostIdentity(attemptDir string, expectedPID int) (*processIdentity, identityLoadState, string) {
	id, state, diag := loadRecordedIdentity(filepath.Join(attemptDir, hostIdentityName), expectedPID)
	if state != identityFileMissing {
		return id, state, diag
	}
	return loadRecordedIdentity(stagedHostIdentityPath(attemptDir, expectedPID), expectedPID)
}

func attemptHasHostIdentity(attemptDir string) bool {
	_, err := os.Stat(filepath.Join(attemptDir, hostIdentityName))
	return !errors.Is(err, os.ErrNotExist)
}

func persistProcessIdentityFile(path string, id processIdentity) error {
	if id.PID <= 1 || strings.TrimSpace(id.StartID) == "" {
		return errors.New("invalid process identity")
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".proc-identity-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// loadRecordedIdentity reads an attempt's recorded process identity file for
// expectedPID, distinguishing a genuinely missing file (legacy attempt) from
// unreadable, corrupt, or PID-mismatched files. An expectedPID of zero
// loads the identity before executor.pgid has been published.
func loadRecordedIdentity(path string, expectedPID int) (*processIdentity, identityLoadState, string) {
	if expectedPID < 0 || expectedPID == 1 {
		return nil, identityFileInvalid, fmt.Sprintf("invalid expected pid %d", expectedPID)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, identityFileMissing, ""
		}
		return nil, identityFileInvalid, fmt.Sprintf("unreadable %s: %v", filepath.Base(path), err)
	}
	var id processIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, identityFileInvalid, fmt.Sprintf("corrupt %s: %v", filepath.Base(path), err)
	}
	if strings.TrimSpace(id.StartID) == "" {
		return nil, identityFileInvalid, fmt.Sprintf("empty start_id in %s", filepath.Base(path))
	}
	if id.PID <= 1 {
		return nil, identityFileInvalid, fmt.Sprintf("invalid pid %d in %s", id.PID, filepath.Base(path))
	}
	if expectedPID != 0 && id.PID != expectedPID {
		return nil, identityFileInvalid, fmt.Sprintf("pid mismatch in %s: recorded pid %d != expected pid %d", filepath.Base(path), id.PID, expectedPID)
	}
	return &id, identityFileValid, ""
}

func verifyProcessIdentity(recorded processIdentity) (identityStatus, string, error) {
	if recorded.PID <= 1 || strings.TrimSpace(recorded.StartID) == "" {
		return identityUnrecorded, "", nil
	}
	currentID, err := queryProcessStartID(recorded.PID)
	if err != nil {
		if errors.Is(err, errProcessNotFound) {
			return identityExited, "", nil
		}
		return identityUnverifiable, "", err
	}
	if currentID != recorded.StartID {
		return identityMismatch, currentID, nil
	}
	return identityMatch, currentID, nil
}

// parseLinuxProcStatState extracts field 3 (process state, e.g. 'R', 'S', 'Z')
// from Linux /proc/<pid>/stat content. Parsing starts after the final ')'.
func parseLinuxProcStatState(data []byte) (byte, error) {
	s := strings.TrimSpace(string(data))
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+1 >= len(s) {
		return 0, errors.New("malformed /proc stat: missing comm terminator")
	}
	fields := strings.Fields(s[end+1:])
	if len(fields) == 0 || len(fields[0]) == 0 {
		return 0, errors.New("malformed /proc stat: missing state field")
	}
	return fields[0][0], nil
}

// parseLinuxProcStatPgrp extracts field 5 (pgrp) from Linux /proc/<pid>/stat
// content. Parsing starts after the final ')' of field 2 (comm).
func parseLinuxProcStatPgrp(data []byte) (int, error) {
	s := strings.TrimSpace(string(data))
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+1 >= len(s) {
		return 0, errors.New("malformed /proc stat: missing comm terminator")
	}
	fields := strings.Fields(s[end+1:])
	// Field 3 (state) is fields[0], so field 5 (pgrp) is fields[2].
	if len(fields) <= 2 {
		return 0, fmt.Errorf("malformed /proc stat: only %d fields after comm", len(fields))
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return 0, fmt.Errorf("malformed /proc stat pgrp: %w", err)
	}
	return pgrp, nil
}

// parseLinuxProcStatStartTime extracts field 22 (starttime in clock ticks
// since system boot) from Linux /proc/<pid>/stat content. Field 2 (comm) is
// enclosed in parentheses and may contain spaces or parentheses, so parsing
// begins after the final ')'.
func parseLinuxProcStatStartTime(data []byte) (uint64, error) {
	s := strings.TrimSpace(string(data))
	end := strings.LastIndexByte(s, ')')
	if end < 0 || end+1 >= len(s) {
		return 0, errors.New("malformed /proc stat: missing comm terminator")
	}
	fields := strings.Fields(s[end+1:])
	// Field 3 (state) is fields[0], so field 22 (starttime) is fields[19].
	if len(fields) <= 19 {
		return 0, fmt.Errorf("malformed /proc stat: only %d fields after comm", len(fields))
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("malformed /proc stat starttime: %w", err)
	}
	return ticks, nil
}

// parseLinuxBootID validates and normalizes Linux /proc/sys/kernel/random/boot_id.
func parseLinuxBootID(data []byte) (string, error) {
	id := strings.TrimSpace(string(data))
	if id == "" || strings.ContainsAny(id, " \t\r\n:") {
		return "", errors.New("malformed linux boot_id")
	}
	return id, nil
}

// parseLinuxProcStatBtime extracts the system boot epoch timestamp ("btime")
// from /proc/stat as a fallback boot-instance identifier when boot_id is unavailable.
func parseLinuxProcStatBtime(data []byte) (uint64, error) {
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "btime" {
			btime, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil || btime == 0 {
				return 0, fmt.Errorf("malformed /proc/stat btime: %q", fields[1])
			}
			return btime, nil
		}
	}
	return 0, errors.New("missing btime in /proc/stat")
}

// formatLinuxProcessStartID combines the boot instance identifier with field 22
// starttime ticks so persisted Linux process identities cannot collide across reboots.
func formatLinuxProcessStartID(bootInstance string, ticks uint64) (string, error) {
	bootInstance = strings.TrimSpace(bootInstance)
	if bootInstance == "" || strings.ContainsAny(bootInstance, " \t\r\n:") {
		return "", errors.New("invalid linux boot instance identifier")
	}
	return fmt.Sprintf("linux:%s:%d", bootInstance, ticks), nil
}
