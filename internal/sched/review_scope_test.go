package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestReviewScopeSwitchDefaultsOff(t *testing.T) {
	home := t.TempDir()
	if incrementalReviewScopeEnabled("") || incrementalReviewScopeEnabled(home) {
		t.Fatal("missing config enabled incremental scope")
	}
	path := filepath.Join(home, "config.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, body := range []string{
		"",
		" \n",
		"{}",
		`{"loop":{"rework_limit":2}}`,
		`{"incremental_review_scope":"off"}`,
		`{"incremental_review_scope":""}`,
		`{"incremental_review_scope":" on "}`,
		`{"incremental_review_scope":"ON"}`,
		`{"incremental_review_scope":true}`,
		`{"incremental_review_scope":false}`,
		`{"incremental_review_scope":null}`,
		`{"incremental_review_scope":1}`,
		"{",
	} {
		write(body)
		if incrementalReviewScopeEnabled(home) {
			t.Fatalf("disabled config enabled scope: %s", body)
		}
	}
	write(`{"scratch_dir":"scratch","incremental_review_scope":"on"}`)
	if !incrementalReviewScopeEnabled(home) {
		t.Fatal(`"on" did not enable incremental scope`)
	}
}

func TestReviewScopeAcceptsOnlyAddedFieldWithinBudget(t *testing.T) {
	without := []byte(`{"diff":{"base":"` + strings.Repeat("ab", 20) + `","candidate":"` + strings.Repeat("cd", 20) + `","paths":["a.txt"]},"short_evidence":{"version":1}}`)
	scope := `{"original_base":"` + strings.Repeat("ab", 20) + `","previous_candidate":"` + strings.Repeat("ef", 20) + `","candidate":"` + strings.Repeat("cd", 20) + `","changed_paths_since_previous":["fix.txt"]}`
	with := []byte(`{"diff":{"base":"` + strings.Repeat("ab", 20) + `","candidate":"` + strings.Repeat("cd", 20) + `","paths":["a.txt"]},"review_scope":` + scope + `,"short_evidence":{"version":1}}`)
	if !acceptsReviewScope(without, with) {
		t.Fatal("scope that preserves the handoff was rejected")
	}
	if acceptsReviewScope(without, []byte(string(with)+strings.Repeat(" ", stagePromptLimit))) {
		t.Fatal("over-budget scope accepted")
	}
	dropped := []byte(`{"diff":{"base":"` + strings.Repeat("ab", 20) + `","candidate":"` + strings.Repeat("cd", 20) + `","paths":["a.txt"]},"review_scope":` + scope + `}`)
	if acceptsReviewScope(without, dropped) {
		t.Fatal("scope was allowed to drop short evidence")
	}
}

func TestReviewScopeSmallFixKeepsCumulativeDiff(t *testing.T) {
	fx := newLinearScopeFixture(t)
	stageEvent(t, fx.db, "card:"+fx.source.ID, "review_verdict", map[string]any{
		"review_card_id": "old-review",
		"verdict":        "pass",
		"opinion":        "SYNTHETIC-OLD-REVIEW-OPINION",
		"verdict_coordinate": map[string]string{
			"status": "bound", "base": fx.base, "head": fx.previous,
		},
	})
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	body, prompt := fx.handoff(t, "review-on")
	var doc stageHandoff
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.FrozenDiff == nil || doc.ReviewScope == nil {
		t.Fatalf("missing ranges: diff=%+v scope=%+v", doc.FrozenDiff, doc.ReviewScope)
	}
	if doc.FrozenDiff.Base != fx.base || doc.FrozenDiff.Candidate != fx.head {
		t.Fatalf("cumulative range %+v", doc.FrozenDiff)
	}
	samePaths(t, doc.FrozenDiff.Paths, "base-change.txt", "fix.txt")
	scope := doc.ReviewScope
	if scope.OriginalBase != fx.base || scope.PreviousCandidate != fx.previous || scope.Candidate != fx.head {
		t.Fatalf("incremental coordinates %+v", scope)
	}
	samePaths(t, scope.ChangedPathsSincePrevious, "fix.txt")
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	scopeJSON := raw["review_scope"]
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(scopeJSON, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"original_base", "previous_candidate", "candidate", "changed_paths_since_previous"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("scope missing %s", key)
		}
	}
	if len(keys) != 4 {
		t.Fatalf("scope keys %v", keys)
	}
	for _, unwanted := range []string{"SYNTHETIC-OLD-REVIEW-OPINION", `"verdict":"pass"`, `"mode"`, "focus_points"} {
		if bytes.Contains(body, []byte(unwanted)) || strings.Contains(prompt, unwanted) {
			t.Errorf("handoff copied %s", unwanted)
		}
	}
	for _, want := range []string{fx.base, fx.previous, fx.head, "fix.txt", "base-change.txt", "FROZEN-ACCEPTANCE-PURPOSE"} {
		if !bytes.Contains(body, []byte(want)) || !strings.Contains(prompt, want) {
			t.Errorf("handoff or prompt lost %s", want)
		}
	}
}

