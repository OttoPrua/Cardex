//go:build !windows

package host

import (
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"syscall"
)

func markSingleShotCloseOnExec(f *os.File) error { syscall.CloseOnExec(int(f.Fd())); return nil }

func startSingleShotWorker(cmd *exec.Cmd, control, report *os.File) (int, func(), error) {
	cmd.ExtraFiles = []*os.File{control, report}
	return 0, func() {}, cmd.Start()
}

func singleShotWorkerHandles(args []string) (control, report *os.File, group int, closeGroup func(), ok bool) {
	if len(args) != 0 {
		return nil, nil, 0, nil, false
	}
	return os.NewFile(3, "protected-spike-control"), os.NewFile(4, "protected-spike-report"), 0, func() {}, true
}

func singleShotNoStartClean(int) bool { return true }

func startSingleShotExecutor(cmd *exec.Cmd, _ int, canStart func() string) (func() singleShotExitResult, string, error) {
	if stop := canStart(); stop != "" {
		return nil, stop, nil
	}
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	return func() singleShotExitResult {
		err := cmd.Wait()
		r := singleShotExitResult{}
		if cmd.ProcessState == nil {
			r.err = errors.Join(err, errors.New("no executor process state"))
			return r
		}
		v := exitCode(err)
		r.exit = &v
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			r.err = err
		}
		return r
	}, "", nil
}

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
