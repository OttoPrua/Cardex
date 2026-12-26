package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

func batchFixture(t *testing.T) *fx {
	t.Helper()
	t.Setenv("GOCACHE", t.TempDir())
	f := newFx(t, model.ModeAuto)
	f.obj.Review = "batch"
	if err := f.db.UpdateObjective(f.ctx, &f.obj); err != nil {
		t.Fatal(err)
	}
	return f
}

func batchResult(t *testing.T, f *fx, review model.Card, base, text string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".cardex-result.md"), []byte("## 复核结论\n"+text+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	review.Status = model.CardHarvesting
	if err := f.db.UpdateCard(f.ctx, &review); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CreateAttempt(f.ctx, &model.Attempt{Card: review.ID, Worktree: dir, BaseCommit: base, Outcome: model.OutcomePassed, EndedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	f.step()
}

func TestBatchDesignReviewBeforeFreeze(t *testing.T) {
	for _, tc := range []struct {
		layer   model.Layer
		mode    model.FreezeMode
		verdict string
		ask     bool
	}{
		{model.LayerDirection, model.FreezeFast, "pass", true},
		{model.LayerModule, model.FreezeSafe, "pass", true},
		{model.LayerModule, model.FreezeFast, "pass", false},
		{model.LayerDetail, model.FreezeSafe, "pass", false},
		{model.LayerDetail, model.FreezeFast, "pass", false},
		{model.LayerDetail, model.FreezeFast, "rework\n## 设计问题\n约束冲突", false},
		{model.LayerDirection, model.FreezeSafe, "blocked", false},
	} {
		t.Run(string(tc.layer)+"/"+string(tc.mode)+"/"+strings.Fields(tc.verdict)[0], func(t *testing.T) {
			f := batchFixture(t)
			f.obj.FreezeMode = tc.mode
			if err := f.db.UpdateObjective(f.ctx, &f.obj); err != nil {
				t.Fatal(err)
			}
			f.node.Status, f.node.Layer = model.NodeDrafting, tc.layer
			if err := f.db.UpdateNode(f.ctx, &f.node); err != nil {
				t.Fatal(err)
			}
			design := func() {
				t.Helper()
				if err := designStep(f.ctx, depsOf(f.db), f.obj.ID); err != nil {
					t.Fatal(err)
				}
			}
			parent := seedCard(t, f.db, f.obj.ID, f.node.ID, model.KindDesign, model.CardDone, "## 可冻结\n是\n")
			design()
			design()
			if len(freezeQs(f.questions(), f.node.ID)) != 0 || nodeOf(t, f.db, f.node.ID).Status != model.NodeFreezable {
				t.Fatal("owner gate or freeze before review")
			}
			reviews := reviewDeps(t, f, parent.ID)
			if len(reviews) != 1 || len(f.events(evReviewBind)) != 1 {
				t.Fatalf("reviews: %+v", reviews)
			}
			review := reviews[0]
			batchResult(t, f, review, "design-base", tc.verdict)
			if c := f.mustCard(parent.ID); c.Status != model.CardDone || c.ReworkCount != 0 || f.mustCard(review.ID).Status != model.CardDone {
				t.Fatalf("devStep changed design or did not finish review: %+v", c)
			}
			design()
			qs := freezeQs(f.questions(), f.node.ID)
			if tc.verdict != "pass" {
				if len(qs) != 0 || len(f.events(evReviewPass)) != 0 || nodeOf(t, f.db, f.node.ID).Status == model.NodeFrozen {
					t.Fatal("non-pass advanced design")
				}
				return
			}
			if len(f.events(evReviewPass)) != 1 || len(reviewDeps(t, f, parent.ID)) != 1 {
				t.Fatal("missing pass or duplicate review")
			}
			if tc.ask {
				if len(qs) != 1 || nodeOf(t, f.db, f.node.ID).Status == model.NodeFrozen {
					t.Fatal("missing owner gate")
				}
				if _, err := question.New(f.db, nil).Answer(f.ctx, qs[0].ID, qs[0].Options[0]); err != nil {
					t.Fatal(err)
				}
				design()
			} else if len(qs) != 0 {
				t.Fatal("unexpected owner gate")
			}
			if nodeOf(t, f.db, f.node.ID).Status != model.NodeFrozen {
				t.Fatal("did not freeze")
			}
		})
	}
}

func batchMergeEvent(t *testing.T, f *fx, id, old, next string) {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"expected_old_sha": old, "proposed_sha": next})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "card:" + id, Type: "merge_success", Data: raw}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchZeroChanges(t *testing.T) {
	f := batchFixture(t)
	f.card(model.Card{ID: "empty", Status: model.CardMerged})
	batchMergeEvent(t, f, "empty", strings.Repeat("a", 40), strings.Repeat("a", 40))
	f.step()
	if len(f.events(model.EventBatchReviewBind)) != 0 || f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatal("zero diff stalled")
	}
}

