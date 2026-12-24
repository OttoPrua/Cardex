package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func writeRetryBackoff(t *testing.T, db *store.Store, seconds int) {
	t.Helper()
	body := fmt.Sprintf("{\"loop\":{\"retry_backoff_seconds\":%d}}\n", seconds)
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func queueBareCard(t *testing.T, db *store.Store, q *Service, obj, id string) {
	t.Helper()
	card := model.Card{
		ID: id, Objective: obj, Kind: model.KindDev, Title: id,
		Tier: model.TierT2, Status: model.CardReady,
	}
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(context.Background(), id); err != nil {
		t.Fatal(err)
	}
}

func setDeps(t *testing.T, db *store.Store, id string, deps []string) {
	t.Helper()
	card, err := db.GetCard(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	card.Deps = deps
	if err := db.UpdateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
}

func isolateEvents(t *testing.T, db *store.Store, cardID string) []mergeIsolatePayload {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	var out []mergeIsolatePayload
	for _, event := range events {
		if event.Type != eventMergeIsolate {
			continue
		}
		var payload mergeIsolatePayload
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, payload)
	}
	return out
}

func cardQuestions(t *testing.T, db *store.Store, objective, cardID string) []model.Question {
	t.Helper()
	all, err := db.ListQuestions(context.Background(), objective)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Question
	for _, question := range all {
		if question.Scope == cardID {
			out = append(out, question)
		}
	}
	return out
}

func TestPersistentMergeErrorMergesIndependentCard(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	writeRetryBackoff(t, db, 0)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	q := New(db)
	queueBareCard(t, db, q, obj, "a-blocked")
	free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
	if err := q.Enqueue(ctx, free.ID); err != nil {
		t.Fatal(err)
	}

	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	blocked, err := db.GetCard(ctx, "a-blocked")
	if err != nil || blocked.Status != model.CardMergeQueued {
		t.Fatalf("blocked card after first failure = %+v %v", blocked, err)
	}
	gotFree, err := db.GetCard(ctx, free.ID)
	if err != nil || gotFree.Status != model.CardMerged {
		t.Fatalf("independent card = %+v %v, want merged", gotFree, err)
	}
	if body, err := gitCmd(repo, "show", "main:free.txt"); err != nil || body != "free" {
		t.Fatalf("free.txt = %q %v", body, err)
	}
	first := isolateEvents(t, db, "a-blocked")
	if len(first) != 1 || first[0].Count != 1 || len(cardQuestions(t, db, obj, "a-blocked")) != 0 {
		t.Fatalf("first isolate = %+v questions %d", first, len(cardQuestions(t, db, obj, "a-blocked")))
	}

	if err := q.Step(ctx, obj); err == nil {
		t.Fatal("step 2 returned nil, want the same merge error")
	}
	second := isolateEvents(t, db, "a-blocked")
	if len(second) != 2 || second[1].Count != 2 || second[1].Fingerprint != second[0].Fingerprint {
		t.Fatalf("second isolate = %+v", second)
	}
	if blocked, err = db.GetCard(ctx, "a-blocked"); err != nil || blocked.Status != model.CardMergeQueued {
		t.Fatalf("blocked card after second failure = %+v %v", blocked, err)
	}

	err = q.Step(ctx, obj)
	if err == nil || !strings.Contains(err.Error(), "resolve card branch") {
		t.Fatalf("step 3 error = %v", err)
	}
	blocked, err = db.GetCard(ctx, "a-blocked")
	if err != nil || blocked.Status != model.CardNeedsInput || blocked.WaitReason != persistentMergeWaitReason || blocked.WaitQuestionID == "" {
		t.Fatalf("blocked card = %+v %v", blocked, err)
	}
	questions := cardQuestions(t, db, obj, "a-blocked")
	if len(questions) != 1 || questions[0].ID != blocked.WaitQuestionID || questions[0].Answer != "" || !strings.Contains(questions[0].Text, "persistent merge error on card a-blocked") {
		t.Fatalf("questions = %+v", questions)
	}

	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("step after needs_input: %v", err)
	}
	if again := cardQuestions(t, db, obj, "a-blocked"); len(again) != 1 {
		t.Fatalf("question spam after idle step: %+v", again)
	}

	blocked.Status = model.CardMergeQueued
	blocked.WaitReason = ""
	blocked.WaitQuestionID = ""
	if err := db.UpdateCard(ctx, &blocked); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err == nil {
		t.Fatal("requeued step returned nil")
	}
	blocked, err = db.GetCard(ctx, "a-blocked")
	if err != nil || blocked.Status != model.CardNeedsInput || blocked.WaitQuestionID != questions[0].ID {
		t.Fatalf("requeued card = %+v %v", blocked, err)
	}
	if again := cardQuestions(t, db, obj, "a-blocked"); len(again) != 1 {
		t.Fatalf("question spam after requeue: %+v", again)
	}
}

