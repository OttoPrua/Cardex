package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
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
		{model.LayerDetail, model.FreezeSafe, "`pass`", false},
		{model.LayerDirection, model.FreezeFast, "**pass**", true},
		{model.LayerDetail, model.FreezeFast, "rework\n## 设计问题\n约束冲突", false},
		{model.LayerDetail, model.FreezeSafe, "rework 缺少边界条件", false},
		{model.LayerDirection, model.FreezeSafe, "blocked", false},
		{model.LayerModule, model.FreezeFast, "escalate", false},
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
			switch tc.verdict {
			case "pass", "`pass`", "**pass**":
				if reopen := questionsKind(f, model.QuestionReopen); len(reopen) != 0 {
					t.Fatalf("pass opened a reopen question: %+v", reopen)
				}
			default:
				if len(qs) != 0 || len(f.events(evReviewPass)) != 0 || nodeOf(t, f.db, f.node.ID).Status == model.NodeFrozen {
					t.Fatal("non-pass advanced design")
				}
				design()
				reopen := questionsKind(f, model.QuestionReopen)
				if len(reopen) != 1 || reopen[0].Scope != f.node.ID || reopen[0].Answer != "" {
					t.Fatalf("missing or duplicate reopen question: %+v", reopen)
				}
				if strings.Contains(tc.verdict, "设计问题") {
					if reopen[0].Text != "约束冲突" {
						t.Fatal(reopen[0].Text)
					}
				} else if !strings.Contains(reopen[0].Text, tc.verdict) {
					t.Fatal(reopen[0].Text)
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

func TestDesignSafeDetailReviewRejected(t *testing.T) {
	for _, verdict := range []string{"rework", "blocked", "escalate"} {
		t.Run(verdict, func(t *testing.T) {
			t.Setenv("GOCACHE", t.TempDir())
			f := newFx(t, model.ModeAuto)
			f.node.Status = model.NodeDrafting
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
			reviews := reviewDeps(t, f, parent.ID)
			if len(reviews) != 1 || !hasCardEvent(t, f, reviews[0].ID, evReviewBind) {
				t.Fatalf("expected a bound detail review: %+v", reviews)
			}
			batchResult(t, f, reviews[0], "design-base", verdict+" 缺少约束")
			design()
			design()
			if c := f.mustCard(parent.ID); c.Status != model.CardDone || c.ReworkCount != 0 || f.mustCard(reviews[0].ID).Status != model.CardDone {
				t.Fatalf("changed design or did not finish review: %+v", c)
			}
			reopen := questionsKind(f, model.QuestionReopen)
			if len(reopen) != 1 || reopen[0].Scope != f.node.ID || !strings.Contains(reopen[0].Text, verdict+" 缺少约束") {
				t.Fatalf("expected one actionable reopen question: %+v", reopen)
			}
			if len(f.events(evReviewPass)) != 0 || nodeOf(t, f.db, f.node.ID).Status != model.NodeFreezable {
				t.Fatal("rejected review advanced design")
			}
			if _, err := question.New(f.db, nil).Answer(f.ctx, reopen[0].ID, "同意"); err != nil {
				t.Fatal(err)
			}
			design()
			if nodeOf(t, f.db, f.node.ID).Status != model.NodeReopened || readyKind(t, f.db, f.obj.ID, f.node.ID, model.KindReplan) == "" {
				t.Fatal("accepted reopen did not start replanning")
			}
		})
	}
}

func TestReviewManualDesignVerdict(t *testing.T) {
	for _, verdict := range []string{"pass", "rework", "blocked", "escalate"} {
		t.Run(verdict, func(t *testing.T) {
			t.Setenv("GOCACHE", t.TempDir())
			f := newFx(t, model.ModeManual)
			parent := f.card(model.Card{ID: "design", Kind: model.KindDesign, Status: model.CardDone})
			review := f.card(model.Card{ID: "manual", Kind: model.KindReview, Deps: []string{parent.ID}})
			batchResult(t, f, review, "design-base", verdict+" 手动复核意见")
			f.step()
			if c := f.mustCard(parent.ID); c.Status != model.CardDone || c.ReworkCount != 0 || f.mustCard(review.ID).Status != model.CardDone {
				t.Fatalf("changed design or did not finish review: %+v", c)
			}
			events := f.events("review_verdict")
			var v reviewVerdictData
			if len(events) != 1 || events[0].Entity != "card:"+parent.ID || json.Unmarshal(events[0].Data, &v) != nil ||
				v.ReviewCardID != review.ID || v.Verdict != verdict || !strings.Contains(v.Opinion, "手动复核意见") {
				t.Fatalf("missing design review verdict: %+v, %+v", events, v)
			}
		})
	}
}

func TestBatchReopenedDesignReview(t *testing.T) {
	f := batchFixture(t)
	design := func() {
		t.Helper()
		if err := designStep(f.ctx, depsOf(f.db), f.obj.ID); err != nil {
			t.Fatal(err)
		}
	}
	svc := question.New(f.db, nil)
	q, err := svc.Create(f.ctx, model.Question{Objective: f.obj.ID, Scope: f.node.ID, Kind: model.QuestionReopen, Text: "重新规划", Options: []string{"同意", "拒绝"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Answer(f.ctx, q.ID, "同意"); err != nil {
		t.Fatal(err)
	}
	design()
	replan := readyKind(t, f.db, f.obj.ID, f.node.ID, model.KindReplan)
	if replan == "" || nodeOf(t, f.db, f.node.ID).Status != model.NodeReopened {
		t.Fatal("reopen did not start a replan")
	}
	finishCard(t, f.db, replan, "## 可冻结\n是\n")
	design()
	reviews := reviewDeps(t, f, replan)
	if len(reviews) != 1 || nodeOf(t, f.db, f.node.ID).Status != model.NodeFreezable {
		t.Fatalf("wrong review for replan: %+v", reviews)
	}
	batchResult(t, f, reviews[0], "replan-base", "pass")
	if c := f.mustCard(replan); c.Status != model.CardDone || c.ReworkCount != 0 {
		t.Fatalf("review changed replan: %+v", c)
	}
	design()
	if nodeOf(t, f.db, f.node.ID).Status != model.NodeFrozen || len(f.events(evReviewPass)) != 1 {
		t.Fatal("replan review pass did not freeze node")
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

func TestBatchGitOutsideWriter(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		manual     bool
	}{
		{"manual", "show-ref --verify --hash", true},
		{"automatic", "merge-base --is-ancestor", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := batchFixture(t)
			repo, base := integrationRepo(t)
			f.pointRepo(repo)
			f.card(model.Card{ID: "dev", Status: model.CardMerged})
			batchMergeEvent(t, f, "dev", base, gitSHA(t, repo, "integration"))
			cx12WhileGitBlocked(t, f, tc.args, func(ctx context.Context) error {
				if tc.manual {
					_, err := ReviewBatch(ctx, f.db, f.obj.ID)
					return err
				}
				return DevStep(ctx, f.obj.ID)
			}, func(writer *store.Store) error {
				return writer.CreateCard(f.ctx, &model.Card{ID: "late", Objective: f.obj.ID, Kind: model.KindDev, Status: model.CardReady})
			})
			// A late dev card stops automatic review. An operator can still
			// request a checkpoint while development continues.
			if got := len(f.events(model.EventBatchReviewBind)); tc.manual && got != 1 || !tc.manual && got != 0 {
				t.Fatalf("did not recheck queue under writer: %d bindings", got)
			}
		})
	}
}

func TestBatchCompletionWriterUsesVerifiedHead(t *testing.T) {
	f := batchFixture(t)
	repo, base := integrationRepo(t)
	f.pointRepo(repo)
	head := gitSHA(t, repo, "integration")
	f.card(model.Card{ID: "dev", Status: model.CardMerged})
	batchMergeEvent(t, f, "dev", base, head)
	f.setNodeStatus(f.node.ID, model.NodeDrafting)
	f.step()
	reviews := cardsKind(f, model.KindReview)
	if len(reviews) != 1 {
		t.Fatalf("expected one batch review, got %d", len(reviews))
	}
	batchResult(t, f, reviews[0], head, "pass")
	f.setNodeStatus(f.node.ID, model.NodeFrozen)

	cx12WhileGitBlocked(t, f, "show-ref --verify --hash", func(ctx context.Context) error {
		return evaluateObjectiveCompletion(ctx, f.db, f.home, f.obj.ID, LoadConfig(f.home), time.Now())
	}, func(writer *store.Store) error {
		return writer.AppendEvent(f.ctx, &model.Event{Entity: "objective:" + f.obj.ID, Type: "concurrent_write"})
	})
	if f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatal("verified batch did not complete")
	}
	// The final in-transaction check must work without any Git executable.
	t.Setenv("PATH", t.TempDir())
	if err := f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
		s, err := loadSnap(tx, f.db, f.obj.ID)
		if err != nil {
			return err
		}
		st := &step{ctx: tx, db: f.db, snap: s}
		for _, oid := range []string{head, base} {
			if ok, err := st.batchCovered(oid); err != nil || ok != (oid == head) {
				t.Errorf("batchCovered(%s) = %v, %v", oid, ok, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBatchOptionalComparisonCompletion(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	f, repo, base := api2CompletionFixture(t)
	obj := f.objective()
	obj.Review = "batch"
	if err := f.db.UpdateObjective(f.ctx, &obj); err != nil {
		t.Fatal(err)
	}
	api2HoldUnlaunchedCard(f, api2StandaloneCard(f, nil))
	head := gitSHA(t, repo, "integration")
	batchMergeEvent(t, f, "finished", base, head)
	f.step()
	reviews := cardsKind(f, model.KindReview)
	if len(reviews) != 1 || f.objective().Status != model.ObjectiveActive {
		t.Fatal("optional comparison bypassed batch review")
	}
	batchResult(t, f, reviews[0], head, "pass")
	pendingComparisonApproval(t, f, head, "")
}

func TestBatchHistoryIgnoresOlderPassRetry(t *testing.T) {
	f := batchFixture(t)
	repo, a := integrationRepo(t)
	f.pointRepo(repo)
	f.setNodeStatus(f.node.ID, model.NodeDrafting)
	pass := func(id, base, head string) model.Card {
		t.Helper()
		f.card(model.Card{ID: id, Status: model.CardMerged})
		batchMergeEvent(t, f, id, base, head)
		reviewID, err := ReviewBatch(f.ctx, f.db, f.obj.ID)
		if err != nil || reviewID == "" {
			t.Fatalf("review %s..%s: %q %v", base, head, reviewID, err)
		}
		review := f.mustCard(reviewID)
		batchResult(t, f, review, head, "pass")
		return review
	}
	b := gitSHA(t, repo, "integration")
	first := pass("dev1", a, b)
	gitRun(t, repo, "checkout", "integration")
	gitRun(t, repo, "commit", "--allow-empty", "-m", "next")
	c := gitSHA(t, repo, "integration")
	pass("dev2", b, c)
	batchResult(t, f, f.mustCard(first.ID), b, "pass")
	if got := len(f.events(model.EventBatchReviewVerdict)); got != 3 {
		t.Fatalf("expected two passes and a retry verdict, got %d", got)
	}

	s, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := &step{ctx: f.ctx, db: f.db, snap: s}
	h, err := st.batchHistory()
	if err != nil || h.base != c || h.passed != c || len(h.members) != 0 {
		t.Fatalf("want checkpoint %s, got base=%s passed=%s members=%v err=%v", c, h.base, h.passed, h.members, err)
	}
	if ok, err := st.batchCovered(c); err != nil || !ok {
		t.Fatalf("batchCovered(%s) = %v, %v", c, ok, err)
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
	if !strings.HasPrefix(first.Body, "复核模式：review，档位 T1") || !strings.Contains(first.Body, base+".."+head) {
		t.Fatalf("missing review mode or range: %s", first.Body)
	}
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
	if id, err := ReviewBatch(f.ctx, f.db, f.obj.ID); id != "" || err == nil || !strings.Contains(err.Error(), "祖先") || len(questionsKind(f, model.QuestionCustom)) != 2 {
		t.Fatalf("manual trigger after rewrite: %q %v", id, err)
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
