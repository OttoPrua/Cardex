package route

import (
	"errors"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestDesignTierBorrowLimit(t *testing.T) {
	req := Request{
		Card:               model.Card{Kind: model.KindDesign, Tier: model.TierT2},
		Channels:           []model.Channel{{ID: "scarce", Models: []string{"test-model"}, Health: model.HealthOK}},
		ChannelBilling:     map[string]string{"scarce": string(BillingSubscription)},
		Positioning:        []model.Positioning{{Model: "test-model", Tiers: []model.Tier{model.TierT1}}},
		SubscriptionPolicy: &SubscriptionPolicy{ProtectedChannels: map[string]bool{"scarce": true}},
	}
	_, why, err := Select(t.Context(), req)
	if !errors.Is(err, ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonProtectedTier {
		t.Fatalf("protected borrowed: %+v %v", why, err)
	}
	req.SubscriptionPolicy = nil
	if offer, _, err := Select(t.Context(), req); err != nil || offer.Channel != "scarce" {
		t.Fatalf("empty config changed borrowing: %+v %v", offer, err)
	}
	req.Card.Kind, req.Card.Tier = model.KindResearch, model.TierT1
	if _, _, err := Select(t.Context(), req); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("research exceeded T2: %v", err)
	}
	req.Positioning[0].Tiers = []model.Tier{model.TierT2}
	req.Card.Tier = model.TierT3
	if offer, why, err := Select(t.Context(), req); err != nil || offer.Channel != "scarce" || why.Candidates[0].Tier != model.TierT2 {
		t.Fatalf("research could not borrow T2: %+v %+v %v", offer, why, err)
	}
}

func TestSpikeRequiresExecutableRunner(t *testing.T) {
	req := Request{
		Card:        model.Card{Kind: model.KindSpike, Requires: []string{"exec"}},
		Channels:       []model.Channel{{ID: "chat", Models: []string{"chat-model"}, Health: model.HealthOK}},
		ChannelBilling: map[string]string{"chat": string(BillingSubscription)},
		Positioning: []model.Positioning{{Model: "chat-model", Tiers: []model.Tier{model.TierT2}}},
	}
	_, why, err := Select(t.Context(), req)
	if !errors.Is(err, ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonCapability {
		t.Fatalf("non-executing route selected: %+v %v", why, err)
	}
	req.Card.Channel = "chat"
	if _, _, err := Select(t.Context(), req); !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("pin bypassed exec requirement: %v", err)
	}
	req.Positioning[0].Capabilities = []string{"exec"}
	if offer, _, err := Select(t.Context(), req); err != nil || offer.Channel != "chat" {
		t.Fatalf("exec route not admitted: %+v %v", offer, err)
	}
}

func TestSpikeSameChannelRetrySelectsExecutableModel(t *testing.T) {
	req := Request{
		Card: model.Card{Kind: model.KindSpike, Tier: model.TierT2, Requires: []string{"exec"}},
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"chat-model", "exec-model"}, Health: model.HealthOK,
		}},
		ChannelBilling: map[string]string{"shared": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "chat-model", Tiers: []model.Tier{model.TierT2}},
			{Model: "exec-model", Tiers: []model.Tier{model.TierT2}, Capabilities: []string{"exec"}},
		},
	}
	first, _, err := Select(t.Context(), req)
	if err != nil || first.Model != "exec-model" {
		t.Fatalf("initial route %+v: %v", first, err)
	}
	req.Card.Channel = first.Channel
	retry, why, err := Select(t.Context(), req)
	if err != nil || retry != first || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonCapability {
		t.Fatalf("retry route %+v, reason %+v, err %v; want %+v", retry, why, err, first)
	}
}

