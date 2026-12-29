package sched

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestCX40PoolProbeDispatch(t *testing.T) {
	for _, outcome := range []string{"pass", "cancel", "prompt", "quota", "failure", "pin", "objective-speed", "manual-model", "manual-spike", "resume-failure", "takeover", "terminal"} {
		t.Run(outcome, func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			if outcome == "objective-speed" {
				config := `{"channel_speed_args":{"primary":{"fast":["--effort","max"]}}}`
				if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
			}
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
			if outcome == "takeover" {
				start := r.Launch
				r.Launch = func(ctx context.Context, home, id string) (int, error) {
					_, err := start(ctx, home, id)
					check(err)
					return 0, errors.New("stale launch failure")
				}
				launch(card, "")
			} else {
				launch(card, ch.ID)
			}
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
			switch outcome {
			case "takeover":
				if a.PID <= 0 || a.Outcome != "" {
					t.Fatalf("lost live attempt: %+v", a)
				}
				return
			case "pin", "objective-speed", "manual-model", "manual-spike":
				switch outcome {
				case "objective-speed":
					obj.Channel = ch.ID
					check(db.UpdateObjective(ctx, &obj))
					check(db.SetCardSpeed(ctx, second.ID, model.SpeedFast))
					second, err = db.GetCard(ctx, second.ID)
					check(err)
				case "manual-model":
					second.Kind, second.Channel = model.KindDev, ""
					second.Model, second.ManualModel = a.Route.Model, a.Route.Model
				case "manual-spike":
					second.Kind, second.Channel, second.ManualChannel = model.KindSpike, ch.ID, ch.ID
				case "pin":
					selected := true
					candidate := model.Attempt{ID: "pinned", Card: second.ID, Route: a.Route, RouteReason: model.RouteReason{PinSelected: &selected}}
					for _, pin := range []model.Card{
						{Kind: model.KindDev, Model: a.Route.Model},
						{Kind: model.KindSpike, Channel: ch.ID},
					} {
						other := second
						other.Kind, other.Channel, other.Model = pin.Kind, pin.Channel, pin.Model
						check(db.UpdateCard(ctx, &other))
						if err := r.preparedPoolRefusal(ctx, db, other, ch, candidate); err == nil {
							t.Fatalf("prepared non-manual pin allowed: %+v", pin)
						}
						if ok, err := r.claimPoolRecheck(ctx, db, candidate); err != nil || ok {
							t.Fatalf("unexpected exemption for %+v: %v %v", pin, ok, err)
						}
					}
					second.Channel = ch.ID
				}
				check(db.UpdateCard(ctx, &second))
				if outcome == "manual-model" || outcome == "manual-spike" {
					check(db.SetManualPin(ctx, &second))
				}
				launch(second, ch.ID)
				rows, err := db.ListAttempts(ctx, second.ID)
				check(err)
				if len(rows) != 1 {
					t.Fatalf("pinned attempts=%d", len(rows))
				}
				a = rows[0]
				if outcome == "objective-speed" && (a.Route.Speed != model.SpeedFast || !quota.OwnsPoolProbe(r.Home, pool, attempts[0].ID, *now)) {
					t.Fatal("objective pin lost speed or displaced probe")
				}
				card, err = db.GetCard(ctx, second.ID)
				check(err)
				fallthrough
			case "resume-failure":
				// Restore the fixture to its prepared state before host claim.
				a.PID = 0
				check(db.UpdateAttempt(ctx, &a))
				if outcome == "resume-failure" {
					check(quota.ReleasePoolProbe(r.Home, pool, a.ID))
					r.Launch = func(context.Context, string, string) (int, error) {
						if !quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
							t.Fatal("resume did not claim probe")
						}
						return 0, errors.New("host failed")
					}
				}
				check(r.preparedPoolRefusal(ctx, db, card, ch, a))
				got, err := r.resumeAttempt(ctx, db, card, obj, &a)
				check(err)
				if outcome != "resume-failure" {
					if got != ch.ID || !quota.OwnsPoolProbe(r.Home, pool, attempts[0].ID, *now) {
						t.Fatal("pin refused or displaced probe")
					}
				} else if got != "" || a.Outcome != model.OutcomeLaunchFailed || quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
					t.Fatal("resume failed to close and release probe")
				}
				return
			}
			a.EndedAt = *now
			if outcome == "terminal" {
				card.Status = model.CardCanceled
				check(db.UpdateCard(ctx, &card))
				check(db.UpdateAttempt(ctx, &a))
				settled, err := r.settleTerminalUnavailableAttempt(ctx, db, card, a, "missing worktree")
				check(err)
				if !settled {
					t.Fatal("terminal attempt not settled")
				}
			} else if outcome == "cancel" {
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
				if ok, err := r.claimPoolRecheck(ctx, db, model.Attempt{ID: "stale", Card: second.ID, Route: a.Route}); err != nil || ok {
					t.Fatalf("stale route admitted during cooldown: %v %v", ok, err)
				}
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
