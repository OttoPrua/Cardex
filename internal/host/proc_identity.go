package host

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	hostIdentityName       = "host.identity"
	executorIdentityName   = "executor.identity"
	deadlineRefusedLogName = "deadline-kill-refused.log"
)

// errProcessNotFound reports that no OS process currently holds the queried PID.
var errProcessNotFound = errors.New("process not found")

// readProcessStartID queries the OS for a stable start identity of pid.
// Tests may replace this hook to simulate PID reuse deterministically.
var readProcessStartID = osProcessStartID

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
	// PID (for example, a legacy attempt created before CX-16). Callers use
	// the documented legacy PID/PGID fallback path.
	identityUnrecorded identityStatus = iota
	// identityMatch means the OS process currently holding PID has the exact
	// start identity recorded when the attempt launched.
	identityMatch
	// identityMismatch means a live OS process currently holds PID, but its
	// start identity differs from the recorded identity (PID was recycled).
	identityMismatch
	// identityExited means no OS process currently holds PID.
	identityExited
	// identityUnverifiable means a recorded identity exists, but querying the
	// OS for PID failed with an error other than not-found (such as EPERM).
	identityUnverifiable
)

func captureProcessIdentity(pid int) (processIdentity, error) {
	if pid <= 1 {
		return processIdentity{}, errProcessNotFound
	}
	startID, err := readProcessStartID(pid)
	if err != nil {
		return processIdentity{}, err
	}
	if strings.TrimSpace(startID) == "" {
		return processIdentity{}, errors.New("empty process start identity")
	}
	return processIdentity{PID: pid, StartID: startID}, nil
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
// expectedPID. Missing or unparseable files return (nil, false) so callers
// can apply the documented legacy fallback without panicking.
func loadRecordedIdentity(path string, expectedPID int) (*processIdentity, bool) {
	if expectedPID <= 1 {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var id processIdentity
	if err := json.Unmarshal(raw, &id); err != nil {
		return nil, false
	}
	if id.PID != expectedPID || strings.TrimSpace(id.StartID) == "" {
		return nil, false
	}
	return &id, true
}

func verifyProcessIdentity(recorded processIdentity) (identityStatus, string, error) {
	if recorded.PID <= 1 || strings.TrimSpace(recorded.StartID) == "" {
		return identityUnrecorded, "", nil
	}
	currentID, err := readProcessStartID(recorded.PID)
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
