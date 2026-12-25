//go:build darwin

package host

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

func osProcessStartID(pid int) (string, error) {
	if pid <= 1 {
		return "", errProcessNotFound
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
			return "", errProcessNotFound
		}
		return "", err
	}
	for i := range procs {
		if int(procs[i].Proc.P_pid) == pid {
			st := procs[i].Proc.P_starttime
			return fmt.Sprintf("darwin:%d.%06d", st.Sec, st.Usec), nil
		}
	}
	return "", errProcessNotFound
}

func osBindVerifiedProcess(recorded processIdentity) (verifiedProcessHandle, identityStatus, string, error) {
	status, cur, err := verifyProcessIdentity(recorded)
	return nil, status, cur, err
}

func osLeaderInGroup(pid int) bool {
	if pid <= 1 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}
