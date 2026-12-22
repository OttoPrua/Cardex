package sched

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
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
