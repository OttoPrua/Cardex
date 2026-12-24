package merge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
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
	events, err := db.EntityEventSequence(context.Background(), "card:"+cardID)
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
		if question.ScopeKind == "card" && question.Scope == cardID {
			out = append(out, question)
		}
	}
	return out
}

func canceledAlertQuestions(t *testing.T, db *store.Store, objective, cardID string) []model.Question {
	t.Helper()
	all, err := db.ListQuestions(context.Background(), objective)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Question
	for _, question := range all {
		if question.ScopeKind == "objective" && question.Scope == objective &&
			strings.Contains(question.Text, "canceled card "+cardID+" ") {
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
	if err != nil || blocked.Status != model.CardNeedsInput || blocked.WaitReason != persistentMergeWaitReason || blocked.WaitQuestionID != "" {
		t.Fatalf("blocked card = %+v %v", blocked, err)
	}
	questions := cardQuestions(t, db, obj, "a-blocked")
	if len(questions) != 1 || questions[0].Answer != "" || len(questions[0].Options) != 2 || questions[0].Options[0] != "approve" || questions[0].Options[1] != "reject" || !strings.Contains(questions[0].Text, "persistent merge error on card a-blocked") {
		t.Fatalf("questions = %+v", questions)
	}
	third := isolateEvents(t, db, "a-blocked")
	if len(third) != 3 || third[2].QuestionID != questions[0].ID {
		t.Fatalf("third isolate = %+v", third)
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
	if err != nil || blocked.Status != model.CardNeedsInput || blocked.WaitReason != persistentMergeWaitReason || blocked.WaitQuestionID != "" {
		t.Fatalf("requeued card = %+v %v", blocked, err)
	}
	if again := cardQuestions(t, db, obj, "a-blocked"); len(again) != 1 || again[0].ID != questions[0].ID {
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
		questions := canceledAlertQuestions(t, db, obj, card.ID)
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
		if again := canceledAlertQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})

	t.Run("finalize after branch moved away from proposed", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-moved", "a.txt", "shipped\n")
		old, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		other, err := gitOut(ctx, repo, "commit-tree", old+"^{tree}", "-p", old, "-m", "external commit")
		if err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		q.afterUpdateRef = func(cardID, opID string) error {
			if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", other); err != nil {
				return err
			}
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
		if questions := canceledAlertQuestions(t, db, obj, card.ID); len(questions) != 0 {
			t.Fatalf("unexpected alert for commit absent from main: %+v", questions)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != other {
			t.Fatalf("finalize changed ref %s -> %s (%v)", other, head, err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents = %+v %v, want 0 after confirming absence", open, err)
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
		questions := canceledAlertQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, moved) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v", questions)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		if again, err := gitRev(repo, "main"); err != nil || again != moved {
			t.Fatalf("reconcile reverted %s -> %s (%v)", moved, again, err)
		}
		if again := canceledAlertQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})

	t.Run("reconcile after branch advanced past proposed", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-advanced", "a.txt", "shipped\n")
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
		proposed, err := gitRev(repo, "main")
		if err != nil || proposed == old {
			t.Fatalf("integration ref = %s, old %s (%v)", proposed, old, err)
		}
		// Advance integration branch with a later commit on top of proposed.
		wt := filepath.Join(t.TempDir(), "later")
		if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", wt, proposed); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = gitOut(context.Background(), repo, "worktree", "remove", "--force", wt) })
		later := commitInWorktree(t, wt, "later.txt", "later\n", "later commit")
		if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", later, proposed); err != nil {
			t.Fatal(err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v", got, err)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != later {
			t.Fatalf("reconcile changed ref %s -> %s (%v)", later, head, err)
		}
		questions := canceledAlertQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, proposed) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v, want alert for %s", questions, proposed)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatal(err)
		}
		if again := canceledAlertQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})

	t.Run("zero-commit cancel during checks does not alert", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		head, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		card := model.Card{
			ID: "c-noop", Objective: obj, Kind: model.KindDev, Title: "noop",
			Tier: model.TierT2, Status: model.CardReady,
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if _, err := gitOut(ctx, repo, "branch", CardBranch(obj, card.ID), head); err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		q.afterMergeChecks = func(cardID string) {
			cur, err := db.GetCard(ctx, cardID)
			if err != nil {
				t.Errorf("get card: %v", err)
				return
			}
			cur.Status = model.CardCanceled
			if err := db.UpdateCard(ctx, &cur); err != nil {
				t.Errorf("cancel card: %v", err)
			}
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v", got, err)
		}
		if after, err := gitRev(repo, "main"); err != nil || after != head {
			t.Fatalf("main moved %s -> %s (%v)", head, after, err)
		}
		if all, err := db.ListQuestions(ctx, obj); err != nil || len(all) != 0 {
			t.Fatalf("unexpected alert on zero-commit cancel: %+v %v", all, err)
		}
		if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
			t.Fatalf("merge_success events = %d", n)
		}
	})

	t.Run("finalize leaves intent for reconcile after repo temporarily unreadable", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-unreadable", "a.txt", "shipped\n")
		old, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		offline := repo + ".offline"
		t.Cleanup(func() {
			if _, err := os.Stat(repo); os.IsNotExist(err) {
				_ = os.Rename(offline, repo)
			}
		})
		var moved string
		q.afterUpdateRef = func(cardID, opID string) error {
			var err error
			moved, err = gitRev(repo, "main")
			if err != nil {
				return err
			}
			cur, err := db.GetCard(ctx, cardID)
			if err != nil {
				return err
			}
			cur.Status = model.CardCanceled
			if err := db.UpdateCard(ctx, &cur); err != nil {
				return err
			}
			return os.Rename(repo, offline)
		}
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "verify canceled merge") {
			t.Fatalf("finalize error = %v, want verification error", err)
		}
		if moved == "" || moved == old {
			t.Fatalf("integration ref = %s, old %s", moved, old)
		}
		if err := q.ReconcilePending(ctx); err == nil {
			t.Fatal("expected reconcile error while repo unreadable")
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 1 {
			t.Fatalf("open intents while repo unreadable = %+v %v, want 1", open, err)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert while repo unreadable: %+v", qs)
		}

		// Restore repository readability and reconcile again.
		if err := os.Rename(offline, repo); err != nil {
			t.Fatal(err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("reconcile after repo restored: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents after recovery = %+v %v, want 0", open, err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v", got, err)
		}
		if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
			t.Fatalf("merge_success events = %d", n)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != moved {
			t.Fatalf("integration ref changed %s -> %s (%v)", moved, head, err)
		}
		questions := canceledAlertQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, moved) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v", questions)
		}

		// Subsequent reconcile must remain idempotent and keep the ref untouched.
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("second reconcile after recovery: %v", err)
		}
		if again := canceledAlertQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != moved {
			t.Fatalf("integration ref changed on repeat %s -> %s (%v)", moved, head, err)
		}
	})

	t.Run("reconcile retries after ancestor check temporarily fails", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-ancestor-retry", "a.txt", "shipped\n")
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
		proposed, err := gitRev(repo, "main")
		if err != nil || proposed == old {
			t.Fatalf("integration ref = %s, old %s (%v)", proposed, old, err)
		}

		// Advance main past proposed so reconcile must run merge-base --is-ancestor.
		wt := filepath.Join(t.TempDir(), "later")
		if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", wt, proposed); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = gitOut(context.Background(), repo, "worktree", "remove", "--force", wt) })
		later := commitInWorktree(t, wt, "later.txt", "later\n", "later commit")
		if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", later, proposed); err != nil {
			t.Fatal(err)
		}

		// Hide the proposed loose commit object so rev-parse refs/heads/main succeeds
		// while git merge-base --is-ancestor fails with exit 128.
		objPath := filepath.Join(repo, ".git", "objects", proposed[:2], proposed[2:])
		objOffline := objPath + ".offline"
		if _, err := os.Stat(objPath); err != nil {
			t.Fatalf("expected loose commit object %s: %v", objPath, err)
		}
		if err := os.Rename(objPath, objOffline); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := os.Stat(objPath); os.IsNotExist(err) {
				_ = os.Rename(objOffline, objPath)
			}
		})

		if err := q.ReconcilePending(ctx); err == nil {
			t.Fatal("expected reconcile error while ancestor check fails")
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 1 {
			t.Fatalf("open intents while ancestor check unavailable = %+v %v, want 1", open, err)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert while ancestor check unavailable: %+v", qs)
		}

		// Restore object readability and reconcile again.
		if err := os.Rename(objOffline, objPath); err != nil {
			t.Fatal(err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("reconcile after object restored: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents after recovery = %+v %v, want 0", open, err)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != later {
			t.Fatalf("integration ref changed %s -> %s (%v)", later, head, err)
		}
		questions := canceledAlertQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, proposed) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v, want alert for %s", questions, proposed)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("repeat reconcile: %v", err)
		}
		if again := canceledAlertQuestions(t, db, obj, card.ID); len(again) != 1 {
			t.Fatalf("question spam = %+v", again)
		}
	})

	t.Run("reconcile closes canceled intent confirmed not landed on advanced branch", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-not-landed", "a.txt", "shipped\n")
		old, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}
		var extSHA string
		q.beforeUpdateRef = func(cardID, opID string) error {
			wt := filepath.Join(t.TempDir(), "ext")
			if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", wt, old); err != nil {
				return err
			}
			defer func() { _, _ = gitOut(ctx, repo, "worktree", "remove", "--force", wt) }()
			extSHA = commitInWorktree(t, wt, "ext.txt", "ext\n", "external commit")
			if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", extSHA, old); err != nil {
				return err
			}
			cur, err := db.GetCard(ctx, cardID)
			if err != nil {
				return err
			}
			cur.Status = model.CardCanceled
			if err := db.UpdateCard(ctx, &cur); err != nil {
				return err
			}
			return errors.New("crash before update-ref")
		}
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("expected crash")
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("reconcile confirmed non-landed: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents after confirmed non-landed = %+v %v, want 0", open, err)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert for non-landed canceled card: %+v", qs)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != extSHA {
			t.Fatalf("integration ref changed %s -> %s (%v)", extSHA, head, err)
		}
	})

	t.Run("reconcile closes canceled intent without alert when integration ref deleted", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "integration")
		card := commitCard(t, db, repo, obj, "integration", "c-deleted-ref", "a.txt", "shipped\n")
		old, err := gitRev(repo, "integration")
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
		moved, err := gitRev(repo, "integration")
		if err != nil || moved == old {
			t.Fatalf("integration ref = %s, old %s (%v)", moved, old, err)
		}

		// Delete the integration branch while keeping the repository readable.
		if _, err := gitOut(ctx, repo, "branch", "-D", "integration"); err != nil {
			t.Fatal(err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("reconcile with deleted integration ref: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents after deleted integration ref = %+v %v, want 0", open, err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardCanceled {
			t.Fatalf("card = %+v %v, want canceled", got, err)
		}
		if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
			t.Fatalf("merge_success events = %d", n)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert for deleted integration ref: %+v", qs)
		}

		// Subsequent reconcile must stay clean and quiet.
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("repeat reconcile with deleted integration ref: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents on repeat = %+v %v, want 0", open, err)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert on repeat: %+v", qs)
		}
	})

	t.Run("reconcile retries when existing integration ref target is temporarily unreadable", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		card := commitCard(t, db, repo, obj, "main", "c-bad-ref-obj", "a.txt", "shipped\n")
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
		proposed, err := gitRev(repo, "main")
		if err != nil || proposed == old {
			t.Fatalf("integration ref = %s, old %s (%v)", proposed, old, err)
		}

		// Hide the target commit object so refs/heads/main still exists while
		// rev-parse refs/heads/main^{commit} fails; reconcile must retry.
		objPath := filepath.Join(repo, ".git", "objects", proposed[:2], proposed[2:])
		objOffline := objPath + ".offline"
		if _, err := os.Stat(objPath); err != nil {
			t.Fatalf("expected loose commit object %s: %v", objPath, err)
		}
		if err := os.Rename(objPath, objOffline); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := os.Stat(objPath); os.IsNotExist(err) {
				_ = os.Rename(objOffline, objPath)
			}
		})

		if err := q.ReconcilePending(ctx); err == nil {
			t.Fatal("expected reconcile error while ref target object unreadable")
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 1 {
			t.Fatalf("open intents while ref target unreadable = %+v %v, want 1", open, err)
		}
		if qs := canceledAlertQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected alert while ref target unreadable: %+v", qs)
		}

		// Restore object readability; reconcile should close and alert once.
		if err := os.Rename(objOffline, objPath); err != nil {
			t.Fatal(err)
		}
		if err := q.ReconcilePending(ctx); err != nil {
			t.Fatalf("reconcile after object restored: %v", err)
		}
		if open, err := q.openMergeIntents(ctx, card.ID); err != nil || len(open) != 0 {
			t.Fatalf("open intents after recovery = %+v %v, want 0", open, err)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != proposed {
			t.Fatalf("integration ref changed %s -> %s (%v)", proposed, head, err)
		}
		questions := canceledAlertQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || !strings.Contains(questions[0].Text, proposed) || !strings.Contains(questions[0].Text, "not reverted") {
			t.Fatalf("questions = %+v, want alert for %s", questions, proposed)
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

func TestDependencyOrderingRespectsBlockedParent(t *testing.T) {
	ctx := context.Background()

	t.Run("earlier child id blocked during backoff and after needs_input", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 3600)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		// Child ID "0-child" sorts before parent ID "z-parent".
		child := commitCard(t, db, repo, obj, "main", "0-child", "child.txt", "child\n")
		setDeps(t, db, child.ID, []string{"z-parent"})
		if err := q.Enqueue(ctx, child.ID); err != nil {
			t.Fatal(err)
		}
		queueBareCard(t, db, q, obj, "z-parent")
		free := commitCard(t, db, repo, obj, "main", "m-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, free.ID); err != nil {
			t.Fatal(err)
		}

		// Step 1: 0-child is skipped (blocked by z-parent), m-free merges.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("free = %+v %v", got, err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child merged ahead of parent: %+v %v", got, err)
		}

		// Step 2: z-parent hits persistent error #1 and enters backoff; 0-child stays queued.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 2: want persistent error from z-parent")
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child merged after parent error: %+v %v", got, err)
		}

		// Step 3: z-parent is backed off; 0-child must STILL not merge.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 3 during backoff: %v", err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child merged during parent backoff: %+v %v", got, err)
		}
		if _, err := gitCmd(repo, "show", "main:child.txt"); err == nil {
			t.Fatal("child.txt landed on main while parent backed off")
		}
	})

	t.Run("earlier child id waits for healthy queued parent", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		child := commitCard(t, db, repo, obj, "main", "0-child", "child.txt", "child\n")
		setDeps(t, db, child.ID, []string{"z-parent"})
		parent := commitCard(t, db, repo, obj, "main", "z-parent", "parent.txt", "parent\n")
		if err := q.Enqueue(ctx, child.ID); err != nil || q.Enqueue(ctx, parent.ID) != nil {
			t.Fatal("enqueue")
		}

		// Step 1 must merge z-parent first, not 0-child.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, parent.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("parent = %+v %v, want merged", got, err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child = %+v %v, want merge_queued", got, err)
		}

		// Step 2 merges 0-child after z-parent is merged.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2: %v", err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("child = %+v %v, want merged", got, err)
		}
	})

	t.Run("parent in needs_input still blocks earlier child on subsequent step", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		child := commitCard(t, db, repo, obj, "main", "0-child", "child.txt", "child\n")
		setDeps(t, db, child.ID, []string{"z-parent"})
		if err := q.Enqueue(ctx, child.ID); err != nil {
			t.Fatal(err)
		}
		queueBareCard(t, db, q, obj, "z-parent")

		for attempt := 1; attempt <= 3; attempt++ {
			if err := q.Step(ctx, obj); err == nil {
				t.Fatalf("step %d returned nil", attempt)
			}
		}
		parent, err := db.GetCard(ctx, "z-parent")
		if err != nil || parent.Status != model.CardNeedsInput || parent.WaitReason != persistentMergeWaitReason {
			t.Fatalf("parent = %+v %v", parent, err)
		}

		// Next tick after parent left merge_queued for needs_input:
		// 0-child must remain blocked while independent card merges cleanly.
		free := commitCard(t, db, repo, obj, "main", "m-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, free.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step after parent needs_input: %v", err)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("free = %+v %v", got, err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child merged after parent moved to needs_input: %+v %v", got, err)
		}
		// Another idle step with only 0-child queued must still not merge it.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("idle step: %v", err)
		}
		if got, err := db.GetCard(ctx, child.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("child merged on idle step: %+v %v", got, err)
		}
		if _, err := gitCmd(repo, "show", "main:child.txt"); err == nil {
			t.Fatal("child.txt landed on main while parent needs_input")
		}
	})

	t.Run("transitive dependency blocked", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		queueBareCard(t, db, q, obj, "z-root")
		mid := model.Card{
			ID: "m-mid", Objective: obj, Kind: model.KindDev, Title: "mid",
			Tier: model.TierT2, Status: model.CardDone, Deps: []string{"z-root"},
		}
		if err := db.CreateCard(ctx, &mid); err != nil {
			t.Fatal(err)
		}
		leaf := commitCard(t, db, repo, obj, "main", "0-leaf", "leaf.txt", "leaf\n")
		setDeps(t, db, leaf.ID, []string{"m-mid"})
		if err := q.Enqueue(ctx, leaf.ID); err != nil {
			t.Fatal(err)
		}

		for attempt := 1; attempt <= 3; attempt++ {
			if err := q.Step(ctx, obj); err == nil {
				t.Fatalf("step %d returned nil", attempt)
			}
			if got, err := db.GetCard(ctx, leaf.ID); err != nil || got.Status != model.CardMergeQueued {
				t.Fatalf("leaf merged on attempt %d: %+v %v", attempt, got, err)
			}
		}
		// Next step after z-root entered needs_input.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step after root needs_input: %v", err)
		}
		if got, err := db.GetCard(ctx, leaf.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("leaf merged transitively after root needs_input: %+v %v", got, err)
		}
		if _, err := gitCmd(repo, "show", "main:leaf.txt"); err == nil {
			t.Fatal("leaf.txt landed on main")
		}
	})

	t.Run("legacy card merges past canceled dependency with failed upstream", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		failed := model.Card{
			ID: "z-failed", Objective: obj, Kind: model.KindDev, Title: "failed",
			Tier: model.TierT2, Status: model.CardFailed,
		}
		canceled := model.Card{
			ID: "m-canceled", Objective: obj, Kind: model.KindDev, Title: "canceled",
			Tier: model.TierT2, Status: model.CardCanceled, Deps: []string{failed.ID},
		}
		if err := db.CreateCard(ctx, &failed); err != nil || db.CreateCard(ctx, &canceled) != nil {
			t.Fatal("seed upstream")
		}
		downstream := commitCard(t, db, repo, obj, "main", "0-down", "down.txt", "down\n")
		setDeps(t, db, downstream.ID, []string{canceled.ID})
		if err := q.Enqueue(ctx, downstream.ID); err != nil {
			t.Fatal(err)
		}

		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step: %v", err)
		}
		got, err := db.GetCard(ctx, downstream.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("downstream = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:down.txt"); err != nil || body != "down" {
			t.Fatalf("down.txt = %q %v", body, err)
		}
	})

	t.Run("strict card stays blocked behind canceled dependency with failed upstream", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		failed := model.Card{
			ID: "z-failed", Objective: obj, Kind: model.KindDev, Title: "failed",
			Tier: model.TierT2, Status: model.CardFailed,
		}
		canceled := model.Card{
			ID: "m-canceled", Objective: obj, Kind: model.KindDev, Title: "canceled",
			Tier: model.TierT2, Status: model.CardCanceled, Deps: []string{failed.ID},
		}
		if err := db.CreateCard(ctx, &failed); err != nil || db.CreateCard(ctx, &canceled) != nil {
			t.Fatal("seed upstream")
		}
		downstream := commitCard(t, db, repo, obj, "main", "0-strict", "strict.txt", "strict\n")
		cur, err := db.GetCard(ctx, downstream.ID)
		if err != nil {
			t.Fatal(err)
		}
		cur.StrictDeps = true
		cur.Deps = []string{canceled.ID}
		if err := db.UpdateCard(ctx, &cur); err != nil {
			t.Fatal(err)
		}
		if err := q.Enqueue(ctx, downstream.ID); err != nil {
			t.Fatal(err)
		}

		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step: %v", err)
		}
		got, err := db.GetCard(ctx, downstream.ID)
		if err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("strict downstream = %+v %v, want merge_queued", got, err)
		}
		if _, err := gitCmd(repo, "show", "main:strict.txt"); err == nil {
			t.Fatal("strict.txt landed on main")
		}
	})

	for _, tc := range []struct {
		name   string
		kind   model.CardKind
		prefix string
	}{
		{name: "repair chain root blocked", kind: model.KindRepair, prefix: "rp-"},
		{name: "rebase chain root blocked", kind: model.KindRebase, prefix: "rb-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, repo := openFixture(t)
			writeRetryBackoff(t, db, 0)
			proj := seedProject(t, db, repo, "p", "true")
			obj := seedObjective(t, db, repo, proj, "o", "main")
			q := New(db)

			followID := tc.prefix + "z-root"
			root := model.Card{
				ID: "z-root", Objective: obj, Kind: model.KindDev, Title: "root",
				Tier: model.TierT2, Status: model.CardWaiting,
				WaitReason: string(tc.kind) + " " + followID,
			}
			follow := model.Card{
				ID: followID, Objective: obj, Kind: tc.kind, Title: "follow",
				Tier: model.TierT2, Status: model.CardMergeQueued,
				Deps: []string{"z-root"},
			}
			if err := db.CreateCard(ctx, &root); err != nil || db.CreateCard(ctx, &follow) != nil {
				t.Fatal("seed chain")
			}
			downstream := commitCard(t, db, repo, obj, "main", "0-down", "down.txt", "down\n")
			setDeps(t, db, downstream.ID, []string{"z-root"})
			if err := q.Enqueue(ctx, downstream.ID); err != nil {
				t.Fatal(err)
			}

			// Drive follow card to needs_input via 3 missing-branch errors.
			for attempt := 1; attempt <= 3; attempt++ {
				if err := q.Step(ctx, obj); err == nil {
					t.Fatalf("step %d returned nil", attempt)
				}
				if got, err := db.GetCard(ctx, downstream.ID); err != nil || got.Status != model.CardMergeQueued {
					t.Fatalf("downstream merged on attempt %d: %+v %v", attempt, got, err)
				}
			}
			gotFollow, err := db.GetCard(ctx, followID)
			if err != nil || gotFollow.Status != model.CardNeedsInput || gotFollow.WaitReason != persistentMergeWaitReason {
				t.Fatalf("follow = %+v %v", gotFollow, err)
			}
			// Next step after follow entered needs_input: downstream must remain held.
			if err := q.Step(ctx, obj); err != nil {
				t.Fatalf("step after follow needs_input: %v", err)
			}
			if got, err := db.GetCard(ctx, downstream.ID); err != nil || got.Status != model.CardMergeQueued {
				t.Fatalf("downstream merged after chain root isolated: %+v %v", got, err)
			}
			if _, err := gitCmd(repo, "show", "main:down.txt"); err == nil {
				t.Fatal("down.txt landed on main")
			}
		})
	}
}

