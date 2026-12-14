package sched

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/workspace"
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

func TestFrozenFallbackEventKeepsOriginalReasonWhenScopeFails(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	base := rev(t, repo, "HEAD")
	src := model.Card{
		ID: "scope-source", Objective: objID, Kind: model.KindDev, Title: "synthetic source",
		Tier: model.TierT2, Status: model.CardReviewing,
	}
	if err := db.CreateCard(ctx, &src); err != nil {
		t.Fatal(err)
	}
	branch(t, repo, objID, src.ID, "change.txt", "synthetic\n")
	ref := cardBranchName(objID, src.ID)
	head := rev(t, repo, ref)
	sourceDir := filepath.Join(home, "attempts", "scope-source-a")
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sourceAttempt := model.Attempt{
		ID: "scope-source-a", Card: src.ID, Branch: ref, BaseCommit: base, HeadCommit: head,
		Outcome: model.OutcomePassed, PromptPath: filepath.Join(sourceDir, "prompt.txt"),
	}
	if err := db.CreateAttempt(ctx, &sourceAttempt); err != nil {
		t.Fatal(err)
	}
	rv := model.Card{
		ID: "scope-review", Objective: objID, Kind: model.KindReview, Title: "strict review",
		Tier: model.TierT1, Status: model.CardReady, StrictDeps: true, Deps: []string{src.ID},
	}
	if err := db.CreateCard(ctx, &rv); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "review")
	git(t, repo, "worktree", "add", "--detach", wt, head)
	dest := model.Attempt{
		ID: "scope-review-a", Card: rv.ID, Worktree: wt, BaseCommit: head,
		PromptPath: filepath.Join(home, "attempts", "scope-review-a", "prompt.txt"),
	}
	if err := db.CreateAttempt(ctx, &dest); err != nil {
		t.Fatal(err)
	}
	stageEvent(t, db, "attempt:"+dest.ID, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: src.ID})

	prev := verifyStageObjectScope
	t.Cleanup(func() { verifyStageObjectScope = prev })
	calls := 0
	verifyStageObjectScope = func(ctx context.Context, repo, worktree, commit string) bool {
		calls++
		if calls == 1 {
			return workspace.VerifyReviewObjectScope(ctx, repo, worktree, commit)
		}
		return false
	}
	r := New(home)
	if err := r.writePrompt(ctx, db, rv, obj, model.Project{RepoPath: repo}, &dest); err != nil {
		t.Fatal(err)
	}
	prompt := string(mustRead(t, dest.PromptPath))
	if !strings.Contains(prompt, `"reason":"strict_review_git_object_scope_unverified"`) || strings.Contains(prompt, `"diff"`) {
		t.Fatalf("prompt did not discard the recovered range: %s", prompt)
	}
	events := eventsOfType(t, db, "attempt:"+dest.ID, stageHandoffFallback)
	if len(events) != 1 {
		t.Fatalf("fallback events %+v", events)
	}
	body := string(events[0].Data)
	if !strings.Contains(body, `"reason":"stage_evidence_unavailable"`) || strings.Contains(body, "strict_review_git_object_scope_unverified") || strings.Contains(body, `"missing"`) {
		t.Fatalf("fallback reason changed while recovery was off: %s", body)
	}
}
