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
)

func TestKillGroupAcceptanceCancel(t *testing.T) {
	repo, head := integrationRepo(t)
	pidFile := filepath.Join(t.TempDir(), "sleep.pid")
	// The background shell execs sleep with stdout still connected to cat.
	command := `sh -c 'echo "$1 $$" > "$2"; exec sleep 60' sh "$$" '` +
		strings.ReplaceAll(pidFile, "'", "'\\''") + `' | cat & wait`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := acceptancePasses(ctx, repo, head, []string{command}, "")
		done <- err
	}()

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
		case err := <-done:
			t.Fatalf("acceptance exited before sleep started: %v", err)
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
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("acceptance returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("acceptance still running 5s after cancellation")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("probe sleep %d after cancellation: %v, want ESRCH", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
