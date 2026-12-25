//go:build linux

package host

import (
	"errors"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	linuxBootIDPath   = "/proc/sys/kernel/random/boot_id"
	linuxProcStatPath = "/proc/stat"
)

func linuxBootInstanceID() (string, error) {
	if raw, err := os.ReadFile(linuxBootIDPath); err == nil {
		if id, perr := parseLinuxBootID(raw); perr == nil {
			return id, nil
		}
	}
	raw, err := os.ReadFile(linuxProcStatPath)
	if err != nil {
		return "", err
	}
	btime, err := parseLinuxProcStatBtime(raw)
	if err != nil {
		return "", err
	}
	return "btime-" + strconv.FormatUint(btime, 10), nil
}

func osProcessStartID(pid int) (string, error) {
	if pid <= 1 {
		return "", errProcessNotFound
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.ENOENT) {
			return "", errProcessNotFound
		}
		return "", err
	}
	ticks, err := parseLinuxProcStatStartTime(data)
	if err != nil {
		return "", err
	}
	bootID, err := linuxBootInstanceID()
	if err != nil {
		return "", err
	}
	return formatLinuxProcessStartID(bootID, ticks)
}

type linuxVerifiedHandle struct {
	fd int
}

func (h *linuxVerifiedHandle) SignalVerified(sig syscall.Signal) (bool, error) {
	if h == nil || h.fd < 0 {
		return false, nil
	}
	err := unix.PidfdSendSignal(h.fd, sig, nil, 0)
	if errors.Is(err, unix.ENOSYS) {
		return false, err
	}
	return true, err
}

func (h *linuxVerifiedHandle) Close() {
	if h == nil || h.fd < 0 {
		return
	}
	_ = unix.Close(h.fd)
	h.fd = -1
}

func osBindVerifiedProcess(recorded processIdentity) (verifiedProcessHandle, identityStatus, string, error) {
	if recorded.PID <= 1 {
		return nil, identityExited, "", nil
	}
	pidfd, fdErr := unix.PidfdOpen(recorded.PID, 0)
	if fdErr != nil {
		if errors.Is(fdErr, unix.ESRCH) {
			return nil, identityExited, "", nil
		}
		if errors.Is(fdErr, unix.ENOSYS) {
			status, cur, err := verifyProcessIdentity(recorded)
			return nil, status, cur, err
		}
		return nil, identityUnverifiable, "", fdErr
	}
	currentID, err := osProcessStartID(recorded.PID)
	if err != nil {
		_ = unix.Close(pidfd)
		if errors.Is(err, errProcessNotFound) {
			return nil, identityExited, "", nil
		}
		return nil, identityUnverifiable, "", err
	}
	if currentID != recorded.StartID {
		_ = unix.Close(pidfd)
		return nil, identityMismatch, currentID, nil
	}
	if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil {
		_ = unix.Close(pidfd)
		if errors.Is(err, unix.ESRCH) {
			return nil, identityExited, "", nil
		}
		if errors.Is(err, unix.ENOSYS) {
			return nil, identityMatch, currentID, nil
		}
		return nil, identityUnverifiable, "", err
	}
	return &linuxVerifiedHandle{fd: pidfd}, identityMatch, currentID, nil
}

func osLeaderInGroup(pid int) bool {
	if pid <= 1 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}
