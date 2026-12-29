package loop

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestRouteInputUnknownQuotaConfirmationWithModesOff(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	ch := model.Channel{ID: "sub", SourceGroup: "shared", Runner: model.RunnerCodex, Models: []string{"worker"}, Health: model.HealthOK}
	channels := []model.Channel{ch}
	req := route.Request{Now: now, Channels: channels, Card: model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Positioning: []model.Positioning{{Model: "worker", Tiers: []model.Tier{model.TierT2}}}}
	if p := loadSubscriptionPolicy(home, channels, now); p != nil {
		t.Fatalf("empty home activated policy: %+v", p)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, string(ch.Runner), now); err != nil {
		t.Fatal(err)
	}
	p := loadSubscriptionPolicy(home, channels, now)
	if p == nil || p.Confirmations[quota.SubscriptionKey(ch.SourceGroup, ch.ID)] == nil || p.Balance != nil ||
		p.RecordSignals || p.ApplySoftAvoid || p.ShadowSoftAvoid || p.EnforceRedline || p.ShadowRedline ||
		p.ApplyResetBoost || p.ShadowResetBoost || len(p.RuleHits) != 0 {
		t.Fatalf("expected billing confirmation only: %+v", p)
	}
	req.SubscriptionPolicy = p
	if rt, why, err := route.Select(t.Context(), req); err != nil || rt.Channel != ch.ID || len(why.Subscription) != 0 {
		t.Fatalf("confirmed channel with no ledger: %+v %+v %v", rt, why, err)
	}

	// A conflicting provider must still invalidate the confirmation with all modes off.
	left := .8
	snap := quota.Subscription{Provider: "claude", Source: "oauth", CapturedAt: now, State: "known",
		Windows: []quota.SubscriptionWindow{{Name: "week", Remaining: &left, ResetAt: now.Add(time.Hour)}}}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, snap); err != nil {
		t.Fatal(err)
	}
	req.SubscriptionPolicy = loadSubscriptionPolicy(home, channels, now)
	if _, why, err := route.Select(t.Context(), req); !errors.Is(err, route.ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != route.ReasonUnknownQuota {
		t.Fatalf("conflicting snapshot admitted: %+v %v", why, err)
	}
}

func TestRouteInputBalanceOnlyDefaultRedline(t *testing.T) {
	home := t.TempDir()
	cfg := `{"subscription_routing":{"default_redline":0.15,"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"channels":["sub"]},"windows":[{"id":"week","estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ch := model.Channel{ID: "sub", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"worker"}}
	left := .18
	snap := quota.Subscription{Provider: string(ch.Runner), Source: "oauth", CapturedAt: now, State: "known",
		Windows: []quota.SubscriptionWindow{{ID: "week", Remaining: &left, ResetAt: now.Add(time.Hour)}}}
	if err := quota.SaveSubscription(home, "", ch.ID, snap); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, snap.Provider, now); err != nil {
		t.Fatal(err)
	}
	p := loadSubscriptionPolicy(home, []model.Channel{ch}, now)
	if p == nil || p.Balance == nil || p.DefaultRedline != .15 || p.EnforceRedline {
		t.Fatalf("balance-only policy: %+v", p)
	}
	req := route.Request{Now: now, Channels: []model.Channel{ch}, Card: model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Positioning: []model.Positioning{{Model: "worker", Tiers: []model.Tier{model.TierT2}}}, SubscriptionPolicy: p}
	if _, why, err := route.Select(t.Context(), req); !errors.Is(err, route.ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != "balance_reserve" {
		t.Fatalf("remaining .18 minus default reserve .15 cannot fit .05: %+v %v", why, err)
	}
}
