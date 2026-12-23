package merge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR7MergeLockKeyedByRepoAndBranch(t *testing.T) {
	db, _ := openFixture(t)
	q := New(db)
	m1 := q.mutex("/repo/a", "main")
	m2 := q.mutex("/repo/a", "main")
	m3 := q.mutex("/repo/a", "dev")
	m4 := q.mutex("/repo/b", "main")
	if m1 != m2 {
		t.Fatal("same repo+branch must share mutex")
	}
	if m1 == m3 {
		t.Fatal("different branch must not share mutex")
	}
	if m1 == m4 {
		t.Fatal("different repo must not share mutex")
	}
}

func TestPR7ChainCompletedWhitelist(t *testing.T) {
	child := model.Card{ID: "rp-p1", Kind: model.KindRepair}
	other := model.Card{ID: "rp-other", Kind: model.KindRepair}
	cases := []struct {
		name   string
		parent model.Card
		child  model.Card
		want   bool
	}{
		{"merged", model.Card{ID: "p1", Status: model.CardMerged}, child, true},
		{"waiting_exact_match", model.Card{ID: "p1", Status: model.CardWaiting, WaitReason: "repair rp-p1"}, child, true},
		{"waiting_legacy_empty", model.Card{ID: "p1", Status: model.CardWaiting, WaitReason: ""}, child, true},
		{"waiting_other_child", model.Card{ID: "p1", Status: model.CardWaiting, WaitReason: "repair rp-other"}, child, false},
		{"waiting_backoff", model.Card{ID: "p1", Status: model.CardWaiting, WaitReason: "backoff:2026-12-24T00:00:00Z"}, child, false},
		{"waiting_unrelated_empty", model.Card{ID: "p1", Status: model.CardWaiting, WaitReason: ""}, other, false},
		{"canceled", model.Card{ID: "p1", Status: model.CardCanceled}, child, false},
		{"failed", model.Card{ID: "p1", Status: model.CardFailed}, child, false},
		{"needs_input", model.Card{ID: "p1", Status: model.CardNeedsInput}, child, false},
		{"paused", model.Card{ID: "p1", Status: model.CardPaused}, child, false},
		{"ready", model.Card{ID: "p1", Status: model.CardReady}, child, false},
		{"running", model.Card{ID: "p1", Status: model.CardRunning}, child, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := chainCompletedForChild(tc.parent, tc.child); got != tc.want {
				t.Fatalf("chainCompletedForChild(%+v, %+v) = %v, want %v", tc.parent, tc.child, got, tc.want)
			}
		})
	}
}

func TestPR7MergeIntentReconcileAbortedWhenRefUnchanged(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "one\n")
	oldHead, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	q.beforeUpdateRef = func(cardID, opID string) error {
		return errors.New("simulated crash before update-ref")
	}
	if err := q.Step(ctx, obj); err == nil {
		t.Fatal("expected simulated crash error")
	}
	headAfterCrash, err := gitRev(repo, "main")
	if err != nil || headAfterCrash != oldHead {
		t.Fatalf("ref moved unexpectedly: %s vs %s (%v)", headAfterCrash, oldHead, err)
	}
	if err := q.ReconcilePending(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("card should remain queued: %+v %v", got, err)
	}
	assertHasMergeReconciled(t, db, c.ID, "aborted")
	open, err := q.openMergeIntents(ctx, c.ID)
	if err != nil || len(open) != 0 {
		t.Fatalf("expected no open intents after reconcile, got %+v %v", open, err)
	}
}

func TestPR7MergeIntentReconcileAutoCompletesWhenQueued(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "one\n")
	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	var crashedOpID string
	q.afterUpdateRef = func(cardID, opID string) error {
		crashedOpID = opID
		return errors.New("simulated crash after update-ref")
	}
	if err := q.Step(ctx, obj); err == nil {
		t.Fatal("expected simulated crash error")
	}
	if crashedOpID == "" {
		t.Fatal("missing operation_id")
	}
	if err := q.ReconcilePending(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("expected card auto-completed to merged, got %+v %v", got, err)
	}
	if _, err := os.Stat(c.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree %s should be cleaned up after reconcile (%v)", c.Worktree, err)
	}
	events := mergeSuccesses(t, db, c.ID)
	if len(events) != 1 {
		t.Fatalf("expected 1 merge_success event, got %d", len(events))
	}
	var p mergeSuccessPayload
	if err := json.Unmarshal(events[0].Data, &p); err != nil {
		t.Fatal(err)
	}
	if p.OperationID != crashedOpID {
		t.Fatalf("merge_success operation_id = %q, want %q", p.OperationID, crashedOpID)
	}
}