func TestMergeQueueBlocksUnsatisfiedExecutionDependencies(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		status     model.CardStatus
		kind       model.CardKind
		waitReason string
		strict     bool
	}{
		{name: "strict canceled", status: model.CardCanceled, strict: true},
		{name: "ready", status: model.CardReady},
		{name: "running", status: model.CardRunning},
		{name: "harvesting", status: model.CardHarvesting},
		{name: "waiting on backoff", status: model.CardWaiting, waitReason: "backoff:retry"},
		{name: "missing"},
		{name: "strict completed review", status: model.CardDone, kind: model.KindReview, strict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, repo := openFixture(t)
			proj := seedProject(t, db, repo, "p", "true")
			obj := seedObjective(t, db, repo, proj, "o", "main")
			q := New(db)
			parent := model.Card{
				ID: "m-parent", Objective: obj, Kind: model.KindDev, Title: "parent",
				Tier: model.TierT2, Status: tc.status, WaitReason: tc.waitReason,
			}
			if tc.kind != "" {
				parent.Kind = tc.kind
			}
			if tc.status != "" {
				if err := db.CreateCard(ctx, &parent); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range []string{"a-child", "z-child"} {
				child := commitCard(t, db, repo, obj, "main", id, id+".txt", "child\n")
				card, err := db.GetCard(ctx, child.ID)
				if err != nil {
					t.Fatal(err)
				}
				card.Deps = []string{parent.ID}
				card.StrictDeps = tc.strict
				if err := db.UpdateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				if err := q.Enqueue(ctx, child.ID); err != nil {
					t.Fatal(err)
				}
			}
			before, err := gitCmd(repo, "rev-parse", "main")
			if err != nil {
				t.Fatal(err)
			}
			if err := q.Step(ctx, obj); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"a-child", "z-child"} {
				if got, err := db.GetCard(ctx, id); err != nil || got.Status != model.CardMergeQueued {
					t.Errorf("%s = %s (%v), want merge_queued", id, got.Status, err)
				}
			}
			if after, err := gitCmd(repo, "rev-parse", "main"); err != nil || after != before {
				t.Fatalf("main = %q (%v), want %q", after, err, before)
			}
		})
	}
}

