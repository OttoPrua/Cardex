package sched

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR7SchedDeliverSkipsSecondAttemptUpdate(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "g", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "c-pr7", Objective: "o", Kind: model.KindDev, Title: "c",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{
		ID: "a-pr7", Card: card.ID, Worktree: home, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	res := harvest.Result{Outcome: model.OutcomePassed}
	if err := r.deliver(ctx, db, &card, &attempt, res); err != nil {
		t.Fatal(err)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome != model.OutcomePassed {
		t.Fatalf("attempt outcome not saved: %+v", gotAtt)
	}

	// Custom Dispose that sets PersistedAttempt=true prevents second UpdateAttempt.
	card2 := model.Card{
		ID: "c-pr7-2", Objective: "o", Kind: model.KindDev, Title: "c2",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if err := db.CreateCard(ctx, &card2); err != nil {
		t.Fatal(err)
	}
	attempt2 := model.Attempt{
		ID: "a-pr7-2", Card: card2.ID, Worktree: home, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &attempt2); err != nil {
		t.Fatal(err)
	}
	// If deliver skipped the second update, DB retains original empty outcome.
	r.Dispose = func(ctx context.Context, c *model.Card, _ harvest.Result) error {
		// Use a fresh loop.Dispose call wouldn't let us inspect the unexported key,
		// so test via the exported WithDispositionReceipt/WithAtomicAttempt contract.
		var rc loop.DispositionReceipt
		a := attempt2
		ctx2 := loop.WithAtomicAttempt(loop.WithDispositionReceipt(loop.WithStore(loop.WithAttempt(loop.WithHome(ctx, home), a.ID), db), &rc), &a)
		if err := loop.Dispose(ctx2, c, res); err != nil {
			return err
		}
		if !rc.PersistedAttempt {
			t.Fatal("expected PersistedAttempt = true")
		}
		return nil
	}
	if err := r.deliver(ctx, db, &card2, &attempt2, res); err != nil {
		t.Fatal(err)
	}
	gotAtt2, err := db.GetAttempt(ctx, attempt2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt2.Outcome != model.OutcomePassed {
		t.Fatalf("attempt2 outcome not saved: %+v", gotAtt2)
	}
}
