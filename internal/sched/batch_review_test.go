package sched

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/merge"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestBatchManualObjectiveTick(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := loop.WithStore(loop.WithHome(t.Context(), home), db)
	_, id := seedRepo(t, db, repo, "")
	obj, err := db.GetObjective(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	obj.Mode, obj.Review = model.ModeManual, "batch"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	base := rev(t, repo, obj.IntegrationBranch)
	branch(t, repo, id, "dev", "note.txt", "done\n")
	c := model.Card{ID: "dev", Objective: id, Kind: model.KindDev, Status: model.CardHarvesting}
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{Card: c.ID, Branch: merge.CardBranch(id, c.ID), BaseCommit: base, EndedAt: time.Now().UTC()}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	if err := loop.Dispose(loop.WithAtomicAttempt(loop.WithAttempt(ctx, a.ID), &a), &c, harvest.Result{Outcome: model.OutcomePassed}); err != nil {
		t.Fatal(err)
	}
	if c.Status != model.CardMergeQueued {
		t.Fatalf("manual dev card not queued: %s", c.Status)
	}
	r := New(home)
	r.Engine = func(context.Context, string) error {
		t.Fatal("manual objective entered auto engine")
		return nil
	}
	for range 2 {
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	c, err = db.GetCard(ctx, c.ID)
	if err != nil || c.Status != model.CardMerged {
		t.Fatalf("merge: %s %v", c.Status, err)
	}
	events, err := db.ListEventsByTypes(ctx, model.EventBatchReviewBind)
	if err != nil || len(events) != 1 {
		t.Fatalf("manual objective bindings: %+v %v", events, err)
	}
	var b model.BatchReviewBind
	if err := json.Unmarshal(events[0].Data, &b); err != nil || b.BatchBase != base || b.BatchHead != rev(t, repo, obj.IntegrationBranch) || !slices.Equal(b.Members, []string{c.ID}) {
		t.Fatalf("manual objective range: %+v %v", b, err)
	}
}

func TestBatchReviewEndToEnd(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := loop.WithStore(loop.WithHome(t.Context(), home), db)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, id := seedRepo(t, db, repo, "")
	seedRoutes(t, db)
	obj, err := db.GetObjective(ctx, id)
	must(err)
	obj.Review = "batch"
	obj.IntegrationBranch = "integration"
	must(db.UpdateObjective(ctx, &obj))
	must(db.CreateNode(ctx, &model.DesignNode{Objective: id, Status: model.NodeFrozen, Layer: model.LayerDetail}))
	git(t, repo, "branch", "integration")
	base := rev(t, repo, "integration")
	step := func() { t.Helper(); must(loop.DevStep(ctx, id)) }
	queue := merge.New(db)
	deliver := func(name, ch, family string) {
		t.Helper()
		git(t, repo, "checkout", "integration")
		branch(t, repo, id, name, name+".go", "package example\n")
		c := model.Card{ID: name, Objective: id, Title: name, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardHarvesting}
		must(db.CreateCard(ctx, &c))
		must(db.CreateAttempt(ctx, &model.Attempt{Card: name, Route: model.Route{Channel: ch}, Branch: merge.CardBranch(id, name), Outcome: model.OutcomePassed, EndedAt: time.Now().UTC()}))
		step()
		c, err := db.GetCard(ctx, name)
		must(err)
		progress, err := db.ReviewProgress(ctx, name)
		must(err)
		if c.Status != model.CardMergeQueued || c.AuthorFamily != family || progress.Phase != "deferred" || progress.Verdict != "" {
			t.Fatalf("card %+v progress %+v", c, progress)
		}
		must(queue.Step(ctx, id))
		c, err = db.GetCard(ctx, name)
		must(err)
		if c.Status != model.CardMerged {
			t.Fatalf("merge stalled: %+v", c)
		}
	}
	binds := func(n int) []model.Event {
		t.Helper()
		ev, err := db.ListEventsByTypes(ctx, model.EventBatchReviewBind)
		must(err)
		if len(ev) != n {
			t.Fatalf("got %d bindings, want %d", len(ev), n)
		}
		return ev
	}
	deliver("first", "cha", "alpha")
	deliver("second", "chb", "beta")
	binds(0)
	step()
	step()
	head := rev(t, repo, "integration")
	getReview := func(n int) model.Card {
		t.Helper()
		bound := binds(n)[n-1]
		card, err := db.GetCard(ctx, strings.TrimPrefix(bound.Entity, "card:"))
		must(err)
		b, err := db.BatchReviewBinding(ctx, card)
		must(err)
		if b == nil || b.BatchBase != base || b.BatchHead != rev(t, repo, "integration") || card.Kind != model.KindReview || card.Tier != model.TierT1 || len(card.Deps) != 0 || card.Base != b.BatchHead || !slices.Equal(b.AuthorFamilies, []string{"alpha", "beta"}) {
			t.Fatalf("binding %+v, card %+v", b, card)
		}
		return card
	}
	review := getReview(1)
	r := New(home)
	channels, err := db.ListChannels(ctx)
	must(err)
	pos, err := db.ListPositioning(ctx)
	must(err)
	selectRoute := func() string {
		t.Helper()
		rt, _, _, held, err := r.resolveLaunchRoute(ctx, db, review, obj, channels, pos, nil, nil, model.TierNone)
		must(err)
		if held || rt.Channel == "" {
			t.Fatal("batch route stalled")
		}
		return rt.Channel
	}
	if selectRoute() != selectRoute() {
		t.Fatal("unstable all-author fallback")
	}
	channels = append(channels, model.Channel{ID: "peer", Runner: model.RunnerFake, Models: []string{"third"}, Family: "gamma", Health: model.HealthOK, Concurrency: 1})
	pos = append(pos, model.Positioning{Model: "third", Tiers: []model.Tier{model.TierT1}, Preference: 5})
	must(db.CreateChannel(ctx, &channels[len(channels)-1]))
	must(db.CreatePositioning(ctx, &pos[len(pos)-1]))
	if got := selectRoute(); got != "peer" {
		t.Fatalf("author selected: %s", got)
	}
	if rt, _, _, _, _ := r.resolveLaunchRoute(ctx, db, review, obj, channels, pos, map[string]int{"peer": 1}, nil, model.TierNone); rt.Channel != "" {
		t.Fatalf("busy peer let author through: %+v", rt)
	}
	dir := t.TempDir()
	dest := model.Attempt{ID: "batch-attempt", Card: review.ID, BaseCommit: head, Worktree: repo}
	stage, fallback, err := r.buildStageContext(ctx, db, review, obj, repo, dest, dir)
	must(err)
	if fallback || stage == nil || !stage.Review || stage.ReviewUnavailable || !stage.ReviewAcceptanceUnavailable {
		t.Fatalf("stage: %+v", stage)
	}
	var record stageHandoff
	must(json.Unmarshal(stage.Data, &record))
	if d := record.FrozenDiff; d == nil || d.Base != base || d.Candidate != head || !slices.Equal(d.Paths, []string{"first.go", "second.go"}) || !slices.Equal(record.Members, []string{"first", "second"}) {
		t.Fatalf("handoff %+v diff %+v", record, d)
	}
	dest.BaseCommit = base
	if _, _, err := r.buildStageContext(ctx, db, review, obj, repo, dest, t.TempDir()); err == nil {
		t.Fatal("wrong checkout accepted")
	}
	verdict := func(card model.Card, text string) {
		t.Helper()
		r.Launch = func(ctx context.Context, _ string, id string) (int, error) {
			// Acknowledge the fake launch immediately, as the host would.
			a, err := db.GetAttempt(ctx, id)
			if err != nil {
				return 0, err
			}
			a.PID = os.Getpid()
			return a.PID, db.UpdateAttempt(ctx, &a)
		}
		_, err := r.launchCard(ctx, db, card, obj, channels, pos, map[string]int{}, nil)
		must(err)
		a := reviewAttempt(t, db, card.ID)
		data, err := os.ReadFile(a.PromptPath)
		must(err)
		if a.BaseCommit != card.Base || rev(t, a.Worktree, "HEAD") != card.Base || !strings.Contains(string(data), "冻结差异已定位") || strings.Contains(string(data), "冻结差异和验收证据不可用") {
			t.Fatalf("expected review of %s at %s with frozen diff", card.Base, a.BaseCommit)
		}
		must(os.WriteFile(filepath.Join(a.Worktree, ".cardex-result.md"), []byte("## 复核结论\n"+text+"\n"), 0600))
		a.Outcome, a.EndedAt = model.OutcomePassed, time.Now().UTC()
		must(db.UpdateAttempt(ctx, &a))
		step()
	}
	git(t, repo, "branch", merge.CardBranch(id, review.ID), base)
	verdict(review, "rework fix interaction")
	step()
	step()
	binds(1)
	qs, err := db.ListQuestions(ctx, id)
	must(err)
	if len(qs) != 1 || qs[0].ScopeKind != "objective" || !strings.Contains(qs[0].Text, "fix interaction") {
		t.Fatalf("missing actionable question: %+v", qs)
	}
	current, err := db.GetObjective(ctx, id)
	must(err)
	if current.Status != model.ObjectiveActive {
		t.Fatal("finished without pass")
	}
	deliver("fix", "cha", "alpha")
	step()
	second := getReview(2)
	if second.Base == head {
		t.Fatal("fix did not advance head")
	}
	verdict(second, "pass")
	current, err = db.GetObjective(ctx, id)
	must(err)
	if current.Status != model.ObjectiveDoneCandidate {
		t.Fatalf("completion stalled: %+v", current)
	}
	events, err := db.ListEventsByTypes(ctx, "review_skipped", "review_verdict", "loop.review_pass")
	must(err)
	if len(events) != 0 {
		t.Fatalf("unexpected single-card verdicts %+v", events)
	}
}