func TestPersistentMergeBackoffSkipsDependents(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	writeRetryBackoff(t, db, 3600)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	q := New(db)
	queueBareCard(t, db, q, obj, "a-blocked")
	dep := commitCard(t, db, repo, obj, "main", "b-dep", "dep.txt", "dep\n")
	setDeps(t, db, dep.ID, []string{"a-blocked"})
	free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
	if err := q.Enqueue(ctx, dep.ID); err != nil || q.Enqueue(ctx, free.ID) != nil {
		t.Fatal("enqueue")
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	events := isolateEvents(t, db, "a-blocked")
	if len(events) != 1 || events[0].Count != 1 {
		t.Fatalf("isolate events = %+v", events)
	}
	until, err := time.Parse(time.RFC3339Nano, events[0].Until)
	if err != nil || !until.After(time.Now().UTC().Add(30*time.Minute)) {
		t.Fatalf("backoff until %q (%v)", events[0].Until, err)
	}
	gotFree, err := db.GetCard(ctx, free.ID)
	if err != nil || gotFree.Status != model.CardMerged {
		t.Fatalf("independent card = %+v %v", gotFree, err)
	}
	gotDep, err := db.GetCard(ctx, dep.ID)
	if err != nil || gotDep.Status != model.CardMergeQueued {
		t.Fatalf("dependent card = %+v %v", gotDep, err)
	}

	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("step during backoff: %v", err)
	}
	if again := isolateEvents(t, db, "a-blocked"); len(again) != 1 {
		t.Fatalf("backoff retried: %+v", again)
	}
	gotDep, err = db.GetCard(ctx, dep.ID)
	if err != nil || gotDep.Status != model.CardMergeQueued {
		t.Fatalf("dependent card merged during backoff: %+v %v", gotDep, err)
	}
	if _, err := gitCmd(repo, "show", "main:dep.txt"); err == nil {
		t.Fatal("dependent file is on the integration branch")
	}
	head, err := gitRev(repo, "main")
	if err != nil || head == before {
		t.Fatalf("independent merge did not move main (%s -> %s, %v)", before, head, err)
	}
	blocked, err := db.GetCard(ctx, "a-blocked")
	if err != nil || blocked.Status != model.CardMergeQueued || len(cardQuestions(t, db, obj, "a-blocked")) != 0 {
		t.Fatalf("blocked card = %+v %v", blocked, err)
	}
}

func TestCanceledMergedAsksOnceWithoutRevert(t *testing.T) {
	ctx := context.Background()
	t.Run("finalize", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-cancel", "a.txt", "shipped\n")
		old, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		q.afterUpdateRef = func(cardID, opID string) error {
			cur, err := db.GetCard(ctx, cardID)
			if err != nil {
				return err
			}
			cur.Status = model.CardCanceled
			return db.UpdateCard(ctx, &cur)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		moved, err := gitRev(repo, "main")
		if err != nil || moved == old {
			t.Fatalf("integration ref = %s, old %s (%v)", moved, old, err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v", got, err)
		}
		if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
			t.Fatalf("merge_success events = %d", n)
		}
		questions := cardQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, "canceled card "+card.ID+" is on integration branch") || !strings.Contains(questions[0].Text, "not reverted") || !strings.Contains(questions[0].Text, moved) {
			t.Fatalf("questions = %+v", questions)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if again, err := gitRev(repo, "main"); err != nil || again != moved {
			t.Fatalf("ref changed after alert %s -> %s (%v)", moved, again, err)
		}
		if again := cardQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})

	t.Run("reconcile", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-crash", "a.txt", "shipped\n")
		old, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		q.afterUpdateRef = func(cardID, opID string) error {
			cur, err := db.GetCard(ctx, cardID)
			if err != nil {
				return err
			}
			cur.Status = model.CardCanceled
			if err := db.UpdateCard(ctx, &cur); err != nil {
				return err
			}
			return errors.New("crash after cancel")
		}
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("expected crash")
		}
		moved, err := gitRev(repo, "main")
		if err != nil || moved == old {
			t.Fatalf("integration ref = %s, old %s (%v)", moved, old, err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v", got, err)
		}
		if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
			t.Fatalf("merge_success events = %d", n)
		}
		questions := cardQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, moved) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v", questions)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		if again, err := gitRev(repo, "main"); err != nil || again != moved {
			t.Fatalf("reconcile reverted %s -> %s (%v)", moved, again, err)
		}
		if again := cardQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})
}