func TestBatchRepairRangeAndManualRetry(t *testing.T) {
	f := batchFixture(t)
	repo, base := integrationRepo(t)
	f.pointRepo(repo)
	head := gitSHA(t, repo, "integration")
	f.card(model.Card{ID: "source", Status: model.CardMerged, AuthorFamily: "one"})
	f.card(model.Card{ID: "fix", Kind: model.KindRepair, Deps: []string{"source"}, Status: model.CardMerged, AuthorFamily: "two"})
	f.card(model.Card{ID: "more", Status: model.CardReady})
	batchMergeEvent(t, f, "source", strings.Repeat("f", 40), strings.Repeat("f", 40))
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "card:source", Type: "merge_success"}); err != nil {
		t.Fatal(err)
	}
	batchMergeEvent(t, f, "fix", base, head)
	f.step()
	if len(f.events(model.EventBatchReviewBind)) != 0 {
		t.Fatal("automatic review during development")
	}
	trigger := func() model.Card {
		t.Helper()
		id, err := ReviewBatch(f.ctx, f.db, f.obj.ID)
		if err != nil || id == "" {
			t.Fatalf("manual trigger: %q %v", id, err)
		}
		return f.mustCard(id)
	}
	first := trigger()
	b, err := f.db.BatchReviewBinding(f.ctx, first)
	if err != nil || b == nil || b.BatchBase != base || b.BatchHead != head || !slices.Equal(b.Members, []string{"fix", "source"}) || !slices.Equal(b.AuthorFamilies, []string{"one", "two"}) {
		t.Fatalf("%+v %v", b, err)
	}
	more := f.mustCard("more")
	more.Status = model.CardDone
	if err := f.db.UpdateCard(f.ctx, &more); err != nil {
		t.Fatal(err)
	}
	batchResult(t, f, first, base, "pass")
	f.step()
	if f.objective().Status != model.ObjectiveActive || len(f.events(model.EventBatchReviewBind)) != 1 || len(questionsKind(f, model.QuestionCustom)) != 1 {
		t.Fatal("wrong checkout covered range or auto-retried")
	}
	second := trigger()
	if second.ID == first.ID {
		t.Fatal("blocked review was not retried")
	}
	gitRun(t, repo, "checkout", "integration")
	gitRun(t, repo, "commit", "--allow-empty", "-m", "later")
	next := gitSHA(t, repo, "integration")
	batchMergeEvent(t, f, "more", head, next)
	batchResult(t, f, second, head, "pass")
	if f.objective().Status != model.ObjectiveActive {
		t.Fatal("an old pass covered the new integration head")
	}
	third := trigger()
	b, err = f.db.BatchReviewBinding(f.ctx, third)
	if err != nil || b == nil || b.BatchBase != head || b.BatchHead != next || !slices.Equal(b.Members, []string{"more"}) {
		t.Fatalf("advanced range %+v %v", b, err)
	}
	gitRun(t, repo, "checkout", "main")
	gitRun(t, repo, "branch", "-f", "integration", "main")
	batchResult(t, f, third, next, "pass")
	f.step()
	if f.objective().Status != model.ObjectiveActive || len(questionsKind(f, model.QuestionCustom)) != 2 || len(f.events(model.EventBatchReviewBind)) != 3 {
		t.Fatal("non-ancestor must stop with one new question")
	}
}

func TestBatchReviewCardOverrides(t *testing.T) {
	f := batchFixture(t)
	f.channel("source", "author")
	for _, item := range []struct {
		id   string
		kind model.CardKind
		mode string
	}{
		{"explicit", model.KindDev, "review"},
		{"check", model.KindBacklog, "check"},
		{"automatic", model.KindSkeleton, "auto"},
		{"off", model.KindRepair, "off"},
		{"inherit", model.KindRebase, ""},
		{"prior", model.KindDev, ""},
	} {
		c := f.card(model.Card{ID: item.id, Kind: item.kind, Review: item.mode})
		if c.ID == "prior" {
			f.card(model.Card{ID: "previous", Kind: model.KindReview, Status: model.CardDone, Review: "review", Tier: model.TierT1, Deps: []string{c.ID}})
		}
		f.attempt(c, 1, model.OutcomePassed, "source", "")
	}
	f.step()
	for _, id := range []string{"explicit", "check", "prior"} {
		if f.mustCard(id).Status != model.CardReviewing {
			t.Fatalf("missing per-card review for %s", id)
		}
	}
	for _, id := range []string{"automatic", "off", "inherit"} {
		if c := f.mustCard(id); c.Status != model.CardMergeQueued || c.AuthorFamily != "author" || !hasCardEvent(t, f, id, model.EventBatchReviewDeferred) || hasCardEvent(t, f, id, "review_skipped") {
			t.Fatalf("not deferred: %+v", c)
		}
	}
}
