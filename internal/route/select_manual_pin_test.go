package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func markManualPin(card model.Card) model.Card {
	card.ManualChannel = card.Channel
	card.ManualModel = card.Model
	return card
}

func TestSelectManualReviewPinBypassesFamilyAndPositioning(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	author := model.Channel{
		ID: "author-ch", Family: "author-fam", Models: []string{"author-model"},
		Concurrency: 1, Health: model.HealthOK,
	}
	other := model.Channel{
		ID: "other-ch", Family: "other-fam", Models: []string{"other-model"},
		Concurrency: 1, Health: model.HealthOK,
	}
	pos := []model.Positioning{
		{Model: "author-model", Family: "author-fam", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}},
		{Model: "other-model", Family: "other-fam", Tiers: []model.Tier{model.TierT2}},
	}
	review := model.Card{Kind: model.KindReview, Tier: model.TierT2, AuthorFamily: "author-fam"}

	t.Run("same family card pin", func(t *testing.T) {
		card := markManualPin(review)
		card.Channel, card.Model = author.ID, "author-model"
		card = markManualPin(card)
		rt, _, err := Select(context.Background(), Request{
			Card: card, Channels: []model.Channel{author, other}, Positioning: pos, Now: now,
			ReviewRouting:   ReviewRouting{Mode: RequireDifferent, AuthorModel: "author-model"},
			CheckPinnedPool: true,
			SubscriptionPolicy: &SubscriptionPolicy{
				PoolBlocks: map[string]PoolBlock{author.ID: {Scopes: quota.ExhaustionScopes{"channel:" + author.ID: true}}},
			},
		})
		if err != nil || rt.Channel != author.ID || rt.Model != "author-model" {
			t.Fatalf("manual review pin %+v err %v", rt, err)
		}
	})

	t.Run("unlisted review model pin", func(t *testing.T) {
		card := review
		card.Model = "author-model"
		card = markManualPin(card)
		rt, _, err := Select(context.Background(), Request{
			Card: card, Channels: []model.Channel{author, other}, Positioning: pos, Now: now,
		})
		if err != nil || rt.Channel != author.ID || rt.Model != "author-model" {
			t.Fatalf("unlisted review model pin %+v err %v", rt, err)
		}
	})
}

func TestSelectUnpinnedKeepsFamilyPositioningAndQuota(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	led, _, channels, pos := build(t, now, []spec{
		{id: "author", modelName: "author-model", family: "author-fam", tier: model.TierT2, pref: 0, limit: 100, used: 10},
		{id: "other", modelName: "other-model", family: "other-fam", tier: model.TierT2, pref: 5, limit: 100, used: 10},
		{id: "spent", modelName: "spent-model", family: "other-fam", tier: model.TierT2, pref: 1, limit: 100, used: 99, redline: 0.2},
	})
	review, reason, err := call(t, now, led, channels, pos, model.Card{
		Kind: model.KindReview, Tier: model.TierT2, AuthorFamily: "author-fam",
	}, nil)
	if err != nil || review.Channel != "other" || review.Model != "other-model" {
		t.Fatalf("unpinned review %+v err %v reason %+v", review, err, reason)
	}
	if got, ok := oneReason(reason, "author"); !ok || got != ReasonFamily {
		t.Fatalf("unpinned family filter %+v", reason.Filtered)
	}
	if got, ok := oneReason(reason, "spent"); !ok || got != ReasonRedline {
		t.Fatalf("unpinned quota filter %+v", reason.Filtered)
	}

	pos[0].Kinds = []model.CardKind{model.KindDev}
	dev, _, err := call(t, now, led, channels, pos, model.Card{Kind: model.KindDev, Tier: model.TierT2}, nil)
	if err != nil || dev.Channel != "author" {
		t.Fatalf("unpinned positioning %+v err %v", dev, err)
	}
	listed, listedReason, err := call(t, now, led, channels, pos, model.Card{
		Kind: model.KindReview, Tier: model.TierT2, AuthorFamily: "other-fam",
	}, nil)
	if err != nil || listed.Channel == "author" {
		t.Fatalf("unlisted review kind still selected %+v err %v reason %+v", listed, err, listedReason)
	}

	objective, _, err := call(t, now, led, channels, pos, model.Card{
		Kind: model.KindReview, Tier: model.TierT2, AuthorFamily: "author-fam",
	}, func(r *Request) {
		r.Objective = model.Objective{Channel: "author", Model: "author-model"}
	})
	if err != nil || objective.Channel != "other" {
		t.Fatalf("objective pin should still yield %+v err %v", objective, err)
	}
}

func TestSelectManualPinRequiresAvailableOfferedModel(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "pin-ch", Family: "f", Models: []string{"listed"}, Health: model.HealthOK}
	down := model.Channel{ID: "down-ch", Family: "f", Models: []string{"listed"}, Health: model.HealthDegraded}

	_, _, err := Select(context.Background(), Request{
		Card:     markManualPin(model.Card{Kind: model.KindDev, Channel: ch.ID, Model: "missing"}),
		Channels: []model.Channel{ch}, Now: now,
	})
	if !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("unoffered model err %v", err)
	}
	_, _, err = Select(context.Background(), Request{
		Card:     markManualPin(model.Card{Kind: model.KindDev, Channel: down.ID, Model: "listed"}),
		Channels: []model.Channel{down}, Now: now,
	})
	if !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("unavailable channel err %v", err)
	}
}

