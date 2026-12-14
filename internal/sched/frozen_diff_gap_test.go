package sched

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
)

func TestFrozenDiffUnavailableRecordsMissing(t *testing.T) {
	fx := newRebaseScopeFixture(t)
	for _, tc := range []struct{ id, body string }{
		{"review-frozen-empty", ""},
		{"review-frozen-off", `{"blocked_review_recovery":"off"}`},
		{"review-frozen-bool", `{"blocked_review_recovery":true}`},
		{"review-frozen-upper", `{"blocked_review_recovery":"ON"}`},
	} {
		if tc.body == "" {
			if err := os.Remove(filepath.Join(fx.home, "config.json")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		} else {
			fx.setSwitch(t, tc.body)
		}
		_, off := fx.prompt(t, tc.id)
		if strings.Contains(off, `"missing"`) || strings.Contains(off, loop.FrozenDiffRecordedBaseNotAncestor) {
			t.Fatalf("config %q recorded a frozen-diff gap", tc.body)
		}
	}
	fx.setSwitch(t, `{"blocked_review_recovery":"on"}`)
	attempt, on := fx.prompt(t, "review-frozen-on")
	for _, want := range []string{
		`"evidence_status":"unavailable"`,
		"frozen_diff_unavailable",
		`"missing":"` + loop.FrozenDiffRecordedBaseNotAncestor + `"`,
	} {
		if !strings.Contains(on, want) {
			t.Errorf("prompt missing %s", want)
		}
	}
	if strings.Contains(on, `"diff"`) || strings.Contains(on, "review_scope") || strings.Contains(on, "previous_candidate") {
		t.Fatal("recording the gap invented a diff or an old review scope")
	}
	events := eventsOfType(t, fx.db, "attempt:"+attempt.ID, stageHandoffFallback)
	if len(events) != 1 || !strings.Contains(string(events[0].Data), `"missing":"`+loop.FrozenDiffRecordedBaseNotAncestor+`"`) {
		t.Fatalf("fallback event %+v", events)
	}

	current, err := fx.db.GetAttempt(t.Context(), "rebase-a1")
	if err != nil {
		t.Fatal(err)
	}
	emptyHead := current
	emptyHead.HeadCommit = ""
	diff, missing, err := explainStageReviewDiff(t.Context(), fx.db, fx.source, emptyHead, fx.repo)
	if err != nil || diff != nil || missing != loop.FrozenDiffCandidateHeadEmpty {
		t.Fatalf("empty head diff=%+v missing=%s err=%v", diff, missing, err)
	}
	emptyBase := current
	emptyBase.BaseCommit = ""
	diff, missing, err = explainStageReviewDiff(t.Context(), fx.db, fx.source, emptyBase, fx.repo)
	if err != nil || diff != nil || missing != loop.FrozenDiffRecordedBaseEmpty {
		t.Fatalf("empty base diff=%+v missing=%s err=%v", diff, missing, err)
	}
}
