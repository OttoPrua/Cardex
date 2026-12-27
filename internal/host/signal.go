package host

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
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

// CleanupProcessGroup requires an unreaped direct child on Unix or a held
// job on Windows. Keep that ownership through the last signal.
func CleanupProcessGroup(pgid int, grace time.Duration) {
	if !processGroupAlive(pgid) || SignalGroup(pgid, syscall.SIGTERM) != nil {
		return
	}
	// On Unix the zombie leader can keep signal 0 successful by itself.
	if !waitGroupGoneAlive(pgid, grace, osGroupHasLiveMember) {
		_ = SignalGroup(pgid, syscall.SIGKILL)
	}
}

// RunAcceptanceCommand waits for a shell prepared with proc.NewGroup and
// group cancellation. Attach the Windows job before the shell can fork:
// taskkill cannot find descendants once their parent has exited.
func RunAcceptanceCommand(cmd *exec.Cmd, output io.Writer) error {
	cmd.Stdout, cmd.Stderr = output, output
	// os/exec can call Cancel even after Process.Wait reaps the shell.
	// Disarm it and join any in-flight group signal before giving up the PID.
	var cancelOnce sync.Once
	if cancel := cmd.Cancel; cancel != nil {
		cmd.Cancel = func() error {
			err := os.ErrProcessDone
			cancelOnce.Do(func() { err = cancel() })
			return err
		}
	}
	disarm := func() { cancelOnce.Do(func() {}) }
	suspendExecutorStart(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	release, err := joinGroup(pid)
	defer release()
	if err == nil {
		err = resumeExecutor(pid)
	}
	if err != nil {
		disarm()
		_ = stopDirectProcess(cmd.Process)
		_ = cmd.Wait()
		return err
	}
	// osWaitExecutor runs cleanup before Wait on Unix, and after Wait
	// with the job handle still held on Windows.
	err, _ = osWaitExecutor(cmd.Wait, pid, func() waitCopyResult {
		disarm()
		CleanupProcessGroup(pid, 100*time.Millisecond)
		return waitCopyResult{}
	})
	// A successful shell may leave a descendant holding the output pipe.
	// Preserve real exit errors and cancellation.
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState.Success() {
		return nil
	}
	return err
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

// stopDirectProcess uses the launching process handle while it is still
// owned by the caller.
func stopDirectProcess(p *os.Process) error {
	if p == nil || p.Pid <= 1 || p.Pid == os.Getpid() {
		return ErrRefused
	}
	return p.Kill()
}
