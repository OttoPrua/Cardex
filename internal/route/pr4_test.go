package route

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR4UnknownQuotaBillingMatrix(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	pos := []model.Positioning{{ID: "p", Model: "m", Family: "f", Tiers: []model.Tier{model.TierT2}, Preference: 1}}
	card := model.Card{ID: "c", Kind: model.KindDev, Tier: model.TierT2}

	cases := []struct {
		name    string
		ch      model.Channel
		policy  string
		billing map[string]string
		wantOK  bool
		reason  string
	}{
		{"synthetic allows in auto", model.Channel{ID: "f", Runner: model.RunnerFake, Models: []string{"m"}, Health: model.HealthOK}, "", nil, true, ""},
		{"unknown excludes in auto (D-09)", model.Channel{ID: "u", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}, "", nil, false, ReasonUnknownQuota},
		{"subscription allows in auto", model.Channel{ID: "s", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}, "auto", map[string]string{"s": "subscription"}, true, ""},
		{"metered excludes in auto", model.Channel{ID: "a", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}, "auto", map[string]string{"a": "metered_api"}, false, ReasonUnknownQuota},
		{"engine_profile excludes even if config says subscription", model.Channel{ID: "e", Runner: model.RunnerClaude, EngineProfile: "api-1", Models: []string{"m"}, Health: model.HealthOK}, "auto", map[string]string{"e": "subscription"}, false, ReasonUnknownQuota},
		{"global exclude blocks subscription", model.Channel{ID: "s", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}, "exclude", map[string]string{"s": "subscription"}, false, ReasonUnknownQuota},
		{"global allow relaxes metered", model.Channel{ID: "a", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}, "allow", map[string]string{"a": "metered_api"}, true, ""},
		{"invalid redline filtered", model.Channel{ID: "r", Runner: model.RunnerFake, Models: []string{"m"}, Health: model.HealthOK, Redline: math.NaN()}, "allow", nil, false, ReasonInvalidRedline},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, why, err := Select(ctx, Request{
				Card: card, Channels: []model.Channel{tc.ch}, Positioning: pos,
				UnknownQuota: tc.policy, ChannelBilling: tc.billing, Now: now,
			})
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected allowed, got err=%v filtered=%+v", err, why.Filtered)
				}
				return
			}
			if !errors.Is(err, ErrNoCandidate) {
				t.Fatalf("expected ErrNoCandidate, got %v", err)
			}
			if len(why.Filtered) == 0 || why.Filtered[0].Reason != tc.reason {
				t.Fatalf("expected reason %q, got %+v", tc.reason, why.Filtered)
			}
		})
	}
}

func TestPR4NonManualPinRespectsUnknownQuotaPolicy(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "api", Runner: model.RunnerGrok, Models: []string{"m"}, Health: model.HealthOK}
	pos := []model.Positioning{{ID: "p", Model: "m", Family: "f", Tiers: []model.Tier{model.TierT2}, Preference: 1}}

	// Non-manual pin (e.g. automatic saved route) must be blocked by unknown_quota.
	autoCard := model.Card{ID: "c", Kind: model.KindDev, Tier: model.TierT2, Channel: "api", Model: "m"}
	_, why, err := Select(ctx, Request{
		Card: autoCard, Channels: []model.Channel{ch}, Positioning: pos,
		UnknownQuota: "auto", ChannelBilling: map[string]string{"api": "metered_api"}, Now: now,
	})
	if !errors.Is(err, ErrNoCandidate) || len(why.Filtered) == 0 || why.Filtered[0].Reason != ReasonUnknownQuota {
		t.Fatalf("non-manual pin bypassed unknown_quota: err=%v filtered=%+v", err, why.Filtered)
	}

	// Explicit manual pin keeps its privilege.
	manualCard := autoCard
	manualCard.ManualChannel = "api"
	manualCard.ManualModel = "m"
	rt, _, err := Select(ctx, Request{
		Card: manualCard, Channels: []model.Channel{ch}, Positioning: pos,
		UnknownQuota: "auto", ChannelBilling: map[string]string{"api": "metered_api"}, Now: now,
	})
	if err != nil || rt.Channel != "api" || rt.Model != "m" {
		t.Fatalf("manual pin should keep privilege: rt=%+v err=%v", rt, err)
	}
}
