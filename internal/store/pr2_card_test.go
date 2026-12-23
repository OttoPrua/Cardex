package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func openPR2Store(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPR2Card(t *testing.T, db *Store, card model.Card) {
	t.Helper()
	ctx := t.Context()
	p := model.Project{ID: "p1", RepoPath: t.TempDir()}
	if err := db.CreateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	o := model.Objective{ID: "o1", Project: p.ID, Title: "o1", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	card.Objective = o.ID
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
}

func TestPR2SetUnassignedTierAndClaims(t *testing.T) {
	db := openPR2Store(t)
	ctx := t.Context()
	seedPR2Card(t, db, model.Card{
		ID:     "c1",
		Kind:   model.KindDev,
		Title:  "t1",
		Status: model.CardReady,
		Claims: []model.Claim{{ID: "cl-fixed", Path: "a.go"}},
	})
	// Wrong status does not update.
	changed, err := db.SetUnassignedTier(ctx, "c1", model.CardWaiting, model.TierT2)
	if err != nil || changed {
		t.Fatalf("wrong status: changed=%v err=%v", changed, err)
	}
	// Matching status + empty tier succeeds and preserves claims.
	changed, err = db.SetUnassignedTier(ctx, "c1", model.CardReady, model.TierT2)
	if err != nil || !changed {
		t.Fatalf("expected change: changed=%v err=%v", changed, err)
	}
	got, err := db.GetCard(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != model.TierT2 {
		t.Fatalf("tier=%s want T2", got.Tier)
	}
	if len(got.Claims) != 1 || got.Claims[0].ID != "cl-fixed" {
		t.Fatalf("claims modified: %+v", got.Claims)
	}
	// Second attempt on assigned tier is rejected.
	changed, err = db.SetUnassignedTier(ctx, "c1", model.CardReady, model.TierT3)
	if err != nil || changed {
		t.Fatalf("assigned tier should not overwrite: changed=%v err=%v", changed, err)
	}
}

func TestPR2SetUnassignedStrictTierUpdatesChangedAt(t *testing.T) {
	db := openPR2Store(t)
	ctx := t.Context()
	seedPR2Card(t, db, model.Card{
		ID:         "c-strict",
		Kind:       model.KindDev,
		Title:      "strict",
		Status:     model.CardReady,
		StrictDeps: true,
	})
	revsBefore, err := db.ListCardRevisions(ctx, "o1")
	if err != nil || len(revsBefore) != 1 {
		t.Fatalf("revs before: %+v %v", revsBefore, err)
	}
	time.Sleep(2 * time.Millisecond)
	changed, err := db.SetUnassignedStrictTier(ctx, "c-strict", model.TierT2)
	if err != nil || !changed {
		t.Fatalf("SetUnassignedStrictTier: changed=%v err=%v", changed, err)
	}
	revsAfter, err := db.ListCardRevisions(ctx, "o1")
	if err != nil || len(revsAfter) != 1 {
		t.Fatalf("revs after: %+v %v", revsAfter, err)
	}
	if !revsAfter[0].ChangedAt.After(revsBefore[0].ChangedAt) {
		t.Fatalf("changed_at did not advance: before=%s after=%s", revsBefore[0].ChangedAt, revsAfter[0].ChangedAt)
	}
}

func TestPR2BudgetFillDoesNotOverwrite(t *testing.T) {
	db := openPR2Store(t)
	ctx := t.Context()
	seedPR2Card(t, db, model.Card{
		ID:     "c-bud",
		Kind:   model.KindDev,
		Title:  "original-title",
		Status: model.CardReady,
		Budget: model.Budget{SoftTokens: 100, HardTokens: 200},
		Claims: []model.Claim{{ID: "cl-b1", Path: "b.go"}},
	})
	changed, err := db.FillEmptyCardBudget(ctx, "c-bud", model.CardReady, model.Budget{SoftTokens: 10, HardTokens: 20})
	if err != nil || changed {
		t.Fatalf("non-empty budget should not be overwritten: changed=%v err=%v", changed, err)
	}
	got, err := db.GetCard(ctx, "c-bud")
	if err != nil {
		t.Fatal(err)
	}
	if got.Budget.SoftTokens != 100 || got.Budget.HardTokens != 200 || got.Title != "original-title" {
		t.Fatalf("unexpected card after refused fill: %+v", got)
	}
	if len(got.Claims) != 1 || got.Claims[0].ID != "cl-b1" {
		t.Fatalf("claims modified: %+v", got.Claims)
	}
}

func TestPR2BudgetFillDoesNotRebuildClaims(t *testing.T) {
	db := openPR2Store(t)
	ctx := t.Context()
	seedPR2Card(t, db, model.Card{
		ID:     "c-fill",
		Kind:   model.KindDev,
		Title:  "fill",
		Status: model.CardReady,
		Claims: []model.Claim{{ID: "cl-keep", Path: "k.go"}},
	})
	changed, err := db.FillEmptyCardBudget(ctx, "c-fill", model.CardReady, model.Budget{SoftTokens: 50, HardTokens: 90})
	if err != nil || !changed {
		t.Fatalf("expected fill: changed=%v err=%v", changed, err)
	}
	got, err := db.GetCard(ctx, "c-fill")
	if err != nil {
		t.Fatal(err)
	}
	if got.Budget.SoftTokens != 50 || got.Budget.HardTokens != 90 {
		t.Fatalf("unexpected budget: %+v", got.Budget)
	}
	if len(got.Claims) != 1 || got.Claims[0].ID != "cl-keep" {
		t.Fatalf("claims rebuilt or dropped: %+v", got.Claims)
	}
}

func TestPR2ReleaseBackoffConditions(t *testing.T) {
	db := openPR2Store(t)
	ctx := t.Context()
	reason := "backoff:2026-01-01T00:00:00Z"
	seedPR2Card(t, db, model.Card{
		ID:         "c-bo",
		Kind:       model.KindDev,
		Title:      "bo",
		Status:     model.CardWaiting,
		WaitReason: reason,
		Claims:     []model.Claim{{ID: "cl-bo", Path: "r.go"}},
	})
	// Wrong reason does not release.
	changed, err := db.ReleaseCardBackoff(ctx, "c-bo", "backoff:2099-01-01T00:00:00Z")
	if err != nil || changed {
		t.Fatalf("wrong reason released: changed=%v err=%v", changed, err)
	}
	// Matching reason releases and preserves claims.
	changed, err = db.ReleaseCardBackoff(ctx, "c-bo", reason)
	if err != nil || !changed {
		t.Fatalf("expected release: changed=%v err=%v", changed, err)
	}
	got, err := db.GetCard(ctx, "c-bo")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardReady || got.WaitReason != "" || got.WaitQuestionID != "" {
		t.Fatalf("unexpected released card: %+v", got)
	}
	if len(got.Claims) != 1 || got.Claims[0].ID != "cl-bo" {
		t.Fatalf("claims modified: %+v", got.Claims)
	}
	// Canceled card is never released.
	got.Status = model.CardCanceled
	got.WaitReason = reason
	if err := db.UpdateCard(ctx, &got); err != nil {
		t.Fatal(err)
	}
	changed, err = db.ReleaseCardBackoff(ctx, "c-bo", reason)
	if err != nil || changed {
		t.Fatalf("canceled card released: changed=%v err=%v", changed, err)
	}
}
