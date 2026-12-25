//go:build darwin

package host

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

const darwinSZOMB = 5 // SZOMB from <sys/proc.h>

func darwinStartIDFromKinfo(k *unix.KinfoProc) string {
	st := k.Proc.P_starttime
	return fmt.Sprintf("darwin:%d.%06d", st.Sec, st.Usec)
}

func osProcessIsLiveNonZombie(pid int) bool {
	if pid <= 1 {
		return false
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return false
	}
	for i := range procs {
		if int(procs[i].Proc.P_pid) == pid {
			return procs[i].Proc.P_stat != darwinSZOMB
		}
	}
	return false
}

func osGroupHasLiveMember(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
			return false
		}
		return processGroupAlive(pgid)
	}
	for i := range procs {
		if procs[i].Proc.P_stat != darwinSZOMB {
			return true
		}
	}
	return false
}

// darwinWaitExitWithoutReap blocks until direct child pid exits without reaping
// its zombie so pid and pgid=pid stay kernel-reserved until the host disarms
// its deadline goroutine and drains any remaining group members.
func darwinWaitExitWithoutReap(pid int) error {
	if pid <= 1 {
		return nil
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq)

	change := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	for {
		_, err := unix.Kevent(kq, change, nil, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.ESRCH) {
			// Process already exited (zombie or reaped).
			return nil
		}
		if err != nil {
			return err
		}
		break
	}
	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, nil, events, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 {
			if events[0].Flags&unix.EV_ERROR != 0 {
				errno := unix.Errno(events[0].Data)
				if errno == 0 || errno == unix.ESRCH {
					return nil
				}
				return errno
			}
			return nil
		}
	}
}

func osWaitExecutor(waitFn func() error, pid int, runWaitCopy func() waitCopyResult) (error, waitCopyResult) {
	if pid <= 1 {
		waitErr := waitFn()
		return waitErr, runWaitCopy()
	}
	if err := darwinWaitExitWithoutReap(pid); err != nil {
		waitErr := waitFn()
		return waitErr, runWaitCopy()
	}
	copyResult := runWaitCopy()
	waitErr := waitFn()
	return waitErr, copyResult
}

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
			return darwinStartIDFromKinfo(&procs[i]), nil
		}
	}
	return "", errProcessNotFound
}

func osBindVerifiedProcess(recorded processIdentity) (verifiedProcessHandle, identityStatus, string, error) {
	status, cur, err := verifyProcessIdentity(recorded)
	return nil, status, cur, err
}

// osConfirmGroupForSignal checks in a single kernel process-group snapshot
// whether process group recorded.PID is currently led by the exact process
// recorded in recorded.
func osConfirmGroupForSignal(recorded processIdentity) (groupConfirmState, string, error) {
	pid := recorded.PID
	if pid <= 1 {
		return groupConfirmExited, "", nil
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
			status, curID, verr := verifyProcessIdentity(recorded)
			switch status {
			case identityMismatch:
				return groupConfirmRecycled, curID, nil
			case identityMatch:
				return groupConfirmLeaderLeftGroup, curID, nil
			case identityExited:
				return groupConfirmExited, "", nil
			default:
				return groupConfirmUnverifiable, "", verr
			}
		}
		return groupConfirmUnverifiable, "", err
	}
	if len(procs) == 0 {
		status, curID, verr := verifyProcessIdentity(recorded)
		switch status {
		case identityMismatch:
			return groupConfirmRecycled, curID, nil
		case identityMatch:
			return groupConfirmLeaderLeftGroup, curID, nil
		case identityExited:
			return groupConfirmExited, "", nil
		default:
			return groupConfirmUnverifiable, "", verr
		}
	}
	for i := range procs {
		if int(procs[i].Proc.P_pid) == pid {
			curID := darwinStartIDFromKinfo(&procs[i])
			if curID != recorded.StartID {
				return groupConfirmRecycled, curID, nil
			}
			return groupConfirmLeaderMatch, curID, nil
		}
	}
	// Group has members, but leader pid is not in the group.
	status, curID, verr := verifyProcessIdentity(recorded)
	switch status {
	case identityMismatch:
		return groupConfirmRecycled, curID, nil
	case identityMatch:
		return groupConfirmLeaderLeftGroup, curID, nil
	case identityExited:
		return groupConfirmOrphanUnverified, "", nil
	default:
		return groupConfirmUnverifiable, "", verr
	}
}

func osLeaderInGroup(pid int) bool {
	if pid <= 1 {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}
