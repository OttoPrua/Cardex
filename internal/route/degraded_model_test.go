package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestDegradedChannelKeepsOtherModels(t *testing.T) {
	channels := []model.Channel{{
		ID:          "agy",
		Runner:      model.RunnerAGY,
		Family:      "gemini",
		Models:      []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Concurrency: 6,
		Health:      model.HealthDegraded,
		LastError:   "unavailable: model gemini-4-carbon-high: error: invalid model selection",
	}}
	pos := []model.Positioning{
		{ID: "carbon", Model: "gemini-4-carbon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{ID: "neon", Model: "gemini-4-neon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 2},
	}
	rt, reason, err := Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Channel != "agy" || rt.Model != "gemini-4-neon-high" {
		t.Fatalf("route %s/%s, want agy/gemini-4-neon-high; filtered=%+v", rt.Channel, rt.Model, reason.Filtered)
	}
	found := false
	for _, f := range reason.Filtered {
		if f.Model == "gemini-4-carbon-high" && f.Reason == ReasonHealth {
			found = true
		}
		if f.Model == "gemini-4-neon-high" && f.Reason == ReasonHealth {
			t.Fatalf("healthy model filtered by health: %+v", reason.Filtered)
		}
	}
	if !found {
		t.Fatalf("failed model was not filtered by health: %+v", reason.Filtered)
	}

	channels[0].LastError = ""
	_, reason, err = Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription)},
	})
	if err == nil {
		t.Fatal("manual degraded channel should still exclude every model")
	}
	for _, modelName := range []string{"gemini-4-carbon-high", "gemini-4-neon-high"} {
		ok := false
		for _, f := range reason.Filtered {
			if f.Model == modelName && f.Reason == ReasonHealth {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s not filtered on manual degradation: %+v", modelName, reason.Filtered)
		}
	}
}

func TestObjectiveChannelPinChecksReplacementModel(t *testing.T) {
	channels := []model.Channel{
		{
			ID:          "agy",
			Runner:      model.RunnerAGY,
			Family:      "gemini",
			Models:      []string{"carbon", "neon"},
			Concurrency: 6,
			Health:      model.HealthDegraded,
			LastError:   "unavailable: model carbon: invalid model selection",
		},
		{
			ID:          "web",
			Runner:      model.RunnerGrok,
			Family:      "grok",
			Models:      []string{"web-m"},
			Concurrency: 6,
			Health:      model.HealthOK,
		},
	}
	pos := []model.Positioning{
		{ID: "carbon", Model: "carbon", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 1, Capabilities: []string{"web"}},
		{ID: "neon", Model: "neon", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 2},
		{ID: "web", Model: "web-m", Family: "grok", Tiers: []model.Tier{model.TierT2}, Preference: 3, Capabilities: []string{"web"}},
	}
	rt, reason, err := Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindResearch, Tier: model.TierT2, Requires: []string{"web"}},
		Objective:      model.Objective{Channel: "agy"},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription), "web": string(BillingSubscription)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Channel != "web" || rt.Model != "web-m" {
		t.Fatalf("route %s/%s, want web/web-m; filtered=%+v", rt.Channel, rt.Model, reason.Filtered)
	}
}

func TestHealthProbeOnlyAdmitsExactScopedRoute(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerFake, Models: []string{"a", "b"}, Health: model.HealthDegraded, LastError: model.MarkModelQuarantine("", []string{"a", "b"}, "")}
	target := model.Route{Channel: "c", Model: "b"}
	req := Request{Card: model.Card{Kind: model.KindDev, Tier: model.TierT2}, Channels: []model.Channel{ch},
		Positioning:         []model.Positioning{{Model: "a", Tiers: []model.Tier{model.TierT2}}, {Model: "b", Tiers: []model.Tier{model.TierT2}}},
		HealthProbeEligible: map[model.Route]bool{target: true}}
	if !req.healthBlocked(ch, "a"+ChannelModelSeparator+"c") || req.healthBlocked(ch, "b"+ChannelModelSeparator+"c") {
		t.Fatal("aliased names escaped exact scope")
	}
	other := ch
	other.ID = "other"
	if !req.healthBlocked(other, "b") {
		t.Fatal("allowance crossed channels")
	}
	for _, pin := range []model.Route{{}, {Channel: "c"}, {Model: "b"}, target} {
		req.Card.Channel, req.Card.Model = pin.Channel, pin.Model
		req.Quota = nil
		if rt, why, err := Select(t.Context(), req); err != nil || rt != target {
			t.Fatalf("%+v got %+v %+v %v", pin, rt, why, err)
		}
		req.Quota = blockedQuotas{reset: time.Now().Add(time.Hour)}
		if rt, _, err := Select(t.Context(), req); err == nil {
			t.Fatalf("quota bypass by %+v: %+v", pin, rt)
		}
	}
}

func TestHealthProbeAliasedPinsRespectQuotaAndPool(t *testing.T) {
	alias := "m" + ChannelModelSeparator + "c"
	ch := model.Channel{ID: "c", Runner: model.RunnerFake, Models: []string{alias}, Health: model.HealthDegraded,
		LastError: model.MarkModelQuarantine("", []string{"m"}, "")}
	for _, mode := range []string{"fixed", "manual"} {
		t.Run(mode, func(t *testing.T) {
			req := Request{Card: model.Card{Kind: model.KindDev, Channel: ch.ID, Model: alias}, Channels: []model.Channel{ch},
				HealthProbeEligible: map[model.Route]bool{{Channel: ch.ID, Model: "m"}: true}}
			if mode == "manual" {
				req.Card.ManualChannel, req.Card.ManualModel = ch.ID, alias
			}
			if rt, _, err := Select(t.Context(), req); err != nil || rt.Model != alias {
				t.Fatalf("eligible pin: %+v %v", rt, err)
			}
			check := func(want string) {
				t.Helper()
				rt, why, err := Select(t.Context(), req)
				if !errors.Is(err, ErrNoCandidate) || !hasReason(why.Filtered, ch.ID, want) {
					t.Errorf("want %s, got %+v %+v %v", want, rt, why.Filtered, err)
				}
			}
			req.Quota = blockedQuotas{reset: time.Now().Add(time.Hour)}
			check(ReasonBlocked)
			req.Quota = nil
			req.SubscriptionPolicy = &SubscriptionPolicy{PoolBlocks: map[string]PoolBlock{ch.ID: {Scopes: quota.ExhaustionScopes{"model:m": true}}}}
			check(ReasonExhaustionPool)
		})
	}
}
