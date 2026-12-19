package loop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestSubscriptionRuleBoostInsideReleaseWindow(t *testing.T) {
	home := t.TempDir()
	raw := `{
  "subscription_routing": {
    "rules": [
      {
        "id": "weekly-redline-3tier",
        "mode": "on",
        "match": {
          "channel": "agy",
          "provider": "antigravity",
          "source": "cli",
          "window": {"period": "weekly", "id": "antigravity-quota-summary-gemini-weekly"},
          "models": ["gemini-*"]
        },
        "demote_below": 0.25,
        "exclude_below": 0.10,
        "release_within": "8h",
        "boost": [
          {"reset_within": "48h", "remaining_at_least": 0.45},
          {"reset_within": "24h", "remaining_at_least": 0.30},
          {"reset_within": "8h",  "remaining_at_least": 0.05}
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if len(cfg.Warnings) != 0 {
		t.Fatalf("expected zero warnings for release-window boost rule, got %v", cfg.Warnings)
	}
	if len(cfg.SubscriptionRouting.Rules) != 1 {
		t.Fatalf("expected 1 valid rule, got %d", len(cfg.SubscriptionRouting.Rules))
	}

	rule := cfg.SubscriptionRouting.Rules[0]
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	rem := 0.12
	w := quota.SubscriptionWindow{
		ID:        "antigravity-quota-summary-gemini-weekly",
		Period:    "weekly",
		Remaining: &rem,
		ResetAt:   now.Add(6 * time.Hour),
	}
	hits := rule.hits(model.Channel{ID: "agy"}, "gemini-3-pro", w, now)
	if len(hits) != 2 || hits[0].Action != route.RuleReleased || hits[1].Action != route.RuleBoost {
		t.Fatalf("expected [released, boost] inside release window at 12%% remaining, got %+v", hits)
	}

	// Outside release window (12h left, 12% remaining): demote applies, no boost.
	wOutside := quota.SubscriptionWindow{
		ID:        "antigravity-quota-summary-gemini-weekly",
		Period:    "weekly",
		Remaining: &rem,
		ResetAt:   now.Add(12 * time.Hour),
	}
	hitsOutside := rule.hits(model.Channel{ID: "agy"}, "gemini-3-pro", wOutside, now)
	if len(hitsOutside) != 1 || hitsOutside[0].Action != route.RuleDemote {
		t.Fatalf("expected [demote] outside release window at 12%% remaining, got %+v", hitsOutside)
	}
}

func TestSubscriptionRuleBoostOutsideReleaseWindowStillRejectsBelowDemote(t *testing.T) {
	home := t.TempDir()
	raw := `{
  "subscription_routing": {
    "rules": [
      {
        "id": "bad-boost-outside-release",
        "mode": "on",
        "match": {
          "channel": "agy",
          "provider": "antigravity",
          "window": {"period": "weekly"}
        },
        "demote_below": 0.25,
        "release_within": "8h",
        "boost": [
          {"reset_within": "24h", "remaining_at_least": 0.20}
        ]
      }
    ]
  }
}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if len(cfg.SubscriptionRouting.Rules) != 0 || len(cfg.Warnings) == 0 {
		t.Fatalf("expected boost outside release_within with remaining<=demote_below to be rejected, rules=%d warnings=%v",
			len(cfg.SubscriptionRouting.Rules), cfg.Warnings)
	}
}

func TestSubscriptionRoutingExampleTemplateLoadsCleanly(t *testing.T) {
	examplePath := filepath.Join("..", "..", "docs", "examples", "subscription-routing-rules.json")
	data, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("read example template: %v", err)
	}
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if len(cfg.Warnings) != 0 {
		t.Fatalf("example template produced warnings: %v", cfg.Warnings)
	}
	if len(cfg.SubscriptionRouting.Rules) != 3 {
		t.Fatalf("expected 3 rules in example template, got %d", len(cfg.SubscriptionRouting.Rules))
	}
}
