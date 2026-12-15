package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDisposeDesignIssueHarvest(t *testing.T) {
	const problem = "接口不一致"

	t.Run("once", func(t *testing.T) {
		f, card, attempt := designIssueDev(t, true)
		disposeDesignIssue(t, f, &card, attempt.ID, "## 结论\n完成\n\n## 设计问题\n"+problem+"\n")
		qs := harvestedDesignQuestions(t, f, problem)
		if len(qs) != 1 {
			t.Fatalf("reopen questions %d", len(qs))
		}
		if qs[0].Answer != "" || len(qs[0].Options) != 2 || qs[0].Options[0] != "同意" || qs[0].Options[1] != "拒绝" {
			t.Fatalf("question was approved or reshaped: %+v", qs[0])
		}
		if qs[0].Scope != f.node.ID || qs[0].ScopeKind != "node" {
			t.Fatalf("scope %+v", qs[0])
		}
		if len(f.events(designIssueHarvestedEvent)) != 1 {
			t.Fatalf("harvest markers %d", len(f.events(designIssueHarvestedEvent)))
		}
		if len(f.events(designIssueUnscopedEvent)) != 0 {
			t.Fatal("node issue also wrote an unscoped signal")
		}
		assertDesignIssueSideEffects(t, f, card.ID)
	})

	t.Run("repeat", func(t *testing.T) {
		f, card, attempt := designIssueDev(t, true)
		text := "## 设计问题\n" + problem + "\n"
		disposeDesignIssue(t, f, &card, attempt.ID, text)
		disposeDesignIssue(t, f, &card, attempt.ID, text)
		if len(harvestedDesignQuestions(t, f, problem)) != 1 {
			t.Fatalf("questions %+v", f.questions())
		}
		if len(f.events(designIssueHarvestedEvent)) != 1 {
			t.Fatalf("harvest markers %d", len(f.events(designIssueHarvestedEvent)))
		}
	})

	t.Run("late attempt", func(t *testing.T) {
		f, card, current := designIssueDev(t, true)
		exit := 0
		old := model.Attempt{
			ID: "a-old", Card: card.ID, Index: 0, Worktree: t.TempDir(),
			Exit: &exit, EndedAt: time.Now().UTC(),
		}
		if current.Index != 1 {
			t.Fatalf("current index %d", current.Index)
		}
		if err := f.db.CreateAttempt(f.ctx, &old); err != nil {
			t.Fatal(err)
		}
		disposeDesignIssue(t, f, &card, current.ID, "## 设计问题\n"+problem+"\n")
		disposeDesignIssue(t, f, &card, old.ID, "## 设计问题\n旧设计问题\n")
		qs := harvestedDesignQuestions(t, f, "")
		if len(qs) != 1 || qs[0].Text != problem {
			t.Fatalf("questions %+v", qs)
		}
		oldEvents, err := f.db.ListEvents(f.ctx, attemptKey(old.ID))
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range oldEvents {
			if event.Type == designIssueHarvestedEvent || event.Type == designIssueUnscopedEvent {
				t.Fatalf("late attempt recorded %s", event.Type)
			}
		}
	})

	t.Run("late attempt first", func(t *testing.T) {
		f, card, current := designIssueDev(t, true)
		exit := 0
		old := model.Attempt{
			ID: "a-old", Card: card.ID, Index: 0, Worktree: t.TempDir(),
			Exit: &exit, EndedAt: time.Now().UTC(),
		}
		if err := f.db.CreateAttempt(f.ctx, &old); err != nil {
			t.Fatal(err)
		}
		disposeDesignIssue(t, f, &card, old.ID, "## 设计问题\n旧设计问题\n")
		if len(harvestedDesignQuestions(t, f, "")) != 0 {
			t.Fatalf("late attempt created %+v", f.questions())
		}
		disposeDesignIssue(t, f, &card, current.ID, "## 设计问题\n"+problem+"\n")
		qs := harvestedDesignQuestions(t, f, "")
		if len(qs) != 1 || qs[0].Text != problem {
			t.Fatalf("questions %+v", qs)
		}
	})

	t.Run("no node", func(t *testing.T) {
		f, card, attempt := designIssueDev(t, false)
		text := "## 设计问题\n" + problem + "\n"
		disposeDesignIssue(t, f, &card, attempt.ID, text)
		disposeDesignIssue(t, f, &card, attempt.ID, text)
		if len(harvestedDesignQuestions(t, f, "")) != 0 {
			t.Fatalf("unscoped card created %+v", f.questions())
		}
		events := f.events(designIssueUnscopedEvent)
		if len(events) != 1 {
			t.Fatalf("management signals %d", len(events))
		}
		if events[0].Entity != "objective:"+f.obj.ID {
			t.Fatalf("entity %s", events[0].Entity)
		}
		body := string(events[0].Data)
		for _, want := range []string{problem, "card has no node", card.ID, attempt.ID} {
			if !strings.Contains(body, want) {
				t.Fatalf("signal %s missing %q", body, want)
			}
		}
		if len(f.events(designIssueHarvestedEvent)) != 1 {
			t.Fatalf("harvest markers %d", len(f.events(designIssueHarvestedEvent)))
		}
		for _, got := range f.cards() {
			if got.Kind == model.KindDesign || got.Status == model.CardMergeQueued {
				t.Fatalf("design issue authorized more work: %+v", got)
			}
		}
	})

	t.Run("absent", func(t *testing.T) {
		f, card, attempt := designIssueDev(t, true)
		if err := os.WriteFile(filepath.Join(attempt.Worktree, ".cardex-result.md"), []byte("## 设计问题\n旧文件里的问题\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		disposeDesignIssue(t, f, &card, attempt.ID, "## 结论\n完成\n")
		if card.Status != model.CardReviewing {
			t.Fatalf("status %s", card.Status)
		}
		if len(reviewDeps(t, f, card.ID)) != 1 {
			t.Fatal("passed dev did not dispatch a review")
		}
		if len(f.questions()) != 0 || len(f.events(designIssueHarvestedEvent)) != 0 || len(f.events(designIssueUnscopedEvent)) != 0 {
			t.Fatalf("section-less harvest changed design issue state questions=%d", len(f.questions()))
		}
		assertDesignIssueSideEffects(t, f, card.ID)
	})

	t.Run("empty payload uses this attempt file", func(t *testing.T) {
		f, card, attempt := designIssueDev(t, true)
		if err := os.WriteFile(filepath.Join(attempt.Worktree, ".cardex-result.md"), []byte("## 设计问题\n"+problem+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		disposeDesignIssue(t, f, &card, attempt.ID, "")
		if len(harvestedDesignQuestions(t, f, problem)) != 1 {
			t.Fatalf("questions %+v", f.questions())
		}
	})

	t.Run("review", func(t *testing.T) {
		f := newFx(t, model.ModeManual)
		parent := f.card(model.Card{ID: "c1", Kind: model.KindDev, Title: "c1", Status: model.CardReviewing})
		review := f.card(model.Card{
			ID: "rv", Kind: model.KindReview, Title: "rv", Status: model.CardRunning, Deps: []string{parent.ID},
		})
		text := "## 复核结论\nrework\n边界冲突\n\n## 设计问题\n" + problem + "\n"
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".cardex-result.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		exit := 0
		attempt := model.Attempt{ID: "a-rv", Card: review.ID, Index: 0, Worktree: dir, Exit: &exit, EndedAt: time.Now().UTC()}
		if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		disposeDesignIssue(t, f, &review, attempt.ID, text)
		if f.mustCard(parent.ID).Status == model.CardMergeQueued || f.mustCard(parent.ID).ReworkCount != 1 {
			t.Fatalf("parent %+v", f.mustCard(parent.ID))
		}
		qs := harvestedDesignQuestions(t, f, problem)
		if len(qs) != 1 || qs[0].Answer != "" {
			t.Fatalf("questions %+v", qs)
		}
		assertDesignIssueSideEffects(t, f, review.ID)
	})
}

func TestDevStepDesignIssueHarvest(t *testing.T) {
	f, card, attempt := designIssueDev(t, true)
	if err := os.WriteFile(filepath.Join(attempt.Worktree, ".cardex-result.md"), []byte("## 设计问题\n接口不一致\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt.Outcome = model.OutcomePassed
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	f.step()
	f.step()
	if len(harvestedDesignQuestions(t, f, "接口不一致")) != 1 {
		t.Fatalf("questions %+v", f.questions())
	}
	if len(f.events(designIssueHarvestedEvent)) != 1 {
		t.Fatalf("harvest markers %d", len(f.events(designIssueHarvestedEvent)))
	}
	assertDesignIssueSideEffects(t, f, card.ID)
}

func TestAbsorbDisposedDesignIssueNoNode(t *testing.T) {
	f, card, attempt := designIssueDev(t, false)
	text := "## 设计问题\n没有节点\n"
	if err := AbsorbDisposed(f.ctx, Deps{Store: f.db}, attempt.ID, model.OutcomePassed, text); err != nil {
		t.Fatal(err)
	}
	if err := AbsorbDisposed(f.ctx, Deps{Store: f.db}, attempt.ID, model.OutcomePassed, text); err != nil {
		t.Fatal(err)
	}
	if len(harvestedDesignQuestions(t, f, "")) != 0 {
		t.Fatalf("questions %+v", f.questions())
	}
	events := f.events(designIssueUnscopedEvent)
	if len(events) != 1 || !strings.Contains(string(events[0].Data), "没有节点") || !strings.Contains(string(events[0].Data), "card has no node") {
		t.Fatalf("signals %+v", events)
	}
	if f.mustCard(card.ID).Status == model.CardMergeQueued || f.mustCard(card.ID).Status == model.CardDone {
		t.Fatalf("status %s", f.mustCard(card.ID).Status)
	}
}

func designIssueDev(t *testing.T, withNode bool) (*fx, model.Card, model.Attempt) {
	t.Helper()
	f := newFx(t, model.ModeManual)
	card := model.Card{
		ID: "dev", Objective: f.obj.ID, Kind: model.KindDev, Title: "dev",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if withNode {
		card.Node = f.node.ID
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{
		ID: "a-dev", Card: card.ID, Index: 1, Worktree: t.TempDir(),
		Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	return f, card, attempt
}

func disposeDesignIssue(t *testing.T, f *fx, card *model.Card, attemptID, text string) {
	t.Helper()
	ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), attemptID), f.db)
	if err := Dispose(ctx, card, harvest.Result{Outcome: model.OutcomePassed, ResultText: text}); err != nil {
		t.Fatal(err)
	}
}

func harvestedDesignQuestions(t *testing.T, f *fx, text string) []model.Question {
	t.Helper()
	var out []model.Question
	for _, q := range f.questions() {
		if q.Kind != model.QuestionReopen {
			continue
		}
		if text != "" && strings.TrimSpace(q.Text) != text {
			continue
		}
		out = append(out, q)
	}
	return out
}

func assertDesignIssueSideEffects(t *testing.T, f *fx, cardID string) {
	t.Helper()
	node, err := f.db.GetNode(f.ctx, f.node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if node.Status != model.NodeFrozen {
		t.Fatalf("node status %s", node.Status)
	}
	if f.mustCard(cardID).Status == model.CardMergeQueued {
		t.Fatal("design issue queued a merge")
	}
	for _, card := range f.cards() {
		if card.Kind == model.KindDesign || card.Kind == model.KindReplan {
			t.Fatalf("design issue created %s %s", card.Kind, card.ID)
		}
	}
}
