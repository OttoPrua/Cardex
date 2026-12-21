package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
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

	cfg = write(`{"subscription_routing":{"balance":{"mode":"balanced","unmanaged_policy":"fallback_only","min_horizon_hours":{"weekly":6},"pools":[{"id":"alpha","weight":1,"match":{"channels":["ch"],"models":["alpha-*"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05,"tail_ramp_start":"48h","tail_within":"8h","tail_reserve":0.4}]},{"id":"beta","match":{"channels":["ch"],"models":["beta-*"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.1,"estimated_cost":0.04}]}]}}}`)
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
