package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSelectManualOnlyAutomaticAndPins(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "main", Family: "fam", Health: model.HealthOK, Models: []string{"scarce-high", "workhorse"}}
	pos := []model.Positioning{
		{Model: "scarce-high", Family: "fam", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{Model: "workhorse", Family: "fam", Tiers: []model.Tier{model.TierT2}, Preference: 2},
	}
	policy := &SubscriptionPolicy{ManualOnlyModels: []string{"scarce-*"}}
	req := Request{
		Card: model.Card{Kind: model.KindDev, Tier: model.TierT2}, Channels: []model.Channel{ch},
		Positioning: pos, Now: now, SubscriptionPolicy: policy,
		ChannelBilling: map[string]string{"main": string(BillingSubscription)},
	}

	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Model != "workhorse" {
		t.Fatalf("automatic route %+v err %v filtered %+v", got, err, reason.Filtered)
	}
	if len(reason.Filtered) == 0 || reason.Filtered[0].Reason != ReasonManualOnly {
		t.Fatalf("expected manual_only filter, got %+v", reason.Filtered)
	}

	req.Card.Model = "scarce-high"
	if _, reason, err = Select(context.Background(), req); !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("system model pin should stay blocked: %v %+v", err, reason)
	}

	req.Card.Channel = "main"
	req.Card.Model = ""
	got, _, err = Select(context.Background(), req)
	if err != nil || got.Model != "workhorse" {
		t.Fatalf("channel-only pin picked %+v err %v", got, err)
	}

	req.Card.Channel, req.Card.Model = "main", "scarce-high"
	req.Card.ManualChannel, req.Card.ManualModel = "main", "scarce-high"
	got, _, err = Select(context.Background(), req)
	if err != nil || got.Model != "scarce-high" {
		t.Fatalf("manual operator pin %+v err %v", got, err)
	}

	req.Card.ManualModel = ""
	req.Card.Model = ""
	got, _, err = Select(context.Background(), req)
	if err != nil || got.Model != "workhorse" {
		t.Fatalf("manual channel-only pin %+v err %v", got, err)
	}
}

func TestSelectEmptyManualOnlyKeepsBaselineOrder(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := Request{
		Card: model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Now:  now,
		Channels: []model.Channel{
			{ID: "a", Family: "f", Health: model.HealthOK, Models: []string{"a-m"}},
			{ID: "b", Family: "f", Health: model.HealthOK, Models: []string{"b-m"}},
		},
		ChannelBilling: map[string]string{"a": string(BillingSubscription), "b": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "a-m", Tiers: []model.Tier{model.TierT2}, Preference: 1},
			{Model: "b-m", Tiers: []model.Tier{model.TierT2}, Preference: 2},
		},
		SubscriptionPolicy: &SubscriptionPolicy{Balance: &BalancePolicy{Mode: "off"}},
	}
	got, _, err := Select(context.Background(), req)
	if err != nil || got.Channel != "a" || got.Model != "a-m" {
		t.Fatalf("baseline route %+v err %v", got, err)
	}
}

func TestChooseChannelModelSkipsManualOnly(t *testing.T) {
	ch := model.Channel{ID: "main", Health: model.HealthOK, Models: []string{"scarce-high", "workhorse"}}
	req := Request{
		Card:               model.Card{Kind: model.KindSpike, Requires: []string{"exec"}},
		SubscriptionPolicy: &SubscriptionPolicy{ManualOnlyModels: []string{"scarce-high"}},
		Positioning: []model.Positioning{
			{Model: "scarce-high", Kinds: []model.CardKind{model.KindSpike}, Capabilities: []string{"exec"}},
			{Model: "workhorse", Kinds: []model.CardKind{model.KindSpike}, Capabilities: []string{"exec"}},
		},
	}
	got, ok := chooseChannelModel(req, ch, "scarce-high", nil, nil)
	if !ok || got != "workhorse" {
		t.Fatalf("chooseChannelModel=%q ok=%v", got, ok)
	}
}
