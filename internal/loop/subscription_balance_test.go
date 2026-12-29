package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestManualOnlyAndBalanceConfig(t *testing.T) {
	home := t.TempDir()
	cfg := LoadConfig(home)
	if cfg.SubscriptionRouting.Balance.Mode != "off" || len(cfg.SubscriptionRouting.ManualOnlyModels) != 0 {
		t.Fatalf("defaults %+v", cfg.SubscriptionRouting)
	}
	if policy := SubscriptionPolicyFor(home, nil, time.Now(), cfg.SubscriptionRouting); policy != nil {
		t.Fatalf("empty config must keep a nil policy: %+v", policy)
	}

	write := func(raw string) Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}

	cfg = write(`{"subscription_routing":{"manual_only_models":["scarce-high","scarce-*","["]}}`)
	if len(cfg.SubscriptionRouting.ManualOnlyModels) != 2 || !cfg.SubscriptionRouting.ManualOnly("scarce-high") ||
		!strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.manual_only_models") {
		t.Fatalf("manual only parse %+v warnings %v", cfg.SubscriptionRouting.ManualOnlyModels, cfg.Warnings)
	}
	policy := SubscriptionPolicyFor(home, nil, time.Now(), cfg.SubscriptionRouting)
	if policy == nil || !policy.ManualOnly("scarce-x") {
		t.Fatalf("policy should attach manual-only models: %+v", policy)
	}

	cfg = write(`{"subscription_routing":{"balance":{"mode":"balanced","unmanaged_policy":"fallback_only","min_horizon_hours":{"weekly":6},"pools":[{"id":"alpha","weight":1,"match":{"channels":["ch"],"models":["alpha-*"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05,"tail_ramp_start":"48h","tail_within":"8h","tail_reserve":0.1}]},{"id":"beta","match":{"channels":["ch"],"models":["beta-*"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.1,"estimated_cost":0.04}]}]}}}`)
	if len(cfg.Warnings) != 0 || cfg.SubscriptionRouting.Balance.Mode != "balanced" || len(cfg.SubscriptionRouting.Balance.Pools) != 2 {
		t.Fatalf("legal balance %+v warnings %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
	alpha := cfg.SubscriptionRouting.Balance.PoolsFor("ch", "", "alpha-one")
	beta := cfg.SubscriptionRouting.Balance.PoolsFor("ch", "", "beta-one")
	if len(alpha) != 1 || alpha[0].ID != "alpha" || alpha[0].Windows[0].ID != "alpha-week" {
		t.Fatalf("alpha pool %+v", alpha)
	}
	if len(beta) != 1 || beta[0].ID != "beta" || beta[0].Windows[0].ID != "beta-week" {
		t.Fatalf("beta pool %+v", beta)
	}
	if got := cfg.SubscriptionRouting.Balance.PoolsFor("other", "", "alpha-one"); len(got) != 0 {
		t.Fatalf("channel outside allowlist participated: %+v", got)
	}
	policy = SubscriptionPolicyFor(home, []model.Channel{{ID: "ch"}}, time.Now(), cfg.SubscriptionRouting)
	if policy == nil || policy.Balance == nil || policy.Balance.Mode != "balanced" {
		t.Fatalf("balance policy %+v", policy)
	}

	cfg = write(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"bad","windows":[{"period":"weekly","reserve":2,"estimated_cost":0.1}]}]}}}`)
	if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.balance") {
		t.Fatalf("invalid balance did not fail safe: %+v %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
}

func TestBalanceUnknownPolicyDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	raw := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"reserved","match":{"channels":["a"]},"windows":[{"period":"weekly","reserve":0.20,"estimated_cost":0.05}]},
		{"id":"mixed","match":{"channels":["b"]},"unknown_policy":"","windows":[
			{"period":"daily","reserve":0,"estimated_cost":0.05},
			{"period":"weekly","reserve":0.20,"tail_reserve":0,"estimated_cost":0.05}]},
		{"id":"override","match":{"channels":["c"]},"unknown_policy":"fallback_only","windows":[
			{"period":"weekly","reserve":0.20,"estimated_cost":0.05},
			{"period":"daily","reserve":0.10,"estimated_cost":0.05}]},
		{"id":"zero","match":{"channels":["d"]},"unknown_policy":"fallback_only","windows":[{"period":"weekly","reserve":0,"estimated_cost":0.05}]},
		{"id":"strict","match":{"channels":["e"]},"unknown_policy":"exclude","windows":[{"period":"weekly","estimated_cost":0.05}]},
		{"id":"ignored","match":{"channels":["f"]},"fallback_only":true,"windows":[{"period":"weekly","reserve":0.20,"estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	pools := cfg.SubscriptionRouting.Balance.Pools
	policy := SubscriptionPolicyFor(home, nil, time.Now(), cfg.SubscriptionRouting)
	if len(cfg.Warnings) != 2 || !strings.Contains(cfg.Warnings[0], "pools[2].unknown_policy=fallback_only") ||
		!strings.Contains(cfg.Warnings[0], "reserve") || !strings.Contains(cfg.Warnings[1], "pools[5].fallback_only=true is ignored") {
		t.Fatalf("want one warning per reserved fallback pool, got %v", cfg.Warnings)
	}
	want := []string{"exclude", "exclude", "fallback_only", "fallback_only", "exclude", "exclude"}
	if cfg.SubscriptionRouting.Balance.Mode != "balanced" || len(pools) != len(want) || policy == nil || policy.Balance == nil || len(policy.Balance.Pools) != len(want) {
		t.Fatalf("unexpected balance config: %v, warnings %v", pools, cfg.Warnings)
	}
	for i, expected := range want {
		if got := policy.Balance.Pools[i].UnknownPolicy; pools[i].UnknownPolicy != expected || got != expected {
			t.Errorf("%s: config=%q route=%q want %q", pools[i].ID, pools[i].UnknownPolicy, got, expected)
		}
	}
}

func TestParticipateRequiresExplicitEmptyWindows(t *testing.T) {
	home := t.TempDir()
	load := func(fields string) Config {
		t.Helper()
		raw := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
			{"id":"known","match":{"channels":["a"]},"windows":[{"period":"weekly","estimated_cost":0.05}]},
			{"id":"opt","match":{"channels":["b"]},` + fields + `}
		]}}}`
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}
	cfg := load(`"windows":[],"unknown_policy":"participate"`)
	policy := balancePolicyFrom(cfg.SubscriptionRouting.Balance)
	if len(cfg.Warnings) != 0 || policy == nil || policy.Mode != "balanced" || len(policy.Pools) != 2 ||
		policy.Pools[0].UnknownPolicy != "fallback_only" || policy.Pools[1].UnknownPolicy != "participate" || len(policy.Pools[1].Windows) != 0 {
		t.Fatalf("policy %+v warnings %v", policy, cfg.Warnings)
	}
	for _, fields := range []string{
		`"windows":[{"period":"weekly","reserve":0.2,"estimated_cost":0.05}],"unknown_policy":"participate"`,
		`"windows":[{"period":"weekly","reserve":0,"estimated_cost":0.05}],"unknown_policy":"participate"`,
		`"windows":[]`, `"windows":[],"unknown_policy":""`,
		`"windows":[],"unknown_policy":"fallback_only"`, `"windows":[],"unknown_policy":"exclude"`,
		`"windows":null,"unknown_policy":"participate"`, `"unknown_policy":"participate"`,
	} {
		cfg := load(fields)
		warnings := strings.Join(cfg.Warnings, "\n")
		if cfg.SubscriptionRouting.Balance.Mode != "off" || len(cfg.SubscriptionRouting.Balance.Pools) != 0 ||
			!strings.Contains(warnings, "invalid subscription_routing.balance.pools[1].") ||
			!strings.Contains(warnings, "windows") || !strings.Contains(warnings, "unknown_policy=participate") {
			t.Errorf("%s: balance %+v warnings %v", fields, cfg.SubscriptionRouting.Balance, cfg.Warnings)
		}
	}
}

