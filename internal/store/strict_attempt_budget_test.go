package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestStrictBudgetContendingWritersAndRestart(t *testing.T) {
	ctx := t.Context()
	s := openDB(t)
	objective := model.Objective{ID: "budget-objective", Project: "fixture", Title: "Fixture", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}
	if err := s.CreateObjective(ctx, &objective); err != nil {
		t.Fatal(err)
	}
	b := model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 6}
	if err := s.ConfigureStrictAttemptBudget(ctx, objective.ID, b); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "budget-fake", Runner: model.RunnerFake, Health: model.HealthOK}
	if err := s.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	rt := model.Route{Channel: ch.ID, Model: "fixture"}
	var cards [2]model.Card
	for i, id := range []string{"budget-card-one", "budget-card-two"} {
		cards[i] = model.Card{ID: id, Objective: objective.ID, Title: id, Kind: model.KindDev, Status: model.CardReady}
		if err := s.CreateCard(ctx, &cards[i]); err != nil {
			t.Fatal(err)
		}
	}
	other, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	type result struct {
		attempt model.Attempt
		err     error
	}
	receive := make(chan result, 2)
	start := make(chan struct{})
	var ready sync.WaitGroup
	for i, db := range []*Store{s, other} {
		i, db := i, db
		ready.Add(1)
		go func() {
			c := cards[i]
			a := model.Attempt{ID: c.ID + "-attempt", Card: c.ID, Route: rt, StartedAt: time.Now().UTC()}
			ready.Done()
			<-start
			err := db.WithWriteTx(ctx, func(tx context.Context) error {
				if err := db.ReserveStrictBudget(tx, c, a); err != nil {
					return err
				}
				return db.CreateAttempt(tx, &a)
			})
			receive <- result{attempt: a, err: err}
		}()
	}
	ready.Wait()
	close(start)
	var win model.Attempt
	var denied int
	for range 2 {
		r := <-receive
		switch {
		case r.err == nil:
			win = r.attempt
		case errors.Is(r.err, ErrStrictBudgetBlocked):
			denied++
		default:
			t.Fatal(r.err)
		}
	}
	if denied != 1 || win.ID == "" {
		t.Fatalf("expected one reservation, denied=%d win=%s", denied, win.ID)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := Open(s.path)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	check := func(spent, held, unknown, remaining int64) {
		t.Helper()
		r, err := restarted.StrictBudgetStatus(ctx, objective.ID)
		if err != nil || r.Spent != spent || r.InFlight != held || r.Unknown != unknown || r.Remaining != remaining {
			t.Fatalf("budget %+v, error %v", r, err)
		}
	}
	check(0, 6, 0, 0)
	if r, err := restarted.CheckStrictBudgetPreparation(ctx, win); err != nil || r == nil || r.Limit != 6 {
		t.Fatalf("resume %+v %v", r, err)
	}
	if err := restarted.WithWriteTx(ctx, func(tx context.Context) error { return restarted.ClaimStrictBudgetPreparation(tx, win) }); err != nil {
		t.Fatal(err)
	}
	if err := restarted.WithWriteTx(ctx, func(tx context.Context) error { return restarted.ClaimStrictBudgetPreparation(tx, win) }); !errors.Is(err, ErrStrictBudgetBlocked) {
		t.Fatalf("second claim %v", err)
	}
	if err := restarted.WithWriteTx(ctx, func(tx context.Context) error { return restarted.SettleStrictBudget(tx, win, nil) }); err != nil {
		t.Fatal(err)
	}
	check(0, 0, 6, 0)
	if err := restarted.WithWriteTx(ctx, func(tx context.Context) error { return restarted.SettleStrictBudget(tx, win, nil) }); !errors.Is(err, ErrStrictBudgetBlocked) {
		t.Fatalf("second settlement %v", err)
	}
	check(0, 0, 6, 0)
	if err := restarted.CreateAttempt(ctx, &model.Attempt{ID: "unfenced-attempt", Card: win.Card, Route: rt}); err == nil {
		t.Fatal("attempt insert without reservation succeeded")
	}
	if err := restarted.ConfigureStrictAttemptBudget(ctx, objective.ID, model.StrictAttemptBudget{AttemptTokens: 7, ObjectiveTokens: 7}); err == nil {
		t.Fatal("strict cap changed")
	}
}

func TestStrictBudgetDamagedReservationFailsClosed(t *testing.T) {
	ctx, s := t.Context(), openDB(t)
	o := model.Objective{ID: "strict-damage", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := s.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	ok, err := s.StrictBudgetStatus(ctx, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(ok)
	if err != nil || string(data) != `{"policy":null,"status":"disabled"}` {
		t.Fatalf("legacy strict report: %s %v", data, err)
	}
	if err := s.ConfigureStrictAttemptBudget(ctx, o.ID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 20}); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "fixture-fake", Runner: model.RunnerFake, Health: model.HealthOK}
	if err := s.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	c := model.Card{ID: "fixture-card", Objective: o.ID, Kind: model.KindDev, Status: model.CardReady}
	if err := s.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "fixture-attempt", Card: c.ID, Route: model.Route{Channel: ch.ID, Model: "fake"}}
	if err := s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.ReserveStrictBudget(tx, c, a); err != nil {
			return err
		}
		if err := s.CreateAttempt(tx, &a); err != nil {
			return err
		}
		return s.ClaimStrictBudgetPreparation(tx, a)
	}); err != nil {
		t.Fatal(err)
	}
	other := model.Card{ID: "second-fixture", Objective: o.ID, Kind: model.KindDev, Status: model.CardReady}
	if err := s.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	waiting := model.Attempt{ID: "second-attempt", Card: other.ID, Route: a.Route}
	if err := s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.ReserveStrictBudget(tx, other, waiting); err != nil {
			return err
		}
		return s.CreateAttempt(tx, &waiting)
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate an incomplete recovery snapshot, not a normal code path.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM strict_attempt_reservations WHERE attempt_id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.StrictBudgetAttemptClaimed(ctx, a); claimed || !errors.Is(err, ErrStrictBudgetBlocked) {
		t.Fatalf("lost-host fence: %t %v", claimed, err)
	}
	got, err := s.StrictBudgetStatus(ctx, o.ID)
	if err != nil || got.UnknownAttempts != 1 || got.BlockReason == "" || got.Remaining != 0 {
		t.Fatalf("budget %+v %v", got, err)
	}
	if _, err := s.CheckStrictBudgetPreparation(ctx, waiting); !errors.Is(err, ErrStrictBudgetBlocked) {
		t.Fatalf("already prepared launch missed objective-wide hold: %v", err)
	}
	if err := s.HoldStrictBudgetPreparation(ctx, waiting, got.BlockReason); err != nil {
		t.Fatal(err)
	}
	saved, err := s.GetAttempt(ctx, waiting.ID)
	if err != nil || saved.Usage.BudgetUsage == nil || saved.Usage.BudgetUsage.NonCache == nil ||
		*saved.Usage.BudgetUsage.NonCache != 0 || saved.Usage.Source != "" {
		t.Fatalf("proved no-send must show versioned zero only: %+v %v", saved.Usage, err)
	}
	if _, err := s.StrictBudgetAdmission(ctx, c, a.Route); !errors.Is(err, ErrStrictBudgetBlocked) {
		t.Fatalf("admits despite inconsistent ledger: %v", err)
	}
}
