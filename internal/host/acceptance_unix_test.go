//go:build !windows

package host

import (
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
)

func TestCX33AcceptanceGroupReuse(t *testing.T) {
	cmd := proc.Shell(t.Context(), "sleep 1 &")
	proc.NewGroup(cmd)
	cmd.WaitDelay = 50 * time.Millisecond
	cmd.Cancel = func() error { return SignalGroup(cmd.Process.Pid, syscall.SIGKILL) }

	prev := signalKill
	t.Cleanup(func() { signalKill = prev })
	var term, kill bool
	signalKill = func(pid int, sig syscall.Signal) error {
		if pid != -cmd.Process.Pid || cmd.ProcessState != nil {
			// Model immediate PGID reuse after Wait. Even a liveness
			// probe succeeds, but the group is no longer ours.
			if sig != 0 {
				t.Errorf("signal %v to unowned group %d", sig, -pid)
			}
			return nil
		}
		switch sig {
		case syscall.SIGTERM:
			term = true // child ignores TERM and keeps the output pipe open
		case syscall.SIGKILL:
			kill = true
			return prev(pid, sig)
		}
		return nil
	}
	if err := RunAcceptanceCommand(cmd, io.Discard); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Cancel() // simulate a late context watcher
	if !term || !kill {
		t.Fatalf("cleanup before reap: TERM=%t KILL=%t", term, kill)
	}
}
