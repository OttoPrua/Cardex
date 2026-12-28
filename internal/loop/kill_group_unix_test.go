//go:build unix

package loop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
)

func TestKillGroupAcceptanceCancel(t *testing.T) {
	repo, head := integrationRepo(t)
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	// The background shell execs sleep with stdout still connected to cat.
	command := `sh -c 'echo "$1 $$" > "$2"; exec sleep 60' sh "$$" '` +
		strings.ReplaceAll(pidFile, "'", "'\\''") + `' | cat & wait`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var doneErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, doneErr = acceptancePasses(ctx, repo, head, []string{command}, "")
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	var group, pid int
	startup := time.After(10 * time.Second)
	for {
		data, err := os.ReadFile(pidFile)
		if err == nil && strings.HasSuffix(string(data), "\n") {
			if _, err := fmt.Sscan(string(data), &group, &pid); err != nil || group <= 1 || pid <= 1 || group == pid {
				t.Fatalf("invalid process IDs %q", data)
			}
			break
		}
		select {
		case <-done:
			t.Fatalf("acceptance exited before sleep started: %v", doneErr)
		case <-startup:
			t.Fatalf("waiting for sleep PID: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != group || group == syscall.Getpgrp() {
		t.Fatalf("sleep %d group = %d, want isolated group %d: %v", pid, pgid, group, err)
	}
	t.Cleanup(func() {
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid == group {
			_ = host.SignalProcess(pid, syscall.SIGKILL)
		}
	})

	cancel()
	select {
	case <-done:
		if !errors.Is(doneErr, context.Canceled) {
			t.Fatalf("acceptance returned %v, want context.Canceled", doneErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acceptance still running 5s after cancellation")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := host.SignalProcess(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("probe sleep %d after cancellation: %v, want ESRCH", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
