package sched

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func isolateCX07Env(t *testing.T, home string) {
	t.Helper()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
}

func writeBalanceWindows(t *testing.T, home string, db *store.Store, channelID string, now time.Time, windows []quota.SubscriptionWindow) {
	t.Helper()
	ch, err := db.GetChannel(t.Context(), channelID)
	if err != nil {
		t.Fatal(err)
	}
	s := quota.Subscription{
		Provider:   "codex",
		Source:     "codex-cli",
		State:      "known",
		CapturedAt: now,
		Windows:    windows,
	}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
}

func countEventsByType(t *testing.T, db *store.Store, entity, eventType string) int {
	t.Helper()
	events, err := db.ListEvents(t.Context(), entity)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == eventType {
			n++
		}
	}
	return n
}

func TestBalanceSystemPinRetryReroutesFirstTick(t *testing.T) {
	for _, tc := range []struct {
		name      string
		modelName string
		eventType string
		eventData string
		priorCh   string
		blockKind string // "reserve" or "inflight"
	}{
		{
			name:      "retry_backoff at reserve floor",
			modelName: "",
			eventType: "retry_backoff",
			eventData: `{"channel":"alpha","pin":""}`,
			blockKind: "reserve",
		},
		{
			name:      "auto_route failover at reserve floor",
			modelName: "workhorse",
			eventType: "auto_route",
			eventData: `{"channel":"alpha","model":"workhorse","exclude":"other","attempt":"prior-a","pin":"","model_pin":""}`,
			priorCh:   "other",
			blockKind: "reserve",
		},
		{
			name:      "pin_released replacement at reserve floor",
			modelName: "workhorse",
			eventType: eventPinReleased,
			eventData: `{"pin_channel":"dead","pin_model":"old","channel":"alpha","model":"workhorse","reason":"health"}`,
			blockKind: "reserve",
		},
		{
			name:      "retry_backoff at max_inflight",
			modelName: "",
			eventType: "retry_backoff",
			eventData: `{"channel":"alpha","pin":""}`,
			blockKind: "inflight",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := occupancyFixture(t)
			isolateCX07Env(t, r.Home)
			ctx := t.Context()

			if tc.blockKind == "reserve" {
				// remaining 0.22 - reserve 0.20 = 0.02 < cost 0.05 (at reserve floor)
				writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
			} else {
				writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
				holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
				if err := db.CreateCard(ctx, &holder); err != nil {
					t.Fatal(err)
				}
				if err := db.CreateAttempt(ctx, &model.Attempt{
					ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
					RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
					StartedAt:   now, PID: os.Getpid(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

			card := model.Card{
				ID: "sys-pin", Objective: obj, Kind: model.KindDev, Tier: model.TierT2,
				Status: model.CardReady, Channel: "alpha", Model: tc.modelName,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if tc.priorCh != "" {
				if err := db.CreateAttempt(ctx, &model.Attempt{
					ID: "prior-a", Card: card.ID, Route: model.Route{Channel: tc.priorCh, Model: "old"},
					Outcome: model.OutcomeTransport, StartedAt: now.Add(-2 * time.Minute), EndedAt: now.Add(-time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.AppendEvent(ctx, &model.Event{
				TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: tc.eventType, Data: []byte(tc.eventData),
			}); err != nil {
				t.Fatal(err)
			}

			// Verify transactional admission rejects the system-pinned route even
			// when PinSelected is true and Balance is nil.
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
			pinnedTrue := true
			if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card,
				model.Route{Channel: "alpha", Model: "workhorse"},
				model.RouteReason{PinSelected: &pinnedTrue}, now); !errors.Is(err, errPoolReservationChanged) {
				t.Fatalf("verifyPoolAdmissionTx on system pin = %v, want errPoolReservationChanged", err)
			}

			// Verify FIRST tick dispatches directly to beta with zero conflict loop and 1 worktree.
			orig := addWorktree
			worktrees := 0
			addWorktree = func(ctx context.Context, req workspace.CreateRequest) (workspace.Worktree, error) {
				worktrees++
				return orig(ctx, req)
			}
			t.Cleanup(func() { addWorktree = orig })

			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			attempts, err := db.ListAttempts(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			var dispatched *model.Attempt
			for i := range attempts {
				if attempts[i].ID != "prior-a" {
					dispatched = &attempts[i]
				}
			}
			if dispatched == nil || dispatched.Route.Channel != "beta" {
				t.Fatalf("expected first-tick dispatch to beta, got attempts=%+v", attempts)
			}
			if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
				t.Fatalf("expected 0 route_balance_admission_conflict events, got %d", conflicts)
			}
			if worktrees != 1 {
				t.Fatalf("expected exactly 1 worktree creation (no refusal thrash), got %d", worktrees)
			}
		})
	}
}

func TestBalanceSavedRouteRespectsReserveAndMaxInflight(t *testing.T) {
	t.Run("saved route at reserve floor reroutes on first tick and rejects in tx", func(t *testing.T) {
		r, db, obj, now := occupancyFixture(t)
		isolateCX07Env(t, r.Home)
		ctx := t.Context()

		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
		writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

		card := model.Card{ID: "saved-c", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: model.EventLaunchFailed,
			Data: []byte(`{"channel":"alpha","model":"workhorse"}`),
		}); err != nil {
			t.Fatal(err)
		}

		// Direct tx check with the saved-route shape (Balance == nil).
		channels, err := db.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
		pinnedFalse := false
		savedReason := model.RouteReason{
			PinSelected: &pinnedFalse,
			Candidates:  []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}},
		}
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card,
			model.Route{Channel: "alpha", Model: "workhorse"}, savedReason, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("verifyPoolAdmissionTx on saved route at reserve floor = %v, want errPoolReservationChanged", err)
		}

		// First tick reroutes to beta without refusal loop.
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		got := subscriptionAttempt(t, db, card.ID)
		if got.Route.Channel != "beta" {
			t.Fatalf("saved route at reserve floor dispatched to %+v, want beta", got.Route)
		}
		if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
			t.Fatalf("expected 0 conflict events, got %d", conflicts)
		}
	})

	t.Run("saved route respects max_inflight in selection and tx", func(t *testing.T) {
		r, db, obj, now := occupancyFixture(t)
		isolateCX07Env(t, r.Home)
		ctx := t.Context()

		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
		writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

		holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
		if err := db.CreateCard(ctx, &holder); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   now, PID: os.Getpid(),
		}); err != nil {
			t.Fatal(err)
		}

		card := model.Card{ID: "saved-inflight", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: model.EventLaunchFailed,
			Data: []byte(`{"channel":"alpha","model":"workhorse"}`),
		}); err != nil {
			t.Fatal(err)
		}

		channels, err := db.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card,
			model.Route{Channel: "alpha", Model: "workhorse"},
			model.RouteReason{Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}}}, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("verifyPoolAdmissionTx on saved route at max_inflight = %v, want errPoolReservationChanged", err)
		}

		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		got := subscriptionAttempt(t, db, card.ID)
		if got.Route.Channel != "beta" {
			t.Fatalf("saved route at max_inflight dispatched to %+v, want beta", got.Route)
		}
		if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
			t.Fatalf("expected 0 conflict events, got %d", conflicts)
		}
	})
}