func TestLegacySpikeRequiresExecutableRunner(t *testing.T) {
	req := Request{
		Card: model.Card{Kind: model.KindSpike, Tier: model.TierT2},
		Channels: []model.Channel{
			{ID: "chat", Models: []string{"chat-model"}, Health: model.HealthOK},
			{ID: "exec", Models: []string{"exec-model"}, Health: model.HealthOK},
		},
		ChannelBilling: map[string]string{"chat": string(BillingSubscription), "exec": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "chat-model", Tiers: []model.Tier{model.TierT2}},
			{Model: "exec-model", Tiers: []model.Tier{model.TierT2}, Preference: 1, Capabilities: []string{"exec"}},
		},
	}
	for _, objectiveChannel := range []string{"", "chat"} {
		req.Objective.Channel = objectiveChannel
		got, _, err := Select(t.Context(), req)
		if err != nil || got.Channel != "exec" {
			t.Fatalf("objective channel %q: legacy Spike selected %+v: %v", objectiveChannel, got, err)
		}
	}
	req.Card.Channel, req.Card.Model = "chat", "chat-model"
	if _, _, err := Select(t.Context(), req); !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("legacy Spike pin bypassed exec requirement: %v", err)
	}
}

func TestLegacySpikeRetainsObjectiveChannelWithExecutableModel(t *testing.T) {
	req := Request{
		Card:      model.Card{Kind: model.KindSpike, Tier: model.TierT2},
		Objective: model.Objective{Channel: "shared"},
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"chat-model", "exec-model"}, Health: model.HealthOK,
		}},
		ChannelBilling: map[string]string{"shared": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "chat-model", Tiers: []model.Tier{model.TierT2}},
			{Model: "exec-model", Tiers: []model.Tier{model.TierT3}, Capabilities: []string{"exec"}},
		},
	}
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt != (model.Route{Channel: "shared", Model: "exec-model"}) ||
		why.PinSelected == nil || !*why.PinSelected {
		t.Fatalf("objective pin lost: %+v %+v %v", rt, why, err)
	}
}

func TestPinnedSpikeRequiresAllCapabilities(t *testing.T) {
	req := Request{
		Card: model.Card{Kind: model.KindSpike, Channel: "shared", Requires: []string{"web"}},
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"exec-only", "exec-and-web"}, Health: model.HealthOK,
		}},
		ChannelBilling: map[string]string{"shared": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "exec-only", Capabilities: []string{"exec"}},
			{Model: "exec-and-web", Capabilities: []string{"exec", "web"}},
		},
	}
	got, why, err := Select(t.Context(), req)
	if err != nil || got.Model != "exec-and-web" || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonCapability {
		t.Fatalf("channel pin selected %+v, reason %+v: %v", got, why, err)
	}
	req.Card.Model = "exec-only"
	if _, _, err := Select(t.Context(), req); !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("exact pin bypassed web requirement: %v", err)
	}
}

func TestPinnedSpikeFiltersEachModelBySubscription(t *testing.T) {
	req := Request{
		Card: model.Card{Kind: model.KindSpike, Channel: "shared"},
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"chat", "exhausted", "excluded", "allowed"}, Health: model.HealthOK,
		}},
		ChannelBilling: map[string]string{"shared": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "exhausted", Capabilities: []string{"exec"}},
			{Model: "excluded", Capabilities: []string{"exec"}},
			{Model: "allowed", Capabilities: []string{"exec"}},
		},
		SubscriptionPolicy: &SubscriptionPolicy{
			PoolBlocks: map[string]PoolBlock{"shared": {Scopes: quota.ExhaustionScopes{"model:exhausted": true}}},
			RuleHits:   map[string]map[string][]model.SubscriptionRuleHit{"shared": {"excluded": {{Mode: "on", Action: RuleExclude}}}},
		},
	}
	got, why, err := Select(t.Context(), req)
	if err != nil || got.Model != "excluded" || len(why.Filtered) != 2 ||
		why.Filtered[0].Reason != ReasonCapability || why.Filtered[1].Reason != ReasonExhaustionPool {
		t.Fatalf("explicit channel pin selected %+v, reason %+v: %v", got, why, err)
	}
	req.CheckPinnedPool = true
	got, why, err = Select(t.Context(), req)
	if err != nil || got.Model != "allowed" || len(why.Filtered) != 3 ||
		why.Filtered[0].Reason != ReasonCapability || why.Filtered[1].Reason != ReasonExhaustionPool ||
		why.Filtered[2].Reason != ReasonSubscriptionRedline || len(why.SubscriptionRules) != 1 {
		t.Fatalf("selected %+v, reason %+v: %v", got, why, err)
	}
}