func TestPersistentMergeApprovalUsesCausalEventOrder(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	writeRetryBackoff(t, db, 0)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	q := New(db)
	card := model.Card{
		ID: "c-recover", Objective: obj, Kind: model.KindDev, Title: "recover",
		Tier: model.TierT2, Status: model.CardNeedsInput, WaitReason: persistentMergeWaitReason,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	qid, err := q.ensureCardQuestion(ctx, card, "Retry the merge?", true)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 1, 1, 0, 0, 1, 500000000, time.UTC)
	for _, event := range []struct {
		ts      time.Time
		payload mergeIsolatePayload
	}{
		{first, mergeIsolatePayload{Fingerprint: "missing branch", Count: 1}},
		{first.Add(23456 * time.Microsecond), mergeIsolatePayload{Fingerprint: "missing branch", Count: 3, QuestionID: qid}},
	} {
		data, err := json.Marshal(event.payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + card.ID, Type: eventMergeIsolate, TS: event.ts, Data: data,
		}); err != nil {
			t.Fatal(err)
		}
	}

	payload, ok, err := q.latestIsolatePayload(ctx, card.ID)
	if err != nil || !ok || payload.Count != 3 || payload.QuestionID != qid {
		t.Errorf("latest isolate payload = %+v, found %t (%v), want count 3 and question %s", payload, ok, err, qid)
	}
	if _, err := question.New(db, nil).Answer(ctx, qid, "approve"); err != nil {
		t.Fatal(err)
	}
	var isolated *isolatedMergeError
	if err := q.Step(ctx, obj); !errors.As(err, &isolated) {
		t.Errorf("step = %v, want isolated missing branch error after resuming", err)
	}
	if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("card after approval = %s (%v), want merge_queued", got.Status, err)
	}
}

func TestPersistentMergeErrorApprovalRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("approve resumes to merge_queued and resets failure streak", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)
		queueBareCard(t, db, q, obj, "c-recover")

		for attempt := 1; attempt <= 3; attempt++ {
			if err := q.Step(ctx, obj); err == nil {
				t.Fatalf("step %d returned nil", attempt)
			}
		}
		card, err := db.GetCard(ctx, "c-recover")
		if err != nil || card.Status != model.CardNeedsInput || card.WaitReason != persistentMergeWaitReason || card.WaitQuestionID != "" {
			t.Fatalf("card after 3 failures = %+v %v", card, err)
		}
		questions := cardQuestions(t, db, obj, "c-recover")
		if len(questions) != 1 {
			t.Fatalf("questions = %+v", questions)
		}
		firstQ := questions[0]

		// Unanswered manual requeue must reuse the same unanswered question.
		card.Status = model.CardMergeQueued
		card.WaitReason = ""
		if err := db.UpdateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("unanswered requeue step returned nil")
		}
		if again := cardQuestions(t, db, obj, "c-recover"); len(again) != 1 || again[0].ID != firstQ.ID {
			t.Fatalf("unanswered requeue created duplicate question: %+v", again)
		}
		if card, err = db.GetCard(ctx, "c-recover"); err != nil || card.Status != model.CardNeedsInput {
			t.Fatalf("card after unanswered requeue = %+v %v", card, err)
		}

		// Approve the question via question service (same path as `question answer <id> approve`).
		qsvc := question.New(db, nil)
		if _, err := qsvc.Answer(ctx, firstQ.ID, "approve"); err != nil {
			t.Fatalf("answer approve: %v", err)
		}
		// Must NOT be moved back to ready by resumeApprovedCardQuestion.
		card, err = db.GetCard(ctx, "c-recover")
		if err != nil || card.Status == model.CardReady {
			t.Fatalf("card wrongly moved to ready after approve: %+v %v", card, err)
		}

		// Step 1 after approve: resumes to merge_queued, fails once with Count=1, stays merge_queued.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 1 after approve: want missing branch error")
		}
		card, err = db.GetCard(ctx, "c-recover")
		if err != nil || card.Status != model.CardMergeQueued {
			t.Fatalf("card after 1st failure post-approve = %+v %v, want merge_queued", card, err)
		}
		events := isolateEvents(t, db, "c-recover")
		if last := events[len(events)-1]; last.Count != 1 {
			t.Fatalf("streak did not reset after approve: last=%+v", last)
		}

		// Step 2 after approve: fails with Count=2, stays merge_queued.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 2 after approve: want missing branch error")
		}
		card, err = db.GetCard(ctx, "c-recover")
		if err != nil || card.Status != model.CardMergeQueued {
			t.Fatalf("card after 2nd failure post-approve = %+v %v, want merge_queued", card, err)
		}
		events = isolateEvents(t, db, "c-recover")
		if last := events[len(events)-1]; last.Count != 2 {
			t.Fatalf("expected count 2, got %+v", last)
		}

		// Step 3 after approve: hits Count=3 -> needs_input with a NEW second question.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 3 after approve: want missing branch error")
		}
		card, err = db.GetCard(ctx, "c-recover")
		if err != nil || card.Status != model.CardNeedsInput || card.WaitReason != persistentMergeWaitReason {
			t.Fatalf("card after 3rd failure post-approve = %+v %v", card, err)
		}
		questions = cardQuestions(t, db, obj, "c-recover")
		if len(questions) != 2 {
			t.Fatalf("expected 2 questions after second round, got %+v", questions)
		}
		var secondQ model.Question
		for _, item := range questions {
			if item.ID != firstQ.ID {
				secondQ = item
			}
		}
		if secondQ.ID == "" || secondQ.Answer != "" {
			t.Fatalf("second question = %+v", secondQ)
		}

		// Now fix the missing branch, approve secondQ, and verify Step merges cleanly.
		wt := filepath.Join(t.TempDir(), "fix")
		if _, err := gitOut(ctx, repo, "worktree", "add", "-b", CardBranch(obj, "c-recover"), wt, "main"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = gitOut(context.Background(), repo, "worktree", "remove", "--force", wt) })
		commitInWorktree(t, wt, "recovered.txt", "ok\n", "recover branch")
		if _, err := qsvc.Answer(ctx, secondQ.ID, "approve"); err != nil {
			t.Fatalf("answer second approve: %v", err)
		}
		if card, err = db.GetCard(ctx, "c-recover"); err != nil || card.Status == model.CardReady {
			t.Fatalf("card wrongly moved to ready on second approve: %+v %v", card, err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("merge after fix and approve: %v", err)
		}
		if card, err = db.GetCard(ctx, "c-recover"); err != nil || card.Status != model.CardMerged {
			t.Fatalf("card after fix = %+v %v, want merged", card, err)
		}
		if body, err := gitCmd(repo, "show", "main:recovered.txt"); err != nil || body != "ok" {
			t.Fatalf("recovered.txt = %q %v", body, err)
		}
	})

	t.Run("reject keeps card in needs_input", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)
		queueBareCard(t, db, q, obj, "c-reject")

		for attempt := 1; attempt <= 3; attempt++ {
			if err := q.Step(ctx, obj); err == nil {
				t.Fatalf("step %d returned nil", attempt)
			}
		}
		questions := cardQuestions(t, db, obj, "c-reject")
		if len(questions) != 1 {
			t.Fatalf("questions = %+v", questions)
		}
		if _, err := question.New(db, nil).Answer(ctx, questions[0].ID, "reject"); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step after reject: %v", err)
		}
		card, err := db.GetCard(ctx, "c-reject")
		if err != nil || card.Status != model.CardNeedsInput || card.WaitReason != persistentMergeWaitReason {
			t.Fatalf("rejected card = %+v %v, want needs_input", card, err)
		}
	})
}

