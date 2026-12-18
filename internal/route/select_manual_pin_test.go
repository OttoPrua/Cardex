package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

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
		card := review
		card.Channel, card.Model = author.ID, "author-model"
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
		Card:     model.Card{Kind: model.KindDev, Channel: ch.ID, Model: "missing"},
		Channels: []model.Channel{ch}, Now: now,
	})
	if !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("unoffered model err %v", err)
	}
	_, _, err = Select(context.Background(), Request{
		Card:     model.Card{Kind: model.KindDev, Channel: down.ID, Model: "listed"},
		Channels: []model.Channel{down}, Now: now,
	})
	if !errors.Is(err, ErrPinnedUnavailable) {
		t.Fatalf("unavailable channel err %v", err)
	}
}
