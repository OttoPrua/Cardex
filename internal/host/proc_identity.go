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
)

const (
	hostIdentityName       = "host.identity"
	executorIdentityName   = "executor.identity"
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
}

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

// verifiedProcessHandle binds a verified OS process instance so follow-up
// termination cannot hit a newly recycled PID after a group signal.
type verifiedProcessHandle interface {
	SignalVerified(sig syscall.Signal) (handled bool, err error)
	Close()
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
	return persistProcessIdentityFile(filepath.Join(attemptDir, hostIdentityName), id)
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
// unreadable, corrupt, or PID-mismatched files.
func loadRecordedIdentity(path string, expectedPID int) (*processIdentity, identityLoadState, string) {
	if expectedPID <= 1 {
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
	if id.PID != expectedPID {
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
