package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestQuestionAnswerRereviewHandoff(t *testing.T) {
	ctx := t.Context()
	home, repo := t.TempDir(), t.TempDir()
	initGit(t, repo, "main")
	writeSchedules(t, home)
	base := gitRev(t, repo, "HEAD")
	wt := filepath.Join(t.TempDir(), "candidate")
	gitCmd(t, repo, "worktree", "add", "-b", "cardex/o/c/dev", wt, base)
	if err := os.WriteFile(filepath.Join(wt, "README"), []byte("candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, wt, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-am", "candidate")
	head := gitRev(t, wt, "HEAD")
	db := openBriefDB(t, home)
	db.SetLifecycleWake(func() {})
	parent := model.Card{ID: "dev", Objective: "o", Kind: model.KindDev, Title: "test change", Status: model.CardReviewing,
		AuthorFamily: "author", Tier: model.TierT2, Review: "auto", Channel: "original", Model: "writer", Acceptance: []string{"git diff --check"}}
	prior := model.Card{ID: "prior", Objective: "o", Kind: model.KindReview, Tier: model.TierT2, Status: model.CardRunning,
		Review: "check", Deps: []string{parent.ID}, Body: loop.AppendReviewHold("prior task", model.TierT2, "old", "held")}
	source := model.Attempt{ID: "source", Card: parent.ID, Worktree: wt, Branch: "cardex/o/c/dev", BaseCommit: base, HeadCommit: head,
		EndedAt: time.Now(), Outcome: model.OutcomePassed, PromptPath: filepath.Join(home, "attempts", "source", "prompt.txt")}
	reviewer := model.Attempt{ID: "review", Card: prior.ID, BaseCommit: head, Worktree: t.TempDir(), Outcome: model.OutcomePassed, EndedAt: time.Now()}
	for _, err := range []error{
		db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo, WorktreeRoot: t.TempDir(), TestCmd: "true"}),
		db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive,
			IntegrationBranch: "main", Origin: "file:manager", Events: "on"}),
		db.CreateChannel(ctx, &model.Channel{ID: "new", Family: "other", SourceGroup: "other", Runner: model.RunnerFake, Models: []string{"replacement"},
			Health: model.HealthOK, Concurrency: 1, Tier: model.TierT2}),
		db.CreatePositioning(ctx, &model.Positioning{ID: "pos", Family: "other", Model: "replacement", Tiers: []model.Tier{model.TierT2}, Preference: 1}),
		db.CreateCard(ctx, &parent), db.CreateCard(ctx, &prior), db.CreateAttempt(ctx, &source), db.CreateAttempt(ctx, &reviewer),
		db.AppendEvent(ctx, &model.Event{Entity: "attempt:source", Type: "dev_disposed", Data: []byte(`{"outcome":"passed","card":"dev"}`)}),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if res, err := harvest.Harvest(ctx, harvest.Input{Attempt: source, Card: parent, Home: home}); err != nil || res.Outcome != model.OutcomePassed || res.EvidenceErr != nil {
		t.Fatalf("candidate evidence %+v: %v", res, err)
	}
	text := "## 复核结论\nblocked PRIVATE-OLD-VERDICT\n"
	if err := os.WriteFile(filepath.Join(reviewer.Worktree, ".cardex-result.md"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	disposeCtx := loop.WithStore(loop.WithAttempt(loop.WithHome(ctx, home), reviewer.ID), db)
	if err := loop.Dispose(disposeCtx, &prior, harvest.Result{Outcome: model.OutcomePassed, ResultText: text}); err != nil {
		t.Fatal(err)
	}
	qid := mustGetCard(t, db, parent.ID).WaitQuestionID
	before, err := db.ListEntityEvents(ctx, "card:dev", "review_verdict")
	if err != nil || len(before) != 1 || !strings.Contains(string(before[0].Data), `"verdict":"blocked"`) {
		t.Fatalf("blocked verdict %+v: %v", before, err)
	}
	for _, flag := range []string{"--note", "--evidence"} {
		code, _, msg := runMain(t, "--home", home, "question", "answer", qid, "redev", flag, "x")
		if code != 2 || !strings.Contains(msg, "rereview") {
			t.Fatalf("invalid %s: %d %s", flag, code, msg)
		}
	}
	for _, note := range []string{"", " "} {
		code, _, msg := runMain(t, "--home", home, "question", "answer", qid, "rereview", "--note", note)
		if code != 2 || !strings.Contains(msg, "--note") {
			t.Fatalf("empty --note %q: %d %s", note, code, msg)
		}
	}
	paths := []string{"proof one.txt", "proof-two.json"}
	code, out, msg := runMain(t, "--home", home, "--json", "question", "answer", qid, "rereview", "--channel", "new", "--model", "replacement",
		"--note", "verify again", "--evidence", paths[0], "--evidence", paths[1])
	var answered model.Question
	if code != 0 || msg != "" || json.Unmarshal([]byte(out), &answered) != nil || answered.Answer != "rereview" {
		t.Fatalf("answer %d %s %s", code, out, msg)
	}
	if version, err := db.SchemaVersion(ctx); err != nil || version != 20 {
		t.Fatalf("schema %d: %v", version, err)
	}
	got := mustGetCard(t, db, parent.ID)
	if got.Status != model.CardReviewing || got.WaitQuestionID != "" || got.WaitReason != "" || got.Channel != parent.Channel || got.Model != parent.Model ||
		got.ManualChannel != "" || got.ManualModel != "" {
		t.Fatalf("parent %+v", got)
	}
	cards, err := db.ListCards(ctx, "o")
	if err != nil || len(cards) != 3 {
		t.Fatalf("cards %+v %v", cards, err)
	}
	var child model.Card
	for _, c := range cards {
		if c.Kind == model.KindReview && c.ID != prior.ID {
			child = c
		}
	}
	if _, _, _, held := loop.ReviewHold(child); held || child.Status != model.CardReady || child.AuthorFamily != parent.AuthorFamily || child.Review != prior.Review ||
		child.Channel != "new" || child.Model != "replacement" || child.ManualChannel != child.Channel || child.ManualModel != child.Model || !slices.Equal(child.Deps, []string{parent.ID}) {
		t.Fatalf("review child %+v", child)
	}
	// Use scheduler preparation and the real prompt writer with a synthetic host.
	tickHome(t, home)
	attempts := mustAttempts(t, db, child.ID)
	if len(attempts) != 1 || attempts[0].Route.Channel != child.Channel || attempts[0].Route.Model != child.Model {
		t.Fatalf("review attempts %+v, card %+v", attempts, mustGetCard(t, db, child.ID))
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(attempts[0].PromptPath), "stage-handoff.v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var handoff struct {
		Stage  string                   `json:"stage"`
		Source harvest.StageEvidence    `json:"source"`
		Hints  []model.ReviewSupplement `json:"review_supplements"`
	}
	if err := json.Unmarshal(raw, &handoff); err != nil || handoff.Stage != "independent_review" || handoff.Source.Attempt != source.ID ||
		len(handoff.Hints) != 1 || strings.Contains(string(raw), "PRIVATE-OLD-VERDICT") {
		t.Fatalf("handoff %s: %v", raw, err)
	}
	hint := handoff.Hints[0]
	if hint.Note != "verify again" || hint.SourceAttemptID != source.ID || hint.CandidateHead != head || hint.AddedBy != "manager" || hint.At.IsZero() || !slices.Equal(hint.EvidencePaths, paths) {
		t.Fatalf("supplement %+v", hint)
	}
	if dev := mustAttempts(t, db, parent.ID); len(dev) != 1 || dev[0].ID != source.ID {
		t.Fatalf("DEV rerun %+v", dev)
	}
	if after, err := db.ListEntityEvents(ctx, "card:dev", "review_verdict"); err != nil || len(after) != 1 || after[0].ID != before[0].ID || !slices.Equal(after[0].Data, before[0].Data) {
		t.Fatalf("verdict changed %+v: %v", after, err)
	}
}
