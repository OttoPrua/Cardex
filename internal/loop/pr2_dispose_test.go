package loop

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR2DeliverDoesNotOverwriteCancellation(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := model.Card{
		ID: "dev-cancel", Objective: f.obj.ID, Kind: model.KindDev, Title: "dev",
		Tier: model.TierT2, Status: model.CardCanceled,
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{
		ID: "a-dev-cancel", Card: card.ID, Worktree: f.home, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	var receipt DispositionReceipt
	ctx := WithDispositionReceipt(WithStore(WithAttempt(WithHome(f.ctx, f.home), attempt.ID), f.db), &receipt)
	if err := Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed}); err != nil {
		t.Fatal(err)
	}
	if !receipt.PersistedCard {
		t.Fatal("expected disposeDev to set receipt.PersistedCard = true")
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardCanceled {
		t.Fatalf("canceled card resurrected: %+v", got)
	}
}

func TestPR2DeliverPreservesClaimsAndFamily(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := model.Card{
		ID: "dev-cf", Objective: f.obj.ID, Kind: model.KindDev, Title: "dev",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{
		ID: "a-dev-cf", Card: card.ID, Worktree: f.home, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	card.Claims = []model.Claim{{ID: "cl-harvest", Path: "h.go"}}
	card.AuthorFamily = "family-x"
	var receipt DispositionReceipt
	ctx := WithDispositionReceipt(WithStore(WithAttempt(WithHome(f.ctx, f.home), attempt.ID), f.db), &receipt)
	if err := Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed}); err != nil {
		t.Fatal(err)
	}
	if !receipt.PersistedCard {
		t.Fatal("expected receipt.PersistedCard = true")
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AuthorFamily != "family-x" {
		t.Fatalf("author family lost: %+v", got)
	}
	if len(got.Claims) != 1 || got.Claims[0].ID != "cl-harvest" {
		t.Fatalf("claims lost: %+v", got.Claims)
	}
}

func TestPR2FillCardBudgetsNoOverwrite(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := model.Card{
		ID: "dev-bud", Objective: f.obj.ID, Kind: model.KindDev, Title: "orig",
		Tier: model.TierT2, Status: model.CardReady,
		Claims: []model.Claim{{ID: "cl-bud", Path: "b.go"}},
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	snap, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Concurrent operator sets manual budget & edits title after snap loaded.
	edited := card
	edited.Budget = model.Budget{SoftTokens: 777, HardTokens: 999}
	edited.Title = "edited"
	if err := f.db.UpdateCard(f.ctx, &edited); err != nil {
		t.Fatal(err)
	}
	st := &step{ctx: f.ctx, db: f.db, home: f.home, cfg: LoadConfig(f.home), snap: snap, now: time.Now().UTC()}
	if err := st.fillCardBudgets(); err != nil {
		t.Fatal(err)
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Budget.SoftTokens != 777 || got.Budget.HardTokens != 999 || got.Title != "edited" {
		t.Fatalf("operator edit overwritten: %+v", got)
	}
	inSnap, ok := st.snap.card(card.ID)
	if !ok || inSnap.Title != "edited" || inSnap.Budget.HardTokens != 999 {
		t.Fatalf("snap not refreshed: %+v", inSnap)
	}
}

func TestPR2ReleaseBackoffSkipsChangedReason(t *testing.T) {
	f := newFx(t, model.ModeManual)
	oldReason := "backoff:" + time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	newReason := "backoff:" + time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	card := model.Card{
		ID: "dev-bo", Objective: f.obj.ID, Kind: model.KindDev, Title: "bo",
		Tier: model.TierT2, Status: model.CardWaiting, WaitReason: oldReason,
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	snap, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	edited := card
	edited.WaitReason = newReason
	if err := f.db.UpdateCard(f.ctx, &edited); err != nil {
		t.Fatal(err)
	}
	st := &step{ctx: f.ctx, db: f.db, home: f.home, cfg: LoadConfig(f.home), snap: snap, now: time.Now().UTC()}
	if err := st.releaseBackoff(); err != nil {
		t.Fatal(err)
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardWaiting || got.WaitReason != newReason {
		t.Fatalf("changed backoff reason overwritten: %+v", got)
	}
	inSnap, ok := st.snap.card(card.ID)
	if !ok || inSnap.WaitReason != newReason {
		t.Fatalf("snap not refreshed: %+v", inSnap)
	}
}