func TestBalanceFailoverConfirmedPoolWithoutSnapshot(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	f := newFx(t, model.ModeManual)
	now := time.Now().UTC()
	ch := f.channel("alpha", "shared", "first")
	holder := f.card(model.Card{ID: "holder", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning})
	if err := f.db.CreateAttempt(f.ctx, &model.Attempt{
		ID: "live", Card: holder.ID, Route: model.Route{Channel: ch.ID, Model: ch.Models[0]}, StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	cfg := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"provider":"fixture"},"windows":[{"id":"week","reserve":0.2,"estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := WithSubscriptionTick(f.ctx, f.home)
	p := LoadSubscriptionPolicy(ctx, []model.Channel{ch}, now)
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	p.Confirmations[key] = &quota.MappingConfirmation{Key: key, Provider: "fixture", Fingerprint: quota.MappingFingerprint(ch, "fixture")}
	probe := f.card(model.Card{ID: "probe", Kind: model.KindDev, Tier: model.TierT2})
	req, err := routeRequestFrom(ctx, f.db, probe, f.obj, now, "", true)
	if err != nil {
		t.Fatal(err)
	}
	got := req.SubscriptionPolicy
	if got.PoolInFlight["shared"] != 1 || got.PoolReserved["shared"]["week"] != 0.05 {
		t.Fatalf("confirmed pool occupancy: in flight=%v reserved=%v", got.PoolInFlight, got.PoolReserved)
	}
}

func TestBalanceFailoverWaitsForSnapshotRefresh(t *testing.T) {
	for _, why := range []string{quota.ReasonMissing, quota.ReasonStale, "partial", quota.ReasonUnavailable,
		quota.ReasonNoKnownWindow, quota.ReasonResetElapsedAwaitingSnapshot} {
		t.Run(why, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			t.Setenv("GOCACHE", t.TempDir())
			now := time.Now().UTC()
			first := f.channel("first", "first", "primary")
			alt := f.channel("alt", "alt", "secondary")
			cfg := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
				{"id":"shared","match":{"provider":"codex"},"windows":[{"id":"week","reserve":0.2,"estimated_cost":0.05}]}
			]}}}`
			if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			mapping, err := quota.SaveMappingConfirmation(f.home, alt, "codex", now)
			if err != nil {
				t.Fatal(err)
			}
			reset := now.Add(time.Minute)
			low, high := 0.22, 0.80
			snap := quota.Subscription{Provider: mapping.Provider, Source: "oauth", State: "known", CapturedAt: now,
				Windows: []quota.SubscriptionWindow{{ID: "week", Remaining: &low, ResetAt: reset}}}
			switch why {
			case quota.ReasonStale:
				snap.CapturedAt = now.Add(-time.Hour)
			case "partial":
				snap.Windows = []quota.SubscriptionWindow{{ID: "other", Remaining: &high, ResetAt: now.Add(time.Hour)}}
			case quota.ReasonResetElapsedAwaitingSnapshot:
				snap.Windows = append(snap.Windows, quota.SubscriptionWindow{ID: "other", Remaining: &high, ResetAt: now.Add(time.Hour)})
			}
			if why != quota.ReasonMissing {
				if err := quota.SaveSubscription(f.home, alt.SourceGroup, alt.ID, snap); err != nil {
					t.Fatal(err)
				}
			}
			card := f.card(model.Card{ID: "work", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID, Status: model.CardHarvesting})
			attempt := f.attempt(card, 0, model.OutcomeNoOutput, first.ID, "")
			checkWaiting := func() model.Card {
				t.Helper()
				got := f.mustCard(card.ID)
				if got.Status != model.CardWaiting || got.WaitReason != subscriptionRetryPrefix+attempt.ID ||
					len(f.questions()) != 0 || len(f.events("auto_route")) != 0 {
					t.Fatalf("status=%s wait=%q questions=%d routes=%d", got.Status, got.WaitReason, len(f.questions()), len(f.events("auto_route")))
				}
				return got
			}
			f.stepAt(now)
			waiting := checkWaiting()
			ctx := WithSubscriptionTick(f.ctx, f.home)
			if why == quota.ReasonNoKnownWindow {
				// The disk reader marks an entirely expired snapshot unavailable.
				// Derive the quota signal directly from the last known snapshot.
				p := LoadSubscriptionPolicy(ctx, []model.Channel{first, alt}, reset)
				deriveQuotaSignal := quota.Signal
				sig := deriveQuotaSignal(&snap, nil, &mapping, alt, reset, 0)
				if sig.UnknownWhy != why {
					t.Fatalf("snapshot reason = %q, want %q", sig.UnknownWhy, why)
				}
				p.Signals[alt.ID] = sig
			}
			if err := ResumeSubscriptionRetry(ctx, f.db, f.home, waiting, reset); err != nil {
				t.Fatal(err)
			}
			waiting = checkWaiting()
			fresh := reset.Add(time.Second)
			writeLoopBalanceWindow(t, f.home, alt, "week", fresh, high)
			if err := ResumeSubscriptionRetry(WithSubscriptionTick(f.ctx, f.home), f.db, f.home, waiting, fresh); err != nil {
				t.Fatal(err)
			}
			got := f.mustCard(card.ID)
			if got.Status != model.CardReady || got.Channel != alt.ID || got.Model != alt.Models[0] || got.WaitReason != "" ||
				len(f.questions()) != 0 || len(f.events("auto_route")) != 1 {
				t.Fatalf("refresh: status=%s route=%s/%s wait=%q questions=%d routes=%d", got.Status, got.Channel, got.Model,
					got.WaitReason, len(f.questions()), len(f.events("auto_route")))
			}
		})
	}
}

func TestBalanceFailoverUnknownCannotFitFullWindow(t *testing.T) {
	f := newFx(t, model.ModeManual)
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Now().UTC()
	first := f.channel("first", "first", "primary")
	alt := f.channel("alt", "alt", "secondary")
	// A mismatched snapshot cannot move the probe out of the confirmed
	// pool. Even a full refresh cannot pay the second window's cost.
	if _, err := quota.SaveMappingConfirmation(f.home, alt, "codex", now); err != nil {
		t.Fatal(err)
	}
	high := 0.80
	snap := quota.Subscription{Provider: "claude", Source: "oauth", CapturedAt: now,
		Windows: []quota.SubscriptionWindow{{ID: "week", Remaining: &high, ResetAt: now.Add(time.Hour)}}}
	if err := quota.SaveSubscription(f.home, alt.SourceGroup, alt.ID, snap); err != nil {
		t.Fatal(err)
	}
	cfg := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"shared","match":{"provider":"codex"},"windows":[
			{"id":"week","reserve":0.2,"estimated_cost":0.05},
			{"period":"daily","reserve":0.98,"estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "work", Kind: model.KindDev, Tier: model.TierT2, Channel: first.ID, Status: model.CardHarvesting})
	f.attempt(card, 0, model.OutcomeNoOutput, first.ID, "")
	f.stepAt(now)
	if got := f.mustCard(card.ID); got.Status != model.CardNeedsInput || len(f.questions()) != 1 || len(f.events("auto_route")) != 0 {
		t.Fatalf("impossible reserve: status=%s questions=%d routes=%d", got.Status, len(f.questions()), len(f.events("auto_route")))
	}
}

func TestBalanceTailReserveOmittedAndExplicit(t *testing.T) {
	home := t.TempDir()
	write := func(raw string) Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	eval := func(t *testing.T, cfg Config, ttl time.Duration) float64 {
		t.Helper()
		if cfg.SubscriptionRouting.Balance.Mode != "balanced" || len(cfg.SubscriptionRouting.Balance.Pools) != 1 {
			t.Fatalf("balance config %+v warnings %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
		}
		specs := cfg.SubscriptionRouting.Balance.Pools[0].specs()
		if len(specs) != 1 {
			t.Fatalf("specs %+v", specs)
		}
		return quota.EffectiveHardReserve(specs[0], 0, now.Add(ttl), now)
	}

	omitted := write(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"family","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.15,"estimated_cost":0.05,"tail_ramp_start":"48h"}]}]}}}`)
	if omitted.SubscriptionRouting.Balance.Pools[0].Windows[0].TailReserve != nil {
		t.Fatalf("omitted tail_reserve was stored as %v", omitted.SubscriptionRouting.Balance.Pools[0].Windows[0].TailReserve)
	}
	for _, ttl := range []time.Duration{49 * time.Hour, 30 * time.Hour, 12 * time.Hour, 0} {
		if got := eval(t, omitted, ttl); got < 0.15-1e-9 || got > 0.15+1e-9 {
			t.Fatalf("omitted tail_reserve at %s = %v, want 0.15", ttl, got)
		}
	}

	explicit := write(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"family","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.15,"estimated_cost":0.05,"tail_ramp_start":"48h","tail_within":"24h","tail_reserve":0.05}]}]}}}`)
	for _, tc := range []struct {
		ttl  time.Duration
		want float64
	}{
		{49 * time.Hour, 0.15},
		{48 * time.Hour, 0.15},
		{36 * time.Hour, 0.10},
		{24 * time.Hour, 0.05},
		{0, 0.05},
	} {
		if got := eval(t, explicit, tc.ttl); got < tc.want-1e-9 || got > tc.want+1e-9 {
			t.Fatalf("explicit tail_reserve at %s = %v, want %v", tc.ttl, got, tc.want)
		}
	}

	zero := write(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"family","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.15,"estimated_cost":0.05,"tail_ramp_start":"48h","tail_within":"24h","tail_reserve":0}]}]}}}`)
	if zero.SubscriptionRouting.Balance.Pools[0].Windows[0].TailReserve == nil || *zero.SubscriptionRouting.Balance.Pools[0].Windows[0].TailReserve != 0 {
		t.Fatalf("explicit zero tail_reserve %+v", zero.SubscriptionRouting.Balance.Pools[0].Windows[0].TailReserve)
	}
	if got := eval(t, zero, 12*time.Hour); got < -1e-9 || got > 1e-9 {
		t.Fatalf("explicit tail_reserve 0 at 12h = %v", got)
	}

	for _, raw := range []string{
		`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"family","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.15,"estimated_cost":0.05,"tail_reserve":-0.01}]}]}}}`,
		`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"family","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.15,"estimated_cost":0.05,"tail_reserve":0.16}]}]}}}`,
	} {
		cfg := write(raw)
		if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.balance") {
			t.Fatalf("illegal tail_reserve did not fail safe: %+v %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
		}
	}
}

func TestBalanceDemoteDefaultsAndFailSafe(t *testing.T) {
	home := t.TempDir()
	write := func(raw string) Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}
	cfg := write(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"alpha","match":{"channels":["ch"],"models":["workhorse"]},"windows":[{"id":"week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`)
	if cfg.SubscriptionRouting.Balance.DemoteBehavior != "factor" || cfg.SubscriptionRouting.Balance.DemoteFactor != 0.25 || cfg.SubscriptionRouting.Balance.InflightPenalty != 0.2 {
		t.Fatalf("defaults %+v", cfg.SubscriptionRouting.Balance)
	}
	cfg = write(`{"subscription_routing":{"balance":{"mode":"balanced","demote_factor":1.5,"pools":[{"id":"alpha","match":{"channels":["ch"],"models":["workhorse"]},"windows":[{"id":"week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`)
	if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.balance") {
		t.Fatalf("illegal demote_factor did not fail safe: %+v %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
}

func TestBalanceEmptyMatchRejected(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"all","match":{},"windows":[{"id":"week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), "invalid subscription_routing.balance") {
		t.Fatalf("empty match did not fail safe: %+v %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
}

func TestCandidatesFromChannelsSkipsManualOnly(t *testing.T) {
	channels := []model.Channel{{ID: "ch", Tier: model.TierT2, Models: []string{"scarce-high", "workhorse"}}}
	_, rows := candidatesFromChannels(channels, SubscriptionRoutingConfig{})
	if len(rows) != 2 {
		t.Fatalf("baseline rows %+v", rows)
	}
	bound, rows := candidatesFromChannels(channels, SubscriptionRoutingConfig{ManualOnlyModels: []string{"scarce-*"}})
	if len(rows) != 1 || rows[0].Model != "workhorse" || len(bound[0].Models) != 1 || bound[0].Models[0] != "workhorse" {
		t.Fatalf("filtered %+v %+v", bound, rows)
	}
}

func TestBalanceExplicitZeroInflightPenaltyConfig(t *testing.T) {
	home := t.TempDir()
	raw := `{"subscription_routing":{"balance":{"mode":"balanced","inflight_penalty":0,"pools":[{"id":"alpha","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if len(cfg.Warnings) != 0 || cfg.SubscriptionRouting.Balance.InflightPenalty != 0 {
		t.Fatalf("explicit zero penalty %+v warnings %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
	policy := SubscriptionPolicyFor(home, []model.Channel{{ID: "ch"}}, time.Now(), cfg.SubscriptionRouting)
	if policy == nil || policy.Balance == nil || policy.Balance.InflightPenalty != 0 {
		t.Fatalf("route policy lost explicit zero: %+v", policy)
	}
}

func TestBalanceIDOnlyWindowHasMinimumHorizon(t *testing.T) {
	home := t.TempDir()
	raw := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"alpha","match":{"channels":["ch"]},"windows":[{"id":"custom","reserve":0,"estimated_cost":0.05}]}]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if len(cfg.Warnings) != 0 || cfg.SubscriptionRouting.Balance.Mode != "balanced" {
		t.Fatalf("id-only window config %+v warnings %v", cfg.SubscriptionRouting.Balance, cfg.Warnings)
	}
	window := cfg.SubscriptionRouting.Balance.Pools[0].Windows[0]
	if window.MinHorizon != time.Hour {
		t.Fatalf("id-only minimum horizon %s, want 1h", window.MinHorizon)
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	remaining := 0.50
	eval := quota.EvaluatePoolBalance("alpha", quota.SubscriptionSignal{
		State:   quota.SignalUsable,
		Windows: []quota.SubscriptionWindow{{ID: "custom", Remaining: &remaining, ResetAt: now.Add(5 * time.Minute)}},
	}, 0, cfg.SubscriptionRouting.Balance.Pools[0].specs(), nil, model.TierT2, now)
	if len(eval.Windows) != 1 || eval.Windows[0].EffectiveHours != 1 || eval.Windows[0].Throughput != 10 {
		t.Fatalf("near-reset weight inputs %+v", eval.Windows)
	}
}

func TestBalanceInvalidWindowFieldHasExactWarning(t *testing.T) {
	home := t.TempDir()
	raw := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[{"id":"alpha","match":{"channels":["ch"]},"windows":[{"id":"week","period":"weekly","reserve":2,"estimated_cost":0.05}]}]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	want := "invalid subscription_routing.balance.pools[0].windows[0].reserve"
	if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), want) {
		t.Fatalf("invalid reserve fail-safe %+v warnings %v, want %q", cfg.SubscriptionRouting.Balance, cfg.Warnings, want)
	}

	raw = `{"subscription_routing":{"balance":{"mode":"balanced","inflight_penalty":"zero"}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = LoadConfig(home)
	want = "invalid subscription_routing.balance.inflight_penalty"
	if cfg.SubscriptionRouting.Balance.Mode != "off" || !strings.Contains(strings.Join(cfg.Warnings, "\n"), want) {
		t.Fatalf("invalid penalty fail-safe %+v warnings %v, want %q", cfg.SubscriptionRouting.Balance, cfg.Warnings, want)
	}
}