func TestHeldReviewBalanceAdmissionRespectsReserveAndMaxInflight(t *testing.T) {
	t.Run("held review pinned by review hold waits at reserve floor and rejects in tx", func(t *testing.T) {
		r, db, objID, now := occupancyFixture(t)
		isolateCX07Env(t, r.Home)
		ctx := t.Context()

		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
		writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

		dev := model.Card{ID: "dev-subj", Objective: objID, Kind: model.KindDev, Title: "dev", Status: model.CardReviewing}
		if err := db.CreateCard(ctx, &dev); err != nil {
			t.Fatal(err)
		}
		// Match production dev_apply.go: held review carries holdChannel/holdModel
		// on card.Channel/card.Model AND ReviewHold in card.Body.
		review := model.Card{
			ID: "held-rv", Objective: objID, Kind: model.KindReview, Tier: model.TierT2,
			Status: model.CardReady, Channel: "alpha", Model: "workhorse",
			Body: loop.AppendReviewHold("review body", model.TierT2, "alpha", "workhorse"),
			Deps: []string{dev.ID},
		}
		if err := db.CreateCard(ctx, &review); err != nil {
			t.Fatal(err)
		}
		channels, err := db.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := db.ListPositioning(ctx)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}

		// Selection time: held review must wait (ErrNoCandidate, settled == false),
		// NOT breach reserve and NOT settle needs_input.
		_, _, _, settled, err := r.chooseHeldReviewRoute(ctx, db, review, obj, channels, pos, nil, nil, model.TierT2)
		if settled || !errors.Is(err, route.ErrNoCandidate) {
			t.Fatalf("chooseHeldReviewRoute at reserve floor: settled=%v err=%v, want settled=false ErrNoCandidate", settled, err)
		}
		stored, err := db.GetCard(ctx, review.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Status != model.CardReady {
			t.Fatalf("held review at reserve floor changed status to %s, want ready", stored.Status)
		}

		// Transactional admission must also refuse with errPoolReservationChanged.
		policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
		pinnedTrue := true
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, review,
			model.Route{Channel: "alpha", Model: "workhorse"},
			model.RouteReason{PinSelected: &pinnedTrue, Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}}}, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("verifyPoolAdmissionTx on held review at reserve floor = %v, want errPoolReservationChanged", err)
		}
	})

	t.Run("held review respects max_inflight in selection and tx", func(t *testing.T) {
		r, db, objID, now := occupancyFixture(t)
		isolateCX07Env(t, r.Home)
		ctx := t.Context()

		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
		writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

		holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
		if err := db.CreateCard(ctx, &holder); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   now, PID: os.Getpid(),
		}); err != nil {
			t.Fatal(err)
		}

		review := model.Card{
			ID: "held-rv-inflight", Objective: objID, Kind: model.KindReview, Tier: model.TierT2,
			Status: model.CardReady, Channel: "alpha", Model: "workhorse",
			Body: loop.AppendReviewHold("review body", model.TierT2, "alpha", "workhorse"),
		}
		if err := db.CreateCard(ctx, &review); err != nil {
			t.Fatal(err)
		}
		channels, err := db.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := db.ListPositioning(ctx)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}

		_, _, _, settled, err := r.chooseHeldReviewRoute(ctx, db, review, obj, channels, pos, nil, nil, model.TierT2)
		if settled || !errors.Is(err, route.ErrNoCandidate) {
			t.Fatalf("chooseHeldReviewRoute at max_inflight: settled=%v err=%v, want settled=false ErrNoCandidate", settled, err)
		}

		policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
		pinnedTrue := true
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, review,
			model.Route{Channel: "alpha", Model: "workhorse"},
			model.RouteReason{PinSelected: &pinnedTrue, Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}}}, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("verifyPoolAdmissionTx on held review at max_inflight = %v, want errPoolReservationChanged", err)
		}
	})
}

