package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

func writeLoopBalanceWindow(t *testing.T, home string, ch model.Channel, windowID string, now time.Time, remaining float64) {
	t.Helper()
	remain := remaining
	s := quota.Subscription{
		Provider:   "codex",
		Source:     "codex-cli",
		State:      "known",
		CapturedAt: now,
		Windows: []quota.SubscriptionWindow{{
			ID:            windowID,
			Period:        "weekly",
			Name:          "weekly",
			Remaining:     &remain,
			ResetAt:       now.Add(48 * time.Hour),
			WindowMinutes: 10080,
		}},
	}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
}

func TestFailoverBalanceOccupancySkipsReservedAndFullPool(t *testing.T) {
	t.Run("skips pool pushed to reserve floor by live reserved occupancy", func(t *testing.T) {
		f := newFx(t, model.ModeManual)
		t.Setenv("CARDEX_HOME", f.home)
		t.Setenv("GOCACHE", filepath.Join(f.home, "go-build"))

		now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
		first := f.channel("first", "first", "m-first")
		alpha := f.channel("alpha", "alpha", "workhorse")
		beta := f.channel("beta", "beta", "sidekick")
		// Give alpha better preference and higher weight so without occupancy it wins over beta.
		for i, ch := range []model.Channel{first, alpha, beta} {
			row := model.Positioning{Model: ch.Models[0], Family: ch.Family, Tiers: []model.Tier{model.TierT2}, Preference: i + 1, Version: 1}
			if err := f.db.CreatePositioning(f.ctx, &row); err != nil {
				t.Fatal(err)
			}
		}

		// alpha has remaining 0.25, reserve 0.20, cost 0.05:
		// without occupancy available = 0.05 >= 0.05 (would be chosen!),
		// with one open/settling attempt reserving 0.05, available = 0.00 < 0.05 (at reserve floor -> skipped!).
		writeLoopBalanceWindow(t, f.home, first, "first-week", now, 0.80)
		writeLoopBalanceWindow(t, f.home, alpha, "alpha-week", now, 0.25)
		writeLoopBalanceWindow(t, f.home, beta, "beta-week", now, 0.80)

		cfg := map[string]any{
			"schedules": []any{},
			"subscription_routing": map[string]any{
				"balance": map[string]any{
					"mode": "balanced",
					"pools": []any{
						map[string]any{
							"id": "first", "weight": 1, "max_inflight": 2,
							"match":   map[string]any{"channels": []string{"first"}, "models": []string{"m-first"}},
							"windows": []any{map[string]any{"id": "first-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
						map[string]any{
							"id": "alpha", "weight": 4, "max_inflight": 2,
							"match":   map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
							"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
						map[string]any{
							"id": "beta", "weight": 1, "max_inflight": 2,
							"match":   map[string]any{"channels": []string{"beta"}, "models": []string{"sidekick"}},
							"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
					},
				},
			},
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}

		// Holder card has a live open attempt on alpha reserving 0.05.
		holder := f.card(model.Card{ID: "holder", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning})
		if err := f.db.CreateAttempt(f.ctx, &model.Attempt{
			ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}

		failed := f.card(model.Card{ID: "fail-card", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID})
		req, err := routeRequestFrom(f.ctx, f.db, failed, f.objective(), now, first.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		if req.SubscriptionPolicy == nil || req.SubscriptionPolicy.PoolReserved["alpha"]["alpha-week"] != 0.05 {
			t.Fatalf("failover request missing alpha reserved occupancy: %+v", req.SubscriptionPolicy)
		}
		if req.SubscriptionPolicy.PoolInFlight["alpha"] != 1 {
			t.Fatalf("failover request missing alpha inflight occupancy: %+v", req.SubscriptionPolicy.PoolInFlight)
		}
		picked, reason, err := route.Select(f.ctx, req)
		if err != nil {
			t.Fatalf("failover route.Select: %v reason=%+v", err, reason)
		}
		if picked.Channel != "beta" {
			t.Fatalf("failover chose %+v, want beta (alpha is at reserve floor with occupancy)", picked)
		}
	})

	t.Run("skips pool at max_inflight during failover", func(t *testing.T) {
		f := newFx(t, model.ModeManual)
		t.Setenv("CARDEX_HOME", f.home)
		t.Setenv("GOCACHE", filepath.Join(f.home, "go-build"))

		now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
		first := f.channel("first", "first", "m-first")
		alpha := f.channel("alpha", "alpha", "workhorse")
		beta := f.channel("beta", "beta", "sidekick")
		for i, ch := range []model.Channel{first, alpha, beta} {
			row := model.Positioning{Model: ch.Models[0], Family: ch.Family, Tiers: []model.Tier{model.TierT2}, Preference: i + 1, Version: 1}
			if err := f.db.CreatePositioning(f.ctx, &row); err != nil {
				t.Fatal(err)
			}
		}

		writeLoopBalanceWindow(t, f.home, first, "first-week", now, 0.80)
		writeLoopBalanceWindow(t, f.home, alpha, "alpha-week", now, 0.90)
		writeLoopBalanceWindow(t, f.home, beta, "beta-week", now, 0.80)

		cfg := map[string]any{
			"schedules": []any{},
			"subscription_routing": map[string]any{
				"balance": map[string]any{
					"mode": "balanced",
					"pools": []any{
						map[string]any{
							"id": "first", "weight": 1, "max_inflight": 1,
							"match":   map[string]any{"channels": []string{"first"}, "models": []string{"m-first"}},
							"windows": []any{map[string]any{"id": "first-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
						map[string]any{
							"id": "alpha", "weight": 8, "max_inflight": 1,
							"match":   map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
							"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
						map[string]any{
							"id": "beta", "weight": 1, "max_inflight": 1,
							"match":   map[string]any{"channels": []string{"beta"}, "models": []string{"sidekick"}},
							"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
					},
				},
			},
		}
		raw, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), raw, 0600); err != nil {
			t.Fatal(err)
		}

		holder := f.card(model.Card{ID: "holder", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning})
		if err := f.db.CreateAttempt(f.ctx, &model.Attempt{
			ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}

		failed := f.card(model.Card{ID: "fail-card", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID})
		req, err := routeRequestFrom(f.ctx, f.db, failed, f.objective(), now, first.ID, true)
		if err != nil {
			t.Fatal(err)
		}
		picked, reason, err := route.Select(f.ctx, req)
		if err != nil {
			t.Fatalf("failover route.Select: %v reason=%+v", err, reason)
		}
		if picked.Channel != "beta" {
			t.Fatalf("failover chose %+v, want beta (alpha is at max_inflight=1)", picked)
		}
	})
}