func TestReviewScopeDisabledHandoffBytesMatch(t *testing.T) {
	fx := newLinearScopeFixture(t)
	var off []byte
	for i, body := range []string{
		"",
		"{}",
		`{"incremental_review_scope":"off"}`,
		`{"incremental_review_scope":false}`,
		`{"incremental_review_scope":true}`,
		"{",
	} {
		if body == "" {
			if err := os.Remove(filepath.Join(fx.home, "config.json")); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		} else {
			fx.setSwitch(t, body)
		}
		got, prompt := fx.handoff(t, "review-off-"+string(rune('a'+i)))
		if bytes.Contains(got, []byte("review_scope")) || bytes.Contains(got, []byte("previous_candidate")) || strings.Contains(prompt, "review_scope") {
			t.Fatalf("disabled config %q changed the handoff", body)
		}
		if !bytes.Contains(got, []byte(fx.base)) || !bytes.Contains(got, []byte("base-change.txt")) || !bytes.Contains(got, []byte("fix.txt")) {
			t.Fatalf("disabled handoff lost the cumulative diff: %s", body)
		}
		if off == nil {
			off = got
			continue
		}
		if !bytes.Equal(off, got) {
			t.Fatalf("config %q changed handoff bytes", body)
		}
	}
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	on, _ := fx.handoff(t, "review-enabled")
	if bytes.Equal(off, on) {
		t.Fatal("enabled switch did not add a scope")
	}
	if !onlyAddsReviewScope(off, on) {
		t.Fatal("enabled handoff changed more than review_scope")
	}
}

