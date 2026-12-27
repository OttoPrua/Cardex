package loop

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestProtectedChannelsWorkWithSubscriptionModesOff(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"subscription_routing":{"protected_channels":["scarce"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	c := LoadConfig(home).SubscriptionRouting
	policy := SubscriptionPolicyFor(home, nil, time.Now(), c)
	if c.Mode != "off" || policy == nil || !policy.ProtectedChannels["scarce"] {
		t.Fatalf("config=%+v policy=%+v", c, policy)
	}
}

func TestSubscriptionRoutingConfig(t *testing.T) {
	home := t.TempDir()
	cfg := LoadConfig(home)
	assertOff := func(c SubscriptionRoutingConfig) {
		t.Helper()
		if c.Mode != "off" || c.RedlineMode != "off" || c.ResetBoostMode != "off" {
			t.Fatalf("subscription routing is not off: %+v", c)
		}
	}
	assertOff(cfg.SubscriptionRouting)
	load := func(raw string) Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}
	cfg = load(`{"subscription_routing":{"mode":"invalid","redline_mode":"invalid","reset_boost_mode":"invalid","floor":2,"default_redline":-1,"max_age":"-2m","reset_grace":"bad"}}`)
	assertOff(cfg.SubscriptionRouting)
	if len(cfg.Warnings) != 7 || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.max_age") ||
		cfg.SubscriptionRouting.MaxAge != 15*time.Minute || cfg.SubscriptionRouting.Floor != .15 {
		t.Fatalf("invalid values did not warn and fall back: %+v / %v", cfg.SubscriptionRouting, cfg.Warnings)
	}
	cfg = load(`{"subscription_routing":{"mode":"soft","redline_mode":"enforce","reset_boost_mode":"on","groups":["group:sub"],"floor":0.25,"default_redline":0.1,"max_age":"5m","reset_grace":"1m"}}`)
	c := cfg.SubscriptionRouting
	if len(cfg.Warnings) != 0 || c.Mode != "soft" || c.RedlineMode != "enforce" || c.ResetBoostMode != "on" ||
		!c.Groups["group:sub"] || c.Floor != .25 || c.DefaultRedline != .1 || c.MaxAge != 5*time.Minute || c.ResetGrace != time.Minute {
		t.Fatalf("legal config did not parse: %+v / %v", c, cfg.Warnings)
	}
	cfg = load(`{"subscription_routing":{"max_age":"15m"}}`)
	if cfg.SubscriptionRouting.MaxAge != 15*time.Minute || len(cfg.Warnings) != 0 {
		t.Fatalf("max_age at cap: %v / %v", cfg.SubscriptionRouting.MaxAge, cfg.Warnings)
	}
	cfg = load(`{"subscription_routing":{"mode":"soft","max_age":"1h"}}`)
	if cfg.SubscriptionRouting.MaxAge != 15*time.Minute || cfg.SubscriptionRouting.Mode != "soft" ||
		len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "subscription_routing.max_age") || !strings.Contains(cfg.Warnings[0], "15m") {
		t.Fatalf("max_age above cap: %+v / %v", cfg.SubscriptionRouting, cfg.Warnings)
	}
}

func TestSubscriptionDevRouteUsesHome(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	f := newFx(t, model.ModeAuto)
	now := time.Now().UTC()
	ch := f.channel("route", "sub", "model")
	ch.Redline = .2
	if err := f.db.UpdateChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(`{"subscription_routing":{"redline_mode":"enforce"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	floor := .1
	s := quota.Subscription{Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now,
		Windows: []quota.SubscriptionWindow{{Name: "week", Remaining: &floor, ResetAt: now.Add(time.Hour)}}}
	if err := quota.SaveSubscription(f.home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(f.home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_HOME", t.TempDir()) // WithHome must win over this unrelated home.
	ctx := WithHome(f.ctx, f.home)
	req, err := routeRequestFrom(ctx, f.db, model.Card{Kind: model.KindDev, Tier: model.TierT2}, f.obj, now, "", true)
	if err != nil {
		t.Fatal(err)
	}
	_, reason, err := route.Select(ctx, req)
	if !errors.Is(err, route.ErrNoCandidate) || len(reason.Filtered) == 0 || reason.Filtered[0].Reason != route.ReasonSubscriptionRedline {
		t.Fatalf("recovery selection did not apply subscription routing: %+v %v", reason, err)
	}
	if hold, err := quota.ReadRedlineHold(f.home, quota.SubscriptionKey(ch.SourceGroup, ch.ID)); err != nil || hold != nil {
		t.Fatalf("read-only route input wrote a hold: %+v %v", hold, err)
	}
}
