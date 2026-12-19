package sched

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

// TestManagedHostGuardRefusesRecursiveTestBinary verifies that invoking the
// test binary with exact `host <attempt-id>` but invalid or managed markers
// exits non-zero immediately instead of falling through into testing.Main().
func TestManagedHostGuardRefusesRecursiveTestBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		env  []string
	}{
		{
			name: "managed_marker_present",
			env: []string{
				"CARDEX_HOME=" + t.TempDir(),
				"CARDEX_SCHED_HOST=1",
				"CARDEX_SCHED_ATTEMPT=a-guard-1",
				proc.ManagedExecutorEnv + "=1",
			},
		},
		{
			name: "missing_sched_host",
			env: []string{
				"CARDEX_HOME=" + t.TempDir(),
				"CARDEX_SCHED_ATTEMPT=a-guard-2",
			},
		},
		{
			name: "mismatched_attempt",
			env: []string{
				"CARDEX_HOME=" + t.TempDir(),
				"CARDEX_SCHED_HOST=1",
				"CARDEX_SCHED_ATTEMPT=other",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "host", "a-guard-1")
			base := proc.ExecutorEnv(os.Environ())
			cmd.Env = append(base, tc.env...)
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			err := cmd.Run()
			if err == nil {
				t.Fatalf("expected non-zero exit for %s, got success; output=%s", tc.name, out.String())
			}
			if !strings.Contains(out.String(), "refusing test binary host launch") {
				t.Fatalf("expected guard message for %s, got: %s", tc.name, out.String())
			}
		})
	}
}

// TestManagedHostStartDetachedStripsManagedEnv verifies startDetached clears
// CARDEX_MANAGED_EXECUTOR so the spawned test binary enters host.Run once and
// exits cleanly without recursing into testing.Main().
func TestManagedHostStartDetachedStripsManagedEnv(t *testing.T) {
	t.Setenv(proc.ManagedExecutorEnv, "1")
	home := t.TempDir()
	dir := filepath.Join(home, "attempts", "a-missing")
	pid, exited, err := startDetached(context.Background(), home, "a-missing", dir)
	if err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	if pid <= 1 {
		t.Fatalf("expected pid > 1, got %d", pid)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatalf("detached host did not exit promptly (possible recursion)")
	}
	logBytes, err := os.ReadFile(filepath.Join(dir, "launcher.log"))
	if err != nil {
		t.Fatalf("read launcher.log: %v", err)
	}
	if strings.Contains(string(logBytes), "refusing test binary host launch") || strings.Contains(string(logBytes), "=== RUN") {
		t.Fatalf("unexpected test-suite fallback in launcher.log: %s", string(logBytes))
	}
}
