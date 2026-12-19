package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
)

func TestManagedHost(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("refuses_managed_marker_without_recursion", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "host", "a-e2e-guard")
		cmd.Env = append(proc.ExecutorEnv(os.Environ()),
			"CARDEX_HOME="+t.TempDir(),
			"CARDEX_SCHED_HOST=1",
			"CARDEX_SCHED_ATTEMPT=a-e2e-guard",
			proc.ManagedExecutorEnv+"=1",
		)
		var out bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		if err == nil {
			t.Fatalf("expected non-zero exit, got success; out=%s", out.String())
		}
		if !strings.Contains(out.String(), "refusing test binary host launch") {
			t.Fatalf("expected guard refusal, got: %s", out.String())
		}
	})

	t.Run("startE2EHost_clears_managed_and_unregisters", func(t *testing.T) {
		t.Setenv(proc.ManagedExecutorEnv, "1")
		home := t.TempDir()
		pid, done, err := startE2EHost(context.Background(), home, "a-e2e-once")
		if err != nil {
			t.Fatalf("startE2EHost: %v", err)
		}
		rememberE2E(e2eStart{home: home, id: "a-e2e-once", pid: pid, done: done})
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			signalE2E(e2eStart{home: home, id: "a-e2e-once", pid: pid, done: done})
			t.Fatalf("startE2EHost did not exit promptly")
		}
		if _, ok := takeE2EByKey(home, "a-e2e-once", pid); ok {
			t.Fatalf("expected completed host to be unregistered from e2eStarted")
		}
		logBytes, err := os.ReadFile(filepath.Join(home, "attempts", "a-e2e-once", "launcher.log"))
		if err != nil {
			t.Fatalf("read launcher.log: %v", err)
		}
		if strings.Contains(string(logBytes), "=== RUN") || strings.Contains(string(logBytes), "refusing test binary host launch") {
			t.Fatalf("unexpected fallback output in launcher.log: %s", string(logBytes))
		}
	})
}
