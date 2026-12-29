package sched

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStageReviewUsesColdFrozenEvidence(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	authorContext := "SYNTHETIC-AUTHOR-CONTEXT " + strings.Repeat("unrelated history. ", 600)
	file := filepath.Join(repo, "docs", "design", obj, "context.md")
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(authorContext), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "docs")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "context")
	frozenBase := rev(t, repo, "HEAD")
	source := model.Card{ID: "source-demo", Objective: obj, Kind: model.KindDev, Title: "Synthetic task scope", Body: "SYNTHETIC-AUTHOR-TASK-BODY", Tier: model.TierT2, Status: model.CardReviewing, Acceptance: []string{"git diff --check"}}
	if err := db.CreateCard(ctx, &source); err != nil {
		t.Fatal(err)
	}
	branch(t, repo, obj, source.ID, "change.txt", "synthetic retained change\n")
	head := rev(t, repo, "cardex/"+obj+"/c/"+source.ID)
	wt := filepath.Join(t.TempDir(), "authored")
	git(t, repo, "worktree", "add", "--detach", wt, head)
	dir := filepath.Join(home, "attempts", "a-source")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	att := model.Attempt{ID: "a-source", Card: source.ID, Worktree: wt, BaseCommit: frozenBase, HeadCommit: head, Outcome: model.OutcomePassed, PromptPath: filepath.Join(dir, "prompt.txt")}
	if err := os.WriteFile(att.PromptPath, []byte("SYNTHETIC-AUTHOR-DIALOGUE"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &att); err != nil {
		t.Fatal(err)
	}
	if _, err := harvest.Harvest(ctx, harvest.Input{Attempt: att, Card: source, Home: home, Output: []byte("SYNTHETIC-AUTHOR-OUTPUT")}); err != nil {
		t.Fatal(err)
	}
	rv := model.Card{ID: "rv-demo", Objective: obj, Kind: model.KindReview, Title: "Review synthetic change", Body: "Perform this review", Tier: model.TierT3, Status: model.CardReady, Deps: []string{source.ID}, ReworkNote: "SYNTHETIC-PREVIOUS-REVIEW"}
	if err := db.CreateCard(ctx, &rv); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Launch = func(context.Context, string, string) (int, error) { return 77, nil }
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	a := reviewAttempt(t, db, rv.ID)
	data, err := os.ReadFile(a.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic review prompt bytes: %d; vendor input tokens: unknown; vendor cached tokens: unknown", len(data))
	for _, want := range []string{"cardex-stage-handoff", frozenBase, head, "change.txt", "git diff --check", "acceptance.log", "Perform this review", "SYNTHETIC-AUTHOR-TASK-BODY"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %q in prompt", want)
		}
	}
	for _, unwanted := range []string{"SYNTHETIC-AUTHOR-CONTEXT", "SYNTHETIC-AUTHOR-DIALOGUE", "SYNTHETIC-AUTHOR-OUTPUT", "SYNTHETIC-PREVIOUS-REVIEW", harvest.StageEvidenceName, `"file":"result.md"`, "冻结的验收说明"} {
		if strings.Contains(string(data), unwanted) {
			t.Errorf("prompt copied %q", unwanted)
		}
	}
}

func TestStagePlanThenImplementationAndSafeFallback(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	proj, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := db.GetProject(ctx, proj)
	if err != nil {
		t.Fatal(err)
	}
	p.ForbiddenPaths = []string{"protected/"}
	if err := db.UpdateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	designPath := "docs/design/" + objID + "/path.md"
	contextPath := "docs/design/" + objID + "/context.md"
	for path, body := range map[string]string{designPath: "SYNTHETIC-CURRENT-DESIGN", contextPath: "SYNTHETIC-PREVIOUS-HISTORY"} {
		target := filepath.Join(repo, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "add", "docs")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "design")
	head := rev(t, repo, "HEAD")
	node := model.DesignNode{ID: "n-main", Objective: objID, Layer: model.LayerModule, Status: model.NodeFrozen, DocPath: designPath}
	if err := db.CreateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}

	design := model.Card{ID: "design-stage", Objective: objID, Node: node.ID, Kind: model.KindDesign, Title: "frozen design", Status: model.CardDone}
	firstPlan := model.Card{ID: "plan-stage", Objective: objID, Node: node.ID, Kind: model.KindPlan, Title: "Current implementation plan", Body: "PLAN-CARD-INSTRUCTIONS", Status: model.CardReady}
	dev := model.Card{ID: "scoped-dev", Objective: objID, Node: node.ID, Kind: model.KindDev, Title: "Current dev task", Body: "DEV-CARD-INSTRUCTIONS", Status: model.CardReady}
	for _, card := range []*model.Card{&design, &firstPlan, &dev} {
		if err := db.CreateCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []model.Question{
		{ID: "q-owner", Objective: objID, Scope: node.ID, ScopeKind: "node", Kind: model.QuestionFreeze, Text: "Freeze this design", Answer: "approved"},
		{ID: "q-hold", Objective: objID, Scope: node.ID, ScopeKind: "node", Kind: model.QuestionCustom, Text: "One open decision"},
		{ID: "q-other", Objective: objID, Scope: "n-other", ScopeKind: "node", Kind: model.QuestionCustom, Text: "SYNTHETIC-UNRELATED-DECISION"},
	} {
		if err := db.CreateQuestion(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	stageEvent(t, db, "node:"+node.ID, "loop.freezable", map[string]any{"card": design.ID, "gen": 0})
	stageEvent(t, db, "node:"+node.ID, "loop.freezable", map[string]any{"card": "old-design", "gen": 19})
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 结论\nSynthetic design\n"), 0600); err != nil {
		t.Fatal(err)
	}
	first := stageFixtureAttempt(t, db, home, repo, design, "stage-design", head, head, model.OutcomePassed, 0)
	planAttempt := stageFixtureAttempt(t, db, home, repo, firstPlan, "stage-plan", head, head, model.OutcomePassed, 0)
	stageEvent(t, db, "card:"+dev.ID, loop.StageParentEvent, stageLink{Card: firstPlan.ID, Attempt: planAttempt.ID})

	r := New(home)
	type target struct {
		card                    model.Card
		id, wantStage, sourceID string
	}
	for _, step := range []target{
		{firstPlan, "dest-plan", "planning", first.ID}, {dev, "dest-dev", "implementation", planAttempt.ID},
	} {
		dest, prompt := writeStageTestPrompt(t, r, db, step.card, obj, repo, head, step.id, 0)
		for _, want := range []string{step.wantStage, step.sourceID, "protected/", "approved", "One open decision", contextPath, designPath, step.card.Body} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s: missing %q", step.id, want)
			}
		}
		for _, unwanted := range []string{"SYNTHETIC-PREVIOUS-HISTORY", "SYNTHETIC-UNRELATED-DECISION", "SYNTHETIC-CURRENT-DESIGN"} {
			if strings.Contains(prompt, unwanted) {
				t.Errorf("%s: leaked %q", step.id, unwanted)
			}
		}
		body, err := os.ReadFile(filepath.Join(filepath.Dir(dest.PromptPath), stageHandoffName))
		if err != nil {
			t.Fatal(err)
		}
		var manifest stageHandoff
		if err := json.Unmarshal(body, &manifest); err != nil || manifest.Version != 1 || manifest.Source.Attempt != step.sourceID || manifest.Stage != step.wantStage {
			t.Fatalf("invalid handoff %s: %+v %v", step.id, manifest, err)
		}
	}

	// A malformed or missing exact source artifact leaves the original prompt
	// byte content in use and records the fallback for this attempt only.
	if err := os.WriteFile(filepath.Join(filepath.Dir(planAttempt.PromptPath), harvest.StageEvidenceName), []byte(`{"version":99}`), 0600); err != nil {
		t.Fatal(err)
	}
	fallbackAttempt, old := writeStageTestPrompt(t, r, db, dev, obj, repo, head, "dest-fallback", 0)
	if !strings.Contains(old, "SYNTHETIC-PREVIOUS-HISTORY") || strings.Contains(old, "cardex-stage-handoff") {
		t.Fatal("missing evidence did not use legacy prompt")
	}
	if events := eventsOfType(t, db, "attempt:"+fallbackAttempt.ID, stageHandoffFallback); len(events) != 1 || !strings.Contains(string(events[0].Data), "stage_evidence_unavailable") {
		t.Fatalf("fallback event not scoped to attempt: %+v", events)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(fallbackAttempt.PromptPath), stageHandoffName)); !os.IsNotExist(err) {
		t.Fatalf("fallback wrote handoff: %v", err)
	}
}

func TestStageReworkUsesOnlyTheExactReviewedCandidate(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	base := rev(t, repo, "HEAD")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "--allow-empty", "-m", "reviewed")
	head := rev(t, repo, "HEAD")
	dev := model.Card{ID: "dev-rework", Objective: objID, Kind: model.KindDev, Title: "rework", Body: "SYNTHETIC-DEV-REWORK", Status: model.CardReady, ReworkCount: 1, ReworkNote: "Check synthetic boundary"}
	review := model.Card{ID: "prior-review", Objective: objID, Kind: model.KindReview, Title: "prior review", Status: model.CardDone, Deps: []string{dev.ID}}
	for _, card := range []*model.Card{&dev, &review} {
		if err := db.CreateCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 复核结论\nrework\n- P1 a.txt:1 Synthetic bounded finding\n"), 0600); err != nil {
		t.Fatal(err)
	}
	att := stageFixtureAttempt(t, db, home, repo, review, "reviewed-attempt", head, "", model.OutcomePassed, 0)
	stageEvent(t, db, "attempt:"+att.ID, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: dev.ID})
	stageEvent(t, db, "card:"+dev.ID, "rework", map[string]any{"source": "review", "attempt_id": att.ID, "rework_count": 1, "question_opened": false})
	r := New(home)
	_, prompt := writeStageTestPrompt(t, r, db, dev, obj, repo, head, "correct-rework", 1)
	for _, want := range []string{"review_rework", "Synthetic bounded finding", "Check synthetic boundary", "result.md", "SYNTHETIC-DEV-REWORK"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("review rework is missing %q", want)
		}
	}
	if strings.Count(prompt, "Check synthetic boundary") != 1 {
		t.Error("review note not included exactly once")
	}
	mismatch, legacy := writeStageTestPrompt(t, r, db, dev, obj, repo, base, "stale-rework", 1)
	if strings.Contains(legacy, "review_rework") || !strings.Contains(legacy, "Check synthetic boundary") {
		t.Fatal("mismatched commit did not fall back to its old card note")
	}
	if events := eventsOfType(t, db, "attempt:"+mismatch.ID, stageHandoffFallback); len(events) != 1 || !strings.Contains(string(events[0].Data), "source_not_current") {
		t.Fatalf("missing mismatch fallback: %+v", events)
	}
}

func TestReviewReworkUsesRemainingHandoffBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		note string
	}{
		{name: "chinese-note-fits", note: strings.Repeat("审", 900)},
		{name: "oversized-note-clips", note: strings.Repeat("审", 5000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			_, objID := seedRepo(t, db, repo, "true")
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "--allow-empty", "-m", "reviewed")
			head := rev(t, repo, "HEAD")
			dev := model.Card{ID: "dev-rework", Objective: objID, Kind: model.KindDev, Title: "rework", Body: "SYNTHETIC-DEV-REWORK", Status: model.CardReady, ReworkCount: 1, ReworkNote: tc.note}
			review := model.Card{ID: "prior-review", Objective: objID, Kind: model.KindReview, Title: "prior review", Status: model.CardDone, Deps: []string{dev.ID}}
			for _, card := range []*model.Card{&dev, &review} {
				if err := db.CreateCard(ctx, card); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 复核结论\nrework\n- P1 a.txt:1 Synthetic bounded finding\n"), 0600); err != nil {
				t.Fatal(err)
			}
			att := stageFixtureAttempt(t, db, home, repo, review, "reviewed-attempt", head, "", model.OutcomePassed, 0)
			stageEvent(t, db, "attempt:"+att.ID, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: dev.ID})
			stageEvent(t, db, "card:"+dev.ID, "rework", map[string]any{"source": "review", "attempt_id": att.ID, "rework_count": 1, "question_opened": false})

			dest, _ := writeStageTestPrompt(t, New(home), db, dev, obj, repo, head, "bounded-rework", 1)
			body, err := os.ReadFile(filepath.Join(filepath.Dir(dest.PromptPath), stageHandoffName))
			if err != nil {
				t.Fatal(err)
			}
			data := strings.TrimSuffix(string(body), "\n")
			if len(data) > stagePromptLimit || !utf8.ValidString(data) {
				t.Fatalf("invalid handoff size or UTF-8: bytes=%d valid=%v", len(data), utf8.ValidString(data))
			}
			var manifest stageHandoff
			if err := json.Unmarshal([]byte(data), &manifest); err != nil {
				t.Fatal(err)
			}
			if events := eventsOfType(t, db, "attempt:"+dest.ID, stageHandoffFallback); len(events) != 0 {
				t.Fatalf("unexpected fallback: %+v", events)
			}
			if tc.name == "chinese-note-fits" {
				if utf8.RuneCountInString(tc.note) != 900 || manifest.ReworkNote != tc.note {
					t.Fatalf("900-character note was not preserved: runes=%d bytes=%d", utf8.RuneCountInString(manifest.ReworkNote), len(manifest.ReworkNote))
				}
				return
			}
			if !strings.HasSuffix(manifest.ReworkNote, stageReworkNoteReference) {
				t.Fatalf("clipped note lacks full-note reference: %q", manifest.ReworkNote)
			}
			clipped := strings.TrimSuffix(manifest.ReworkNote, stageReworkNoteReference)
			if clipped == "" || len(clipped) >= len(tc.note) || !strings.HasPrefix(tc.note, clipped) || !utf8.ValidString(clipped) {
				t.Fatalf("note was not clipped on a rune boundary: clipped=%d original=%d", len(clipped), len(tc.note))
			}
		})
	}
}

func TestStageReviewDiffIncludesPreReworkChanges(t *testing.T) {
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	base := rev(t, repo, "HEAD")
	for i, file := range []string{"base-change.txt", "fix.txt"} {
		if err := os.WriteFile(filepath.Join(repo, file), []byte("synthetic\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", file)
		git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", file)
		next := rev(t, repo, "HEAD")
		if i == 0 {
			src := model.Card{ID: "source", Objective: obj, Kind: model.KindDev, Title: "synthetic", Status: model.CardReviewing}
			if err := db.CreateCard(t.Context(), &src); err != nil {
				t.Fatal(err)
			}
			stageFixtureAttempt(t, db, home, repo, src, "attempt-before-rework", base, next, model.OutcomePassed, 0)
		}
	}
	head, currentBase := rev(t, repo, "HEAD"), rev(t, repo, "HEAD^")
	card, err := db.GetCard(t.Context(), "source")
	if err != nil {
		t.Fatal(err)
	}
	last := stageFixtureAttempt(t, db, home, repo, card, "attempt-after-rework", currentBase, head, model.OutcomePassed, 1)
	diff, err := stageReviewDiff(t.Context(), db, card, last, repo)
	if err != nil || diff == nil || diff.Base != base || diff.Candidate != head || strings.Join(diff.Paths, ",") != "base-change.txt,fix.txt" {
		t.Fatalf("full frozen range missing: %+v %v", diff, err)
	}
}

func stageEvent(t *testing.T, db *store.Store, entity, kind string, body any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(t.Context(), &model.Event{Entity: entity, Type: kind, Data: raw}); err != nil {
		t.Fatal(err)
	}
}

func stageFixtureAttempt(t *testing.T, db *store.Store, home, repo string, card model.Card, id, base, head string, outcome model.Outcome, index int) model.Attempt {
	t.Helper()
	a := model.Attempt{ID: id, Card: card.ID, Worktree: repo, BaseCommit: base, HeadCommit: head, Outcome: outcome, Index: index, PromptPath: filepath.Join(home, "attempts", id, "prompt.txt")}
	if err := db.CreateAttempt(t.Context(), &a); err != nil {
		t.Fatal(err)
	}
	result, err := harvest.Harvest(t.Context(), harvest.Input{Attempt: a, Card: card, Home: home})
	if err != nil || result.EvidenceErr != nil || result.Outcome != outcome {
		t.Fatalf("fixture evidence: %+v / %v", result, err)
	}
	return a
}

func writeStageTestPrompt(t *testing.T, r *Runner, db *store.Store, card model.Card, obj model.Objective, repo, head, id string, index int) (model.Attempt, string) {
	t.Helper()
	a := model.Attempt{ID: id, Card: card.ID, Worktree: repo, BaseCommit: head, Index: index, PromptPath: filepath.Join(r.Home, "attempts", id, "prompt.txt")}
	if err := r.writePrompt(t.Context(), db, card, obj, model.Project{RepoPath: repo}, &a); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	return a, string(data)
}

func TestStageEvidenceDoesNotReuseVerifiedArtifactAfterDirtyReharvest(t *testing.T) {
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	base := rev(t, repo, "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "changed.txt"), []byte("synthetic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "changed.txt")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "synthetic candidate")
	head := rev(t, repo, "HEAD")
	card := model.Card{ID: "source", Objective: obj, Kind: model.KindDev, Title: "synthetic", Status: model.CardRunning,
		Acceptance: []string{"true"}}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	// Start with a legitimate artifact. Reharvest of the same attempt still
	// reports its normal outcome; acceptance modified the worktree, however,
	// so the old generation may not be attached to the new log.
	a := stageFixtureAttempt(t, db, home, repo, card, "dirty-attempt", base, head, model.OutcomePassed, 0)
	before, err := harvest.LoadStageEvidence(home, a)
	if err != nil || len(before.Checks) != 1 || before.Checks[0].Command != "true" {
		t.Fatalf("clean acceptance did not produce evidence: %+v / %v", before, err)
	}
	card.Acceptance = []string{"echo changed >> a.txt"}
	res, err := harvest.Harvest(t.Context(), harvest.Input{Attempt: a, Card: card, Home: home})
	if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
		t.Fatalf("ordinary dirty reharvest outcome: %+v / %v", res, err)
	}
	if _, err := harvest.LoadStageEvidence(home, a); !os.IsNotExist(err) {
		t.Fatalf("dirty reharvest kept stale stage evidence: %v", err)
	}
	log, err := os.ReadFile(filepath.Join(filepath.Dir(a.PromptPath), "acceptance.log"))
	if err != nil || !strings.Contains(string(log), "echo changed") {
		t.Fatalf("dirty reharvest did not rewrite verification: %v", err)
	}
}