func TestSelectManualPinBypassesForAnyKind(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	chat := model.Channel{ID: "chat", Family: "chat-fam", Models: []string{"chat-model"}, Health: model.HealthOK}
	exec := model.Channel{ID: "exec", Family: "exec-fam", Models: []string{"exec-model"}, Health: model.HealthOK}
	pos := []model.Positioning{
		{Model: "chat-model", Family: "chat-fam", Tiers: []model.Tier{model.TierT2}},
		{Model: "exec-model", Family: "exec-fam", Tiers: []model.Tier{model.TierT2}, Capabilities: []string{"exec"}},
	}
	for _, kind := range []model.CardKind{model.KindDev, model.KindReview, model.KindDesign, model.KindResearch, model.KindSpike} {
		card := markManualPin(model.Card{Kind: kind, Tier: model.TierT2, Channel: chat.ID, Model: "chat-model", Requires: []string{"exec"}})
		rt, _, err := Select(context.Background(), Request{
			Card: card, Channels: []model.Channel{chat, exec}, Positioning: pos, Now: now,
			CheckPinnedPool: true,
			SubscriptionPolicy: &SubscriptionPolicy{
				PoolBlocks: map[string]PoolBlock{chat.ID: {Scopes: quota.ExhaustionScopes{"channel:" + chat.ID: true}}},
			},
		})
		if err != nil || rt.Channel != chat.ID || rt.Model != "chat-model" {
			t.Fatalf("%s manual pin %+v err %v", kind, rt, err)
		}
	}
}

func TestSelectSystemWrittenChannelKeepsFilters(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	t.Run("same channel spike retry", func(t *testing.T) {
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
			Now: now,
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
	})

	t.Run("require different review retry", func(t *testing.T) {
		req := Request{
			Card: model.Card{Kind: model.KindReview, Tier: model.TierT1},
			Channels: []model.Channel{
				{ID: "preferred", Models: []string{"author", "reviewer"}, Health: model.HealthOK},
			},
			ChannelBilling: map[string]string{"preferred": string(BillingSubscription)},
			Positioning: []model.Positioning{
				{Model: "author", Tiers: []model.Tier{model.TierT1}},
				{Model: "reviewer", Tiers: []model.Tier{model.TierT1}, Preference: 1},
			},
			ReviewRouting: ReviewRouting{Mode: RequireDifferent, AuthorModel: "author"},
			Now:           now,
		}
		initial, _, err := Select(t.Context(), req)
		if err != nil || initial.Model != "reviewer" {
			t.Fatalf("initial route %v, err %v", initial, err)
		}
		req.Card.Channel = initial.Channel
		got, why, err := Select(t.Context(), req)
		if err != nil || got != initial || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonAuthorModel {
			t.Fatalf("retry route %v, reason %+v, err %v; want %v", got, why, err, initial)
		}
	})

	t.Run("auto route channel change", func(t *testing.T) {
		req := Request{
			Card: model.Card{Kind: model.KindSpike, Tier: model.TierT2, Channel: "shared", Requires: []string{"exec"}},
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
			CheckPinnedPool: true,
			Now:             now,
		}
		got, why, err := Select(t.Context(), req)
		if err != nil || got.Model != "allowed" || len(why.Filtered) != 3 ||
			why.Filtered[0].Reason != ReasonCapability || why.Filtered[1].Reason != ReasonExhaustionPool ||
			why.Filtered[2].Reason != ReasonSubscriptionRedline {
			t.Fatalf("system channel pin selected %+v, reason %+v: %v", got, why, err)
		}
	})
}

func TestSelectManualSpikePinBypassesCapabilityAndPool(t *testing.T) {
	req := Request{
		Card: markManualPin(model.Card{Kind: model.KindSpike, Channel: "shared", Requires: []string{"web"}}),
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"exec-only", "exec-and-web"}, Health: model.HealthOK,
		}},
		Positioning: []model.Positioning{
			{Model: "exec-only", Capabilities: []string{"exec"}},
			{Model: "exec-and-web", Capabilities: []string{"exec", "web"}},
		},
	}
	got, why, err := Select(t.Context(), req)
	if err != nil || got.Model != "exec-only" || len(why.Filtered) != 0 {
		t.Fatalf("manual channel pin selected %+v, reason %+v: %v", got, why, err)
	}
	req.Card.Model = "exec-only"
	req.Card = markManualPin(req.Card)
	if got, _, err := Select(t.Context(), req); err != nil || got.Model != "exec-only" {
		t.Fatalf("manual exact pin %+v: %v", got, err)
	}

	req = Request{
		Card: markManualPin(model.Card{Kind: model.KindSpike, Channel: "shared"}),
		Channels: []model.Channel{{
			ID: "shared", Models: []string{"chat", "exhausted", "excluded", "allowed"}, Health: model.HealthOK,
		}},
		Positioning: []model.Positioning{
			{Model: "exhausted", Capabilities: []string{"exec"}},
			{Model: "excluded", Capabilities: []string{"exec"}},
			{Model: "allowed", Capabilities: []string{"exec"}},
		},
		SubscriptionPolicy: &SubscriptionPolicy{
			PoolBlocks: map[string]PoolBlock{"shared": {Scopes: quota.ExhaustionScopes{"model:exhausted": true}}},
			RuleHits:   map[string]map[string][]model.SubscriptionRuleHit{"shared": {"excluded": {{Mode: "on", Action: RuleExclude}}}},
		},
		CheckPinnedPool: true,
	}
	got, why, err = Select(t.Context(), req)
	if err != nil || got.Model != "chat" || len(why.Filtered) != 0 {
		t.Fatalf("manual pool bypass selected %+v, reason %+v: %v", got, why, err)
	}
}