func TestReviewScopeForkMatchesDisabledHandoff(t *testing.T) {
	fx := newForkScopeFixture(t)
	off, _ := fx.handoff(t, "review-fork-off")
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	on, prompt := fx.handoff(t, "review-fork-on")
	if !bytes.Equal(off, on) {
		t.Fatal("unproven ancestry changed the handoff")
	}
	var doc stageHandoff
	if err := json.Unmarshal(on, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ReviewScope != nil || bytes.Contains(on, []byte("review_scope")) || strings.Contains(prompt, "previous_candidate") {
		t.Fatal("fork produced an incremental scope")
	}
	if doc.FrozenDiff == nil || doc.FrozenDiff.Base != fx.base || doc.FrozenDiff.Candidate != fx.head {
		t.Fatalf("fork lost the cumulative diff: %+v", doc.FrozenDiff)
	}
	samePaths(t, doc.FrozenDiff.Paths, "other.txt")
}

func TestReviewScopeRebaseDoesNotInventRange(t *testing.T) {
	fx := newRebaseScopeFixture(t)
	_, off := fx.prompt(t, "review-rebase")
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	_, on := fx.prompt(t, "review-rebase")
	if off != on {
		t.Fatal("rebase ancestry changed the fallback handoff")
	}
	for _, unwanted := range []string{"review_scope", "previous_candidate", "changed_paths_since_previous", `"diff"`} {
		if strings.Contains(on, unwanted) {
			t.Errorf("rebase fallback invented %s", unwanted)
		}
	}
	if !strings.Contains(on, "frozen_diff_unavailable") || !strings.Contains(on, `"evidence_status":"unavailable"`) {
		t.Fatal("rebase did not keep the existing frozen-diff fallback")
	}
}

func TestReviewScopeMismatchedBaseOmitsScope(t *testing.T) {
	fx := newMismatchedBaseFixture(t)
	off, _ := fx.handoff(t, "review-mismatch-off")
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	on, _ := fx.handoff(t, "review-mismatch-on")
	if !bytes.Equal(off, on) {
		t.Fatal("mismatched recorded base changed the handoff")
	}
	var doc stageHandoff
	if err := json.Unmarshal(on, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ReviewScope != nil || doc.FrozenDiff == nil || doc.FrozenDiff.Base != fx.base || doc.FrozenDiff.Candidate != fx.head {
		t.Fatalf("cumulative diff missing or scope invented: %+v %+v", doc.FrozenDiff, doc.ReviewScope)
	}
	samePaths(t, doc.FrozenDiff.Paths, "base-change.txt", "fix.txt")
}

func TestReviewScopeRepairParentIsPreviousCandidate(t *testing.T) {
	fx := newRepairScopeFixture(t)
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	body, _ := fx.handoff(t, "review-repair")
	var doc stageHandoff
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.FrozenDiff == nil || doc.ReviewScope == nil {
		t.Fatalf("repair ranges: diff=%+v scope=%+v", doc.FrozenDiff, doc.ReviewScope)
	}
	if doc.FrozenDiff.Base != fx.base || doc.FrozenDiff.Candidate != fx.head {
		t.Fatalf("repair cumulative range %+v", doc.FrozenDiff)
	}
	samePaths(t, doc.FrozenDiff.Paths, "base-change.txt", "fix.txt")
	scope := doc.ReviewScope
	if scope.OriginalBase != fx.base || scope.PreviousCandidate != fx.previous || scope.Candidate != fx.head {
		t.Fatalf("repair incremental coordinates %+v", scope)
	}
	samePaths(t, scope.ChangedPathsSincePrevious, "fix.txt")
}

func TestReviewScopeMergeParentsAreNotOnePrevious(t *testing.T) {
	fx := newMergeScopeFixture(t)
	off, _ := fx.handoff(t, "review-merge-off")
	fx.setSwitch(t, `{"incremental_review_scope":"on"}`)
	on, _ := fx.handoff(t, "review-merge-on")
	if !bytes.Equal(off, on) {
		t.Fatal("ambiguous merge ancestry changed the handoff")
	}
	var doc stageHandoff
	if err := json.Unmarshal(on, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.ReviewScope != nil || doc.FrozenDiff == nil || doc.FrozenDiff.Base != fx.base || doc.FrozenDiff.Candidate != fx.head {
		t.Fatalf("merge cumulative diff: %+v scope=%+v", doc.FrozenDiff, doc.ReviewScope)
	}
	samePaths(t, doc.FrozenDiff.Paths, "b.txt", "c.txt")
}

type scopeFixture struct {
	home, repo     string
	db             *store.Store
	obj            model.Objective
	source         model.Card
	reviewID       string
	base, previous string
	head           string
	r              *Runner
}

func (f scopeFixture) setSwitch(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f scopeFixture) handoff(t *testing.T, id string) ([]byte, string) {
	t.Helper()
	attempt, prompt := f.prompt(t, id)
	body, err := os.ReadFile(filepath.Join(filepath.Dir(attempt.PromptPath), stageHandoffName))
	if err != nil {
		t.Fatal(err)
	}
	return body, prompt
}

func (f scopeFixture) prompt(t *testing.T, id string) (model.Attempt, string) {
	t.Helper()
	stageEvent(t, f.db, "attempt:"+id, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: f.source.ID})
	review := model.Card{
		ID: f.reviewID, Objective: f.obj.ID, Kind: model.KindReview, Title: "Review synthetic change",
		Body: "Perform this review", ReworkNote: "SYNTHETIC-OLD-REVIEW-OPINION", Deps: []string{f.source.ID},
	}
	return writeStageTestPrompt(t, f.r, f.db, review, f.obj, f.repo, f.head, id, 0)
}

func newLinearScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "linear-source")
	fx.base = rev(t, fx.repo, "HEAD")
	fx.previous = commitScopeFile(t, fx.repo, "base-change.txt", "first synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "linear-a0", fx.base, fx.previous, model.OutcomePassed, 0)
	fx.head = commitScopeFile(t, fx.repo, "fix.txt", "fix synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "linear-a1", fx.previous, fx.head, model.OutcomePassed, 1)
	if err := fx.db.SaveAcceptanceSpec(t.Context(), fx.source, model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE",
		Requirements: []string{"FROZEN-REQUIREMENT"}, NonGoals: []string{"FROZEN-NON-GOAL"},
	}); err != nil {
		t.Fatal(err)
	}
	return fx
}

func newForkScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "fork-source")
	fx.base = rev(t, fx.repo, "HEAD")
	git(t, fx.repo, "checkout", "-b", "side")
	side := commitScopeFile(t, fx.repo, "side.txt", "side synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "fork-a0", fx.base, side, model.OutcomePassed, 0)
	git(t, fx.repo, "checkout", "main")
	fx.head = commitScopeFile(t, fx.repo, "other.txt", "other synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "fork-a1", fx.base, fx.head, model.OutcomePassed, 1)
	return fx
}

func newRebaseScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "rebase-source")
	base := rev(t, fx.repo, "HEAD")
	git(t, fx.repo, "checkout", "-b", "side")
	side := commitScopeFile(t, fx.repo, "side.txt", "side synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "rebase-a0", base, side, model.OutcomePassed, 0)
	git(t, fx.repo, "checkout", "main")
	fx.head = commitScopeFile(t, fx.repo, "other.txt", "other synthetic\n")
	// The recorded base names the abandoned commit, which is not an ancestor.
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "rebase-a1", side, fx.head, model.OutcomePassed, 1)
	fx.base = side
	return fx
}

func newMismatchedBaseFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "mismatch-source")
	fx.base = rev(t, fx.repo, "HEAD")
	previous := commitScopeFile(t, fx.repo, "base-change.txt", "first synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "mismatch-a0", fx.base, previous, model.OutcomePassed, 0)
	fx.head = commitScopeFile(t, fx.repo, "fix.txt", "fix synthetic\n")
	// Current commit really continues previous, but the recorded base does not say so.
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "mismatch-a1", fx.base, fx.head, model.OutcomePassed, 1)
	fx.previous = previous
	return fx
}

func newRepairScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "repair-root")
	fx.base = rev(t, fx.repo, "HEAD")
	fx.previous = commitScopeFile(t, fx.repo, "base-change.txt", "first synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "repair-dev", fx.base, fx.previous, model.OutcomePassed, 0)
	repair := model.Card{
		ID: "repair-follow", Objective: fx.obj.ID, Kind: model.KindRepair, Title: "synthetic repair",
		Status: model.CardReviewing, Deps: []string{fx.source.ID},
	}
	if err := fx.db.CreateCard(t.Context(), &repair); err != nil {
		t.Fatal(err)
	}
	fx.head = commitScopeFile(t, fx.repo, "fix.txt", "fix synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, repair, "repair-a1", fx.previous, fx.head, model.OutcomePassed, 0)
	fx.source = repair
	fx.reviewID = "rv-repair-scope"
	return fx
}

func newMergeScopeFixture(t *testing.T) scopeFixture {
	t.Helper()
	fx := newScopeRepo(t, "merge-source")
	fx.base = rev(t, fx.repo, "HEAD")
	git(t, fx.repo, "checkout", "-b", "side")
	side := commitScopeFile(t, fx.repo, "b.txt", "b synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "merge-b", fx.base, side, model.OutcomePassed, 0)
	git(t, fx.repo, "checkout", "main")
	mainTip := commitScopeFile(t, fx.repo, "c.txt", "c synthetic\n")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "merge-c", fx.base, mainTip, model.OutcomePassed, 1)
	git(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "merge", "-m", "merge", "side")
	fx.head = rev(t, fx.repo, "HEAD")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "merge-m", mainTip, fx.head, model.OutcomePassed, 2)
	return fx
}

func newScopeRepo(t *testing.T, cardID string) scopeFixture {
	t.Helper()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(t.Context(), objID)
	if err != nil {
		t.Fatal(err)
	}
	source := model.Card{
		ID: cardID, Objective: objID, Kind: model.KindDev, Title: "Synthetic task scope",
		Status: model.CardReviewing,
	}
	if err := db.CreateCard(t.Context(), &source); err != nil {
		t.Fatal(err)
	}
	return scopeFixture{
		home: home, repo: repo, db: db, obj: obj, source: source,
		reviewID: "rv-" + cardID, r: New(home),
	}
}

func commitScopeFile(t *testing.T, repo, file, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", file)
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", file)
	return rev(t, repo, "HEAD")
}

func samePaths(t *testing.T, got []string, want ...string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	slices.Sort(g)
	slices.Sort(w)
	if !slices.Equal(g, w) {
		t.Fatalf("paths %v want %v", got, want)
	}
}

func TestReviewScopeDeriveRejectsCancelledContext(t *testing.T) {
	fx := newLinearScopeFixture(t)
	current, err := fx.db.GetAttempt(t.Context(), "linear-a1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	scope, err := deriveIncrementalReviewScope(ctx, fx.db, fx.source, current, fx.repo, &stageDiff{
		Base: fx.base, Candidate: fx.head, Paths: []string{"base-change.txt", "fix.txt"},
	})
	if err == nil || scope != nil {
		t.Fatalf("cancelled derive returned scope=%+v err=%v", scope, err)
	}
}
