package sched

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestCX40PoolProbeDispatch(t *testing.T) {
	for _, outcome := range []string{"pass", "cancel", "prompt", "quota", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			addPinChannel(t, db, pinChannel{id: "primary", modelName: "limited", pref: 1})
			addPinChannel(t, db, pinChannel{id: "alternate", modelName: "other", pref: 2})
			channels, err := db.ListChannels(ctx)
			check(err)
			pos, err := db.ListPositioning(ctx)
			check(err)
			obj, err := db.GetObjective(ctx, objID)
			check(err)
			ch, _ := channelByID(channels, "primary")
			pool := quota.PoolForChannel(r.Home, ch)
			check(quota.ObserveRuntimeExhaustion(r.Home, pool, "", now.Add(-quota.ExhaustionRecheckCooldown), time.Time{}))
			card := model.Card{ID: "first", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			second := card
			second.ID = "second"
			check(db.CreateCard(ctx, &card))
			check(db.CreateCard(ctx, &second))
			launch := func(c model.Card, want string) {
				t.Helper()
				got, err := r.launchCard(ctx, db, c, obj, channels, pos, map[string]int{}, nil)
				if err != nil || got != want {
					t.Fatalf("launch %s got %q, %v want %q", c.ID, got, err, want)
				}
			}
			loop.LoadSubscriptionPolicy(ctx, channels, *now)
			if outcome == "prompt" {
				original := r.Prompt
				called := false
				r.Prompt = func(context.Context, prompt.Input) (string, error) {
					called = true
					if !quota.ActiveExhaustion(r.Home, pool, *now).Blocks(pool, "limited") {
						t.Fatal("no lease during prompt")
					}
					return "", errors.New("prompt failed")
				}
				launch(card, "")
				if !called {
					t.Fatal("missing prompt")
				}
				r.Prompt = original
				launch(second, ch.ID)
				return
			}
			launch(card, ch.ID)
			attempts, err := db.ListAttempts(ctx, card.ID)
			check(err)
			if len(attempts) != 1 {
				t.Fatalf("attempts=%d", len(attempts))
			}
			a := attempts[0]
			if !quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
				t.Fatal("started without probe")
			}
			check(r.preparedPoolRefusal(ctx, db, card, ch, a))
			if ok, err := r.claimPoolRecheck(ctx, db, model.Attempt{ID: "competitor", Card: second.ID, Route: a.Route}); err != nil || ok {
				t.Fatalf("competing claim %v %v", ok, err)
			}
			card, err = db.GetCard(ctx, card.ID)
			check(err)
			a.EndedAt = *now
			if outcome == "cancel" {
				card.Status = model.CardCanceled
				check(db.UpdateCard(ctx, &card))
				closed, err := r.closeCanceledAttempt(ctx, db, &card, &a)
				check(err)
				if !closed {
					t.Fatal("cancel did not close")
				}
			} else {
				r.Dispose = func(context.Context, *model.Card, harvest.Result) error { return nil }
				res := harvest.Result{Outcome: model.OutcomePassed}
				switch outcome {
				case "pass":
					launch(second, "alternate")
					second.ID = "after-pass"
					check(db.CreateCard(ctx, &second))
				case "failure":
					res.Outcome = model.OutcomeViolation
				case "quota":
					a.ErrorClass = model.ErrorQuotaHit
					a.ErrorExcerpt = "HTTP 429: usage limit reached"
					res.Outcome = model.OutcomeQuotaHit
					check(r.observePoolFailure(ctx, db, a))
				}
				check(r.deliver(ctx, db, &card, &a, res))
			}
			if quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
				t.Fatal("leaked lease")
			}
			if outcome == "quota" {
				if !quota.ActiveExhaustion(r.Home, pool, now.Add(quota.ExhaustionRecheckCooldown-time.Second)).Blocks(pool, "limited") {
					t.Fatal("cooldown missing")
				}
				*now = now.Add(quota.ExhaustionRecheckCooldown)
			}
			launch(second, ch.ID)
			attempts, err = db.ListAttempts(ctx, second.ID)
			check(err)
			if len(attempts) != 1 || quota.OwnsPoolProbe(r.Home, pool, attempts[0].ID, *now) != (outcome != "pass") {
				t.Fatalf("unexpected next probe after %s", outcome)
			}
		})
	}
}
