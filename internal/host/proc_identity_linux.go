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
	// PIDFD_SIGNAL_PROCESS_GROUP (Linux 6.9+): deliver signal atomically to the
	// process group of the process referenced by pidfd.
	linuxPidfdSignalProcessGroup = 1 << 2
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

func linuxPIDInGroup(pid, pgid int) bool {
	if pid <= 1 || pgid <= 1 {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	got, err := parseLinuxProcStatPgrp(data)
	return err == nil && got == pgid
}

func linuxGroupMembers(pgid int) []int {
	if pgid <= 1 {
		return nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var members []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if linuxPIDInGroup(pid, pgid) {
			members = append(members, pid)
		}
	}
	return members
}

type linuxVerifiedHandle struct {
	fd       int
	recorded processIdentity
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

func (h *linuxVerifiedHandle) SignalGroupVerified(sig syscall.Signal) (groupKillStatus, string, error) {
	if h == nil || h.fd < 0 {
		return groupKillUnsupported, "", nil
	}
	pid := h.recorded.PID
	if !osLeaderInGroup(pid) {
		// Leader is not leading process group pid; signal only the verified
		// leader via pidfd so no unrelated group is hit.
		err := unix.PidfdSendSignal(h.fd, sig, nil, 0)
		if err == nil {
			return groupKillSent, "", nil
		}
		if errors.Is(err, unix.ESRCH) {
			return classifyLeaderGoneAfterVerify(h.recorded)
		}
		if errors.Is(err, unix.ENOSYS) {
			return groupKillUnsupported, "", err
		}
		return groupKillUnverifiable, "", err
	}
	// Linux 6.9+: atomic kernel-bound group signal via pidfd.
	err := unix.PidfdSendSignal(h.fd, sig, nil, linuxPidfdSignalProcessGroup)
	if err == nil {
		return groupKillSent, "", nil
	}
	if errors.Is(err, unix.ESRCH) {
		return classifyLeaderGoneAfterVerify(h.recorded)
	}
	if !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOSYS) {
		return groupKillUnverifiable, "", err
	}
	// Linux < 6.9 fallback: freeze the verified leader via pidfd (immune to
	// PID reuse), signal each verified group member via its own pidfd while
	// confirming the leader pidfd remains alive in group pid, then terminate
	// the leader via pidfd. Never sends a bare kill(-pgid, SIGKILL).
	if stopErr := unix.PidfdSendSignal(h.fd, syscall.SIGSTOP, nil, 0); stopErr != nil {
		if errors.Is(stopErr, unix.ESRCH) {
			return classifyLeaderGoneAfterVerify(h.recorded)
		}
		if errors.Is(stopErr, unix.ENOSYS) {
			return groupKillUnsupported, "", stopErr
		}
		return groupKillUnverifiable, "", stopErr
	}
	for pass := 0; pass < 8; pass++ {
		if probeErr := unix.PidfdSendSignal(h.fd, 0, nil, 0); probeErr != nil {
			if errors.Is(probeErr, unix.ESRCH) {
				return classifyLeaderGoneAfterVerify(h.recorded)
			}
			return groupKillUnverifiable, "", probeErr
		}
		if !osLeaderInGroup(pid) {
			break
		}
		members := linuxGroupMembers(pid)
		signaledAny := false
		for _, mpid := range members {
			if mpid == pid || mpid <= 1 {
				continue
			}
			if refuseTarget(mpid) != nil {
				continue
			}
			mfd, mErr := unix.PidfdOpen(mpid, 0)
			if mErr != nil {
				continue
			}
			if linuxPIDInGroup(mpid, pid) && osLeaderInGroup(pid) && unix.PidfdSendSignal(h.fd, 0, nil, 0) == nil {
				if unix.PidfdSendSignal(mfd, sig, nil, 0) == nil {
					signaledAny = true
				}
			}
			_ = unix.Close(mfd)
		}
		if !signaledAny {
			break
		}
	}
	if killErr := unix.PidfdSendSignal(h.fd, sig, nil, 0); killErr != nil && !errors.Is(killErr, unix.ESRCH) {
		return groupKillUnverifiable, "", killErr
	}
	return groupKillSent, "", nil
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
	return &linuxVerifiedHandle{fd: pidfd, recorded: recorded}, identityMatch, currentID, nil
}

func osConfirmGroupForSignal(recorded processIdentity) (groupConfirmState, string, error) {
	return confirmGroupForSignalViaVerify(recorded)
}

func osLeaderInGroup(pid int) bool {
	if pid <= 1 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}

func osProcessIsLiveNonZombie(pid int) bool {
	if pid <= 1 {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	st, err := parseLinuxProcStatState(data)
	return err == nil && st != 'Z' && st != 'X'
}

func osGroupHasLiveMember(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return processGroupAlive(pgid)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		data, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		gotPgrp, err := parseLinuxProcStatPgrp(data)
		if err != nil || gotPgrp != pgid {
			continue
		}
		st, err := parseLinuxProcStatState(data)
		if err == nil && st != 'Z' && st != 'X' {
			return true
		}
	}
	return false
}

// linuxWaitExitWithoutReap blocks until direct child pid exits without reaping
// its zombie so pid and pgid=pid remain kernel-reserved until the host disarms
// its deadline goroutine and drains any remaining group members.
func linuxWaitExitWithoutReap(pid int) error {
	if pid <= 1 {
		return nil
	}
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ECHILD) {
			return nil
		}
		return err
	}
}

func osWaitExecutor(waitFn func() error, pid int, runWaitCopy func() waitCopyResult) (error, waitCopyResult) {
	if pid <= 1 {
		waitErr := waitFn()
		return waitErr, runWaitCopy()
	}
	if err := linuxWaitExitWithoutReap(pid); err != nil {
		waitErr := waitFn()
		return waitErr, runWaitCopy()
	}
	copyResult := runWaitCopy()
	waitErr := waitFn()
	return waitErr, copyResult
}
