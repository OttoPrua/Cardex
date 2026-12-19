package merge

import (
	"context"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1AcceptRunMergeChecksPrecheckAnd127(t *testing.T) {
	dir := t.TempDir()
	out, failed := runMergeChecks(context.Background(), dir, []string{"验证合并后所有功能正常"}, "", "", false)
	if !failed || !model.IsInvalidAcceptanceExcerpt(out) {
		t.Fatalf("expected invalid acceptance failure in runMergeChecks, got failed=%v out=%q", failed, out)
	}
	out, failed = runMergeChecks(context.Background(), dir, []string{"nonexistent_merge_cmd_999"}, "", "", false)
	if !failed || !model.IsInvalidAcceptanceExcerpt(out) {
		t.Fatalf("expected missing-command 127 in runMergeChecks, got failed=%v out=%q", failed, out)
	}
}