func TestPersistentMergeHookErrorNormalizesWorktreePath(t *testing.T) {
	t.Run("hook output with varying temp worktree path isolates on third failure", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell git hook")
		}
		ctx := context.Background()
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		card := commitCard(t, db, repo, obj, "main", "c-hook", "feature.txt", "feature\n")
		// Advance main with a non-conflicting commit so git merge creates a
		// merge commit and executes pre-merge-commit without conflicts.
		advWT := filepath.Join(t.TempDir(), "advance")
		if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", advWT, "main"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = gitOut(context.Background(), repo, "worktree", "remove", "--force", advWT) })
		mainHead, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		advHead := commitInWorktree(t, advWT, "other.txt", "other\n", "advance main")
		if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", advHead, mainHead); err != nil {
			t.Fatal(err)
		}

		hookPath := filepath.Join(repo, ".git", "hooks", "pre-merge-commit")
		hookScript := "#!/bin/sh\necho \"merge policy rejected in $(pwd)\" >&2\nexit 1\n"
		if err := os.WriteFile(hookPath, []byte(hookScript), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := q.Enqueue(ctx, card.ID); err != nil {
			t.Fatal(err)
		}

		// Failure 1: stays merge_queued, count=1, raw path preserved in Detail, excluded from Fingerprint.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "merge policy rejected in ") {
			t.Fatalf("step 1 error = %v", err)
		}
		got, err := db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("after step 1 card = %+v %v", got, err)
		}
		ev1 := isolateEvents(t, db, card.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "cardex-merge-") {
			t.Fatalf("ev1 detail lost raw temp worktree path: %q", ev1[0].Detail)
		}
		if strings.Contains(ev1[0].Fingerprint, "cardex-merge-") || !strings.Contains(ev1[0].Fingerprint, "<merge-worktree>") {
			t.Fatalf("ev1 fingerprint did not normalize temp worktree path: %q", ev1[0].Fingerprint)
		}
		if qs := cardQuestions(t, db, obj, card.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 1: %+v", qs)
		}

		// Failure 2: different temp worktree path in Detail, identical Fingerprint -> count=2.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 2 returned nil")
		}
		ev2 := isolateEvents(t, db, card.ID)
		if len(ev2) != 2 || ev2[1].Count != 2 {
			t.Fatalf("ev2 = %+v", ev2)
		}
		if ev2[1].Detail == ev2[0].Detail {
			t.Fatalf("expected distinct worktree path across attempts, got identical detail %q", ev2[1].Detail)
		}
		if ev2[1].Fingerprint != ev2[0].Fingerprint {
			t.Fatalf("fingerprint changed across attempts: %q vs %q", ev2[0].Fingerprint, ev2[1].Fingerprint)
		}
		if got, err = db.GetCard(ctx, card.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("after step 2 card = %+v %v", got, err)
		}

		// Failure 3: transitions to needs_input and raises one question preserving raw diagnostic text.
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 3 returned nil")
		}
		got, err = db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason || got.WaitQuestionID != "" {
			t.Fatalf("after step 3 card = %+v %v", got, err)
		}
		ev3 := isolateEvents(t, db, card.ID)
		if len(ev3) != 3 || ev3[2].Count != 3 || ev3[2].Fingerprint != ev3[0].Fingerprint || ev3[2].Detail == ev3[1].Detail {
			t.Fatalf("ev3 = %+v", ev3)
		}
		questions := cardQuestions(t, db, obj, card.ID)
		if len(questions) != 1 || questions[0].Answer != "" {
			t.Fatalf("questions after step 3 = %+v", questions)
		}
		if !strings.Contains(questions[0].Text, ev3[2].Detail) || !strings.Contains(questions[0].Text, "cardex-merge-") {
			t.Fatalf("question text did not preserve raw diagnostic text: %q (detail %q)", questions[0].Text, ev3[2].Detail)
		}
		if ev3[2].QuestionID != questions[0].ID {
			t.Fatalf("ev3 question_id = %q, want %q", ev3[2].QuestionID, questions[0].ID)
		}

		// Manual requeue without answering: 4th attempt emits another temp path
		// and must reuse the existing unanswered question rather than spamming.
		got.Status = model.CardMergeQueued
		got.WaitReason = ""
		if err := db.UpdateCard(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err == nil {
			t.Fatal("step 4 returned nil")
		}
		got, err = db.GetCard(ctx, card.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason {
			t.Fatalf("after step 4 card = %+v %v", got, err)
		}
		if again := cardQuestions(t, db, obj, card.ID); len(again) != 1 || again[0].ID != questions[0].ID {
			t.Fatalf("manual requeue created duplicate question: %+v", again)
		}
	})

	t.Run("distinct error messages stay distinct after path normalization", func(t *testing.T) {
		tmp1 := filepath.Join(t.TempDir(), "cardex-merge-111")
		wt1 := filepath.Join(tmp1, "wt")
		tmp2 := filepath.Join(t.TempDir(), "cardex-merge-222")
		wt2 := filepath.Join(tmp2, "wt")

		fp1 := mergeErrorFingerprint("hook A rejected "+wt1, wt1, tmp1)
		fp2 := mergeErrorFingerprint("hook A rejected "+wt2, wt2, tmp2)
		fp3 := mergeErrorFingerprint("hook B rejected "+wt2, wt2, tmp2)
		if fp1 != fp2 {
			t.Fatalf("same error with different temp worktrees differed: %q vs %q", fp1, fp2)
		}
		if fp1 == fp3 {
			t.Fatalf("distinct errors collided: %q", fp1)
		}
	})
}

func TestInterruptedRepairCloseoutUnblocksQueuedDependent(t *testing.T) {
	ctx := context.Background()

	t.Run("recovers original card closeout before merging queued dependent", func(t *testing.T) {
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		// Simulate crash after repair tail rp-z-root was marked merged, while
		// original card z-root is still waiting on repair closeout with a
		// leftover worktree, and dependent 0-dep is already merge_queued.
		root := commitCard(t, db, repo, obj, "main", "z-root", "root.txt", "root\n")
		rootCard, err := db.GetCard(ctx, root.ID)
		if err != nil {
			t.Fatal(err)
		}
		tailID := "rp-" + root.ID
		rootCard.Status = model.CardWaiting
		rootCard.WaitReason = "repair " + tailID
		if err := db.UpdateCard(ctx, &rootCard); err != nil {
			t.Fatal(err)
		}
		tail := model.Card{
			ID: tailID, Objective: obj, Kind: model.KindRepair, Title: "repair root",
			Tier: model.TierT2, Status: model.CardMerged, Deps: []string{root.ID},
			Base: CardBranch(obj, root.ID),
		}
		if err := db.CreateCard(ctx, &tail); err != nil {
			t.Fatal(err)
		}
		dep := commitCard(t, db, repo, obj, "main", "0-dep", "dep.txt", "dep\n")
		setDeps(t, db, dep.ID, []string{root.ID})
		if err := q.Enqueue(ctx, dep.ID); err != nil {
			t.Fatal(err)
		}

		// Step 1: 0-dep is held by unclosed z-root, so Step recovers z-root closeout first.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1 (closeout recovery): %v", err)
		}
		gotRoot, err := db.GetCard(ctx, root.ID)
		if err != nil || gotRoot.Status != model.CardMerged {
			t.Fatalf("root after step 1 = %+v %v, want merged", gotRoot, err)
		}
		if _, err := os.Stat(root.Worktree); !os.IsNotExist(err) {
			t.Fatalf("root worktree %s was not cleaned up (%v)", root.Worktree, err)
		}
		gotDep, err := db.GetCard(ctx, dep.ID)
		if err != nil || gotDep.Status != model.CardMergeQueued {
			t.Fatalf("dependent after step 1 = %+v %v, want merge_queued until next step", gotDep, err)
		}

		// Step 2: z-root is closed, so 0-dep merges cleanly.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2 (merge dependent): %v", err)
		}
		gotDep, err = db.GetCard(ctx, dep.ID)
		if err != nil || gotDep.Status != model.CardMerged {
			t.Fatalf("dependent after step 2 = %+v %v, want merged", gotDep, err)
		}
		if body, err := gitCmd(repo, "show", "main:dep.txt"); err != nil || body != "dep" {
			t.Fatalf("dep.txt = %q %v", body, err)
		}
	})

	t.Run("recovers closeout even when an unrelated queued card fails persistently", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		queueBareCard(t, db, q, obj, "a-broken")
		root := model.Card{
			ID: "z-root", Objective: obj, Kind: model.KindDev, Title: "root",
			Tier: model.TierT2, Status: model.CardWaiting,
			WaitReason: "repair rp-z-root",
		}
		tail := model.Card{
			ID: "rp-z-root", Objective: obj, Kind: model.KindRepair, Title: "repair root",
			Tier: model.TierT2, Status: model.CardMerged, Deps: []string{"z-root"},
			Base: CardBranch(obj, "z-root"),
		}
		if err := db.CreateCard(ctx, &root); err != nil || db.CreateCard(ctx, &tail) != nil {
			t.Fatal("seed repair chain")
		}
		dep := commitCard(t, db, repo, obj, "main", "b-dep", "dep.txt", "dep\n")
		setDeps(t, db, dep.ID, []string{"z-root"})
		if err := q.Enqueue(ctx, dep.ID); err != nil {
			t.Fatal(err)
		}

		// Step 1: a-broken records isolated error #1, b-dep is held, interrupted tail closes z-root.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, "z-root"); err != nil || got.Status != model.CardMerged {
			t.Fatalf("z-root after step 1 = %+v %v, want merged", got, err)
		}
		if got, err := db.GetCard(ctx, dep.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("b-dep after step 1 = %+v %v, want merge_queued", got, err)
		}

		// Step 2: a-broken fails again, b-dep is now unblocked and merges cleanly.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2: %v", err)
		}
		if got, err := db.GetCard(ctx, dep.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("b-dep after step 2 = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:dep.txt"); err != nil || body != "dep" {
			t.Fatalf("dep.txt = %q %v", body, err)
		}
	})
}

