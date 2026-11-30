//go:build !windows

package host

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"syscall"
)

func markSingleShotCloseOnExec(f *os.File) { syscall.CloseOnExec(int(f.Fd())) }

func singleShotParentGroup(owner int) (int, error) {
	if os.Getppid() != owner || owner <= 1 || syscall.Getpgrp() != os.Getpid() {
		return 0, errors.New("protected spike worker lacks its own group and live host parent")
	}
	group, err := syscall.Getpgid(owner)
	if err != nil {
		return 0, err
	}
	if group <= 0 || group == os.Getpid() {
		return 0, errors.New("protected spike worker has an invalid parent group")
	}
	return group, nil
}

func leaveSingleShotGroup(owner, parentGroup int) error {
	if os.Getppid() != owner || syscall.Getpgrp() != os.Getpid() {
		return errors.New("protected spike worker lost its owner or group")
	}
	return syscall.Setpgid(0, parentGroup)
}

// Only use this for the supervisor's own reserved PID/group, or the
// unreaped child process spawned by this invocation. No numeric receipt
// read from disk is a valid caller.
func killSingleShotOwnedGroup(group int) {
	if group > 1 && group != syscall.Getpgrp() {
		_ = signalPinnedSpikeGroup(group, syscall.SIGKILL)
	}
}

func killSingleShotOwnGroup() {
	abortIsolatedSpikeWorkerGroup()
}

func singleShotOwnedGroupAlive(group int) bool {
	if group <= 1 || group == syscall.Getpgrp() {
		return true // no positive proof of absence
	}
	return !errors.Is(signalPinnedSpikeGroup(group, 0), syscall.ESRCH)
}

// Unlike a serialized time.Time, this clock is shared by both processes
// and does not jump when the wall clock is adjusted.
func singleShotMonotonicTick() int64 {
	var stamp unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &stamp); err != nil {
		return 0
	}
	return stamp.Nano()
}
