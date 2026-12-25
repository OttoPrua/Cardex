//go:build darwin || linux

package host

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/pty"
)

const (
	detachedPTYHelperEnv = "CARDEX_TEST_DETACHED_PTY_HELPER"
	detachedPTYPIDEnv    = "CARDEX_TEST_DETACHED_PTY_PIDFILE"
)

func TestDetachedPTYSleeperHelper(t *testing.T) {
	if os.Getenv(detachedPTYHelperEnv) != "1" {
		return
	}
	sleeper := exec.Command("/bin/sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	sleeper.Stdin = os.Stdin
	sleeper.Stdout = os.Stdout
	sleeper.Stderr = os.Stderr
	if err := sleeper.Start(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	pid := []byte(strconv.Itoa(sleeper.Process.Pid) + "\n")
	if err := os.WriteFile(os.Getenv(detachedPTYPIDEnv), pid, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := sleeper.Process.Release(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func TestPTYDeadlineReturnsWithDetachedSlaveHolder(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "sleeper.pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestDetachedPTYSleeperHelper$")
	cmd.Env = append(os.Environ(), detachedPTYHelperEnv+"=1", detachedPTYPIDEnv+"="+pidFile)
	session, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	pid := session.Cmd.Process.Pid
	sleeperPID := 0
	t.Cleanup(func() {
		if sleeperPID > 1 {
			_ = SignalProcess(sleeperPID, syscall.SIGKILL)
		}
		killGroup(pid)
		_ = session.Master.Close()
	})

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(io.Discard, session.Master)
	}()
	for deadline := time.Now().Add(400 * time.Millisecond); time.Now().Before(deadline); {
		raw, readErr := os.ReadFile(pidFile)
		if readErr == nil {
			sleeperPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if sleeperPID > 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sleeperPID <= 1 {
		t.Fatal("detached sleeper did not start")
	}

	started := time.Now()
	identity, err := captureProcessIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	executor := trackedExecutor{identity: &identity}
	stop, killed, _ := executor.arm(context.Background(), pid, 500*time.Millisecond, func() {
		_ = session.Master.Close()
	})
	defer stop()

	type waitResult struct {
		err  error
		copy waitCopyResult
	}
	done := make(chan waitResult, 1)
	go func() {
		waitErr, result := osWaitExecutor(session.Wait, pid, func() waitCopyResult {
			return executor.waitCopy(copied, stop, killed, pid)
		})
		done <- waitResult{err: waitErr, copy: result}
	}()
	select {
	case result := <-done:
		if result.err == nil {
			t.Fatal("PTY helper exited before the deadline")
		}
		if result.copy.captureTimedOut {
			t.Fatal("closing the PTY master did not unblock capture")
		}
		if result.copy.unreapedGroup {
			t.Fatal("reaped PTY child group reported as unreaped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("PTY deadline remained blocked by the detached slave holder")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("PTY deadline took %s", elapsed)
	}
}