func headMutatingAcceptance(t *testing.T) (string, string) {
	t.Helper()
	counterPath := filepath.Join(t.TempDir(), "runs.txt")
	p := filepath.ToSlash(counterPath)
	cmd := fmt.Sprintf(`echo x >> "%s" && echo rogue > rogue.txt && git add rogue.txt && git -c user.name=r -c user.email=r@invalid commit -F "%s"`, p, p)
	return cmd, counterPath
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return len(splitLines(string(data)))
}

func TestPersistentMergeHeadChangeDuringChecksIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("configured backoff skips retries while independent card merges", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 3600)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		mutCmd, counterPath := headMutatingAcceptance(t)
		headMut := commitCard(t, db, repo, obj, "main", "a-head-mut", "headmut.txt", "card\n")
		headMutCard, err := db.GetCard(ctx, headMut.ID)
		if err != nil {
			t.Fatal(err)
		}
		headMutCard.Acceptance = []string{mutCmd}
		if err := db.UpdateCard(ctx, &headMutCard); err != nil {
			t.Fatal(err)
		}
		dep := commitCard(t, db, repo, obj, "main", "b-dep", "dep.txt", "dep\n")
		setDeps(t, db, dep.ID, []string{headMut.ID})
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, headMut.ID); err != nil || q.Enqueue(ctx, dep.ID) != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}
		initialMain, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: a-head-mut fails with HEAD-changed error (isolated with backoff),
		// b-dep stays held, and independent c-free merges cleanly.
		beforeStep1 := time.Now().UTC()
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if runs := countLines(t, counterPath); runs != 1 {
			t.Fatalf("acceptance runs after step 1 = %d, want 1", runs)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:free.txt"); err != nil || body != "free" {
			t.Fatalf("free.txt = %q %v", body, err)
		}
		if _, err := gitCmd(repo, "show", "main:headmut.txt"); err == nil {
			t.Fatal("head-mutating card commit landed on main")
		}
		if _, err := gitCmd(repo, "show", "main:rogue.txt"); err == nil {
			t.Fatal("rogue acceptance commit landed on main")
		}
		if got, err := db.GetCard(ctx, dep.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("dependent card = %+v %v, want merge_queued", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil || mainAfterFree == initialMain {
			t.Fatalf("main did not advance for independent card (%s -> %s, %v)", initialMain, mainAfterFree, err)
		}
		ev1 := isolateEvents(t, db, headMut.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		until1, err := time.Parse(time.RFC3339Nano, ev1[0].Until)
		if err != nil || !until1.After(beforeStep1.Add(30*time.Minute)) {
			t.Fatalf("backoff until %q (%v)", ev1[0].Until, err)
		}
		if qs := cardQuestions(t, db, obj, headMut.ID); len(qs) != 0 {
			t.Fatalf("unexpected question on first failure: %+v", qs)
		}

		// Step 2 during active backoff: skips a-head-mut without re-running acceptance.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2 during backoff: %v", err)
		}
		if runs := countLines(t, counterPath); runs != 1 {
			t.Fatalf("backoff retried acceptance: runs = %d, want 1", runs)
		}
		if again := isolateEvents(t, db, headMut.ID); len(again) != 1 {
			t.Fatalf("backoff recorded extra isolate event: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main moved during backoff %s -> %s (%v)", mainAfterFree, head, err)
		}
		if got, err := db.GetCard(ctx, headMut.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("head-mutating card during backoff = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, headMut.ID); len(qs) != 0 {
			t.Fatalf("unexpected question during backoff: %+v", qs)
		}
	})

	t.Run("stable fingerprint reaches threshold with one question and never merges rogue commit", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		mutCmd, counterPath := headMutatingAcceptance(t)
		headMut := commitCard(t, db, repo, obj, "main", "a-head-mut", "headmut.txt", "card\n")
		headMutCard, err := db.GetCard(ctx, headMut.ID)
		if err != nil {
			t.Fatal(err)
		}
		headMutCard.Acceptance = []string{mutCmd}
		if err := db.UpdateCard(ctx, &headMutCard); err != nil {
			t.Fatal(err)
		}
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, headMut.ID); err != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}

		// Step 1: a-head-mut fails (#1) and independent c-free merges cleanly.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		ev1 := isolateEvents(t, db, headMut.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "HEAD changed during merge checks") {
			t.Fatalf("ev1 detail = %q", ev1[0].Detail)
		}
		if qs := cardQuestions(t, db, obj, headMut.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 1: %+v", qs)
		}

		// Step 2: main advanced and rogue commit SHA changed; fingerprint stays identical -> count=2.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "HEAD changed during merge checks") {
			t.Fatalf("step 2 error = %v", err)
		}
		ev2 := isolateEvents(t, db, headMut.ID)
		if len(ev2) != 2 || ev2[1].Count != 2 {
			t.Fatalf("ev2 = %+v", ev2)
		}
		if ev2[1].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("fingerprint changed across attempts: %q vs %q", ev1[0].Fingerprint, ev2[1].Fingerprint)
		}
		if ev2[1].Detail == ev1[0].Detail {
			t.Fatalf("expected distinct SHAs across attempts, got identical detail %q", ev2[1].Detail)
		}
		if got, err := db.GetCard(ctx, headMut.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("card after step 2 = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, headMut.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 2: %+v", qs)
		}

		// Step 3: hits threshold -> needs_input with exactly ONE question.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "HEAD changed during merge checks") {
			t.Fatalf("step 3 error = %v", err)
		}
		ev3 := isolateEvents(t, db, headMut.ID)
		if len(ev3) != 3 || ev3[2].Count != 3 || ev3[2].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("ev3 = %+v", ev3)
		}
		if ev3[2].Detail == ev2[1].Detail {
			t.Fatalf("expected distinct rogue commit SHA on step 3, got %q", ev3[2].Detail)
		}
		got, err := db.GetCard(ctx, headMut.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason || got.WaitQuestionID != "" {
			t.Fatalf("card after step 3 = %+v %v", got, err)
		}
		questions := cardQuestions(t, db, obj, headMut.ID)
		if len(questions) != 1 || questions[0].Answer != "" ||
			len(questions[0].Options) != 2 || questions[0].Options[0] != "approve" || questions[0].Options[1] != "reject" ||
			!strings.Contains(questions[0].Text, "persistent merge error on card "+headMut.ID) ||
			!strings.Contains(questions[0].Text, "HEAD changed during merge checks") {
			t.Fatalf("questions after step 3 = %+v", questions)
		}
		if ev3[2].QuestionID != questions[0].ID {
			t.Fatalf("ev3 question_id = %q, want %q", ev3[2].QuestionID, questions[0].ID)
		}
		if runs := countLines(t, counterPath); runs != 3 {
			t.Fatalf("acceptance runs = %d, want 3", runs)
		}

		// Idle step and manual unanswered requeue must not spam duplicate questions or advance main.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("idle step after needs_input: %v", err)
		}
		got.Status = model.CardMergeQueued
		got.WaitReason = ""
		if err := db.UpdateCard(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "HEAD changed during merge checks") {
			t.Fatalf("requeued step error = %v", err)
		}
		if got, err = db.GetCard(ctx, headMut.ID); err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason {
			t.Fatalf("requeued card = %+v %v", got, err)
		}
		if again := cardQuestions(t, db, obj, headMut.ID); len(again) != 1 || again[0].ID != questions[0].ID {
			t.Fatalf("question spam after requeue: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main changed %s -> %s (%v)", mainAfterFree, head, err)
		}
		if _, err := gitCmd(repo, "show", "main:headmut.txt"); err == nil {
			t.Fatal("head-mutating card commit landed on main")
		}
		if _, err := gitCmd(repo, "show", "main:rogue.txt"); err == nil {
			t.Fatal("rogue acceptance commit landed on main")
		}
	})
}