func TestStageReviewFallbackNeverRehydratesAuthorContext(t *testing.T) {
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(t.Context(), objID)
	if err != nil {
		t.Fatal(err)
	}
	contextPath := filepath.Join(repo, "docs", "design", objID, "context.md")
	if err := os.MkdirAll(filepath.Dir(contextPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(contextPath, []byte("SYNTHETIC-OLD-AUTHOR-CONTEXT"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "docs")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "configured context")
	base := rev(t, repo, "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "candidate.txt"), []byte("synthetic\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "candidate.txt")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "candidate")
	head := rev(t, repo, "HEAD")
	src := model.Card{ID: "cold-source", Objective: objID, Kind: model.KindDev, Title: "synthetic candidate", Status: model.CardReviewing}
	if err := db.CreateCard(t.Context(), &src); err != nil {
		t.Fatal(err)
	}
	sourceAttempt := stageFixtureAttempt(t, db, home, repo, src, "cold-source-attempt", base, head, model.OutcomePassed, 0)
	path := filepath.Join(filepath.Dir(sourceAttempt.PromptPath), harvest.StageEvidenceName)
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var large harvest.StageEvidence
	if err := json.Unmarshal(valid, &large); err != nil {
		t.Fatal(err)
	}
	large.Checks = append(large.Checks, harvest.StageCheck{Command: strings.Repeat("synthetic verification", 1000)})
	largeJSON, err := json.Marshal(large)
	if err != nil {
		t.Fatal(err)
	}

	r := New(home)
	for _, tc := range []struct {
		name, reason             string
		body                     []byte
		destBase                 string
		writeFailure, standalone bool
	}{
		{name: "missing", reason: "stage_evidence_unavailable", destBase: head},
		{name: "malformed", reason: "stage_evidence_unavailable", body: []byte("{malformed"), destBase: head},
		{name: "oversize", reason: "stage_evidence_exceeds_prompt_budget", body: largeJSON, destBase: head},
		{name: "stale", reason: "source_not_current", body: valid, destBase: base},
		{name: "write-failure", reason: "stage_handoff_write_failed", body: valid, destBase: head, writeFailure: true},
		{name: "standalone", reason: "source_attempt_missing", body: valid, destBase: head, standalone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			destID := "review-" + tc.name
			entity := "attempt:" + destID
			card := model.Card{ID: "task-" + tc.name, Objective: objID, Kind: model.KindReview, Title: "current review",
				Body:       "CURRENT-REVIEW-SCOPE\n上一档复核（T1）没把握，已升到 T2。上一档意见：SYNTHETIC-OLD-OPINION\n",
				ReworkNote: "SYNTHETIC-OLD-REWORK"}
			if tc.standalone {
				stageEvent(t, db, entity, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: card.ID, Standalone: true})
			} else {
				stageEvent(t, db, entity, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: src.ID})
			}
			if tc.body == nil {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, tc.body, 0600); err != nil {
				t.Fatal(err)
			}
			if tc.writeFailure {
				bad := filepath.Join(home, "attempts", destID, stageHandoffName)
				if err := os.MkdirAll(bad, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bad, "obstruction"), []byte("synthetic"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, prompt := writeStageTestPrompt(t, r, db, card, obj, repo, tc.destBase, destID, 0)
			for _, want := range []string{"CURRENT-REVIEW-SCOPE", `"evidence_status":"unavailable"`, tc.reason, "冻结差异和验收证据不可用"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt missing %q", want)
				}
			}
			for _, unwanted := range []string{"SYNTHETIC-OLD-AUTHOR-CONTEXT", "SYNTHETIC-OLD-OPINION", "SYNTHETIC-OLD-REWORK", "cardex-context", "handoff.diff", `"candidate"`} {
				if strings.Contains(prompt, unwanted) {
					t.Errorf("fallback copied or claimed %q", unwanted)
				}
			}
			if events := eventsOfType(t, db, entity, stageHandoffFallback); len(events) != 1 || !strings.Contains(string(events[0].Data), tc.reason) {
				t.Fatalf("fallback missing reason: %+v", events)
			}
		})
	}
}

func TestStageReviewKeepsPinnedGitRangeWithoutAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		foreign bool
		strict  bool
	}{
		{"pre-upgrade", false, false},
		{"explicit-cross-objective-pin", true, false},
		{"strict-cross-objective-detached", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home, db, repo := newHome(t)
			project, objID := seedRepo(t, db, repo, "true")
			seedRoutes(t, db)
			olderIntegration := rev(t, repo, "HEAD")
			git(t, repo, "branch", "review-integration", olderIntegration)
			if err := os.WriteFile(filepath.Join(repo, "source-integration.txt"), []byte("synthetic base\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "add", "source-integration.txt")
			git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "source base")
			sourceBase := rev(t, repo, "HEAD")
			git(t, repo, "branch", "source-integration", sourceBase)
			targetObj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			targetObj.IntegrationBranch = "source-integration"
			sourceObjID := objID
			if tc.foreign {
				sourceObj := targetObj
				sourceObj.ID = "different-objective"
				sourceObj.Project = project
				if err := db.CreateObjective(ctx, &sourceObj); err != nil {
					t.Fatal(err)
				}
				sourceObjID = sourceObj.ID
				targetObj.IntegrationBranch = "review-integration"
			}
			if err := db.UpdateObjective(ctx, &targetObj); err != nil {
				t.Fatal(err)
			}
			src := model.Card{ID: "pinned-source", Objective: sourceObjID, Kind: model.KindDev, Title: "synthetic source", Status: model.CardReviewing}
			if err := db.CreateCard(ctx, &src); err != nil {
				t.Fatal(err)
			}
			branch(t, repo, sourceObjID, src.ID, "candidate.txt", "synthetic change\n")
			candidateRef := cardBranchName(sourceObjID, src.ID)
			intermediate := rev(t, repo, candidateRef)
			git(t, repo, "checkout", candidateRef)
			if err := os.WriteFile(filepath.Join(repo, "rework.txt"), []byte("synthetic rework\n"), 0600); err != nil {
				t.Fatal(err)
			}
			git(t, repo, "add", "rework.txt")
			git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "candidate rework")
			head := rev(t, repo, "HEAD")
			git(t, repo, "checkout", "main")
			sourceDir := filepath.Join(home, "attempts", "stage-old-source")
			if err := os.MkdirAll(sourceDir, 0700); err != nil {
				t.Fatal(err)
			}
			old := model.Attempt{ID: "stage-old-source", Card: src.ID, Branch: candidateRef, BaseCommit: sourceBase, HeadCommit: intermediate, Outcome: model.OutcomePassed, PromptPath: filepath.Join(sourceDir, "prompt.txt")}
			if err := db.CreateAttempt(ctx, &old); err != nil {
				t.Fatal(err)
			}
			reworked := model.Attempt{ID: "stage-reworked-source", Card: src.ID, Index: 1, Branch: candidateRef, BaseCommit: intermediate, HeadCommit: head, Outcome: model.OutcomePassed}
			if err := db.CreateAttempt(ctx, &reworked); err != nil {
				t.Fatal(err)
			}
			for file, data := range map[string]string{"prompt.txt": "SYNTHETIC-OLD-AUTHOR-PROMPT", "acceptance.log": "SYNTHETIC-OLD-RAW-ACCEPTANCE", "result.md": "SYNTHETIC-OLD-REVIEW-RESULT"} {
				if err := os.WriteFile(filepath.Join(sourceDir, file), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			rv := model.Card{ID: "review-linked", Objective: objID, Kind: model.KindReview, Title: "review the exact candidate",
				Body:       "CURRENT-EXPLICIT-SCOPE\n上一档复核（T1）没把握，已升到 T2。上一档意见：SYNTHETIC-OLD-OPINION\n",
				ReworkNote: "SYNTHETIC-OLD-NOTE", Deps: []string{src.ID}, Status: model.CardReady, Tier: model.TierT3, StrictDeps: tc.strict}
			if err := db.CreateCard(ctx, &rv); err != nil {
				t.Fatal(err)
			}
			r := New(home)
			r.Launch = func(context.Context, string, string) (int, error) { return 77, nil }
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			a := reviewAttempt(t, db, rv.ID)
			if tc.strict && (a.Branch != "" || gitOutput(t, a.Worktree, "rev-parse", "--abbrev-ref", "HEAD") != "HEAD") {
				t.Fatalf("strict review unexpectedly owned the source branch: %+v", a)
			}
			prompt := string(mustRead(t, a.PromptPath))
			for _, want := range []string{"CURRENT-EXPLICIT-SCOPE", `"evidence_status":"acceptance_unavailable"`, `"base":"` + sourceBase + `"`, `"candidate":"` + head + `"`, "既有验收证据不可用", "独立执行任务允许的验证"} {
				if !strings.Contains(prompt, want) {
					t.Errorf("missing scoped Git-only evidence %q", want)
				}
			}
			for _, unwanted := range []string{"SYNTHETIC-OLD-", "cardex-context", "acceptance.log", `"evidence_references"`, "冻结差异和验收证据不可用", olderIntegration} {
				if strings.Contains(prompt, unwanted) {
					t.Errorf("cold fallback copied or misidentified %q", unwanted)
				}
			}

			// An integration advance to either an ancestor of the pinned
			// candidate or the candidate itself must not narrow its range.
			for _, live := range []string{intermediate, head} {
				git(t, repo, "branch", "-f", "source-integration", live)
				if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &a); err != nil {
					t.Fatal(err)
				}
				got := string(mustRead(t, a.PromptPath))
				if !strings.Contains(got, `"base":"`+sourceBase+`"`) ||
					!strings.Contains(got, `"candidate":"`+head+`"`) || strings.Contains(got, `"base":"`+live+`"`) {
					t.Error("advancing integration changed the historical base")
				}
			}

			attached := filepath.Join(t.TempDir(), "attached")
			git(t, repo, "worktree", "add", attached, candidateRef)
			dirty := filepath.Join(t.TempDir(), "dirty")
			git(t, repo, "worktree", "add", "--detach", dirty, head)
			if err := os.WriteFile(filepath.Join(dirty, "candidate.txt"), []byte("dirty tracked edit\n"), 0600); err != nil {
				t.Fatal(err)
			}
			// A subject pin alone does not authorize a different branch,
			// a mismatched HEAD, or an attached or dirty checkout.
			type badCheckout struct {
				name, branch, sha, worktree string
				persist                     bool
			}
			bads := []badCheckout{
				{"wrong-branch", "unrelated", head, a.Worktree, false},
				{"wrong-worktree-sha", candidateRef, sourceBase, a.Worktree, false},
				{"attached", candidateRef, head, attached, false},
				{"dirty", candidateRef, head, dirty, false},
			}
			if tc.strict {
				bads = append(bads, badCheckout{
					"unowned-branchless", "", head, a.Worktree, false,
				}, badCheckout{
					"owned-branchless-wrong-sha", "", sourceBase, a.Worktree, true,
				}, badCheckout{
					"owned-branchless-attached", "", head, attached, true,
				}, badCheckout{
					"owned-branchless-dirty", "", head, dirty, true,
				})
			}
			for _, bad := range bads {
				dest := model.Attempt{ID: bad.name, Card: rv.ID, Branch: bad.branch, Worktree: bad.worktree, BaseCommit: bad.sha}
				if bad.persist {
					if err := db.CreateAttempt(ctx, &dest); err != nil {
						t.Fatal(err)
					}
				}
				stageEvent(t, db, "attempt:"+dest.ID, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: src.ID})
				dest.PromptPath = filepath.Join(home, "attempts", dest.ID, "prompt.txt")
				if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &dest); err != nil {
					t.Fatal(err)
				}
				badPrompt := string(mustRead(t, dest.PromptPath))
				if !strings.Contains(badPrompt, `"evidence_status":"unavailable"`) || strings.Contains(badPrompt, `"diff"`) {
					t.Errorf("%s received an unverified Git range", bad.name)
				}
			}

			if tc.strict {
				// Git prints the requested original SHA even when a local
				// replace ref made this checkout contain a different tree.
				alterSrc := filepath.Join(t.TempDir(), "alter-source")
				git(t, repo, "worktree", "add", "--detach", alterSrc, intermediate)
				if err := os.WriteFile(filepath.Join(alterSrc, "replaced-only.txt"), []byte("synthetic different checkout"), 0600); err != nil {
					t.Fatal(err)
				}
				git(t, alterSrc, "add", "replaced-only.txt")
				git(t, alterSrc, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "different content")
				replacement := rev(t, alterSrc, "HEAD")
				if replacement == head {
					t.Fatal("fixture must provide a different commit")
				}
				git(t, repo, "replace", head, replacement)
				poisoned := filepath.Join(t.TempDir(), "replaced-review")
				git(t, repo, "worktree", "add", "--detach", poisoned, head)
				if _, err := os.Stat(filepath.Join(poisoned, "replaced-only.txt")); err != nil || rev(t, poisoned, "HEAD") != head {
					t.Fatalf("replacement does not reproduce original-SHA/different-content state: %v", err)
				}
				dest := a
				dest.Worktree, dest.PromptPath = poisoned, filepath.Join(home, "attempts", a.ID, "replacement-prompt.txt")
				if err := db.UpdateAttempt(ctx, &dest); err != nil {
					t.Fatal(err)
				}
				if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &dest); err != nil {
					t.Fatal(err)
				}
				replacePrompt := string(mustRead(t, dest.PromptPath))
				if !strings.Contains(replacePrompt, `"evidence_status":"unavailable"`) || strings.Contains(replacePrompt, `"diff"`) {
					t.Error("strict review certified different content under a replacement commit")
				}
				git(t, repo, "replace", "-d", head)
				if err := db.UpdateAttempt(ctx, &a); err != nil {
					t.Fatal(err)
				}
				grafts := filepath.Join(repo, ".git", "info", "grafts")
				if err := os.WriteFile(grafts, []byte(head+" "+intermediate+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &a); err != nil {
					t.Fatal(err)
				}
				graftPrompt := string(mustRead(t, a.PromptPath))
				if !strings.Contains(graftPrompt, `"reason":"strict_review_git_object_scope_unverified"`) || strings.Contains(graftPrompt, `"diff"`) {
					t.Error("strict review certified a scope with repo-local grafts")
				}
				if err := os.Remove(grafts); err != nil {
					t.Fatal(err)
				}
				if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &a); err != nil {
					t.Fatal(err)
				}
				recoveredPrompt := string(mustRead(t, a.PromptPath))
				if !strings.Contains(recoveredPrompt, `"evidence_status":"acceptance_unavailable"`) {
					t.Error("unmodified exact scope did not recover after removing synthetic overlays")
				}
			}

			// Without matching initial lineage, never substitute the
			// narrower last rework's base or today's integration ref.
			old.Branch = "unrelated"
			if err := db.UpdateAttempt(ctx, &old); err != nil {
				t.Fatal(err)
			}
			if err := r.writePrompt(ctx, db, rv, targetObj, model.Project{RepoPath: repo}, &a); err != nil {
				t.Fatal(err)
			}
			got := string(mustRead(t, a.PromptPath))
			if !strings.Contains(got, `"evidence_status":"unavailable"`) || strings.Contains(got, `"diff"`) {
				t.Fatal("incomplete historical lineage received a guessed range")
			}
		})
	}
}

