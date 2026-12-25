//go:build windows

package host

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// openWindowsProcess is used for identity-only OpenProcess calls; tests may
// wrap it to assert least-privilege access masks even when the test runner
// holds SeDebugPrivilege on Windows.
var openWindowsProcess = windows.OpenProcess

func osWindowsUptime() time.Duration { return windows.DurationSinceBoot() }

func windowsStartIDFromHandle(h windows.Handle) (string, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", err
	}
	ticks := (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
	if ticks == 0 {
		return "", errors.New("windows GetProcessTimes returned zero creation time")
	}
	return fmt.Sprintf("windows:%d", ticks), nil
}

func osProcessStartID(pid int) (string, error) {
	if pid <= 1 {
		return "", errProcessNotFound
	}
	h, err := openWindowsProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return "", errProcessNotFound
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return "", syscall.EPERM
		}
		return "", err
	}
	defer windows.CloseHandle(h)
	return windowsStartIDFromHandle(h)
}

type windowsVerifiedHandle struct {
	h windows.Handle
}

func (w *windowsVerifiedHandle) SignalGroupVerified(sig syscall.Signal) (groupKillStatus, string, error) {
	return groupKillUnsupported, "", nil
}

func (w *windowsVerifiedHandle) Close() {
	if w == nil || w.h == 0 {
		return
	}
	_ = windows.CloseHandle(w.h)
	w.h = 0
}

func osBindVerifiedProcess(recorded processIdentity) (verifiedProcessHandle, identityStatus, string, error) {
	if recorded.PID <= 1 {
		return nil, identityExited, "", nil
	}
	// The retained process handle is used for identity checks only. Windows
	// executor termination uses the separately verified Job Object.
	h, err := openWindowsProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(recorded.PID))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil, identityExited, "", nil
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return nil, identityUnverifiable, "", syscall.EPERM
		}
		return nil, identityUnverifiable, "", err
	}
	currentID, err := windowsStartIDFromHandle(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, identityUnverifiable, "", err
	}
	if currentID != recorded.StartID {
		_ = windows.CloseHandle(h)
		return nil, identityMismatch, currentID, nil
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err == nil && code != stillActive {
		_ = windows.CloseHandle(h)
		return nil, identityExited, "", nil
	}
	return &windowsVerifiedHandle{h: h}, identityMatch, currentID, nil
}

func osConfirmGroupForSignal(recorded processIdentity) (groupConfirmState, string, error) {
	return confirmGroupForSignalViaVerify(recorded)
}

func osLeaderInGroup(int) bool { return false }

func osProcessIsLiveNonZombie(pid int) bool { return processAlive(pid) }

func osGroupHasLiveMember(pgid int) bool { return processGroupAlive(pgid) }

func osWaitExecutor(waitFn func() error, _ int, runWaitCopy func() waitCopyResult) (error, waitCopyResult) {
	waitErr := waitFn()
	return waitErr, runWaitCopy()
}