func TestUnknownReviewedHeadFallsBackWithoutLosingStaleRejection(t *testing.T) {
	t.Run("unknown coordinate falls back", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-unknown", "f.txt", "v1\n")
		base, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		head1, err := gitRev(repo, CardBranch(obj, card.ID))
		if err != nil {
			t.Fatal(err)
		}
		rev := model.Card{
			ID: "rv-unknown", Objective: obj, Kind: model.KindReview, Title: "review",
			Tier: model.TierT2, Status: model.CardDone, Deps: []string{card.ID},
		}
		if err := db.CreateCard(ctx, &rev); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-unknown", Card: rev.ID, Index: 1,
			StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		appendVerdictEvent(t, db, card.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"`+attempt.ID+`","verdict":"pass","reviewed_head":"`+head1+`","verdict_coordinate":{"status":"unknown","base":"`+base+`","head":"`+head1+`"}}`)
		head2 := commitInWorktree(t, card.Worktree, "f.txt", "v2\n", "v2")
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("card = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:f.txt"); err != nil || body != "v2" {
			t.Fatalf("f.txt = %q %v, want v2 from %s", body, err, head2)
		}
	})

	t.Run("bound head still rejects a moved branch", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-stale", "f.txt", "v1\n")
		base, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		head1, err := gitRev(repo, CardBranch(obj, card.ID))
		if err != nil {
			t.Fatal(err)
		}
		rev := model.Card{
			ID: "rv-stale", Objective: obj, Kind: model.KindReview, Title: "review",
			Tier: model.TierT2, Status: model.CardDone, Deps: []string{card.ID},
		}
		if err := db.CreateCard(ctx, &rev); err != nil {
			t.Fatal(err)
		}
		appendVerdictEvent(t, db, card.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"missing-attempt","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+base+`","head":"`+head1+`"}}`)
		commitInWorktree(t, card.Worktree, "f.txt", "v2\n", "v2")
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if gotMain, err := gitRev(repo, "main"); err != nil || gotMain != base {
			t.Fatalf("main = %s, want %s (%v)", gotMain, base, err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardReviewing {
			t.Fatalf("card = %+v %v, want reviewing", got, err)
		}
		events, err := db.ListEvents(ctx, "card:"+card.ID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, event := range events {
			if event.Type == "review_stale_at_merge" {
				found = true
			}
		}
		if !found {
			t.Fatal("missing review_stale_at_merge")
		}
	})

	t.Run("legacy unbound evidence ignores attempt checkout", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-legacy-edge", "f.txt", "v1\n")
		head1, err := gitRev(repo, CardBranch(obj, card.ID))
		if err != nil {
			t.Fatal(err)
		}
		rev := model.Card{
			ID: "rv-legacy-edge", Objective: obj, Kind: model.KindReview, Title: "review",
			Tier: model.TierT2, Status: model.CardDone, Deps: []string{card.ID},
		}
		if err := db.CreateCard(ctx, &rev); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-legacy-edge", Card: rev.ID, Index: 1, BaseCommit: head1,
			StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		appendVerdictEvent(t, db, card.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"`+attempt.ID+`","verdict":"pass"}`)
		commitInWorktree(t, card.Worktree, "f.txt", "v2\n", "v2")
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("card = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:f.txt"); err != nil || body != "v2" {
			t.Fatalf("f.txt = %q %v", body, err)
		}
	})
}
