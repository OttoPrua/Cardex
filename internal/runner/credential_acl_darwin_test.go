package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCredentialACLCheckTimesOut(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	savedCommand := credentialACLCommand
	savedTimeout := credentialACLTimeout
	t.Cleanup(func() {
		credentialACLCommand = savedCommand
		credentialACLTimeout = savedTimeout
	})
	credentialACLTimeout = 50 * time.Millisecond
	credentialACLCommand = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 30")
	}

	start := time.Now()
	err = verifyCredentialACL(path, before)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("ACL timeout error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("ACL check exceeded its bound: %v", elapsed)
	}
}
