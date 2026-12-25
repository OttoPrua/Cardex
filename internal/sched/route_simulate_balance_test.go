package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestRouteSimulationBalancedPolicy(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	writeBalanceFixture(t, r, db, obj, *now)
	got, err := r.SimulateRoute(t.Context(), db, "work", "balanced")
	if err != nil || got.Path != "automatic" || got.Current == nil || got.Balanced == nil {
		t.Fatalf("balanced simulation %+v: %v", got, err)
	}
	if got.Current.Reason.Balance != nil {
		t.Fatalf("off baseline recorded balance: %+v", got.Current.Reason.Balance)
	}
	if got.Balanced.Reason.Balance == nil || got.Balanced.Reason.Balance.Mode != "balanced" {
		t.Fatalf("missing balanced record: %+v", got.Balanced)
	}
	if got.Balanced.Reason.Balance.AttemptIndex != 0 {
		t.Fatalf("attempt index %d", got.Balanced.Reason.Balance.AttemptIndex)
	}

	if err := db.CreateAttempt(t.Context(), &model.Attempt{
		ID: "prior", Card: "work", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		Outcome: model.OutcomeTestsFailed, StartedAt: now.Add(-time.Minute), EndedAt: now.Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	got, err = r.SimulateRoute(t.Context(), db, "work", "balanced")
	if err != nil || got.Balanced == nil || got.Balanced.Reason.Balance == nil || got.Balanced.Reason.Balance.AttemptIndex != 1 {
		t.Fatalf("attempt index %+v: %v", got.Balanced, err)
	}

	home := r.Home
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var inspected RouteSimulation
	if err := store.InspectClean(filepath.Join(home, "cardex.db"), func(clean *store.Store) {
		var inspectErr error
		inspected, inspectErr = r.SimulateRoute(t.Context(), clean, "work", "balanced")
		if inspectErr != nil {
			t.Errorf("inspect simulate: %v", inspectErr)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if inspected.Balanced == nil || inspected.Balanced.Reason.Balance == nil {
		t.Fatalf("inspect lost balanced result: %+v", inspected)
	}
	if err := store.Inspect(filepath.Join(home, "cardex.db"), func(clean *store.Store) {
		if _, err := r.SimulateRoute(t.Context(), clean, "work", "balanced"); err != nil {
			t.Errorf("inspect simulate: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRouteSimulationSingleShotAndStrictBudgetPaths(t *testing.T) {
	r, db, objID, _ := subscriptionDispatch(t)
	obj, err := db.GetObjective(t.Context(), objID)
	if err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Family: "fam", Health: model.HealthOK, Models: []string{"workhorse"}, Tier: model.TierT2}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	shot := model.Card{ID: "shot", Objective: obj.ID, Title: "shot", Kind: model.KindSpike, Status: model.CardReady, Channel: ch.ID, Model: "workhorse", Acceptance: []string{"true"}}
	if err := db.CreateSingleShotCard(t.Context(), &shot, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := r.SimulateRoute(t.Context(), db, shot.ID, "balanced")
	if err != nil || got.Path != "single_shot" || got.Current != nil || got.Balanced != nil {
		t.Fatalf("single shot path %+v: %v", got, err)
	}

	if err := db.ConfigureStrictAttemptBudget(t.Context(), obj.ID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 20}); err != nil {
		t.Fatal(err)
	}
	subscriptionCard(t, db, obj.ID, "strict", model.TierT2, model.KindDev, "")
	got, err = r.SimulateRoute(t.Context(), db, "strict", "balanced")
	if err != nil || got.Path != "strict_attempt_budget" || got.Current != nil || got.Balanced != nil {
		t.Fatalf("strict budget path %+v: %v", got, err)
	}

	got, err = r.SimulateRoute(t.Context(), db, "strict", "current")
	if err != nil || got.Path == "strict_attempt_budget" || got.Current == nil {
		t.Fatalf("current policy should preview strict-budget cards: %+v %v", got, err)
	}
	got, err = r.SimulateRoute(t.Context(), db, "strict", "full")
	if err != nil || got.Path == "strict_attempt_budget" || got.Current == nil || got.Full == nil {
		t.Fatalf("full policy should preview strict-budget cards: %+v %v", got, err)
	}
	got, err = r.SimulateRoute(t.Context(), db, shot.ID, "current")
	if err != nil || got.Path == "single_shot" {
		t.Fatalf("current policy should not take the balanced single-shot bypass: %+v %v", got, err)
	}
}

func writeBalanceFixture(t *testing.T, r *Runner, db *store.Store, obj string, now time.Time) {
	t.Helper()
	addPinChannel(t, db, pinChannel{id: "alpha", modelName: "workhorse", pref: 1})
	addPinChannel(t, db, pinChannel{id: "beta", modelName: "sidekick", pref: 1})
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
	writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)
	subscriptionCard(t, db, obj, "work", model.TierT2, model.KindDev, "")
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode": "off",
				"pools": []any{
					map[string]any{"id": "alpha", "weight": 4, "match": map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
					map[string]any{"id": "beta", "weight": 1, "match": map[string]any{"channels": []string{"beta"}, "models": []string{"sidekick"}},
						"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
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
}

func writeBalanceWindow(t *testing.T, home string, db *store.Store, id, window string, now time.Time, remaining float64) {
	t.Helper()
	ch, err := db.GetChannel(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	remain := remaining
	s := quota.Subscription{Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now,
		Windows: []quota.SubscriptionWindow{{ID: window, Period: "weekly", Name: "weekly", Remaining: &remain, ResetAt: now.Add(48 * time.Hour), WindowMinutes: 10080}}}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
}

func TestRouteSimulationAttachesLiveBalanceOccupancy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxInflight  string
		remaining    float64
		wantReason   string
		wantReserved float64
	}{
		{name: "pool concurrency", maxInflight: `"max_inflight":1,`, remaining: 0.80, wantReason: "pool_concurrency", wantReserved: 0.05},
		{name: "window reservation", remaining: 0.30, wantReason: "in_flight", wantReserved: 0.05},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			writeBalanceFixture(t, r, db, obj, *now)
			subscriptionConfig(t, r.Home, `{"balance":{"mode":"balanced","pools":[`+
				`{"id":"alpha",`+tc.maxInflight+`"weight":4,"match":{"channels":["alpha"],"models":["workhorse"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]},`+
				`{"id":"beta","weight":1,"match":{"channels":["beta"],"models":["sidekick"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}`)
			writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", *now, tc.remaining)
			holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
			if err := db.CreateCard(t.Context(), &holder); err != nil {
				t.Fatal(err)
			}
			cost := tc.wantReserved
			if err := db.CreateAttempt(t.Context(), &model.Attempt{
				ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
				RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha", EstimatedCost: &cost}},
				StartedAt:   *now, PID: os.Getpid(),
			}); err != nil {
				t.Fatal(err)
			}
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			got, err := r.SimulateRoute(t.Context(), db, "work", "current")
			if err != nil || got.Current == nil || got.Current.Reason.Balance == nil {
				t.Fatalf("simulation %+v: %v", got, err)
			}
			var alpha *model.BalancePoolCandidate
			for i := range got.Current.Reason.Balance.Pools {
				if got.Current.Reason.Balance.Pools[i].PoolID == "alpha" {
					alpha = &got.Current.Reason.Balance.Pools[i]
				}
			}
			if alpha == nil || alpha.State != "excluded" || alpha.ExcludeReason != tc.wantReason || alpha.InFlightCount != 1 ||
				alpha.InFlightReserved == nil || *alpha.InFlightReserved != tc.wantReserved {
				t.Fatalf("live alpha occupancy %+v", alpha)
			}
			attempts, err := db.ListAttempts(t.Context(), "")
			if err != nil || len(attempts) != 1 || launches != 0 {
				t.Fatalf("simulation side effects attempts=%d launches=%d err=%v", len(attempts), launches, err)
			}
		})
	}
}

func TestShadowRouteSimulationAttachesLiveBalanceOccupancy(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxInflight  string
		remaining    float64
		wantReason   string
		wantReserved float64
	}{
		{name: "pool concurrency", maxInflight: `"max_inflight":1,`, remaining: 0.80, wantReason: "pool_concurrency", wantReserved: 0.05},
		{name: "window reservation", remaining: 0.30, wantReason: "in_flight", wantReserved: 0.05},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			writeBalanceFixture(t, r, db, obj, *now)
			writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", *now, tc.remaining)
			holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
			if err := db.CreateCard(t.Context(), &holder); err != nil {
				t.Fatal(err)
			}
			cost := tc.wantReserved
			if err := db.CreateAttempt(t.Context(), &model.Attempt{
				ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
				RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha", EstimatedCost: &cost}},
				StartedAt:   *now, PID: os.Getpid(),
			}); err != nil {
				t.Fatal(err)
			}

			offSim, err := r.SimulateRoute(t.Context(), db, "work", "current")
			if err != nil || offSim.Current == nil {
				t.Fatalf("off simulation %+v: %v", offSim, err)
			}

			subscriptionConfig(t, r.Home, `{"balance":{"mode":"shadow","pools":[`+
				`{"id":"alpha",`+tc.maxInflight+`"weight":4,"match":{"channels":["alpha"],"models":["workhorse"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]},`+
				`{"id":"beta","weight":1,"match":{"channels":["beta"],"models":["sidekick"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}`)

			got, err := r.SimulateRoute(t.Context(), db, "work", "current")
			if err != nil || got.Current == nil || got.Current.Reason.Balance == nil {
				t.Fatalf("shadow simulation %+v: %v", got, err)
			}
			if len(got.PoolRefusals) != 0 {
				t.Fatalf("shadow simulation produced pool refusals: %+v", got.PoolRefusals)
			}
			if got.Current.Route != offSim.Current.Route || got.Current.Route.Channel != "alpha" {
				t.Fatalf("shadow simulation changed live route got=%+v off=%+v", got.Current.Route, offSim.Current.Route)
			}
			bal := got.Current.Reason.Balance
			if bal.Mode != "shadow" || bal.Applied || bal.Chosen != "beta/sidekick" || bal.ChosenPool != "beta" {
				t.Fatalf("shadow balance record %+v", bal)
			}
			var alpha *model.BalancePoolCandidate
			for i := range bal.Pools {
				if bal.Pools[i].PoolID == "alpha" {
					alpha = &bal.Pools[i]
				}
			}
			if alpha == nil || alpha.State != "excluded" || alpha.ExcludeReason != tc.wantReason || alpha.InFlightCount != 1 ||
				alpha.InFlightReserved == nil || *alpha.InFlightReserved != tc.wantReserved {
				t.Fatalf("shadow live alpha occupancy %+v", alpha)
			}

			// Internal-pinned cards must not emit balance PoolRefusals or unpin in shadow mode.
			pinned := model.Card{ID: "internal-pin", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
			if err := db.CreateCard(t.Context(), &pinned); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(t.Context(), &model.Event{TS: *now, Entity: "card:" + pinned.ID, Type: "auto_route",
				Data: []byte(`{"channel":"alpha","model":"workhorse","pin":""}`)}); err != nil {
				t.Fatal(err)
			}
			pinnedSim, err := r.SimulateRoute(t.Context(), db, pinned.ID, "current")
			if err != nil || pinnedSim.Path != "pinned" || len(pinnedSim.PoolRefusals) != 0 {
				t.Fatalf("shadow pinned simulation path=%s refusals=%+v err=%v", pinnedSim.Path, pinnedSim.PoolRefusals, err)
			}
		})
	}
}

func TestShadowRouteSimulationSurvivesOccupancyQueryError(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	ctx := t.Context()
	writeBalanceFixture(t, r, db, obj, *now)

	offSim, err := r.SimulateRoute(ctx, db, "work", "current")
	if err != nil || offSim.Current == nil {
		t.Fatalf("off baseline simulation %+v: %v", offSim, err)
	}

	subscriptionConfig(t, r.Home, `{"balance":{"mode":"shadow","pools":[`+
		`{"id":"alpha","max_inflight":1,"weight":4,"match":{"channels":["alpha"],"models":["workhorse"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]},`+
		`{"id":"beta","weight":1,"match":{"channels":["beta"],"models":["sidekick"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}`)

	pinned := model.Card{ID: "manual-pin", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
	if err := db.CreateCard(ctx, &pinned); err != nil {
		t.Fatal(err)
	}
	saved := model.Card{ID: "saved-pin", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &saved); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + saved.ID, Type: model.EventLaunchFailed,
		Data: []byte(`{"channel":"alpha","model":"workhorse"}`)}); err != nil {
		t.Fatal(err)
	}

	injected := errors.New("injected shadow simulate occupancy failure")
	orig := listBalanceAttempts
	listBalanceAttempts = func(context.Context, *store.Store, time.Time) ([]store.BalanceAttemptRow, error) {
		return nil, injected
	}
	t.Cleanup(func() { listBalanceAttempts = orig })

	// Fixed-route simulations must still complete and preserve their path.
	pinnedSim, err := r.SimulateRoute(ctx, db, pinned.ID, "current")
	if err != nil || pinnedSim.Path != "pinned" || len(pinnedSim.PoolRefusals) != 0 {
		t.Fatalf("shadow pinned simulation with occupancy error: path=%s refusals=%+v err=%v", pinnedSim.Path, pinnedSim.PoolRefusals, err)
	}
	savedSim, err := r.SimulateRoute(ctx, db, saved.ID, "current")
	if err != nil || savedSim.Path != "saved_route" || len(savedSim.PoolRefusals) != 0 {
		t.Fatalf("shadow saved_route simulation with occupancy error: path=%s refusals=%+v err=%v", savedSim.Path, savedSim.PoolRefusals, err)
	}

	// Automatic-route simulations in shadow mode preserve baseline routing and mark the shadow trial unavailable.
	for _, policyName := range []string{"current", "soft", "full"} {
		sim, err := r.SimulateRoute(ctx, db, "work", policyName)
		if err != nil {
			t.Fatalf("shadow automatic simulation policy=%s failed: %v", policyName, err)
		}
		if sim.Path != "automatic" || sim.Current == nil || sim.Current.Error != "" {
			t.Fatalf("policy=%s simulation %+v", policyName, sim)
		}
		if sim.Current.Route != offSim.Current.Route {
			t.Fatalf("policy=%s changed baseline route got=%+v want=%+v", policyName, sim.Current.Route, offSim.Current.Route)
		}
		bal := sim.Current.Reason.Balance
		if bal == nil || bal.Mode != "shadow" || bal.Applied || bal.Baseline != "alpha/workhorse" ||
			bal.Chosen != "" || bal.FallbackReason != "occupancy_unavailable" || bal.Confidence != "unknown" || len(bal.Pools) != 0 {
			t.Fatalf("policy=%s balance record %+v", policyName, bal)
		}
		hasCoverageNote := slices.ContainsFunc(sim.Coverage, func(note string) bool {
			return strings.Contains(note, "shadow balance trial unavailable")
		})
		if !hasCoverageNote {
			t.Fatalf("policy=%s missing shadow unavailable coverage note: %+v", policyName, sim.Coverage)
		}
	}

	// Explicit active balanced comparison still surfaces the occupancy error after preserving current baseline.
	balSim, err := r.SimulateRoute(ctx, db, "work", "balanced")
	if !errors.Is(err, injected) {
		t.Fatalf("balanced simulation err=%v want %v", err, injected)
	}
	if balSim.Current == nil || balSim.Current.Route != offSim.Current.Route {
		t.Fatalf("balanced simulation lost baseline current result: %+v", balSim.Current)
	}
}

func TestShadowRouteSimulationPreservesCurrentOnComparisonCancellation(t *testing.T) {
	for _, policy := range []string{"soft", "full"} {
		t.Run(policy, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			writeBalanceFixture(t, r, db, obj, *now)
			writeOccupancyConfigForMode(t, r.Home, false, "shadow")
			want, err := r.SimulateRoute(t.Context(), db, "work", "current")
			if err != nil || want.Current == nil || want.Current.Reason.Balance == nil {
				t.Fatalf("current simulation %+v: %v", want, err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			orig := listBalanceAttempts
			t.Cleanup(func() { listBalanceAttempts = orig })
			queries := 0
			listBalanceAttempts = func(ctx context.Context, db *store.Store, since time.Time) ([]store.BalanceAttemptRow, error) {
				queries++
				if queries == 2 {
					cancel()
				}
				return orig(ctx, db, since)
			}

			got, err := r.SimulateRoute(ctx, db, "work", policy)
			if queries != 2 || !errors.Is(err, context.Canceled) {
				t.Fatalf("comparison occupancy queries=%d err=%v, want two queries and context.Canceled", queries, err)
			}
			if got.Current == nil || got.Current.Route != want.Current.Route || got.Current.Error != "" ||
				got.Current.Reason.Balance == nil || got.Current.Reason.Balance.Chosen != want.Current.Reason.Balance.Chosen {
				t.Fatalf("current result lost: got %+v, want %+v", got.Current, want.Current)
			}
			if got.Soft != nil || got.Full != nil || got.Diverged {
				t.Fatalf("unexpected comparison result: %+v", got)
			}
		})
	}
}

func TestRouteSimulationPinBypassesDoNotReportPoolRefusals(t *testing.T) {
	for _, tc := range []struct {
		name         string
		wantPath     string
		strictBudget bool
		setup        func(*testing.T, *store.Store, string, time.Time) string
	}{
		{name: "strict comparison", wantPath: "strict_comparison", setup: func(t *testing.T, db *store.Store, obj string, _ time.Time) string {
			card := model.Card{ID: "strict-comparison", Objective: obj, Kind: model.KindResearch, Status: model.CardReady,
				Channel: "alpha", Model: "workhorse", Body: "synthetic", Requires: []string{model.RequireStrictComparison}}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
		{name: "approved recovery pin", wantPath: "approved_recovery_pin", setup: func(t *testing.T, db *store.Store, obj string, now time.Time) string {
			card := model.Card{ID: "recovery", Objective: obj, Kind: model.KindDev, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			auto := model.Event{TS: now, Entity: "card:" + card.ID, Type: "auto_route", Data: []byte(`{"channel":"alpha","model":"workhorse","pin":""}`)}
			if err := db.AppendEvent(t.Context(), &auto); err != nil {
				t.Fatal(err)
			}
			recovered, err := route.RecoveryPinEvent(card.ID, route.RecoveryAuthorization{
				Route: model.Route{Channel: "alpha", Model: "workhorse"}, Question: "q", Attempt: "a", AutoRoute: auto.ID,
			})
			if err != nil {
				t.Fatal(err)
			}
			recovered.TS = now.Add(time.Second)
			if err := db.AppendEvent(t.Context(), &recovered); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
		{name: "manual pinned", wantPath: "pinned", setup: func(t *testing.T, db *store.Store, obj string, _ time.Time) string {
			card := model.Card{ID: "manual-pinned", Objective: obj, Kind: model.KindDev, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
		{name: "manual held review", wantPath: "held_review", setup: func(t *testing.T, db *store.Store, obj string, _ time.Time) string {
			card := model.Card{ID: "manual-held", Objective: obj, Kind: model.KindReview, Status: model.CardReady,
				Channel: "beta", Model: "sidekick", Body: loop.AppendReviewHold("held", model.TierT2, "alpha", "workhorse")}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
		{name: "manual saved route", wantPath: "saved_route", setup: func(t *testing.T, db *store.Store, obj string, _ time.Time) string {
			card := model.Card{ID: "manual-saved", Objective: obj, Kind: model.KindDev, Status: model.CardReady, Model: "workhorse"}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(t.Context(), &model.Event{Entity: "card:" + card.ID, Type: model.EventLaunchFailed,
				Data: []byte(`{"channel":"alpha","model":"workhorse"}`)}); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
		{name: "strict attempt budget", wantPath: "pinned", strictBudget: true, setup: func(t *testing.T, db *store.Store, obj string, now time.Time) string {
			card := model.Card{ID: "strict-budget-pin", Objective: obj, Kind: model.KindDev, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
			if err := db.CreateCard(t.Context(), &card); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(t.Context(), &model.Event{TS: now, Entity: "card:" + card.ID, Type: "auto_route",
				Data: []byte(`{"channel":"alpha","model":"workhorse","pin":""}`)}); err != nil {
				t.Fatal(err)
			}
			return card.ID
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			writeBalanceFixture(t, r, db, obj, *now)
			subscriptionConfig(t, r.Home, `{"balance":{"mode":"balanced","pools":[`+
				`{"id":"alpha","match":{"channels":["alpha"],"models":["workhorse"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]},`+
				`{"id":"beta","match":{"channels":["beta"],"models":["sidekick"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}`)
			writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", *now, 0.12)
			id := tc.setup(t, db, obj, *now)
			if tc.strictBudget {
				if err := db.ConfigureStrictAttemptBudget(t.Context(), obj, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 20}); err != nil {
					t.Fatal(err)
				}
			}
			got, err := r.SimulateRoute(t.Context(), db, id, "current")
			if err != nil || got.Path != tc.wantPath || len(got.PoolRefusals) != 0 {
				t.Fatalf("simulation path=%s refusals=%+v want=%s: %v", got.Path, got.PoolRefusals, tc.wantPath, err)
			}
		})
	}
}
