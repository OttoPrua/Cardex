package loop

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

type failingNotifier struct {
	calls int
	err   error
}

func (n *failingNotifier) Deliver(context.Context, Notice) error {
	n.calls++
	return n.err
}

func TestPR7DisposeAtomicAttemptAndNoticeFailure(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := model.Card{
		ID: "dev-pr7", Objective: f.obj.ID, Kind: model.KindDev, Title: "dev",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 1
	attempt := model.Attempt{
		ID: "a-dev-pr7", Card: card.ID, Worktree: f.home, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	var receipt DispositionReceipt
	fn := &failingNotifier{err: errors.New("webhook down")}
	ctx := WithNotifier(
		WithAtomicAttempt(
			WithDispositionReceipt(
				WithStore(WithAttempt(WithHome(f.ctx, f.home), attempt.ID), f.db),
				&receipt,
			),
			&attempt,
		),
		fn,
	)
	res := harvest.Result{
		Outcome:    model.OutcomeTestsFailed,
		ErrorClass: model.ErrorTestsFailed,
		Excerpt:    "boom tests failed",
	}
	if err := Dispose(ctx, &card, res); err != nil {
		t.Fatalf("Dispose returned error on notice failure: %v", err)
	}
	if !receipt.PersistedCard {
		t.Fatal("expected PersistedCard = true")
	}
	if !receipt.PersistedAttempt {
		t.Fatal("expected PersistedAttempt = true")
	}
	gotAtt, err := f.db.GetAttempt(f.ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome != model.OutcomeTestsFailed || gotAtt.ErrorClass != model.ErrorTestsFailed || gotAtt.ErrorExcerpt != "boom tests failed" {
		t.Fatalf("attempt outcome not persisted atomically: %+v", gotAtt)
	}
}
