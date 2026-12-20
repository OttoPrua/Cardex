package host

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// signalKill is the only process-signal syscall. Tests replace it.
// A negative pid targets the process group (Unix) or process tree (Windows).
var signalKill = osSignal

// ErrRefused means the target was not signaled.
var ErrRefused = errors.New("signal refused")

// SignalProcess signals one process.
// pid <= 1, this process, and this process group are refused before the syscall.
func SignalProcess(pid int, sig syscall.Signal) error {
	if err := refuseTarget(pid); err != nil {
		return err
	}
	return signalKill(pid, sig)
}

// SignalGroup signals process group pgid.
// The negative kill convention is applied only after the same refusal.
func SignalGroup(pgid int, sig syscall.Signal) error {
	if err := refuseTarget(pgid); err != nil {
		return err
	}
	return signalKill(-pgid, sig)
}

func refuseTarget(id int) error {
	if id <= 1 {
		return fmt.Errorf("%w: target %d", ErrRefused, id)
	}
	if id == os.Getpid() {
		return fmt.Errorf("%w: this process %d", ErrRefused, id)
	}
	if id == ownGroup() || inOurGroup(id) {
		return fmt.Errorf("%w: this process group %d", ErrRefused, id)
	}
	return nil
}

// signalPinnedSpikeGroup is only for the authenticated supervisor's pinned
// identity: its own live PID (after moving out) or the host's unreaped direct
// supervisee. A PID can belong to our group even though its former group,
// still reserved by that PID, is distinct. Never use receipts or stored IDs.
func signalPinnedSpikeGroup(group int, sig syscall.Signal) error {
	if group <= 1 || group == ownGroup() {
		return ErrRefused
	}
	return signalKill(-group, sig)
}

// abortIsolatedSpikeWorkerGroup handles owner loss when the detached runner
// group has this authenticated worker as its leader and no receipt consumer.
func abortIsolatedSpikeWorkerGroup() {
	if pid := os.Getpid(); pid > 1 && ownGroup() == pid {
		_ = signalKill(-pid, syscall.SIGKILL)
	}
}

// A direct OS handle remains owned until Wait. Used only to reap the private
// worker after its report or when anchored group shutdown is necessary.
func stopDirectSpikeWorker(p *os.Process) error {
	if p == nil || p.Pid <= 1 || p.Pid == os.Getpid() {
		return ErrRefused
	}
	return p.Kill()
}