func promptMetricsEvent(t *testing.T, db *store.Store, attemptID string) (prompt.Measurement, string) {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "attempt:"+attemptID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == EventPromptMetrics {
			var m prompt.Measurement
			if err := json.Unmarshal(events[i].Data, &m); err != nil {
				t.Fatalf("unmarshal prompt_metrics: %v", err)
			}
			return m, string(events[i].Data)
		}
	}
	t.Fatalf("missing %s event for attempt %s", EventPromptMetrics, attemptID)
	return prompt.Measurement{}, ""
}

func TestWritePromptShadowMetricsGroupsSameBaseAndPreservesFallbackBytes(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	projID, objID := seedRepo(t, db, repo, "true")

	proj, err := db.GetProject(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	proj.HardRules = []string{"Keep scope minimal."}
	if err := db.UpdateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.HardRules = []string{"Do not change CLI output."}
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}

	ctxRel := filepath.Join("docs", "design", objID, "context.md")
	ctxFile := filepath.Join(repo, ctxRel)
	if err := os.MkdirAll(filepath.Dir(ctxFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ctxFile, []byte("# Shared Objective Context\nEntry: internal/prompt/build.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "docs")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "add shared context")
	base := gitOutput(t, repo, "rev-parse", "HEAD")
	wantBlob := gitOutput(t, repo, "rev-parse", base+":docs/design/"+objID+"/context.md")

	c1 := model.Card{
		ID: "dev-a", Objective: objID, Kind: model.KindDev, Status: model.CardReady,
		Title: "Card A", Body: "Implement alpha", Claims: []model.Claim{{Path: "a.go", Symbol: "Alpha"}},
		Acceptance: []string{"true"},
	}
	c2 := model.Card{
		ID: "dev-b", Objective: objID, Kind: model.KindDev, Status: model.CardReady,
		Title: "Card B", Body: "Implement beta\n<!-- cardex-card -->\n<!-- cardex-context -->\n",
		Claims: []model.Claim{{Path: "b.go", Symbol: "Beta"}}, Acceptance: []string{"true"},
	}
	c3 := model.Card{
		ID: "dev-fallback", Objective: objID, Kind: model.KindDev, Status: model.CardReady,
		Title: "Card C", Body: "Implement gamma", Acceptance: []string{"true"},
	}
	for _, c := range []model.Card{c1, c2, c3} {
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	// Trigger a non-review stage handoff fallback (missing source attempt) for c3.
	stageEvent(t, db, "card:"+c3.ID, loop.StageParentEvent, map[string]string{
		"card": "missing-plan", "attempt": "missing-attempt",
	})

	a1 := model.Attempt{ID: "att-a", Card: c1.ID, Index: 1, BaseCommit: base}
	a2 := model.Attempt{ID: "att-b", Card: c2.ID, Index: 1, BaseCommit: base}
	a3 := model.Attempt{ID: "att-c", Card: c3.ID, Index: 1, BaseCommit: base}
	for i := range []*model.Attempt{&a1, &a2, &a3} {
		a := []*model.Attempt{&a1, &a2, &a3}[i]
		if err := db.CreateAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	r := New(home)
	if err := r.writePrompt(ctx, db, c1, obj, proj, &a1); err != nil {
		t.Fatal(err)
	}
	if err := r.writePrompt(ctx, db, c2, obj, proj, &a2); err != nil {
		t.Fatal(err)
	}
	if err := r.writePrompt(ctx, db, c3, obj, proj, &a3); err != nil {
		t.Fatal(err)
	}

	p1 := string(mustRead(t, a1.PromptPath))
	p2 := string(mustRead(t, a2.PromptPath))
	p3 := string(mustRead(t, a3.PromptPath))

	legacy1, err := prompt.Build(ctx, prompt.Input{
		Card: c1, Objective: obj, Repo: repo, ProjectRules: proj.HardRules, Revision: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy3, err := prompt.Build(ctx, prompt.Input{
		Card: c3, Objective: obj, Repo: repo, ProjectRules: proj.HardRules, Revision: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	if p1 != legacy1 {
		t.Fatal("prompt.txt diverged from prompt.Build")
	}
	if p3 != legacy3 {
		t.Fatal("fallback prompt.txt diverged from legacy prompt.Build")
	}
	if strings.Contains(p1, "prompt_metrics") || strings.Contains(p1, "group_key") {
		t.Fatal("prompt.txt contains injected diagnostics")
	}

	m1, raw1 := promptMetricsEvent(t, db, a1.ID)
	m2, raw2 := promptMetricsEvent(t, db, a2.ID)
	m3, _ := promptMetricsEvent(t, db, a3.ID)

	if m1.Version != prompt.MeasurementVersion || m1.Kind != "dev" || m1.Stage || m1.StageFallback ||
		m1.Base != base || m1.ContextBlob != wantBlob || m1.TotalBytes != len(p1) {
		t.Fatalf("unexpected m1: %+v", m1)
	}
	if m1.GroupKey != m2.GroupKey || m1.StablePrefixDigest != m2.StablePrefixDigest || m1.StablePrefixBytes != m2.StablePrefixBytes {
		t.Fatalf("same-base dev cards did not group together:\nm1=%+v\nm2=%+v", m1, m2)
	}
	if p1[:m1.StablePrefixBytes] != p2[:m2.StablePrefixBytes] {
		t.Fatal("written prompt.txt prefixes are not byte-for-byte identical")
	}
	if m3.Stage || !m3.StageFallback || m3.StablePrefixDigest != m1.StablePrefixDigest || m3.GroupKey != m1.GroupKey {
		t.Fatalf("stage fallback metrics mismatch: %+v", m3)
	}
	for _, secret := range []string{repo, "Implement alpha", "Implement beta", "Shared Objective Context"} {
		if strings.Contains(raw1, secret) || strings.Contains(raw2, secret) {
			t.Fatalf("prompt_metrics leaked %q", secret)
		}
	}
}

func TestIsolatedSameBaseFixtureEndToEndMetering(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	projID, objID := seedRepo(t, db, repo, "true")

	proj, err := db.GetProject(ctx, projID)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}

	ctxFile := filepath.Join(repo, "docs", "design", objID, "context.md")
	if err := os.MkdirAll(filepath.Dir(ctxFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ctxFile, []byte("# Fixture Context\nShared module guide.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "docs")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "fixture context")
	base := gitOutput(t, repo, "rev-parse", "HEAD")

	ch := model.Channel{
		ID: "codex-stub", Runner: model.RunnerCodex, Models: []string{"gpt-5-codex"},
		Health: model.HealthOK, Concurrency: 2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	stub := filepath.Join(binDir, "codex")
	stubScript := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":120,\"cached_input_tokens\":80,\"output_tokens\":10}}'\n"
	if err := os.WriteFile(stub, []byte(stubScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := New(home)
	cards := []model.Card{
		{ID: "fix-1", Objective: objID, Kind: model.KindDev, Status: model.CardRunning, Title: "Fix 1", Body: "First task", Sandbox: "off", Channel: ch.ID, Model: "gpt-5-codex"},
		{ID: "fix-2", Objective: objID, Kind: model.KindDev, Status: model.CardRunning, Title: "Fix 2", Body: "Second task", Sandbox: "off", Channel: ch.ID, Model: "gpt-5-codex"},
	}
	var groups []string
	for i, c := range cards {
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
		wt := filepath.Join(t.TempDir(), c.ID)
		git(t, repo, "worktree", "add", "--detach", wt, base)
		a := model.Attempt{
			ID: "att-" + c.ID, Card: c.ID, Index: 1,
			Route:    model.Route{Channel: ch.ID, Model: "gpt-5-codex"},
			Worktree: wt, BaseCommit: base,
		}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := r.writePrompt(ctx, db, c, obj, proj, &a); err != nil {
			t.Fatal(err)
		}
		if err := host.Run(ctx, home, a.ID); err != nil {
			t.Fatalf("host.Run[%d]: %v", i, err)
		}
		pm, _ := promptMetricsEvent(t, db, a.ID)
		groups = append(groups, pm.GroupKey)

		gotAttempt, err := db.GetAttempt(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAttempt.Usage.Tokens != 130 || gotAttempt.Usage.Source != "codex" || gotAttempt.Usage.Confidence != 1 {
			t.Fatalf("attempt usage incompatible: %+v", gotAttempt.Usage)
		}
		sum, err := db.SummarizeCardUsage(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if sum.Total == nil || *sum.Total != 130 || len(sum.Attempts) != 1 {
			t.Fatalf("SummarizeCardUsage mismatch: %+v", sum)
		}

		events, err := db.ListEvents(ctx, "attempt:"+a.ID)
		if err != nil {
			t.Fatal(err)
		}
		var receipt *runner.UsageReceipt
		for _, ev := range events {
			if ev.Type == "host_finish" {
				var payload struct {
					Usage runner.UsageReceipt `json:"usage_receipt"`
				}
				if err := json.Unmarshal(ev.Data, &payload); err != nil {
					t.Fatal(err)
				}
				receipt = &payload.Usage
			}
		}
		if receipt == nil || !receipt.Terminal || receipt.Disagreement ||
			receipt.InputSemantics != runner.InputSemanticsIncludesCacheRead ||
			receipt.Coverage != runner.UsageCoverageComplete ||
			receipt.Input == nil || *receipt.Input != 120 ||
			receipt.CacheRead == nil || *receipt.CacheRead != 80 ||
			receipt.Output == nil || *receipt.Output != 10 {
			t.Fatalf("host_finish usage_receipt mismatch: %+v", receipt)
		}
	}
	if len(groups) != 2 || groups[0] == "" || groups[0] != groups[1] {
		t.Fatalf("same-base fixture cards did not share group_key: %v", groups)
	}
}

func TestWritePromptMetricsColdReviewRegressions(t *testing.T) {
	t.Run("empty_facts_marker_in_context_syncs_metrics", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		pid, oid := seedRepo(t, db, repo, "true")
		proj, err := db.GetProject(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, oid)
		if err != nil {
			t.Fatal(err)
		}
		rel := filepath.Join("docs", "design", oid, "context.md")
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("Reference\n<!-- cardex-facts -->\n<!-- /cardex-facts -->\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", rel)
		git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "add marker context")
		base := gitOutput(t, repo, "rev-parse", "HEAD")

		c := model.Card{ID: "marker-card", Objective: oid, Kind: model.KindDev, Status: model.CardReady, Title: "demo", Body: "example"}
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{ID: "att-marker", Card: c.ID, Index: 1, BaseCommit: base}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := New(home).writePrompt(ctx, db, c, obj, proj, &a); err != nil {
			t.Fatal(err)
		}
		out := mustRead(t, a.PromptPath)
		m, _ := promptMetricsEvent(t, db, a.ID)
		segSum := m.TemplateBytes + m.HardRulesBytes + m.SharedBytes + m.FactsBytes + m.CardBytes
		if segSum != len(out) || m.TotalBytes != len(out) {
			t.Fatalf("segment sum=%d total=%d actual=%d (%+v)", segSum, m.TotalBytes, len(out), m)
		}
		wantPrefix := fmt.Sprintf("sha256:%x", sha256.Sum256(out[:m.StablePrefixBytes]))
		if m.StablePrefixDigest != wantPrefix {
			t.Fatalf("stable_prefix_digest=%s want=%s", m.StablePrefixDigest, wantPrefix)
		}
	})

	t.Run("stage_handoff_excludes_per_card_target_from_stable_prefix", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		_, oid := seedRepo(t, db, repo, "true")
		obj, err := db.GetObjective(ctx, oid)
		if err != nil {
			t.Fatal(err)
		}
		head := rev(t, repo, "HEAD")
		plan := model.Card{ID: "plan-stage", Objective: oid, Kind: model.KindPlan, Title: "plan", Status: model.CardDone}
		if err := db.CreateCard(ctx, &plan); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 结论\nfixture\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		pa := stageFixtureAttempt(t, db, home, repo, plan, "plan-attempt", head, head, model.OutcomePassed, 0)
		var (
			outputs []string
			metrics []prompt.Measurement
		)
		for _, id := range []string{"X-card", "Y-card"} {
			c := model.Card{ID: id, Objective: oid, Kind: model.KindDev, Title: "dev", Status: model.CardReady}
			if err := db.CreateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			stageEvent(t, db, "card:"+id, loop.StageParentEvent, stageLink{Card: plan.ID, Attempt: pa.ID})
			a, out := writeStageTestPrompt(t, New(home), db, c, obj, repo, head, "att-"+id, 0)
			outputs = append(outputs, out)
			m, _ := promptMetricsEvent(t, db, a.ID)
			metrics = append(metrics, m)
			segSum := m.TemplateBytes + m.HardRulesBytes + m.SharedBytes + m.FactsBytes + m.CardBytes
			if segSum != len(out) || m.TotalBytes != len(out) {
				t.Fatalf("stage metrics sum mismatch: sum=%d total=%d actual=%d", segSum, m.TotalBytes, len(out))
			}
		}
		common := 0
		for common < len(outputs[0]) && common < len(outputs[1]) && outputs[0][common] == outputs[1][common] {
			common++
		}
		if metrics[0].StablePrefixBytes > common || metrics[1].StablePrefixBytes > common {
			t.Fatalf("claimed stable prefix (%d, %d) exceeds actual common prefix %d",
				metrics[0].StablePrefixBytes, metrics[1].StablePrefixBytes, common)
		}
		if metrics[0].StablePrefixBytes != metrics[1].StablePrefixBytes ||
			metrics[0].StablePrefixDigest != metrics[1].StablePrefixDigest ||
			metrics[0].GroupKey != metrics[1].GroupKey {
			t.Fatalf("same-base stage dev cards diverged:\n0=%+v\n1=%+v", metrics[0], metrics[1])
		}
	})

	t.Run("invalid_stored_base_omitted_from_metrics", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		pid, oid := seedRepo(t, db, repo, "true")
		proj, err := db.GetProject(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, oid)
		if err != nil {
			t.Fatal(err)
		}
		c := model.Card{ID: "review-invalid-base", Objective: oid, Kind: model.KindReview, Status: model.CardReady, Title: "review"}
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
		private := filepath.Join(t.TempDir(), "private", "project")
		a := model.Attempt{ID: "att-invalid-base", Card: c.ID, Index: 1, BaseCommit: private}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := New(home).writePrompt(ctx, db, c, obj, proj, &a); err != nil {
			t.Fatal(err)
		}
		m, raw := promptMetricsEvent(t, db, a.ID)
		if m.Base != "" || strings.Contains(raw, private) {
			t.Fatalf("unvalidated base leaked into prompt_metrics: base=%q raw=%s", m.Base, raw)
		}
	})

	t.Run("sha256_repo_matches_git_rev_parse_blob_oid", func(t *testing.T) {
		t.Setenv("GIT_DEFAULT_HASH", "sha256")
		ctx := context.Background()
		home, db, repo := newHome(t)
		pid, oid := seedRepo(t, db, repo, "true")
		proj, err := db.GetProject(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, oid)
		if err != nil {
			t.Fatal(err)
		}
		rel := filepath.Join("docs", "design", oid, "context.md")
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("Reference SHA-256 context\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", rel)
		git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "add sha256 context")
		base := gitOutput(t, repo, "rev-parse", "HEAD")
		wantBlob := gitOutput(t, repo, "rev-parse", "HEAD:"+filepath.ToSlash(rel))
		if len(wantBlob) != 64 {
			t.Fatalf("expected 64-char sha256 blob oid, got %q", wantBlob)
		}
		c := model.Card{ID: "sha256-card", Objective: oid, Kind: model.KindDev, Status: model.CardReady, Title: "demo", Body: "example"}
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{ID: "att-sha256", Card: c.ID, Index: 1, BaseCommit: base}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := New(home).writePrompt(ctx, db, c, obj, proj, &a); err != nil {
			t.Fatal(err)
		}
		m, _ := promptMetricsEvent(t, db, a.ID)
		if m.ContextBlob != wantBlob || m.Base != base {
			t.Fatalf("sha256 blob/base mismatch: got blob=%q base=%q want blob=%q base=%q", m.ContextBlob, m.Base, wantBlob, base)
		}
	})
}

func TestStageAcceptanceSpecReachesReviewWithoutAuthorOrResultText(t *testing.T) {
	fx := newAcceptanceFixture(t, &model.AcceptanceSpec{
		Version:      1,
		Purpose:      "FROZEN-ACCEPTANCE-PURPOSE",
		Requirements: []string{"FROZEN-REQUIREMENT"},
		NonGoals:     []string{"FROZEN-NON-GOAL"},
	})
	upgrade := model.AcceptanceSpec{Version: 1, Purpose: "PLANNER-UPGRADE-PURPOSE", Requirements: []string{"no"}, NonGoals: []string{"no"}}
	digest, ok := upgrade.Digest()
	if !ok {
		t.Fatal("upgrade digest")
	}
	stageEvent(t, fx.db, "card:"+fx.source.ID, model.AcceptanceSpecEvent, model.AcceptanceSpecRecord{
		SubjectCard: fx.source.ID, TaskVersion: model.AcceptanceTaskVersion(fx.source),
		SpecDigest: digest, Source: model.AcceptanceSpecSourceCardImport, Spec: upgrade,
	})
	stageEvent(t, fx.db, "card:"+fx.source.ID, model.AcceptanceSpecEvent, model.AcceptanceSpecRecord{
		SubjectCard: fx.source.ID, TaskVersion: model.AcceptanceTaskVersion(fx.source),
		SpecDigest: digest, Source: "planner", Spec: model.AcceptanceSpec{Version: 1, Purpose: "PLANNER-AUTO-PURPOSE", Requirements: []string{"no"}, NonGoals: []string{"no"}},
	})
	prompt := fx.review(t, "review-bound", fx.head)
	for _, want := range []string{"FROZEN-ACCEPTANCE-PURPOSE", "FROZEN-REQUIREMENT", "FROZEN-NON-GOAL", "逐项对照当前候选、冻结差异和可核验证据", "列为未证实", "既有通过结论", fx.head, "change.txt", "git diff --check"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, unwanted := range []string{"SYNTHETIC-AUTHOR-TASK-BODY", "BODY-FAKE-PURPOSE", "SYNTHETIC-PREVIOUS-REVIEW", "UNTRUSTED-RESULT-SPEC", "PLANNER-UPGRADE-PURPOSE", "PLANNER-AUTO-PURPOSE"} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("prompt copied %q", unwanted)
		}
	}
}

func TestStageAcceptanceSpecBindingBreaksWhenCardOrCandidateChanges(t *testing.T) {
	fx := newAcceptanceFixture(t, &model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE",
		Requirements: []string{"FROZEN-REQUIREMENT"}, NonGoals: []string{"FROZEN-NON-GOAL"},
	})
	if prompt := fx.review(t, "review-first", fx.head); !strings.Contains(prompt, "FROZEN-ACCEPTANCE-PURPOSE") {
		t.Fatal("first review did not receive the frozen spec")
	}
	current, err := fx.db.GetCard(t.Context(), fx.source.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.Title = "Renamed synthetic task"
	if err := fx.db.UpdateCard(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	renamed := fx.review(t, "review-renamed", fx.head)
	if strings.Contains(renamed, "FROZEN-ACCEPTANCE-PURPOSE") || strings.Contains(renamed, "冻结的验收说明") {
		t.Fatal("renamed card kept the frozen spec")
	}
	if !strings.Contains(renamed, fx.head) || !strings.Contains(renamed, "change.txt") {
		t.Fatal("renamed card lost the frozen diff")
	}
	current.Title = fx.source.Title
	if err := fx.db.UpdateCard(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	if prompt := fx.review(t, "review-restored", fx.head); !strings.Contains(prompt, "FROZEN-ACCEPTANCE-PURPOSE") {
		t.Fatal("restored task version did not bind the same candidate")
	}
	if err := os.WriteFile(filepath.Join(fx.repo, "change2.txt"), []byte("second synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, fx.repo, "add", "change2.txt")
	git(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "second")
	head2 := rev(t, fx.repo, "HEAD")
	// Retarget the already bound attempt, even replacing its stage evidence.
	// A distinct DEV attempt is allowed its own range.
	fx.attempt.HeadCommit = head2
	if err := fx.db.UpdateAttempt(t.Context(), &fx.attempt); err != nil {
		t.Fatal(err)
	}
	if result, err := harvest.Harvest(t.Context(), harvest.Input{Attempt: fx.attempt, Card: fx.source, Home: fx.home}); err != nil || result.EvidenceErr != nil {
		t.Fatalf("replaced evidence: %+v / %v", result, err)
	}
	next := fx.review(t, "review-next", head2)
	if strings.Contains(next, "FROZEN-ACCEPTANCE-PURPOSE") || strings.Contains(next, "冻结的验收说明") {
		t.Fatal("new candidate reused the previous binding")
	}
	for _, want := range []string{head2, "change2.txt", "只对照当前任务、验收证据和冻结差异"} {
		if !strings.Contains(next, want) {
			t.Errorf("new candidate lost %q", want)
		}
	}
	if strings.Contains(next, `"evidence_status"`) {
		t.Fatal("candidate change fell out of the cold review")
	}
}

func TestStageAcceptanceSpecOverBudgetKeepsFrozenEvidence(t *testing.T) {
	spec := model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE " + strings.Repeat("p", 1400),
		Requirements: []string{"keep frozen diff"}, NonGoals: []string{"do not drop short evidence"},
	}
	if _, ok := spec.Digest(); !ok {
		t.Fatal("budget spec is not a legal freeze")
	}
	fx := newAcceptanceFixture(t, &spec)
	var found string
	var notes []string
	for pad := 7500; pad <= 11500; pad += 500 {
		fx.padEvidence(t, pad)
		prompt := fx.review(t, fmt.Sprintf("review-budget-%d", pad), fx.head)
		hasPurpose := strings.Contains(prompt, "FROZEN-ACCEPTANCE-PURPOSE")
		hasCheck := strings.Contains(prompt, "CRITICAL-FROZEN-CHECK")
		hasPack := strings.Contains(prompt, "author_session")
		hasHead := strings.Contains(prompt, fx.head)
		fellBack := strings.Contains(prompt, `"evidence_status"`)
		notes = append(notes, fmt.Sprintf("pad=%d purpose=%v check=%v pack=%v head=%v fallback=%v bytes=%d", pad, hasPurpose, hasCheck, hasPack, hasHead, fellBack, len(prompt)))
		if !hasPurpose && hasCheck && hasPack && hasHead && !fellBack {
			found = prompt
			break
		}
	}
	if found == "" {
		t.Fatalf("no budget window kept frozen evidence without the spec:\n%s", strings.Join(notes, "\n"))
	}
	if strings.Contains(found, "SYNTHETIC-AUTHOR-TASK-BODY") || strings.Contains(found, "UNTRUSTED-RESULT-SPEC") {
		t.Fatal("over-budget review copied author or result text")
	}
}

func TestStageAcceptanceSpecLegacyAndUntrustedStayCold(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		fx := newAcceptanceFixture(t, nil)
		prompt := fx.review(t, "review-old", fx.head)
		if strings.Contains(prompt, "冻结的验收说明") || strings.Contains(prompt, "列为未证实") {
			t.Fatal("old card gained acceptance-spec instructions")
		}
		for _, want := range []string{fx.head, "change.txt", "git diff --check", "只对照当前任务、验收证据和冻结差异"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("old review missing %q", want)
			}
		}
	})
	t.Run("corrupt", func(t *testing.T) {
		fx := newAcceptanceFixture(t, nil)
		if err := fx.db.AppendEvent(t.Context(), &model.Event{Entity: "card:" + fx.source.ID, Type: model.AcceptanceSpecEvent, Data: []byte("{")}); err != nil {
			t.Fatal(err)
		}
		assertColdWithoutSpec(t, fx, "review-corrupt", "CORRUPT-SPEC")
	})
	t.Run("version", func(t *testing.T) {
		fx := newAcceptanceFixture(t, nil)
		stageEvent(t, fx.db, "card:"+fx.source.ID, model.AcceptanceSpecEvent, map[string]any{
			"subject_card": fx.source.ID, "task_version": model.AcceptanceTaskVersion(fx.source),
			"spec_digest": "sha256:" + strings.Repeat("ab", 32), "source": model.AcceptanceSpecSourceCardImport,
			"acceptance_spec": map[string]any{"version": 99, "purpose": "VERSION-MISMATCH-PURPOSE", "requirements": []string{}, "non_goals": []string{}},
		})
		assertColdWithoutSpec(t, fx, "review-version", "VERSION-MISMATCH-PURPOSE")
	})
	t.Run("planner", func(t *testing.T) {
		fx := newAcceptanceFixture(t, nil)
		spec := model.AcceptanceSpec{Version: 1, Purpose: "PLANNER-AUTO-PURPOSE", Requirements: []string{"no"}, NonGoals: []string{"no"}}
		digest, ok := spec.Digest()
		if !ok {
			t.Fatal("digest")
		}
		stageEvent(t, fx.db, "card:"+fx.source.ID, model.AcceptanceSpecEvent, model.AcceptanceSpecRecord{
			SubjectCard: fx.source.ID, TaskVersion: model.AcceptanceTaskVersion(fx.source),
			SpecDigest: digest, Source: "planner", Spec: spec,
		})
		assertColdWithoutSpec(t, fx, "review-planner", "PLANNER-AUTO-PURPOSE")
	})
}

func TestStageAcceptanceSpecLeavesStrictComparisonInputUnchanged(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, objectiveID := seedRepo(t, db, repo, "never execute this generic acceptance")
	card := model.Card{
		ID: "compare", Title: "must not send this title", Objective: objectiveID, Kind: model.KindResearch,
		Body: "Explicitly approved question?", Channel: "fixture-route", Model: "fixture-model",
		Requires: []string{model.RequireStrictComparison}, Status: model.CardReady,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAcceptanceSpec(ctx, card, model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-SPEC-MUST-NOT-ENTER-COMPARISON",
		Requirements: []string{"not a comparison question"}, NonGoals: []string{"not approved"},
	}); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Prompt = func(context.Context, prompt.Input) (string, error) {
		t.Fatal("comparison called the ordinary project prompt")
		return "", nil
	}
	approved, digest := card.ComparisonInput()
	dir := filepath.Join(home, "attempts", "approved")
	attempt := model.Attempt{ID: "approved", Card: card.ID, PromptPath: filepath.Join(dir, "prompt.txt"),
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{StrictComparison: true, ComparisonInputDigest: digest}}}
	obj, err := db.GetObjective(ctx, objectiveID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.writePrompt(ctx, db, card, obj, model.Project{RepoPath: repo}, &attempt); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(attempt.PromptPath)
	if err != nil || string(data) != approved || strings.Contains(string(data), "FROZEN-SPEC-MUST-NOT-ENTER-COMPARISON") || strings.Contains(string(data), "must not send") {
		t.Fatalf("strict comparison input changed: %s", data)
	}
}

func TestStageHandoffFitDropsSpecBeforeFrozenEvidence(t *testing.T) {
	base := strings.Repeat("ab", 20)
	head := strings.Repeat("cd", 20)
	diff := `{"base":"` + base + `","candidate":"` + head + `","paths":["change.txt"]}`
	source := `{"attempt":"a-source","card":"source-demo","candidate":"` + head + `","checks":[{"command":"CRITICAL-FROZEN-CHECK","exit":0}]}`
	pack := `{"version":1,"attempt":"a-source","unverified":[{"item":"author_session","reason":"not_copied"}]}`
	without := []byte(`{"diff":` + diff + `,"short_evidence":` + pack + `,"source":` + source + `}`)
	withOK := []byte(`{"acceptance_spec":{"purpose":"FROZEN"},"diff":` + diff + `,"short_evidence":` + pack + `,"source":` + source + `}`)
	withDrop := []byte(`{"acceptance_spec":{"purpose":"FROZEN"},"diff":` + diff + `,"short_evidence":{"version":1,"unverified":[{"item":"short_evidence","reason":"unbound"}]},"source":` + source + `}`)
	if !acceptsAcceptanceSpec(without, withOK) {
		t.Fatal("spec that preserves frozen evidence was rejected")
	}
	if acceptsAcceptanceSpec(without, withDrop) {
		t.Fatal("spec was allowed to replace the short pack")
	}
	if acceptsAcceptanceSpec(without, []byte(string(withOK)+strings.Repeat(" ", stagePromptLimit))) {
		t.Fatal("over-budget spec accepted")
	}

	body := model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE " + strings.Repeat("p", 1400),
		Requirements: []string{"keep evidence"}, NonGoals: []string{"do not drop the pack"},
	}
	digest, ok := body.Digest()
	if !ok {
		t.Fatal("spec")
	}
	card := model.Card{ID: "source-demo", Objective: "o", Kind: model.KindDev, Title: "t"}
	spec := &model.FrozenAcceptanceSpec{
		AcceptanceSpec: body, SubjectCard: card.ID, TaskVersion: model.AcceptanceTaskVersion(card),
		SpecDigest: digest, SourceAttempt: "a-source", Base: base, Candidate: head,
	}
	if !spec.Bound() {
		t.Fatal("fixture binding")
	}
	var kept []byte
	for pad := 7000; pad <= 12000; pad += 250 {
		record := stageHandoff{
			Version: 1, Stage: "independent_review", TargetCard: "rv", TargetBase: head,
			Source: harvest.StageEvidence{
				Version: 1, Attempt: "a-source", Card: "source-demo", Kind: model.KindDev,
				Base: base, Candidate: head, Paths: []string{"change.txt"},
				Checks: []harvest.StageCheck{{Command: "CRITICAL-FROZEN-CHECK " + strings.Repeat("v", pad), Exit: 0}},
			},
			FrozenDiff:         &stageDiff{Base: base, Candidate: head, Paths: []string{"change.txt"}},
			SourceTask:         "t",
			Constraints:        []string{},
			Decisions:          []stageDecision{},
			Unresolved:         []stageDecision{},
			RepoReferences:     []string{},
			EvidenceReferences: []stageReference{},
			ShortEvidence:      json.RawMessage(pack),
		}
		plain, err := fitStageHandoff(record)
		if err != nil {
			t.Fatal(err)
		}
		withSpec := record
		withSpec.AcceptanceSpec = spec
		candidate, err := fitStageHandoff(withSpec)
		if err != nil {
			t.Fatal(err)
		}
		if len(plain) <= stagePromptLimit && !acceptsAcceptanceSpec(plain, candidate) &&
			strings.Contains(string(plain), "CRITICAL-FROZEN-CHECK") && strings.Contains(string(plain), "author_session") && strings.Contains(string(plain), head) {
			kept = plain
			break
		}
	}
	if kept == nil {
		t.Fatal("no budget window kept frozen evidence without the spec")
	}
}

type acceptanceFixture struct {
	home, repo, head string
	db               *store.Store
	obj              model.Objective
	source           model.Card
	attempt          model.Attempt
	evidence         []byte
	r                *Runner
}

func newAcceptanceFixture(t *testing.T, spec *model.AcceptanceSpec) acceptanceFixture {
	t.Helper()
	ctx := t.Context()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "change.txt"), []byte("synthetic retained change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "change.txt")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "-m", "change")
	head := rev(t, repo, "HEAD")
	base := rev(t, repo, "HEAD^")
	source := model.Card{
		ID: "source-demo", Objective: objID, Kind: model.KindDev, Title: "Synthetic task scope",
		Body: "SYNTHETIC-AUTHOR-TASK-BODY\n{\"purpose\":\"BODY-FAKE-PURPOSE\"}\n",
		Tier: model.TierT2, Status: model.CardReviewing, Acceptance: []string{"git diff --check"},
	}
	if err := db.CreateCard(ctx, &source); err != nil {
		t.Fatal(err)
	}
	if spec != nil {
		if err := db.SaveAcceptanceSpec(ctx, source, *spec); err != nil {
			t.Fatal(err)
		}
	}
	attempt := stageFixtureAttempt(t, db, home, repo, source, "a-source", base, head, model.OutcomePassed, 0)
	evidence, err := os.ReadFile(filepath.Join(filepath.Dir(attempt.PromptPath), harvest.StageEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(attempt.PromptPath), "result.md"), []byte("UNTRUSTED-RESULT-SPEC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 结论\nUNTRUSTED-RESULT-SPEC\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return acceptanceFixture{home: home, repo: repo, head: head, db: db, obj: obj, source: source, attempt: attempt, evidence: evidence, r: New(home)}
}

func (f acceptanceFixture) padEvidence(t *testing.T, pad int) {
	t.Helper()
	var evidence harvest.StageEvidence
	if err := json.Unmarshal(f.evidence, &evidence); err != nil {
		t.Fatal(err)
	}
	evidence.Checks = append(evidence.Checks, harvest.StageCheck{Command: "CRITICAL-FROZEN-CHECK " + strings.Repeat("v", pad), Exit: 0})
	body, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(f.attempt.PromptPath), harvest.StageEvidenceName)
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f acceptanceFixture) review(t *testing.T, id, head string) string {
	t.Helper()
	stageEvent(t, f.db, "attempt:"+id, model.ReviewSubjectEvent, model.PinnedReviewSubject{Subject: f.source.ID})
	review := model.Card{
		ID: "rv-" + id, Objective: f.obj.ID, Kind: model.KindReview, Title: "Review synthetic change",
		Body: "Perform this review", ReworkNote: "SYNTHETIC-PREVIOUS-REVIEW", Deps: []string{f.source.ID},
	}
	_, prompt := writeStageTestPrompt(t, f.r, f.db, review, f.obj, f.repo, head, id, 0)
	return prompt
}

func (f acceptanceFixture) reviewHandoff(t *testing.T, id, head string) (stageHandoff, string) {
	t.Helper()
	rendered := f.review(t, id, head)
	raw := mustRead(t, filepath.Join(f.home, "attempts", id, stageHandoffName))
	var h stageHandoff
	if err := json.Unmarshal(raw, &h); err != nil || h.Stage != "independent_review" || h.FrozenDiff == nil || h.FrozenDiff.Candidate != head {
		t.Fatalf("invalid review artifact %s: %v", id, err)
	}
	if len(raw)-1 > stagePromptLimit || !utf8.Valid(raw) || strings.Contains(string(raw), "�") {
		t.Fatalf("handoff size or encoding: %d bytes", len(raw))
	}
	return h, rendered
}

func TestCX49ReviewBriefAndSupplementStayCold(t *testing.T) {
	fx := newAcceptanceFixture(t, nil)
	ctx := t.Context()
	latest := fx.source
	latest.Body = "UPDATED-TASK\n\n<!-- cardex-result -->\nPRIVATE-RESULT"
	latest.Acceptance = []string{"check-updated", "check-another"}
	latest.ReworkNote = "PRIVATE-REWORK"
	if err := fx.db.UpdateCard(ctx, &latest); err != nil {
		t.Fatal(err)
	}
	stageEvent(t, fx.db, "card:"+latest.ID, "review_verdict", map[string]string{"comment": "PRIVATE-VERDICT"})
	dir := filepath.Dir(fx.attempt.PromptPath)
	for _, name := range []string{"prompt.txt", "stdout.log", "stderr.log", "proof.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("PRIVATE-"+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hint := model.ReviewSupplement{CandidateHead: fx.head, Note: "VERIFY-A", EvidencePaths: []string{filepath.Join(dir, "proof.txt")}}
	if err := fx.db.AppendReviewSupplement(ctx, latest.ID, hint); err != nil {
		t.Fatal(err)
	}
	a, rendered := fx.reviewHandoff(t, "review-a", fx.head)
	if a.AcceptanceSpec != nil || len(a.ReviewSupplements) != 1 || a.ReviewSupplements[0].CandidateHead != fx.head {
		t.Fatal("missing candidate A supplement or unexpected acceptance spec")
	}
	for _, want := range []string{"UPDATED-TASK", "check-updated", "check-another"} {
		if !strings.Contains(a.SourceTaskBrief, want) || !strings.Contains(rendered, want) {
			t.Errorf("missing task requirement %q", want)
		}
	}
	evidencePathJSON, err := json.Marshal(hint.EvidencePaths[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"VERIFY-A", string(evidencePathJSON), "不代表批准或 pass", "必须独立核验", "必须返回 blocked"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("missing verification data or instruction %q", want)
		}
	}
	artifact, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{string(artifact), rendered} {
		for _, empty := range []string{`"decisions":[]`, `"unresolved":[]`, `"repo_references":[]`} {
			if !strings.Contains(text, empty) {
				t.Errorf("missing empty field %s", empty)
			}
		}
		for _, unwanted := range []string{"PRIVATE-", "cardex-result --", "SYNTHETIC-AUTHOR-TASK-BODY", "SYNTHETIC-PREVIOUS-REVIEW", "UNTRUSTED-RESULT-SPEC"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("leaked %s", unwanted)
			}
		}
	}
	git(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "--allow-empty", "-m", "next candidate")
	headB := rev(t, fx.repo, "HEAD")
	stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "a-source-2", fx.head, headB, model.OutcomePassed, 1)
	b, next := fx.reviewHandoff(t, "review-b", headB)
	if len(b.ReviewSupplements) > 0 || strings.Contains(next, "VERIFY-A") || strings.Contains(next, "proof.txt") || strings.Contains(next, "review_supplements") {
		t.Fatal("candidate B received candidate A pointers")
	}
	// A stale supplement spliced into a different handoff must also be
	// rejected by the consumer, independent of the store lookup.
	b.ReviewSupplements = a.ReviewSupplements
	stale, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	out, err := prompt.Build(ctx, prompt.Input{Card: model.Card{Kind: model.KindReview}, Stage: &prompt.StageContext{Data: stale, Review: true}})
	if err != nil || strings.Contains(out, "VERIFY-A") || strings.Contains(out, "proof.txt") {
		t.Fatalf("failed to isolate stale supplement: %v", err)
	}
}

func TestCX49ReviewHintsRejectInvalidBinding(t *testing.T) {
	for _, tc := range []struct{ name, source, candidate string }{
		{"invalid commit", "not-a-commit", "not-a-commit"},
		{"source mismatch without base", strings.Repeat("a", 40), strings.Repeat("b", 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{
				"stage":"independent_review", "source":{"candidate":%q},
				"diff":{"base":%q,"candidate":%q}, "source_task_brief":"STALE-TASK",
				"review_supplements":[{"candidate_head":%q,"note":"STALE-HINT","evidence_paths":["stale.txt"]}]
			}`, tc.source, strings.Repeat("c", 40), tc.candidate, tc.candidate)
			out, err := prompt.Build(t.Context(), prompt.Input{
				Card:  model.Card{Kind: model.KindReview},
				Stage: &prompt.StageContext{Data: json.RawMessage(data), Review: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, "STALE-TASK") || strings.Contains(out, "STALE-HINT") || strings.Contains(out, "stale.txt") {
				t.Fatal("unbound review data reached the prompt")
			}
		})
	}
}

func TestCX49ReviewBriefExcludesDiagnosticBodies(t *testing.T) {
	for _, kind := range []model.CardKind{model.KindRepair, model.KindRebase, model.KindReview} {
		brief := reviewTaskBrief(model.Card{Kind: kind, Body: "PRIVATE-DIAGNOSTIC", Acceptance: []string{"check"}})
		if !strings.Contains(brief, "check") || strings.Contains(brief, "PRIVATE-") {
			t.Fatalf("%s brief %q", kind, brief)
		}
	}
}

func TestCX49ReviewBudgetProtectsFrozenEvidence(t *testing.T) {
	fx := newAcceptanceFixture(t, nil)
	latest := fx.source
	latest.Body = "新任务" + strings.Repeat("证<据>", 3000)
	if err := fx.db.UpdateCard(t.Context(), &latest); err != nil {
		t.Fatal(err)
	}
	hint := model.ReviewSupplement{CandidateHead: fx.head, Note: strings.Repeat("提示&", 4096), EvidencePaths: []string{"evidence.json"}}
	if err := fx.db.AppendReviewSupplement(t.Context(), latest.ID, hint); err != nil {
		t.Fatal(err)
	}
	h, rendered := fx.reviewHandoff(t, "review-huge", fx.head)
	if !strings.Contains(h.SourceTaskBrief, "新任务") || !strings.Contains(h.SourceTaskBrief, "git diff --check") ||
		len(h.SourceTaskBrief) > 1536 || len(h.ReviewSupplements) != 1 || !strings.HasPrefix(h.ReviewSupplements[0].Note, "提示") ||
		!strings.Contains(rendered, "evidence.json") || !strings.Contains(string(h.ShortEvidence), "author_session") {
		t.Fatal("lost task, supplemental data or short pack")
	}
	full, _ := json.Marshal(h)
	base := h
	base.SourceTaskBrief, base.ReviewSupplements = "", nil
	plain, _ := json.Marshal(base)
	if len(full)-len(plain) > 2048 {
		t.Fatalf("review fields added %d bytes", len(full)-len(plain))
	}
	// Leave fewer bytes than the supplement metadata alone requires.
	h.SourceTask += strings.Repeat("x", stagePromptLimit-len(plain)-32)
	fitted, err := fitStageHandoff(h)
	if err != nil || len(fitted) > stagePromptLimit {
		t.Fatalf("fit size %d, err %v", len(fitted), err)
	}
	var got stageHandoff
	if err := json.Unmarshal(fitted, &got); err != nil || got.FrozenDiff == nil || got.FrozenDiff.Candidate != fx.head ||
		string(got.ShortEvidence) != string(h.ShortEvidence) || len(got.ReviewSupplements) != 0 {
		t.Fatalf("optional hints displaced frozen evidence: %v", err)
	}
}

func TestCX49AcceptanceSpecReattempt(t *testing.T) {
	for _, same := range []bool{true, false} {
		t.Run(fmt.Sprintf("same_head_%t", same), func(t *testing.T) {
			spec := model.AcceptanceSpec{Version: 1, Purpose: "VERIFY-FROZEN", Requirements: []string{"retain"}, NonGoals: []string{"publish"}}
			fx := newAcceptanceFixture(t, &spec)
			first, _ := fx.reviewHandoff(t, "first", fx.head)
			if first.AcceptanceSpec == nil || first.AcceptanceSpec.SourceAttempt != fx.attempt.ID {
				t.Fatal("missing first binding")
			}
			if !same {
				git(t, fx.repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "--allow-empty", "-m", "rework")
			}
			head := rev(t, fx.repo, "HEAD")
			attempt := stageFixtureAttempt(t, fx.db, fx.home, fx.repo, fx.source, "a-source-2", fx.head, head, model.OutcomePassed, 1)
			if err := fx.db.AppendReviewSupplement(t.Context(), fx.source.ID, model.ReviewSupplement{CandidateHead: head, Note: "RECHECK-POINTER"}); err != nil {
				t.Fatal(err)
			}
			second, rendered := fx.reviewHandoff(t, "second", head)
			bound := second.AcceptanceSpec
			if bound == nil || !bound.Bound() || bound.SourceAttempt != attempt.ID || bound.Candidate != head ||
				bound.Base != second.FrozenDiff.Base || bound.SpecDigest != first.AcceptanceSpec.SpecDigest ||
				bound.TaskVersion != first.AcceptanceSpec.TaskVersion || second.SourceTaskBrief != "" ||
				!strings.Contains(rendered, spec.Purpose) || !strings.Contains(rendered, "RECHECK-POINTER") {
				t.Fatalf("incorrect second binding: %+v", bound)
			}
			second.ReviewSupplements = nil
			plain, err := json.Marshal(second)
			if err != nil {
				t.Fatal(err)
			}
			second.SourceTask += strings.Repeat("x", stagePromptLimit-len(plain))
			second.ReviewSupplements = []model.ReviewSupplement{{CandidateHead: head, Note: "NO-ROOM"}}
			fitted, err := fitStageHandoff(second)
			if err != nil || len(fitted) != stagePromptLimit || !strings.Contains(string(fitted), spec.Purpose) || strings.Contains(string(fitted), "NO-ROOM") {
				t.Fatalf("supplement displaced the bound spec: %v", err)
			}
		})
	}
}

func assertColdWithoutSpec(t *testing.T, fx acceptanceFixture, id, marker string) {
	t.Helper()
	prompt := fx.review(t, id, fx.head)
	if strings.Contains(prompt, marker) || strings.Contains(prompt, "冻结的验收说明") {
		t.Fatalf("unusable spec entered the review: %s", marker)
	}
	for _, want := range []string{fx.head, "change.txt", "只对照当前任务、验收证据和冻结差异"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("cold review missing %q", want)
		}
	}
	if strings.Contains(prompt, `"evidence_status"`) {
		t.Fatal("unusable spec replaced the cold review")
	}
}
