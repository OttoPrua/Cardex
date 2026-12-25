package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

		// Alpha can fit a new attempt at 0.27 with the default 0.01
		// occupancy cost, but cannot fit it after the holder reserves 0.05.
		writeLoopBalanceWindow(t, f.home, first, "first-week", now, 0.80)
		writeLoopBalanceWindow(t, f.home, alpha, "alpha-week", now, 0.27)
		writeLoopBalanceWindow(t, f.home, beta, "beta-week", now, 0.80)

		cfg := map[string]any{
			"schedules": []any{},
			"subscription_routing": map[string]any{
				"balance": map[string]any{
					"mode":           "balanced",
					"eligible_tiers": []string{"T1", "T2"},
					"pools": []any{
						map[string]any{
							"id": "first", "weight": 1, "max_inflight": 2,
							"match":   map[string]any{"channels": []string{"first"}, "models": []string{"m-first"}},
							"windows": []any{map[string]any{"id": "first-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
						},
						map[string]any{
							"id": "alpha", "weight": 4, "max_inflight": 2,
							"match": map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
							"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.20,
								"estimated_cost": 0.01, "cost_by_tier": map[string]float64{"T1": 0.05, "T2": 0.05}}},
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
		holder := f.card(model.Card{ID: "holder", Kind: model.KindReview, Tier: model.TierT3, Status: model.CardRunning, Channel: alpha.ID})
		if err := f.db.CreateAttempt(f.ctx, &model.Attempt{
			ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{
				Dispatch:   &model.RouteDispatch{Tier: model.TierT3, Channel: alpha.ID},
				Candidates: []model.RouteCandidate{{Channel: alpha.ID, Model: "workhorse", Tier: model.TierT1}},
			},
			StartedAt: now.Add(-time.Minute),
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

func TestFailoverBalanceOccupancyWaitsAndRecovers(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxInflight int
		betaRemain  float64
		releaseMode string
	}{
		{
			name:        "waits when only alternate pool is at max_inflight and recovers on release",
			maxInflight: 1,
			betaRemain:  0.80,
			releaseMode: "finish",
		},
		{
			name:        "waits when only alternate pool is at reserve floor due to occupancy and recovers after settle",
			maxInflight: 2,
			betaRemain:  0.26,
			releaseMode: "settle",
		},
		{
			name:        "waits at reserve floor after occupancy clears and recovers after refresh",
			maxInflight: 2,
			betaRemain:  0.22,
			releaseMode: "refresh",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			t.Setenv("CARDEX_HOME", f.home)
			t.Setenv("GOCACHE", filepath.Join(f.home, "go-build"))

			now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
			first := f.channel("first", "first", "m-first")
			beta := f.channel("beta", "beta", "sidekick")
			for i, ch := range []model.Channel{first, beta} {
				row := model.Positioning{Model: ch.Models[0], Family: ch.Family, Tiers: []model.Tier{model.TierT2}, Preference: i + 1, Version: 1}
				if err := f.db.CreatePositioning(f.ctx, &row); err != nil {
					t.Fatal(err)
				}
			}

			writeLoopBalanceWindow(t, f.home, first, "first-week", now, 0.80)
			writeLoopBalanceWindow(t, f.home, beta, "beta-week", now, tc.betaRemain)

			cfg := map[string]any{
				"schedules": []any{},
				"subscription_routing": map[string]any{
					"balance": map[string]any{
						"mode":         "balanced",
						"settle_grace": "2m",
						"pools": []any{
							map[string]any{
								"id": "first", "weight": 1, "max_inflight": 2,
								"match":   map[string]any{"channels": []string{"first"}, "models": []string{"m-first"}},
								"windows": []any{map[string]any{"id": "first-week", "period": "weekly", "reserve": 0.20, "estimated_cost": 0.05}},
							},
							map[string]any{
								"id": "beta", "weight": 1, "max_inflight": tc.maxInflight,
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

			// The holder fills both the channel's local slot and pool occupancy.
			holder := f.card(model.Card{ID: "holder", Kind: model.KindDev, Tier: model.TierT2, Channel: beta.ID, Status: model.CardRunning})
			holderAttempt := model.Attempt{
				ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "beta", Model: "sidekick"},
				RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "beta"}},
				StartedAt:   now.Add(-time.Minute),
			}
			if err := f.db.CreateAttempt(f.ctx, &holderAttempt); err != nil {
				t.Fatal(err)
			}

			card := f.card(model.Card{ID: "work", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID, Status: model.CardHarvesting})
			f.attempt(card, 0, model.OutcomeNoOutput, first.ID, "")

			// Trigger actual failover via DevStep while beta is full/at reserve.
			f.stepAt(now)
			got := f.mustCard(card.ID)
			if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, subscriptionRetryPrefix) {
				t.Fatalf("expected CardWaiting (%s*) when only alternate pool is occupied, got %+v", subscriptionRetryPrefix, got)
			}
			if qs := f.questions(); len(qs) != 0 {
				t.Fatalf("expected 0 human questions while waiting for pool capacity, got %+v", qs)
			}

			// Re-running while occupancy is still held stays waiting without raising a question.
			if err := ResumeSubscriptionRetry(WithSubscriptionTick(f.ctx, f.home), f.db, f.home, got, now.Add(30*time.Second)); err != nil {
				t.Fatal(err)
			}
			got = f.mustCard(card.ID)
			if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, subscriptionRetryPrefix) || len(f.questions()) != 0 {
				t.Fatalf("still-full pool must remain waiting without question, got %+v questions=%d", got, len(f.questions()))
			}

			// Release the holder's occupancy.
			holderAttempt.Outcome = model.OutcomePassed
			holderAttempt.EndedAt = now.Add(30 * time.Second)
			if err := f.db.UpdateAttempt(f.ctx, &holderAttempt); err != nil {
				t.Fatal(err)
			}
			holder.Status = model.CardDone
			if err := f.db.UpdateCard(f.ctx, &holder); err != nil {
				t.Fatal(err)
			}

			resumeAt := now.Add(45 * time.Second)
			if tc.releaseMode == "settle" {
				// Advance past settle_grace and refresh beta's snapshot to release reserve occupancy.
				resumeAt = holderAttempt.EndedAt.Add(3 * time.Minute)
				writeLoopBalanceWindow(t, f.home, beta, "beta-week", resumeAt, tc.betaRemain)
			}
			if tc.releaseMode == "refresh" {
				if err := ResumeSubscriptionRetry(WithSubscriptionTick(f.ctx, f.home), f.db, f.home, got, resumeAt); err != nil {
					t.Fatal(err)
				}
				got = f.mustCard(card.ID)
				if got.Status != model.CardWaiting || len(f.questions()) != 0 {
					t.Fatalf("reserve floor after channel release must remain waiting, got %+v questions=%d", got, len(f.questions()))
				}
				resumeAt = holderAttempt.EndedAt.Add(3 * time.Minute)
				writeLoopBalanceWindow(t, f.home, beta, "beta-week", resumeAt, 0.80)
			}

			if err := ResumeSubscriptionRetry(WithSubscriptionTick(f.ctx, f.home), f.db, f.home, got, resumeAt); err != nil {
				t.Fatal(err)
			}
			recovered := f.mustCard(card.ID)
			if recovered.Status != model.CardReady || recovered.Channel != "beta" || recovered.Model != "sidekick" {
				t.Fatalf("expected automatic recovery to beta/sidekick, got %+v", recovered)
			}
			if len(f.questions()) != 0 || len(f.events("auto_route")) != 1 {
				t.Fatalf("expected 0 questions and 1 auto_route event, got questions=%d auto_route=%d", len(f.questions()), len(f.events("auto_route")))
			}
		})
	}
}

func TestFailoverBorrowedTierReserveRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		channelRedline, defaultRedline, baseCost float64
		wantWait                                 bool
	}{
		{name: "borrowed T1 cost can fit at full quota", baseCost: 0.85, wantWait: true},
		{name: "channel redline prevents recovery", channelRedline: 0.95, baseCost: 0.10},
		{name: "default redline prevents recovery", defaultRedline: 0.95, baseCost: 0.10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			t.Setenv("GOCACHE", filepath.Join(f.home, "go-build"))
			now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
			first := f.channel("first", "first", "m-first")
			beta := f.channel("beta", "beta", "m-beta")
			beta.Redline = tc.channelRedline
			if err := f.db.UpdateChannel(f.ctx, &beta); err != nil {
				t.Fatal(err)
			}
			for _, row := range []model.Positioning{
				{Model: "m-first", Family: first.Family, Tiers: []model.Tier{model.TierT2}},
				{Model: "m-beta", Family: beta.Family, Tiers: []model.Tier{model.TierT1}},
			} {
				if err := f.db.CreatePositioning(f.ctx, &row); err != nil {
					t.Fatal(err)
				}
			}
			cfg := map[string]any{
				"schedules": []any{},
				"subscription_routing": map[string]any{
					"default_redline": tc.defaultRedline,
					"redline_mode":    "shadow",
					"balance": map[string]any{
						"mode": "balanced", "eligible_tiers": []string{"T1"},
						"pools": []any{map[string]any{
							"id": "beta", "weight": 1,
							"match": map[string]any{"channels": []string{"beta"}},
							"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.20,
								"estimated_cost": tc.baseCost, "cost_by_tier": map[string]float64{"T1": 0.10}}},
						}},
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
			writeLoopBalanceWindow(t, f.home, beta, "beta-week", now, 0.25)
			card := f.card(model.Card{ID: "work", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID, Status: model.CardHarvesting})
			f.attempt(card, 0, model.OutcomeNoOutput, first.ID, "")
			f.stepAt(now)

			got := f.mustCard(card.ID)
			if !tc.wantWait {
				if got.Status != model.CardNeedsInput || len(f.questions()) != 1 {
					t.Fatalf("impossible reserve should use no-candidate handling, got %+v, questions=%d", got, len(f.questions()))
				}
				return
			}
			if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, subscriptionRetryPrefix) || len(f.questions()) != 0 {
				t.Fatalf("recoverable borrowed T1 should wait, got %+v, questions=%d", got, len(f.questions()))
			}
			resumeAt := now.Add(time.Minute)
			writeLoopBalanceWindow(t, f.home, beta, "beta-week", resumeAt, 0.80)
			if err := ResumeSubscriptionRetry(WithSubscriptionTick(f.ctx, f.home), f.db, f.home, got, resumeAt); err != nil {
				t.Fatal(err)
			}
			got = f.mustCard(card.ID)
			if got.Status != model.CardReady || got.Channel != beta.ID || got.Model != "m-beta" ||
				len(f.questions()) != 0 || len(f.events("auto_route")) != 1 {
				t.Fatalf("refreshed quota should resume on borrowed T1, got %+v, questions=%d auto_route=%d", got, len(f.questions()), len(f.events("auto_route")))
			}
		})
	}
}