func unresolvableHeadAcceptance(t *testing.T) (string, string) {
	t.Helper()
	counterPath := filepath.Join(t.TempDir(), "runs.txt")
	p := filepath.ToSlash(counterPath)
	cmd := fmt.Sprintf(`echo x >> "%s" && git symbolic-ref HEAD refs/heads/missing-after-checks`, p)
	return cmd, counterPath
}

func TestPersistentMergeUnresolvableHeadAfterChecksIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("configured backoff skips retries while independent card merges", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 3600)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		badCmd, counterPath := unresolvableHeadAcceptance(t)
		bad := commitCard(t, db, repo, obj, "main", "a-bad-head", "badhead.txt", "card\n")
		badCard, err := db.GetCard(ctx, bad.ID)
		if err != nil {
			t.Fatal(err)
		}
		badCard.Acceptance = []string{badCmd}
		if err := db.UpdateCard(ctx, &badCard); err != nil {
			t.Fatal(err)
		}
		dep := commitCard(t, db, repo, obj, "main", "b-dep", "dep.txt", "dep\n")
		setDeps(t, db, dep.ID, []string{bad.ID})
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, bad.ID); err != nil || q.Enqueue(ctx, dep.ID) != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}
		initialMain, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: a-bad-head acceptance exits 0 but leaves HEAD unresolvable;
		// it backs off, b-dep stays held, and independent c-free merges cleanly.
		beforeStep1 := time.Now().UTC()
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if runs := countLines(t, counterPath); runs != 1 {
			t.Fatalf("acceptance runs after step 1 = %d, want 1", runs)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:free.txt"); err != nil || body != "free" {
			t.Fatalf("free.txt = %q %v", body, err)
		}
		if _, err := gitCmd(repo, "show", "main:badhead.txt"); err == nil {
			t.Fatal("broken-head card commit landed on main")
		}
		if got, err := db.GetCard(ctx, dep.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("dependent card = %+v %v, want merge_queued", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil || mainAfterFree == initialMain {
			t.Fatalf("main did not advance for independent card (%s -> %s, %v)", initialMain, mainAfterFree, err)
		}
		ev1 := isolateEvents(t, db, bad.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "resolve HEAD after merge checks") {
			t.Fatalf("ev1 detail = %q", ev1[0].Detail)
		}
		until1, err := time.Parse(time.RFC3339Nano, ev1[0].Until)
		if err != nil || !until1.After(beforeStep1.Add(30*time.Minute)) {
			t.Fatalf("backoff until %q (%v)", ev1[0].Until, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question on first failure: %+v", qs)
		}

		// Step 2 during active backoff: skips a-bad-head without re-running acceptance.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2 during backoff: %v", err)
		}
		if runs := countLines(t, counterPath); runs != 1 {
			t.Fatalf("backoff retried acceptance: runs = %d, want 1", runs)
		}
		if again := isolateEvents(t, db, bad.ID); len(again) != 1 {
			t.Fatalf("backoff recorded extra isolate event: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main moved during backoff %s -> %s (%v)", mainAfterFree, head, err)
		}
		if got, err := db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("broken-head card during backoff = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question during backoff: %+v", qs)
		}
	})

	t.Run("reaches threshold with one question while independent card merges", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		badCmd, counterPath := unresolvableHeadAcceptance(t)
		bad := commitCard(t, db, repo, obj, "main", "a-bad-head", "badhead.txt", "card\n")
		badCard, err := db.GetCard(ctx, bad.ID)
		if err != nil {
			t.Fatal(err)
		}
		badCard.Acceptance = []string{badCmd}
		if err := db.UpdateCard(ctx, &badCard); err != nil {
			t.Fatal(err)
		}
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, bad.ID); err != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}

		// Step 1: a-bad-head fails (#1) and independent c-free merges cleanly.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		ev1 := isolateEvents(t, db, bad.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "resolve HEAD after merge checks") {
			t.Fatalf("ev1 detail = %q", ev1[0].Detail)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 1: %+v", qs)
		}

		// Step 2: same fingerprint -> count=2, stays merge_queued.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge checks") {
			t.Fatalf("step 2 error = %v", err)
		}
		ev2 := isolateEvents(t, db, bad.ID)
		if len(ev2) != 2 || ev2[1].Count != 2 || ev2[1].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("ev2 = %+v", ev2)
		}
		if got, err := db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("card after step 2 = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 2: %+v", qs)
		}

		// Step 3: reaches threshold -> needs_input with exactly ONE question.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge checks") {
			t.Fatalf("step 3 error = %v", err)
		}
		ev3 := isolateEvents(t, db, bad.ID)
		if len(ev3) != 3 || ev3[2].Count != 3 || ev3[2].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("ev3 = %+v", ev3)
		}
		got, err := db.GetCard(ctx, bad.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason || got.WaitQuestionID != "" {
			t.Fatalf("card after step 3 = %+v %v", got, err)
		}
		questions := cardQuestions(t, db, obj, bad.ID)
		if len(questions) != 1 || questions[0].Answer != "" ||
			len(questions[0].Options) != 2 || questions[0].Options[0] != "approve" || questions[0].Options[1] != "reject" ||
			!strings.Contains(questions[0].Text, "persistent merge error on card "+bad.ID) ||
			!strings.Contains(questions[0].Text, "resolve HEAD after merge checks") {
			t.Fatalf("questions after step 3 = %+v", questions)
		}
		if ev3[2].QuestionID != questions[0].ID {
			t.Fatalf("ev3 question_id = %q, want %q", ev3[2].QuestionID, questions[0].ID)
		}
		if runs := countLines(t, counterPath); runs != 3 {
			t.Fatalf("acceptance runs = %d, want 3", runs)
		}

		// Idle step and manual unanswered requeue must not spam duplicate questions or advance main.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("idle step after needs_input: %v", err)
		}
		got.Status = model.CardMergeQueued
		got.WaitReason = ""
		if err := db.UpdateCard(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge checks") {
			t.Fatalf("requeued step error = %v", err)
		}
		if got, err = db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason {
			t.Fatalf("requeued card = %+v %v", got, err)
		}
		if again := cardQuestions(t, db, obj, bad.ID); len(again) != 1 || again[0].ID != questions[0].ID {
			t.Fatalf("question spam after requeue: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main changed %s -> %s (%v)", mainAfterFree, head, err)
		}
		if _, err := gitCmd(repo, "show", "main:badhead.txt"); err == nil {
			t.Fatal("broken-head card commit landed on main")
		}
	})
}

