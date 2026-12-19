package harvest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1AcceptRunAcceptancePrecheckAnd127(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "should_not_exist")
	st, out, _, runs, err := runAcceptance(context.Background(), dir, []string{"touch " + marker, "检查输出结果"}, os.Environ())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if st != acceptFailed || !model.IsInvalidAcceptanceExcerpt(out) {
		t.Fatalf("expected invalid acceptance failure, got state=%v out=%q", st, out)
	}
	if len(runs) != 0 {
		t.Fatalf("must not execute any command when full list pre-check fails, ran %d", len(runs))
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatalf("first command executed despite invalid second command")
	}

	st, out, _, _, err = runAcceptance(context.Background(), dir, []string{"nonexistent_cardex_s1_cmd_999"}, os.Environ())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if st != acceptFailed || !model.IsInvalidAcceptanceExcerpt(out) {
		t.Fatalf("expected missing-command 127 to mark invalid acceptance, got state=%v out=%q", st, out)
	}

	script := filepath.Join(dir, "self127.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, out, _, _, err = runAcceptance(context.Background(), dir, []string{"./self127.sh"}, os.Environ())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if st != acceptFailed || model.IsInvalidAcceptanceExcerpt(out) {
		t.Fatalf("script exiting 127 must remain ordinary test failure, got state=%v out=%q", st, out)
	}
}