func TestHeldReviewWaitsWhenConcurrencyMasksBalance(t *testing.T) {
	for _, limit := range []string{"max_inflight", "reserve"} {
		t.Run(limit, func(t *testing.T) {
			r, db, objID, now := occupancyFixture(t)
			isolateCX07Env(t, r.Home)
			ctx := t.Context()
			alpha, err := db.GetChannel(ctx, "alpha")
			if err != nil {
				t.Fatal(err)
			}
			alpha.Concurrency = 1
			if err := db.UpdateChannel(ctx, &alpha); err != nil {
				t.Fatal(err)
			}
			beta, err := db.GetChannel(ctx, "beta")
			if err != nil {
				t.Fatal(err)
			}
			beta.Health = model.HealthAuthFailed
			if err := db.UpdateChannel(ctx, &beta); err != nil {
				t.Fatal(err)
			}
			if limit == "reserve" {
				writeOccupancyConfig(t, r.Home, false)
				writeBalanceWindow(t, r.Home, db, alpha.ID, "alpha-week", now, 0.22)
			}

			holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT2,
				Channel: alpha.ID, Status: model.CardRunning}
			review := model.Card{ID: "tier-only-review", Objective: objID, Kind: model.KindReview, Tier: model.TierT2,
				Status: model.CardReady, Body: loop.AppendReviewHold("held", model.TierT2, "", "")}
			for _, card := range []*model.Card{&holder, &review} {
				if err := db.CreateCard(ctx, card); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.CreateAttempt(ctx, &model.Attempt{ID: "holder-attempt", Card: holder.ID,
				Route: model.Route{Channel: alpha.ID, Model: "workhorse"}, StartedAt: now, PID: os.Getpid()}); err != nil {
				t.Fatal(err)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetCard(ctx, review.ID)
			if err != nil || got.Status != model.CardReady {
				t.Fatalf("held review status = %s, err = %v, want ready", got.Status, err)
			}
			if questions, err := db.ListQuestions(ctx, objID); err != nil || len(questions) != 0 {
				t.Fatalf("questions = %+v, err = %v, want none", questions, err)
			}
		})
	}
}

func TestBalanceChannelOnlyPinAcrossSiblingPools(t *testing.T) {
	for _, tc := range []struct {
		name       string
		pin        string
		requires   []string
		sameFamily bool
		poolBlock  bool
		single     bool
		fullFirst  bool
		autoRoute  bool
		wantModel  string
	}{
		{name: "card channel switches at reserve", wantModel: "model-b"},
		{name: "internal channel switches at reserve", pin: "internal", wantModel: "model-b"},
		{name: "manual channel without exec switches at max inflight", pin: "manual", requires: []string{"exec"}, fullFirst: true, wantModel: "model-b"},
		{name: "manual channel without exec keeps first model", pin: "manual", requires: []string{"exec"}, wantModel: "model-a"},
		{name: "manual channel without exec refuses at reserve", pin: "manual", requires: []string{"exec"}, single: true},
		{name: "manual same-family review switches at reserve", pin: "manual", sameFamily: true, wantModel: "model-b"},
		{name: "manual same-family review keeps first model", pin: "manual", sameFamily: true, wantModel: "model-a"},
		{name: "manual same-family review refuses at max inflight", pin: "manual", sameFamily: true, single: true, fullFirst: true},
		{name: "manual channel with pool block switches at reserve", pin: "manual", poolBlock: true, wantModel: "model-b"},
		{name: "manual channel with pool block keeps first model", pin: "manual", poolBlock: true, wantModel: "model-a"},
		{name: "manual channel with pool block refuses at reserve", pin: "manual", poolBlock: true, single: true},
		{name: "card channel with pool block switches at max inflight", poolBlock: true, fullFirst: true, wantModel: "model-b"},
		{name: "card channel with pool block keeps first model", poolBlock: true, wantModel: "model-a"},
		{name: "card channel with pool block refuses at max inflight", poolBlock: true, single: true, fullFirst: true},
		{name: "objective channel with pool block switches at reserve", pin: "objective", poolBlock: true, wantModel: "model-b"},
		{name: "objective channel with pool block keeps first model", pin: "objective", poolBlock: true, wantModel: "model-a"},
		{name: "objective channel with pool block refuses at reserve", pin: "objective", poolBlock: true, single: true},
		{name: "automatic model on legacy channel switches at reserve", autoRoute: true, wantModel: "model-b"},
		{name: "automatic model on legacy channel refuses at max inflight", autoRoute: true, single: true, fullFirst: true},
		{name: "automatic model on manual channel switches at max inflight", pin: "manual", autoRoute: true, fullFirst: true, wantModel: "model-b"},
		{name: "automatic model on manual channel refuses at reserve", pin: "manual", autoRoute: true, single: true},
		{name: "automatic model on objective channel switches at reserve", pin: "objective", autoRoute: true, wantModel: "model-b"},
		{name: "automatic model on objective channel refuses at max inflight", pin: "objective", autoRoute: true, single: true, fullFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, objID, nowPtr := subscriptionDispatch(t)
			isolateCX07Env(t, r.Home)
			now := *nowPtr
			ctx := t.Context()

			shared := model.Channel{
				ID: "shared", Runner: model.RunnerFake, Family: "shared", SourceGroup: "shared",
				Models: []string{"model-a", "model-b"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT2,
			}
			if tc.single {
				shared.Models = shared.Models[:1]
			}
			if err := db.CreateChannel(ctx, &shared); err != nil {
				t.Fatal(err)
			}
			for i, name := range shared.Models {
				row := model.Positioning{
					ID: "pos-" + name, Model: name, Family: shared.Family, Tiers: []model.Tier{model.TierT2}, Preference: i + 1,
				}
				if name == "model-b" {
					row.Family = "sibling"
					row.Capabilities = []string{"exec"}
				}
				if err := db.CreatePositioning(ctx, &row); err != nil {
					t.Fatal(err)
				}
			}

			firstRemain, secondRemain := 0.22, 0.80
			if tc.wantModel == "model-a" {
				firstRemain, secondRemain = secondRemain, firstRemain
			}
			if tc.fullFirst {
				firstRemain = 0.80
				holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Status: model.CardRunning}
				if err := db.CreateCard(ctx, &holder); err != nil {
					t.Fatal(err)
				}
				if err := db.CreateAttempt(ctx, &model.Attempt{
					ID: "holder-attempt", Card: holder.ID, Route: model.Route{Channel: shared.ID, Model: "model-a"},
					StartedAt: now, PID: os.Getpid(),
				}); err != nil {
					t.Fatal(err)
				}
			}
			writeBalanceWindows(t, r.Home, db, "shared", now, []quota.SubscriptionWindow{
				{ID: "win-a", Period: "weekly", Name: "win-a", Remaining: &firstRemain, ResetAt: now.Add(48 * time.Hour), WindowMinutes: 10080},
				{ID: "win-b", Period: "weekly", Name: "win-b", Remaining: &secondRemain, ResetAt: now.Add(48 * time.Hour), WindowMinutes: 10080},
			})

			cfg := map[string]any{
				"schedules": []any{},
				"subscription_routing": map[string]any{
					"balance": map[string]any{
						"mode": "balanced",
						"pools": []any{
							map[string]any{
								"id": "pool-a", "weight": 4, "max_inflight": 1,
								"match":   map[string]any{"channels": []string{"shared"}, "models": []string{"model-a"}},
								"windows": []any{map[string]any{"id": "win-a", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
							},
							map[string]any{
								"id": "pool-b", "weight": 1, "max_inflight": 1,
								"match":   map[string]any{"channels": []string{"shared"}, "models": []string{"model-b"}},
								"windows": []any{map[string]any{"id": "win-b", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
							},
						},
					},
				},
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}

			card := model.Card{
				ID: "ch-only", Objective: objID, Kind: model.KindDev, Tier: model.TierT2,
				Status: model.CardReady, Channel: "shared", Model: "",
			}
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.pin {
			case "manual":
				card.ManualChannel = shared.ID
			case "objective":
				card.Channel = ""
				obj.Channel = shared.ID
				if err := db.UpdateObjective(ctx, &obj); err != nil {
					t.Fatal(err)
				}
			}
			card.Requires = tc.requires
			if tc.sameFamily {
				card.Kind, card.AuthorFamily = model.KindReview, shared.Family
				ctx = context.WithValue(ctx, reviewRoutingKey{}, route.ReviewRouting{Mode: route.RequireDifferent})
			}
			if tc.poolBlock {
				pool := quota.PoolForChannel(r.Home, shared)
				if err := quota.ObserveModelExhaustion(r.Home, pool, "model-a", now, now.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				policy := r.poolPolicy(ctx, []model.Channel{shared})
				if !policy.PoolBlocked(shared.ID, "model-a") {
					t.Fatal("fixture did not block the first model")
				}
			}
			if tc.autoRoute {
				card.Channel, card.Model = shared.ID, "model-a"
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if tc.autoRoute {
				userPin := shared.ID
				if tc.pin == "objective" {
					userPin = ""
				}
				data, err := json.Marshal(map[string]string{"channel": shared.ID, "model": card.Model, "pin": userPin})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{
					TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: "auto_route", Data: data,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pin == "internal" {
				if err := db.AppendEvent(ctx, &model.Event{
					TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: "retry_backoff",
					Data: []byte(`{"channel":"shared","pin":""}`),
				}); err != nil {
					t.Fatal(err)
				}
			}

			if tc.single {
				pos, err := db.ListPositioning(ctx)
				if err != nil {
					t.Fatal(err)
				}
				_, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{shared}, pos, nil, nil, "")
				wantReason := route.ReasonBalanceReserve
				if tc.fullFirst {
					wantReason = route.ReasonPoolConcurrency
				}
				if settled || !errors.Is(err, route.ErrNoCandidate) ||
					len(reason.Filtered) != 1 || reason.Filtered[0].Reason != wantReason {
					t.Errorf("route selection: settled=%t, filters=%+v, err=%v, want ErrNoCandidate with %s", settled, reason.Filtered, err, wantReason)
				}
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.single {
				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				attempts, err := db.ListAttempts(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(attempts) != 0 {
					t.Errorf("full channel pin created %d attempts, want zero", len(attempts))
				}
			} else {
				got := subscriptionAttempt(t, db, card.ID)
				if got.Route.Channel != shared.ID || got.Route.Model != tc.wantModel {
					t.Errorf("channel-only pin dispatched %+v, want %s/%s", got.Route, shared.ID, tc.wantModel)
				}
			}
			if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
				t.Fatalf("expected 0 conflict events, got %d", conflicts)
			}
		})
	}
}

func TestVerifyPoolAdmissionTxDefaultTierRespectsEligibleTiers(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	ctx := t.Context()

	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode":           "balanced",
				"eligible_tiers": []string{"T2"},
				"pools": []any{
					map[string]any{
						"id": "alpha", "weight": 1, "max_inflight": 1,
						"match":   map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	// Pool at reserve floor: 0.22 - 0.20 = 0.02 < 0.05.
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)

	card := model.Card{ID: "default-tier", Objective: obj, Kind: model.KindDev, Tier: model.TierNone, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	rt := model.Route{Channel: "alpha", Model: "workhorse"}
	reason := model.RouteReason{Balance: &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"}}

	if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reason, now); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("default-tier dev card with EligibleTiers=[T2] at reserve floor: err=%v, want errPoolReservationChanged", err)
	}

	// Also verify max_inflight is enforced when pool is above reserve floor.
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
	holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &holder); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "holder-a", Card: holder.ID, Route: rt, StartedAt: now, PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge = r.liveBalanceAdmissionConfig(channels)
	if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reason, now); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("default-tier dev card with EligibleTiers=[T2] at max_inflight: err=%v, want errPoolReservationChanged", err)
	}
}

func TestVerifyPoolAdmissionTxClassifiedAndResearchCostByTier(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	ctx := t.Context()

	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode":           "balanced",
				"eligible_tiers": []string{"T1", "T2"},
				"pools": []any{
					map[string]any{
						"id": "alpha", "weight": 1, "max_inflight": 2,
						"match": map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{
							"id": "alpha-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.02,
							"cost_by_tier": map[string]float64{"T1": 0.12, "T2": 0.04, "T3": 0.02},
						}},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	// Remaining 0.28 -> available 0.08: sufficient for T2 (0.04), insufficient for T1 (0.12).
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.28)
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	rt := model.Route{Channel: "alpha", Model: "workhorse"}

	t.Run("classified T1 card with empty card.Tier uses SelectedTier cost_by_tier", func(t *testing.T) {
		card := model.Card{ID: "cls-t1", Objective: obj, Kind: model.KindDev, Tier: model.TierNone, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		reason := model.RouteReason{
			Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT1}},
			Balance:    &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"},
		}
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reason, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("classified T1 card (cost 0.12 > avail 0.08): err=%v, want errPoolReservationChanged", err)
		}
	})

	t.Run("borrowed T1 tier uses cost_by_tier[T1]", func(t *testing.T) {
		card := model.Card{ID: "borrowed-t1", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		reason := model.RouteReason{
			RequestedTier: model.TierT2,
			ActualTier:    model.TierT1,
			Candidates:    []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT1}},
			Balance:       &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"},
		}
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reason, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("borrowed T1 card (cost 0.12 > avail 0.08): err=%v, want errPoolReservationChanged", err)
		}
	})

	t.Run("clamped research T1->T2 aligns cost_by_tier with selection", func(t *testing.T) {
		card := model.Card{ID: "res-clamped", Objective: obj, Kind: model.KindResearch, Tier: model.TierT1, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		// With or without Candidates populated, research T1 clamps to T2 (cost 0.04 <= avail 0.08).
		reasonNoCands := model.RouteReason{Balance: &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"}}
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reasonNoCands, now); err != nil {
			t.Fatalf("clamped research T1->T2 (cost 0.04 <= avail 0.08) unexpectedly refused: %v", err)
		}
		// Now drop remaining to 0.22 (avail 0.02 < cost_by_tier[T2]=0.04) and restrict eligible_tiers to [T2].
		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
		policy2, maxAge2 := r.liveBalanceAdmissionConfig(channels)
		policy2.Balance.EligibleTiers = []string{"T2"}
		if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy2, maxAge2, card, rt, reasonNoCands, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("clamped research T1->T2 with EligibleTiers=[T2] at reserve floor: err=%v, want errPoolReservationChanged", err)
		}
	})
}

func TestVerifyPoolAdmissionTxFallbackMaxInflight(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	ctx := t.Context()

	fbCh := model.Channel{
		ID: "fb", Runner: model.RunnerFake, Family: "fb", SourceGroup: "fb",
		Models: []string{"fallback-m"}, Health: model.HealthOK, Concurrency: 4, Tier: model.TierT2,
	}
	if err := db.CreateChannel(ctx, &fbCh); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode": "balanced",
				"pools": []any{
					map[string]any{
						"id": "fb-pool", "weight": 1, "max_inflight": 1, "unknown_policy": "fallback_only",
						"match":   map[string]any{"channels": []string{"fb"}, "models": []string{"fallback-m"}},
						"windows": []any{map[string]any{"id": "fb-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	db2, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)

	cardA := model.Card{ID: "fb-a", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	cardB := model.Card{ID: "fb-b", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &cardA); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &cardB); err != nil {
		t.Fatal(err)
	}

	rt := model.Route{Channel: "fb", Model: "fallback-m"}
	// Fallback record has Applied: false, FallbackReason: known_pools_unavailable.
	reason := model.RouteReason{
		Candidates: []model.RouteCandidate{{Channel: "fb", Model: "fallback-m", Tier: model.TierT2}},
		Balance: &model.BalanceRecord{
			Version: "v1", Mode: "balanced", Applied: false,
			FallbackReason: "known_pools_unavailable", ChosenPool: "fb-pool", Confidence: "unknown",
		},
	}

	stores := []*store.Store{db, db2}
	cards := []model.Card{cardA, cardB}
	errs := make([]error, 2)
	started := make([]bool, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := range 2 {
		go func(i int) {
			defer wg.Done()
			errs[i] = stores[i].WithWriteTx(ctx, func(tx context.Context) error {
				if err := r.verifyPoolAdmissionTx(tx, stores[i], channels, policy, reserveMaxAge, cards[i], rt, reason, now); err != nil {
					return err
				}
				attempt := model.Attempt{ID: "att-" + cards[i].ID, Card: cards[i].ID, Route: rt, RouteReason: reason, StartedAt: now}
				if err := stores[i].CreateAttempt(tx, &attempt); err != nil {
					return err
				}
				started[i] = true
				return nil
			})
		}(i)
	}
	wg.Wait()

	okCount, refusedCount := 0, 0
	for i := range 2 {
		if errs[i] == nil && started[i] {
			okCount++
		} else if errors.Is(errs[i], errPoolReservationChanged) {
			refusedCount++
		} else {
			t.Fatalf("fallback writer %d: started=%v err=%v", i, started[i], errs[i])
		}
	}
	if okCount != 1 || refusedCount != 1 {
		t.Fatalf("fallback concurrent admission: want 1 admit and 1 refuse, got ok=%d refused=%d errs=%v", okCount, refusedCount, errs)
	}
}

func TestBalanceAdmissionNoLoadConfigInsideWriteTx(t *testing.T) {
	home := t.TempDir()
	isolateCX07Env(t, home)

	forbidden := map[string]bool{
		"LoadConfig":                  true,
		"liveBalancePolicy":           true,
		"liveBalanceAdmissionConfig":  true,
		"reserveMaxAge":               true,
		"projectBalanceOccupancyLive": true,
	}

	fset := token.NewFileSet()
	// 1. Verify no WithWriteTx closure in loop.go or strict_admission.go calls disk config loaders.
	for _, filename := range []string{"loop.go", "strict_admission.go"} {
		file, err := parser.ParseFile(fset, filename, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "WithWriteTx" {
					return true
				}
				for _, arg := range call.Args {
					ast.Inspect(arg, func(inner ast.Node) bool {
						innerCall, ok := inner.(*ast.CallExpr)
						if !ok {
							return true
						}
						if innerSel, ok := innerCall.Fun.(*ast.SelectorExpr); ok && forbidden[innerSel.Sel.Name] {
							t.Errorf("%s:%s calls %s inside WithWriteTx at %s", filename, fn.Name.Name, innerSel.Sel.Name, fset.Position(innerCall.Pos()))
						}
						return true
					})
				}
				return true
			})
		}
	}

	// 2. Verify verifyPoolAdmissionTx and projectBalanceOccupancyLiveWithMaxAge never read config from disk.
	balFile, err := parser.ParseFile(fset, "balance.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checked := map[string]bool{}
	for _, decl := range balFile.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if fn.Name.Name != "verifyPoolAdmissionTx" && fn.Name.Name != "projectBalanceOccupancyLiveWithMaxAge" {
			continue
		}
		checked[fn.Name.Name] = true
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && forbidden[sel.Sel.Name] {
				t.Errorf("balance.go:%s calls %s at %s", fn.Name.Name, sel.Sel.Name, fset.Position(call.Pos()))
			}
			return true
		})
	}
	for _, want := range []string{"verifyPoolAdmissionTx", "projectBalanceOccupancyLiveWithMaxAge"} {
		if !checked[want] {
			t.Fatalf("%s not found in balance.go", want)
		}
	}

	// 3. Runtime check: after preloading config before WithWriteTx, deleting config.json
	// does not affect verifyPoolAdmissionTx inside the write transaction.
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	if err := os.Remove(filepath.Join(r.Home, "config.json")); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "nodisk", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		return r.verifyPoolAdmissionTx(tx, db, channels, policy, reserveMaxAge, card,
			model.Route{Channel: "alpha", Model: "workhorse"},
			model.RouteReason{Balance: &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"}}, now)
	})
	if !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("verifyPoolAdmissionTx after removing config.json = %v, want errPoolReservationChanged", err)
	}
}

func TestLaunchRouteSavedNonReviewBorrowedT1EnforcesT1OnlyBalanceAdmission(t *testing.T) {
	r, db, objID, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	ctx := t.Context()

	// Replace positioning so alpha offers ONLY a T1 model and beta offers ONLY a T1 model,
	// forcing a T2 dev card to borrow T1.
	t1Alpha := model.Channel{
		ID: "t1-alpha", Runner: model.RunnerFake, Family: "t1-alpha", SourceGroup: "t1-alpha",
		Models: []string{"m-t1-a"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT1,
	}
	t1Beta := model.Channel{
		ID: "t1-beta", Runner: model.RunnerFake, Family: "t1-beta", SourceGroup: "t1-beta",
		Models: []string{"m-t1-b"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT1,
	}
	for _, ch := range []model.Channel{t1Alpha, t1Beta} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{
			ID: "pos-" + ch.ID, Model: ch.Models[0], Family: ch.Family, Tiers: []model.Tier{model.TierT1}, Preference: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Only T1 enables balance! A T2 request that borrowed T1 MUST NOT bypass admission.
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode":           "balanced",
				"eligible_tiers": []string{"T1"},
				"pools": []any{
					map[string]any{
						"id": "pool-t1-alpha", "weight": 4, "max_inflight": 1,
						"match":   map[string]any{"channels": []string{"t1-alpha"}},
						"windows": []any{map[string]any{"id": "t1a-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
					},
					map[string]any{
						"id": "pool-t1-beta", "weight": 1, "max_inflight": 2,
						"match":   map[string]any{"channels": []string{"t1-beta"}, "models": []string{"m-t1-b"}},
						"windows": []any{map[string]any{"id": "t1b-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}

	// t1-alpha is at reserve floor (0.22 - 0.20 = 0.02 < 0.05); t1-beta is healthy.
	writeBalanceWindow(t, r.Home, db, "t1-alpha", "t1a-week", now, 0.22)
	writeBalanceWindow(t, r.Home, db, "t1-beta", "t1b-week", now, 0.80)

	t.Run("saved borrowed T1 route at reserve floor refuses single-pool and reroutes when alternate exists", func(t *testing.T) {
		card := model.Card{ID: "dev-t2-saved", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: model.EventLaunchFailed,
			Data: []byte(`{"channel":"t1-alpha","model":"m-t1-a"}`),
		}); err != nil {
			t.Fatal(err)
		}

		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := db.ListPositioning(ctx)
		if err != nil {
			t.Fatal(err)
		}

		// With only t1-alpha in the candidate set, reuseSavedRoute must refuse (ErrNoCandidate), NOT launch!
		if _, _, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "t1-alpha", Model: "m-t1-a"}, []model.Channel{t1Alpha}, pos, nil, nil, ""); settled || !errors.Is(err, route.ErrNoCandidate) {
			t.Fatalf("reuseSavedRoute single full T1 pool: settled=%v err=%v, want settled=false ErrNoCandidate", settled, err)
		}

		// With t1-beta also available, reuseSavedRoute reroutes to t1-beta.
		rt, reason, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "t1-alpha", Model: "m-t1-a"}, []model.Channel{t1Alpha, t1Beta}, pos, nil, nil, "")
		if err != nil || settled || rt.Channel != "t1-beta" {
			t.Fatalf("reuseSavedRoute with healthy alternate: rt=%+v settled=%v err=%v reason=%+v", rt, settled, err, reason)
		}

		// Even if t1-alpha has quota headroom during selection, its returned Reason must carry Tier=T1
		// so verifyPoolAdmissionTx enforces T1 admission inside the write transaction.
		writeBalanceWindow(t, r.Home, db, "t1-alpha", "t1a-week", now, 0.80)
		r.balanceOccReady = false
		rt, reason, _, settled, err = r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "t1-alpha", Model: "m-t1-a"}, []model.Channel{t1Alpha}, pos, nil, nil, "")
		if err != nil || settled || rt != (model.Route{Channel: "t1-alpha", Model: "m-t1-a"}) {
			t.Fatalf("reuseSavedRoute healthy: rt=%+v settled=%v err=%v", rt, settled, err)
		}
		if gotTier := reason.SelectedTier(rt); gotTier != model.TierT1 {
			t.Fatalf("reuseSavedRoute returned SelectedTier=%s, want T1", gotTier)
		}
		// Now drop t1-alpha to reserve floor right before tx admission.
		writeBalanceWindow(t, r.Home, db, "t1-alpha", "t1a-week", now, 0.22)
		policy, reserveMaxAge := r.liveBalanceAdmissionConfig([]model.Channel{t1Alpha})
		if err := r.verifyPoolAdmissionTx(ctx, db, []model.Channel{t1Alpha}, policy, reserveMaxAge, card, rt, reason, now); !errors.Is(err, errPoolReservationChanged) {
			t.Fatalf("verifyPoolAdmissionTx on borrowed T1 saved route = %v, want errPoolReservationChanged", err)
		}
	})

	t.Run("auto_route borrowed T1 is checked before launch and during admission", func(t *testing.T) {
		card := model.Card{ID: "dev-auto-t1", Objective: objID, Kind: model.KindDev, Tier: model.TierT2,
			Status: model.CardReady, Channel: t1Alpha.ID, Model: t1Alpha.Models[0]}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "auto-prior", Card: card.ID, Route: model.Route{Channel: "failed", Model: "old"},
			Outcome: model.OutcomeNoOutput, StartedAt: now.Add(-2 * time.Minute), EndedAt: now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS: now.Add(-time.Second), Entity: "card:" + card.ID, Type: "auto_route",
			Data: []byte(`{"channel":"t1-alpha","model":"m-t1-a","exclude":"failed","attempt":"auto-prior","pin":"","model_pin":""}`),
		}); err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := db.ListPositioning(ctx)
		if err != nil {
			t.Fatal(err)
		}
		channels := []model.Channel{t1Alpha, t1Beta}
		selectRoute := func(remaining float64) (model.Route, model.RouteReason) {
			t.Helper()
			writeBalanceWindow(t, r.Home, db, t1Alpha.ID, "t1a-week", now, remaining)
			r.balanceOccReady = false
			rt, reason, _, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
			if settled || err != nil || reason.SelectedTier(rt) != model.TierT1 {
				t.Fatalf("auto_route: route=%+v tier=%s settled=%v err=%v, want T1 route", rt, reason.SelectedTier(rt), settled, err)
			}
			return rt, reason
		}
		if rt, _ := selectRoute(0.22); rt.Channel != t1Beta.ID {
			t.Fatalf("pool at reserve floor should reroute, got %+v", rt)
		}
		rt, reason := selectRoute(0.80)
		if rt.Channel != t1Alpha.ID {
			t.Fatalf("healthy automatic pin should be kept, got %+v", rt)
		}
		verifyRefusal := func() {
			t.Helper()
			policy, maxAge := r.liveBalanceAdmissionConfig(channels)
			err := db.WithWriteTx(ctx, func(tx context.Context) error {
				return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, card, rt, reason, now)
			})
			if !errors.Is(err, errPoolReservationChanged) {
				t.Fatalf("transaction should reject borrowed T1 after capacity changes: %v", err)
			}
		}
		writeBalanceWindow(t, r.Home, db, t1Alpha.ID, "t1a-week", now, 0.22)
		verifyRefusal()
		holder := model.Card{ID: "t1-holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT1, Status: model.CardRunning}
		if err := db.CreateCard(ctx, &holder); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{ID: "t1-holder-a", Card: holder.ID, Route: rt, StartedAt: now}); err != nil {
			t.Fatal(err)
		}
		writeBalanceWindow(t, r.Home, db, t1Alpha.ID, "t1a-week", now, 0.80)
		verifyRefusal()
		if rt, _ := selectRoute(0.80); rt.Channel != t1Beta.ID {
			t.Fatalf("pool at max_inflight should reroute, got %+v", rt)
		}
	})

	t.Run("unrecoverable saved non-review route re-selects cleanly", func(t *testing.T) {
		card := model.Card{ID: "dev-t2-stale", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		// Add a T2 model on beta; saved route points to t1-alpha with a model absent from positioning.
		t2Beta := model.Channel{
			ID: "t2-beta", Runner: model.RunnerFake, Family: "t2-beta", SourceGroup: "t2-beta",
			Models: []string{"m-t2-b"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT2,
		}
		if err := db.CreateChannel(ctx, &t2Beta); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{
			ID: "pos-t2-beta", Model: "m-t2-b", Family: "t2-beta", Tiers: []model.Tier{model.TierT2}, Preference: 1,
		}); err != nil {
			t.Fatal(err)
		}
		unlisted := t1Alpha
		unlisted.Models = []string{"removed-from-pos"}
		if err := db.UpdateChannel(ctx, &unlisted); err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := db.ListPositioning(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rt, _, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "t1-alpha", Model: "removed-from-pos"}, []model.Channel{unlisted, t2Beta}, pos, nil, nil, "")
		if err != nil || settled || rt.Channel != "t2-beta" || rt.Model != "m-t2-b" {
			t.Fatalf("unrecoverable saved route should re-select t2-beta/m-t2-b, got rt=%+v settled=%v err=%v", rt, settled, err)
		}
		balance := cfg["subscription_routing"].(map[string]any)["balance"].(map[string]any)
		balance["mode"] = "off"
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
		saved := model.Route{Channel: unlisted.ID, Model: unlisted.Models[0]}
		rt, _, _, settled, err = r.reuseSavedRoute(ctx, db, card, obj, saved, []model.Channel{unlisted, t2Beta}, pos, nil, nil, "")
		if err != nil || settled || rt != saved {
			t.Fatalf("balance off should preserve healthy saved route, got rt=%+v settled=%v err=%v", rt, settled, err)
		}

	})
}

func TestLaunchRouteUserChannelOnlyPinEnforcesPoolAdmissionAndPreservesChannelLimit(t *testing.T) {
	t.Run("full single-model user channel-only pin refuses launch and preserves channel limit", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			objChannel  string
			cardChannel string
			manualCh    string
		}{
			{name: "card channel pin", cardChannel: "alpha"},
			{name: "manual card channel pin", cardChannel: "alpha", manualCh: "alpha"},
			{name: "objective channel pin", objChannel: "alpha"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r, db, objID, now := occupancyFixture(t)
				isolateCX07Env(t, r.Home)
				ctx := t.Context()

				// alpha is at max_inflight=1; beta is healthy and free.
				writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
				writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

				holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
				if err := db.CreateCard(ctx, &holder); err != nil {
					t.Fatal(err)
				}
				if err := db.CreateAttempt(ctx, &model.Attempt{
					ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
					RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
					StartedAt:   now, PID: os.Getpid(),
				}); err != nil {
					t.Fatal(err)
				}

				if tc.objChannel != "" {
					obj, err := db.GetObjective(ctx, objID)
					if err != nil {
						t.Fatal(err)
					}
					obj.Channel = tc.objChannel
					if err := db.UpdateObjective(ctx, &obj); err != nil {
						t.Fatal(err)
					}
				}

				card := model.Card{
					ID: "user-ch-only", Objective: objID, Kind: model.KindDev, Tier: model.TierT2,
					Status: model.CardReady, Channel: tc.cardChannel, ManualChannel: tc.manualCh,
				}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}

				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}

				// Must NOT launch on full alpha AND must NOT escape channel limit to beta.
				attempts, err := db.ListAttempts(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(attempts) != 0 {
					t.Fatalf("full channel-only pin created attempts %+v, want 0", attempts)
				}
				stored, err := db.GetCard(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				if stored.Channel != tc.cardChannel || stored.Status != model.CardReady {
					t.Fatalf("channel-only pin mutated card=%+v, want Channel=%q Status=ready", stored, tc.cardChannel)
				}

				// Direct transactional check must also refuse channel-only pin when pool is full.
				channels, err := db.ListChannels(ctx)
				if err != nil {
					t.Fatal(err)
				}
				policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
				pinnedTrue := true
				if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card,
					model.Route{Channel: "alpha", Model: "workhorse"},
					model.RouteReason{PinSelected: &pinnedTrue, Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}}}, now); !errors.Is(err, errPoolReservationChanged) {
					t.Fatalf("verifyPoolAdmissionTx on channel-only pin = %v, want errPoolReservationChanged", err)
				}
			})
		}
	})

	t.Run("concurrent dispatch into same pool rejects second channel-only pin in tx", func(t *testing.T) {
		r, db, objID, now := occupancyFixture(t)
		isolateCX07Env(t, r.Home)
		ctx := t.Context()

		writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
		writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)

		db2, err := store.Open(filepath.Join(r.Home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db2.Close() })

		cardA := model.Card{ID: "ch-pin-a", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alpha", ManualChannel: "alpha"}
		cardB := model.Card{ID: "ch-pin-b", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alpha", ManualChannel: "alpha"}
		if err := db.CreateCard(ctx, &cardA); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateCard(ctx, &cardB); err != nil {
			t.Fatal(err)
		}

		channels, err := db.ListChannels(ctx)
		if err != nil {
			t.Fatal(err)
		}
		policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
		pinnedTrue := true
		rt := model.Route{Channel: "alpha", Model: "workhorse"}
		reason := model.RouteReason{
			PinSelected: &pinnedTrue,
			Candidates:  []model.RouteCandidate{{Channel: "alpha", Model: "workhorse", Tier: model.TierT2}},
		}

		stores := []*store.Store{db, db2}
		cards := []model.Card{cardA, cardB}
		errs := make([]error, 2)
		started := make([]bool, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		for i := range 2 {
			go func(i int) {
				defer wg.Done()
				errs[i] = stores[i].WithWriteTx(ctx, func(tx context.Context) error {
					if err := r.verifyPoolAdmissionTx(tx, stores[i], channels, policy, reserveMaxAge, cards[i], rt, reason, now); err != nil {
						return err
					}
					attempt := model.Attempt{ID: "att-" + cards[i].ID, Card: cards[i].ID, Route: rt, RouteReason: reason, StartedAt: now}
					if err := stores[i].CreateAttempt(tx, &attempt); err != nil {
						return err
					}
					started[i] = true
					return nil
				})
			}(i)
		}
		wg.Wait()

		okCount, refusedCount := 0, 0
		for i := range 2 {
			if errs[i] == nil && started[i] {
				okCount++
			} else if errors.Is(errs[i], errPoolReservationChanged) {
				refusedCount++
			} else {
				t.Fatalf("writer %d: started=%v err=%v", i, started[i], errs[i])
			}
		}
		if okCount != 1 || refusedCount != 1 {
			t.Fatalf("concurrent channel-only pin admission: want 1 admit and 1 refuse, got ok=%d refused=%d errs=%v", okCount, refusedCount, errs)
		}
	})
}

func isolateT1Pool(t *testing.T, home string) {
	t.Helper()
	const config = `{
		"subscription_routing": {"balance": {
			"mode":"balanced", "eligible_tiers":["T1"],
			"pools":[{
				"id":"alpha","weight":1,"max_inflight":1,"match":{"channels":["alpha"]},
				"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,
					"estimated_cost":0.01,"cost_by_tier":{"T1":0.1}}]
			}]
		}}
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchRoutePinnedAndRetainedT1Admission(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind model.CardKind
		tier model.Tier
		pin  string
	}{
		{"card channel", model.KindDev, model.TierT2, "card"},
		{"objective channel", model.KindDev, model.TierT2, "objective"},
		{"spike retry channel", model.KindSpike, model.TierT2, "retry"},
		{"held review at T2", model.KindReview, model.TierT2, "held-model"},
		{"held review at T3", model.KindReview, model.TierT3, "held-channel"},
		{"saved review at T3", model.KindReview, model.TierT3, "saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, objID, now := occupancyFixture(t)
			isolateCX07Env(t, r.Home)
			isolateT1Pool(t, r.Home)
			ctx := t.Context()
			target := model.Route{Channel: "alpha", Model: "workhorse"}
			alpha, err := db.GetChannel(ctx, target.Channel)
			if err != nil {
				t.Fatal(err)
			}
			row, err := db.GetPositioning(ctx, "pos-alpha")
			if err != nil {
				t.Fatal(err)
			}
			row.Tiers = []model.Tier{model.TierT1}
			row.Capabilities = []string{"exec"}
			if err := db.UpdatePositioning(ctx, &row); err != nil {
				t.Fatal(err)
			}
			channels, pos := []model.Channel{alpha}, []model.Positioning{row}
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "probe", Objective: objID, Kind: tc.kind, Tier: tc.tier, Status: model.CardReady}
			switch tc.pin {
			case "card", "retry":
				card.Channel = target.Channel
			case "objective":
				obj.Channel = target.Channel
				if err := db.UpdateObjective(ctx, &obj); err != nil {
					t.Fatal(err)
				}
			case "held-model":
				card.Model = target.Model
				card.Body = loop.AppendReviewHold("review", tc.tier, "", target.Model)
			case "held-channel":
				card.Channel = target.Channel
				card.Body = loop.AppendReviewHold("review", tc.tier, target.Channel, "")
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if tc.pin == "retry" {
				if err := db.AppendEvent(ctx, &model.Event{TS: now.Add(-time.Second), Entity: "card:" + card.ID,
					Type: "retry_backoff", Data: []byte(`{"channel":"alpha","pin":""}`)}); err != nil {
					t.Fatal(err)
				}
			}
			selectRoute := func() (model.Route, model.RouteReason, pinRelease, bool, error) {
				r.balanceOccReady = false
				switch tc.pin {
				case "held-model", "held-channel":
					return r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
				case "saved":
					return r.reuseSavedRoute(ctx, db, card, obj, target, channels, pos, nil, nil, "")
				default:
					return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
				}
			}
			rt, reason, _, settled, err := selectRoute()
			if err != nil || settled || rt != target || reason.SelectedTier(rt) != model.TierT1 {
				t.Fatalf("healthy selection = %+v, tier=%s, settled=%v, err=%v", rt, reason.SelectedTier(rt), settled, err)
			}
			verify := func() error {
				policy, maxAge := r.liveBalanceAdmissionConfig(channels)
				return db.WithWriteTx(ctx, func(tx context.Context) error {
					return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, card, rt, reason, now)
				})
			}
			if err := verify(); err != nil {
				t.Fatalf("healthy transaction: %v", err)
			}
			assertBlocked := func(want string) {
				t.Helper()
				_, rejected, _, settled, err := selectRoute()
				if settled || !errors.Is(err, route.ErrNoCandidate) {
					t.Fatalf("%s selection: settled=%v, err=%v, filtered=%+v", want, settled, err, rejected.Filtered)
				}
				found := false
				for _, candidate := range rejected.Filtered {
					if candidate.Channel == target.Channel && candidate.Model == target.Model && candidate.Reason == want {
						found = true
					}
				}
				if !found {
					t.Fatalf("selection did not report %s: %+v", want, rejected.Filtered)
				}
				if err := verify(); !errors.Is(err, errPoolReservationChanged) {
					t.Fatalf("%s transaction: %v, want errPoolReservationChanged", want, err)
				}
			}
			writeBalanceWindow(t, r.Home, db, target.Channel, "alpha-week", now, 0.26)
			assertBlocked(route.ReasonBalanceReserve)
			writeBalanceWindow(t, r.Home, db, target.Channel, "alpha-week", now, 0.85)
			holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT1, Status: model.CardRunning}
			if err := db.CreateCard(ctx, &holder); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateAttempt(ctx, &model.Attempt{ID: "holder-a", Card: holder.ID, Route: target, StartedAt: now, PID: os.Getpid()}); err != nil {
				t.Fatal(err)
			}
			assertBlocked(route.ReasonPoolConcurrency)
		})
	}
}

func TestBalancePinnedReviewWithoutActualDispatchTier(t *testing.T) {
	r, db, objID, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	isolateT1Pool(t, r.Home)
	ctx := t.Context()

	alpha, err := db.GetChannel(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	alpha.Tier = model.TierT1
	if err := db.UpdateChannel(ctx, &alpha); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetPositioning(ctx, "pos-alpha")
	if err != nil {
		t.Fatal(err)
	}
	row.Kinds = []model.CardKind{model.KindDev}
	if err := db.UpdatePositioning(ctx, &row); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "channel-review", Objective: objID, Kind: model.KindReview, Tier: model.TierT3,
		Channel: alpha.ID, ManualChannel: alpha.ID, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	channels, pos := []model.Channel{alpha}, []model.Positioning{row}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
	if err != nil || settled || rt != (model.Route{Channel: alpha.ID, Model: "workhorse"}) ||
		reason.SelectedTier(rt) != model.TierT1 || loop.ReviewFloorMet(channels, pos, rt.Channel, rt.Model, model.TierT1) {
		t.Fatalf("expected T1 selection without a verified review floor: route=%+v reason=%+v settled=%v err=%v", rt, reason, settled, err)
	}
	d := dispatchExpectation(card, obj, "", channels, pos)
	reason.Dispatch = &d
	writeBalanceWindow(t, r.Home, db, alpha.ID, "alpha-week", now, 0.26)
	policy, maxAge := r.liveBalanceAdmissionConfig(channels)
	for _, tc := range []struct {
		name   string
		reason model.RouteReason
	}{
		{name: "candidate tier beats requested tier", reason: reason},
		{name: "dispatch tier without candidate", reason: model.RouteReason{Dispatch: &model.RouteDispatch{Tier: model.TierT1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := db.WithWriteTx(ctx, func(tx context.Context) error {
				return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, card, rt, tc.reason, now)
			})
			if !errors.Is(err, errPoolReservationChanged) {
				t.Errorf("transaction with T1 cost at reserve = %v, want errPoolReservationChanged", err)
			}
		})
	}
	for range 2 {
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("blocked review attempts = %d, err=%v", len(attempts), err)
	}
	if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
		t.Fatalf("blocked review produced %d admission conflicts", conflicts)
	}

	writeBalanceWindow(t, r.Home, db, alpha.ID, "alpha-week", now, 0.80)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	attempt := subscriptionAttempt(t, db, card.ID)
	if attempt.Route != rt || attempt.RouteReason.Dispatch == nil || attempt.RouteReason.Dispatch.Tier != model.TierT3 ||
		attempt.RouteReason.Dispatch.ActualTier != model.TierNone {
		t.Fatalf("unexpected review dispatch: route=%+v dispatch=%+v", attempt.Route, attempt.RouteReason.Dispatch)
	}
	policy, maxAge = r.liveBalanceAdmissionConfig(channels)
	occ, err := r.projectBalanceOccupancyLiveWithMaxAge(ctx, db, channels, policy, maxAge, now)
	if err != nil || occ.PoolReserved["alpha"]["alpha-week"] != 0.10 {
		t.Fatalf("review occupancy = %+v err=%v, want T1 reservation of 0.10", occ, err)
	}
}

func TestLaunchRouteSavedReviewReselectsRemovedPositioning(t *testing.T) {
	r, db, objID, _ := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	isolateT1Pool(t, r.Home)
	ctx := t.Context()
	card := model.Card{ID: "saved-unpositioned-review", Objective: objID, Kind: model.KindReview, Tier: model.TierT3, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.DeletePositioning(ctx, "pos-alpha"); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	rt, _, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "alpha", Model: "workhorse"}, channels, pos, nil, nil, "")
	if err != nil || settled || rt.Channel != "beta" {
		t.Fatalf("saved review with removed positioning: route=%+v settled=%v err=%v, want beta", rt, settled, err)
	}
}

func TestVerifyPoolAdmissionTxReleasedLegacyPinDoesNotExemptReplacement(t *testing.T) {
	r, db, objID, now := occupancyFixture(t)
	isolateCX07Env(t, r.Home)
	ctx := t.Context()
	dead := model.Channel{ID: "dead", Runner: model.RunnerFake, Family: "alpha", Health: model.HealthAuthFailed, Models: []string{"workhorse"}}
	if err := db.CreateChannel(ctx, &dead); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "legacy-pin", Objective: objID, Kind: model.KindDev, Tier: model.TierT2,
		Status: model.CardReady, Channel: dead.ID, Model: "workhorse"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	alpha, err := db.GetChannel(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	channels := []model.Channel{dead, alpha}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
	if err != nil || settled || !rel.released || rt != (model.Route{Channel: alpha.ID, Model: card.Model}) {
		t.Fatalf("legacy pin release: route=%+v release=%+v settled=%v err=%v", rt, rel, settled, err)
	}
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.22)
	policy, maxAge := r.liveBalanceAdmissionConfig(channels)
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, card, rt, reason, now)
	})
	if !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("replacement with same model before pin_released event: %v, want errPoolReservationChanged", err)
	}
}

func TestBalanceDiscardedObjectiveModelPinOnSavedReview(t *testing.T) {
	for _, limit := range []string{"reserve", "max_inflight"} {
		t.Run(limit, func(t *testing.T) {
			r, db, objID, now := occupancyFixture(t)
			isolateCX07Env(t, r.Home)
			ctx := context.WithValue(t.Context(), reviewRoutingKey{}, route.ReviewRouting{Mode: route.PreferDifferent})
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			saved := model.Route{Channel: "alpha", Model: "workhorse"}
			obj.Model = saved.Model
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pos, err := db.ListPositioning(ctx)
			if err != nil {
				t.Fatal(err)
			}
			db2, err := store.Open(filepath.Join(r.Home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db2.Close() })

			var cards [2]model.Card
			var reasons [2]model.RouteReason
			for i, id := range []string{"saved-review-a", "saved-review-b"} {
				cards[i] = model.Card{ID: id, Objective: objID, Kind: model.KindReview, Tier: model.TierT2,
					AuthorFamily: "alpha", Status: model.CardReady}
				if err := db.CreateCard(ctx, &cards[i]); err != nil {
					t.Fatal(err)
				}
				req := reviewRequest(ctx, launchRequest(cards[i], obj, channels, pos, nil, nil, "", now))
				if channel, name := route.EffectivePin(req); channel != "" || name != "" {
					t.Fatalf("objective pin still effective: %q/%q", channel, name)
				}
				if err := db.AppendEvent(ctx, &model.Event{TS: now, Entity: "card:" + id, Type: model.EventLaunchFailed,
					Data: balanceEventJSON(saved)}); err != nil {
					t.Fatal(err)
				}
				rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, cards[i], obj, channels, pos, nil, nil, "")
				if err != nil || settled || rt != saved || reason.PinSelected == nil || *reason.PinSelected {
					t.Fatalf("expected automatic saved route: route=%+v reason=%+v settled=%v err=%v", rt, reason, settled, err)
				}
				reasons[i] = reason
			}

			wantAdmissions := 1
			if limit == "reserve" {
				writeBalanceWindow(t, r.Home, db, saved.Channel, "alpha-week", now, 0.22)
				wantAdmissions = 0
			}
			policy, maxAge := r.liveBalanceAdmissionConfig(channels)
			stores := []*store.Store{db, db2}
			var outcomes [2]error
			var writers sync.WaitGroup
			writers.Add(len(stores))
			for i, writer := range stores {
				go func() {
					defer writers.Done()
					outcomes[i] = writer.WithWriteTx(ctx, func(tx context.Context) error {
						if err := r.verifyPoolAdmissionTx(tx, writer, channels, policy, maxAge, cards[i], saved, reasons[i], now); err != nil {
							return err
						}
						return writer.CreateAttempt(tx, &model.Attempt{ID: cards[i].ID + "-attempt", Card: cards[i].ID,
							Route: saved, RouteReason: reasons[i], StartedAt: now, PID: os.Getpid()})
					})
				}()
			}
			writers.Wait()
			admissions := 0
			for _, err := range outcomes {
				if err == nil {
					admissions++
				} else if !errors.Is(err, errPoolReservationChanged) {
					t.Fatal(err)
				}
			}
			if admissions != wantAdmissions {
				t.Errorf("admitted %d saved reviews, want %d", admissions, wantAdmissions)
			}

			r.balanceOccReady = false
			rt, _, _, settled, err := r.resolveLaunchRoute(ctx, db, cards[0], obj, channels, pos, nil, nil, "")
			if err != nil || settled || rt.Channel != "beta" {
				t.Fatalf("saved review at %s: route=%+v settled=%v err=%v, want beta", limit, rt, settled, err)
			}
		})
	}
}

func TestBalanceReleasedModelPinReroutesFirstTick(t *testing.T) {
	for _, pin := range []string{"manual", "legacy", "objective", "same-channel", "same-channel-manual", "same-channel-objective"} {
		for _, limit := range []string{"reserve", "max_inflight"} {
			t.Run(pin+"/"+limit, func(t *testing.T) {
				r, db, objID, now := occupancyFixture(t)
				isolateCX07Env(t, r.Home)
				ctx := t.Context()
				obj, err := db.GetObjective(ctx, objID)
				if err != nil {
					t.Fatal(err)
				}
				card := model.Card{ID: "released-model", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
				const oldModel = "unavailable-model"
				var oldChannel string
				switch pin {
				case "manual":
					card.Model, card.ManualModel = oldModel, oldModel
				case "legacy":
					card.Model = oldModel
				case "objective":
					obj.Model = oldModel
					if err := db.UpdateObjective(ctx, &obj); err != nil {
						t.Fatal(err)
					}
				case "same-channel", "same-channel-manual", "same-channel-objective":
					oldChannel = "alpha"
					card.Channel, card.Model = oldChannel, oldModel
					if pin == "same-channel-objective" {
						obj.Channel, obj.Model = oldChannel, oldModel
						if err := db.UpdateObjective(ctx, &obj); err != nil {
							t.Fatal(err)
						}
					}
					if pin == "same-channel-manual" {
						card.ManualChannel, card.ManualModel = oldChannel, oldModel
					} else {
						card.Requires = []string{"exec"}
						for _, id := range []string{"pos-alpha", "pos-beta"} {
							row, err := db.GetPositioning(ctx, id)
							if err != nil {
								t.Fatal(err)
							}
							row.Capabilities = []string{"exec"}
							if err := db.UpdatePositioning(ctx, &row); err != nil {
								t.Fatal(err)
							}
						}
					}
				}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				channels, err := db.ListChannels(ctx)
				if err != nil {
					t.Fatal(err)
				}
				pos, err := db.ListPositioning(ctx)
				if err != nil {
					t.Fatal(err)
				}
				saved := model.Route{Channel: "alpha", Model: "workhorse"}
				rt, _, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, "")
				if err != nil || settled || rt != saved || !rel.released || rel.channel != oldChannel || rel.model != oldModel {
					t.Fatalf("model pin release: route=%+v release=%+v settled=%v err=%v", rt, rel, settled, err)
				}
				card.Channel, card.Model = rt.Channel, rt.Model
				if err := db.UpdateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				if err := appendPinRelease(ctx, db, now.Add(-time.Second), card.ID, rel, rt); err != nil {
					t.Fatal(err)
				}

				if limit == "reserve" {
					writeBalanceWindow(t, r.Home, db, saved.Channel, "alpha-week", now, 0.22)
				} else {
					holder := model.Card{ID: "holder", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
					if err := db.CreateCard(ctx, &holder); err != nil {
						t.Fatal(err)
					}
					if err := db.CreateAttempt(ctx, &model.Attempt{ID: "holder-attempt", Card: holder.ID,
						Route: saved, StartedAt: now, PID: os.Getpid()}); err != nil {
						t.Fatal(err)
					}
				}
				policy, maxAge := r.liveBalanceAdmissionConfig(channels)
				pinned := true
				err = db.WithWriteTx(ctx, func(tx context.Context) error {
					return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, card, saved, model.RouteReason{PinSelected: &pinned}, now)
				})
				if !errors.Is(err, errPoolReservationChanged) {
					t.Errorf("admission at %s = %v, want errPoolReservationChanged", limit, err)
				}
				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				attempts, err := db.ListAttempts(ctx, card.ID)
				if err != nil || len(attempts) != 1 || attempts[0].Route.Channel != "beta" {
					t.Fatalf("first tick at %s: attempts=%+v err=%v, want beta", limit, attempts, err)
				}
				if conflicts := countEventsByType(t, db, "card:"+card.ID, "route_balance_admission_conflict"); conflicts != 0 {
					t.Fatalf("admission conflicts = %d, want 0", conflicts)
				}
				current, err := db.GetCard(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				events, err := db.ListEvents(ctx, "card:"+card.ID)
				if err != nil {
					t.Fatal(err)
				}
				if current.Channel != "beta" || !balanceInternalPoolPin(current, events) {
					t.Fatalf("replacement channel = %q, internal pin = %v, want internal beta",
						current.Channel, balanceInternalPoolPin(current, events))
				}
			})
		}
	}
}