func installBreakHeadPostMergeHook(t *testing.T, repo, triggerFile string) string {
	t.Helper()
	counterPath := filepath.Join(t.TempDir(), "post-merge-runs.txt")
	hookPath := filepath.Join(repo, ".git", "hooks", "post-merge")
	script := fmt.Sprintf("#!/bin/sh\nif [ -f %q ]; then\n  echo x >> %q\n  git symbolic-ref HEAD refs/heads/missing-before-checks\nfi\n", triggerFile, filepath.ToSlash(counterPath))
	if err := os.WriteFile(hookPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return counterPath
}

func TestPersistentMergeUnresolvableHeadBeforeChecksIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell git hook")
	}
	ctx := context.Background()

	t.Run("configured backoff skips retries while independent card merges", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 3600)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		hookCounter := installBreakHeadPostMergeHook(t, repo, "breakhead.txt")
		accCounter := filepath.Join(t.TempDir(), "acc-runs.txt")
		bad := commitCard(t, db, repo, obj, "main", "a-bad-precheck", "breakhead.txt", "card\n")
		badCard, err := db.GetCard(ctx, bad.ID)
		if err != nil {
			t.Fatal(err)
		}
		badCard.Acceptance = []string{fmt.Sprintf(`echo x >> "%s"`, filepath.ToSlash(accCounter))}
		if err := db.UpdateCard(ctx, &badCard); err != nil {
			t.Fatal(err)
		}
		dep := commitCard(t, db, repo, obj, "main", "b-dep", "dep.txt", "dep\n")
		setDeps(t, db, dep.ID, []string{bad.ID})
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, bad.ID); err != nil || q.Enqueue(ctx, dep.ID) != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}
		initialMain, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: post-merge hook corrupts HEAD before checks run; a-bad-precheck
		// backs off, b-dep stays held, and independent c-free merges cleanly.
		beforeStep1 := time.Now().UTC()
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if runs := countLines(t, hookCounter); runs != 1 {
			t.Fatalf("post-merge hook runs after step 1 = %d, want 1", runs)
		}
		if runs := countLines(t, accCounter); runs != 0 {
			t.Fatalf("acceptance ran despite unresolvable pre-check HEAD: runs = %d", runs)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		if body, err := gitCmd(repo, "show", "main:free.txt"); err != nil || body != "free" {
			t.Fatalf("free.txt = %q %v", body, err)
		}
		if _, err := gitCmd(repo, "show", "main:breakhead.txt"); err == nil {
			t.Fatal("broken-head card commit landed on main")
		}
		if got, err := db.GetCard(ctx, dep.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("dependent card = %+v %v, want merge_queued", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil || mainAfterFree == initialMain {
			t.Fatalf("main did not advance for independent card (%s -> %s, %v)", initialMain, mainAfterFree, err)
		}
		ev1 := isolateEvents(t, db, bad.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "resolve HEAD after merge:") {
			t.Fatalf("ev1 detail = %q", ev1[0].Detail)
		}
		until1, err := time.Parse(time.RFC3339Nano, ev1[0].Until)
		if err != nil || !until1.After(beforeStep1.Add(30*time.Minute)) {
			t.Fatalf("backoff until %q (%v)", ev1[0].Until, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question on first failure: %+v", qs)
		}

		// Step 2 during active backoff: skips a-bad-precheck without re-running merge/hook.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 2 during backoff: %v", err)
		}
		if runs := countLines(t, hookCounter); runs != 1 {
			t.Fatalf("backoff retried merge: hook runs = %d, want 1", runs)
		}
		if again := isolateEvents(t, db, bad.ID); len(again) != 1 {
			t.Fatalf("backoff recorded extra isolate event: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main moved during backoff %s -> %s (%v)", mainAfterFree, head, err)
		}
		if got, err := db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("broken-head card during backoff = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question during backoff: %+v", qs)
		}
	})

	t.Run("reaches threshold with one question while independent card merges", func(t *testing.T) {
		db, repo := openFixture(t)
		writeRetryBackoff(t, db, 0)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		q := New(db)

		hookCounter := installBreakHeadPostMergeHook(t, repo, "breakhead.txt")
		accCounter := filepath.Join(t.TempDir(), "acc-runs.txt")
		bad := commitCard(t, db, repo, obj, "main", "a-bad-precheck", "breakhead.txt", "card\n")
		badCard, err := db.GetCard(ctx, bad.ID)
		if err != nil {
			t.Fatal(err)
		}
		badCard.Acceptance = []string{fmt.Sprintf(`echo x >> "%s"`, filepath.ToSlash(accCounter))}
		if err := db.UpdateCard(ctx, &badCard); err != nil {
			t.Fatal(err)
		}
		free := commitCard(t, db, repo, obj, "main", "c-free", "free.txt", "free\n")
		if err := q.Enqueue(ctx, bad.ID); err != nil || q.Enqueue(ctx, free.ID) != nil {
			t.Fatal("enqueue")
		}

		// Step 1: a-bad-precheck fails (#1) and independent c-free merges cleanly.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("step 1: %v", err)
		}
		if got, err := db.GetCard(ctx, free.ID); err != nil || got.Status != model.CardMerged {
			t.Fatalf("independent card = %+v %v, want merged", got, err)
		}
		mainAfterFree, err := gitRev(repo, "main")
		if err != nil {
			t.Fatal(err)
		}
		ev1 := isolateEvents(t, db, bad.ID)
		if len(ev1) != 1 || ev1[0].Count != 1 {
			t.Fatalf("ev1 = %+v", ev1)
		}
		if !strings.Contains(ev1[0].Detail, "resolve HEAD after merge:") {
			t.Fatalf("ev1 detail = %q", ev1[0].Detail)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 1: %+v", qs)
		}

		// Step 2: same fingerprint -> count=2, stays merge_queued.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge:") {
			t.Fatalf("step 2 error = %v", err)
		}
		ev2 := isolateEvents(t, db, bad.ID)
		if len(ev2) != 2 || ev2[1].Count != 2 || ev2[1].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("ev2 = %+v", ev2)
		}
		if got, err := db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardMergeQueued {
			t.Fatalf("card after step 2 = %+v %v", got, err)
		}
		if qs := cardQuestions(t, db, obj, bad.ID); len(qs) != 0 {
			t.Fatalf("unexpected question after step 2: %+v", qs)
		}

		// Step 3: reaches threshold -> needs_input with exactly ONE question.
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge:") {
			t.Fatalf("step 3 error = %v", err)
		}
		ev3 := isolateEvents(t, db, bad.ID)
		if len(ev3) != 3 || ev3[2].Count != 3 || ev3[2].Fingerprint != ev1[0].Fingerprint {
			t.Fatalf("ev3 = %+v", ev3)
		}
		got, err := db.GetCard(ctx, bad.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason || got.WaitQuestionID != "" {
			t.Fatalf("card after step 3 = %+v %v", got, err)
		}
		questions := cardQuestions(t, db, obj, bad.ID)
		if len(questions) != 1 || questions[0].Answer != "" ||
			len(questions[0].Options) != 2 || questions[0].Options[0] != "approve" || questions[0].Options[1] != "reject" ||
			!strings.Contains(questions[0].Text, "persistent merge error on card "+bad.ID) ||
			!strings.Contains(questions[0].Text, "resolve HEAD after merge:") {
			t.Fatalf("questions after step 3 = %+v", questions)
		}
		if ev3[2].QuestionID != questions[0].ID {
			t.Fatalf("ev3 question_id = %q, want %q", ev3[2].QuestionID, questions[0].ID)
		}
		if runs := countLines(t, hookCounter); runs != 3 {
			t.Fatalf("post-merge hook runs = %d, want 3", runs)
		}
		if runs := countLines(t, accCounter); runs != 0 {
			t.Fatalf("acceptance ran despite unresolvable pre-check HEAD: runs = %d", runs)
		}

		// Idle step and manual unanswered requeue must not spam duplicate questions or advance main.
		if err := q.Step(ctx, obj); err != nil {
			t.Fatalf("idle step after needs_input: %v", err)
		}
		got.Status = model.CardMergeQueued
		got.WaitReason = ""
		if err := db.UpdateCard(ctx, &got); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err == nil || !strings.Contains(err.Error(), "resolve HEAD after merge:") {
			t.Fatalf("requeued step error = %v", err)
		}
		if got, err = db.GetCard(ctx, bad.ID); err != nil || got.Status != model.CardNeedsInput || got.WaitReason != persistentMergeWaitReason {
			t.Fatalf("requeued card = %+v %v", got, err)
		}
		if again := cardQuestions(t, db, obj, bad.ID); len(again) != 1 || again[0].ID != questions[0].ID {
			t.Fatalf("question spam after requeue: %+v", again)
		}
		if head, err := gitRev(repo, "main"); err != nil || head != mainAfterFree {
			t.Fatalf("main changed %s -> %s (%v)", mainAfterFree, head, err)
		}
		if _, err := gitCmd(repo, "show", "main:breakhead.txt"); err == nil {
			t.Fatal("broken-head card commit landed on main")
		}
	})
}