func TestPR7MergeIntentReconcileDoesNotResurrectCanceledCard(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "one\n")
	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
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
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardCanceled {
		t.Fatalf("canceled card was resurrected: %+v %v", got, err)
	}
	if n := len(mergeSuccesses(t, db, c.ID)); n != 0 {
		t.Fatalf("expected 0 merge_success events, got %d", n)
	}
	assertHasMergeReconciled(t, db, c.ID, "reconciliation_required")

	// Also verify ReconcilePending never resurrects a canceled card with an open intent.
	c2 := commitCard(t, db, repo, obj, "main", "c2", "b.txt", "two\n")
	if err := q.Enqueue(ctx, c2.ID); err != nil {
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
		t.Fatal("expected crash error")
	}
	if err := q.ReconcilePending(ctx); err != nil {
		t.Fatal(err)
	}
	got2, err := db.GetCard(ctx, c2.ID)
	if err != nil || got2.Status != model.CardCanceled {
		t.Fatalf("reconcile resurrected canceled card: %+v %v", got2, err)
	}
	assertHasMergeReconciled(t, db, c2.ID, "reconciliation_required")
}

func TestPR7MergeIntentReconcileExternalBranchAdvance(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "one\n")
	oldHead, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	q.beforeUpdateRef = func(cardID, opID string) error {
		// Simulate third-party advancing refs/heads/main before crash.
		wt := filepath.Join(t.TempDir(), "ext")
		if _, err := gitOut(ctx, repo, "worktree", "add", "--detach", wt, oldHead); err != nil {
			return err
		}
		defer func() { _, _ = gitOut(ctx, repo, "worktree", "remove", "--force", wt) }()
		if err := os.WriteFile(filepath.Join(wt, "ext.txt"), []byte("ext\n"), 0o644); err != nil {
			return err
		}
		if _, err := gitOut(ctx, wt, "add", "ext.txt"); err != nil {
			return err
		}
		if _, err := gitOut(ctx, wt, "-c", "user.name=ext", "-c", "user.email=ext@invalid", "commit", "-m", "ext"); err != nil {
			return err
		}
		extSHA, err := gitOut(ctx, wt, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if _, err := gitOut(ctx, repo, "update-ref", "refs/heads/main", extSHA, oldHead); err != nil {
			return err
		}
		return errors.New("crash before update-ref")
	}
	if err := q.Step(ctx, obj); err == nil {
		t.Fatal("expected crash error")
	}
	if err := q.ReconcilePending(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("expected card untouched, got %+v %v", got, err)
	}
	assertHasMergeReconciled(t, db, c.ID, "reconciliation_required")
}

func TestPR7MergeDetectsHeadChangeDuringChecks(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	// Acceptance script mutates HEAD by creating an extra commit.
	mutCmd := `echo rogue > rogue.txt && git add rogue.txt && git -c user.name=r -c user.email=r@invalid commit -m rogue`
	proj := seedProject(t, db, repo, "p", mutCmd)
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "one\n")
	oldHead, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	err = q.Step(ctx, obj)
	if err == nil || !strings.Contains(err.Error(), "HEAD changed during merge checks") {
		t.Fatalf("expected HEAD changed error, got %v", err)
	}
	headAfter, err := gitRev(repo, "main")
	if err != nil || headAfter != oldHead {
		t.Fatalf("integration branch should not advance: %s vs %s (%v)", headAfter, oldHead, err)
	}
}

func assertHasMergeReconciled(t *testing.T, db *store.Store, cardID, wantStatus string) {
	t.Helper()
	events, err := db.EntityEventSequence(context.Background(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type != eventMergeReconciled {
			continue
		}
		var p mergeReconciledPayload
		if json.Unmarshal(ev.Data, &p) == nil && p.Status == wantStatus {
			return
		}
	}
	t.Fatalf("card %s missing merge_reconciled status=%q (events=%d)", cardID, wantStatus, len(events))
}
