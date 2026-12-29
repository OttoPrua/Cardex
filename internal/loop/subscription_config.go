package loop

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/OttoPrua/Cardex/internal/quota"
)

type SubscriptionRoutingConfig struct {
	Mode, RedlineMode, ResetBoostMode string
	Groups                            map[string]bool
	ProtectedChannels                 map[string]bool
	Floor, DefaultRedline             float64
	MaxAge, ResetGrace                time.Duration
	SuspectedFailures                 int
	SuspectedRecheck                  time.Duration
	Rules                             []SubscriptionRuleConfig
	// ManualOnlyModels are exact IDs or path.Match globs. Automatic routing
	// never selects them; only a manual operator card pin that names the
	// model explicitly may use them.
	ManualOnlyModels []string
	Balance          BalanceConfig
	// Keep the top-level billing map from the same config snapshot as balance.
	channelBilling map[string]string
}

func defaultSubscriptionRouting() SubscriptionRoutingConfig {
	return SubscriptionRoutingConfig{Mode: "off", RedlineMode: "off", ResetBoostMode: "off",
		Floor: .15, MaxAge: quota.SubscriptionMaxAge, ResetGrace: 20 * time.Minute,
		SuspectedFailures: 2, SuspectedRecheck: 12 * time.Hour, Balance: defaultBalanceConfig()}
}

func applySubscriptionRouting(cfg *Config, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	c := defaultSubscriptionRouting()
	body := struct {
		Mode              string            `json:"mode"`
		RedlineMode       string            `json:"redline_mode"`
		ResetBoost        string            `json:"reset_boost_mode"`
		Groups            []string          `json:"groups"`
		ProtectedChannels []string          `json:"protected_channels"`
		Floor             float64           `json:"floor"`
		Redline           float64           `json:"default_redline"`
		MaxAge            string            `json:"max_age"`
		ResetGrace        string            `json:"reset_grace"`
		SuspectedFailures int               `json:"suspected_failures"`
		SuspectedRecheck  string            `json:"suspected_recheck"`
		Rules             []json.RawMessage `json:"rules"`
		ManualOnlyModels  []string          `json:"manual_only_models"`
		Balance           json.RawMessage   `json:"balance"`
	}{Mode: c.Mode, RedlineMode: c.RedlineMode, ResetBoost: c.ResetBoostMode, Floor: c.Floor,
		MaxAge: c.MaxAge.String(), ResetGrace: c.ResetGrace.String(),
		SuspectedFailures: c.SuspectedFailures, SuspectedRecheck: c.SuspectedRecheck.String()}
	if err := json.Unmarshal(raw, &body); err != nil || string(raw) == "null" {
		cfg.Warnings = append(cfg.Warnings, "subscription_routing config unparsable")
		return
	}
	checkMode := func(name, value string, choices ...string) string {
		if slices.Contains(choices, value) {
			return value
		}
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing."+name)
		return "off"
	}
	c.Mode = checkMode("mode", body.Mode, "off", "shadow", "soft")
	c.RedlineMode = checkMode("redline_mode", body.RedlineMode, "off", "shadow", "enforce")
	c.ResetBoostMode = checkMode("reset_boost_mode", body.ResetBoost, "off", "shadow", "on")
	if body.Floor > 0 && body.Floor < 1 {
		c.Floor = body.Floor
	} else {
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.floor")
	}
	if body.Redline >= 0 && body.Redline <= 1 {
		c.DefaultRedline = body.Redline
	} else {
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.default_redline")
	}
	age, err := time.ParseDuration(body.MaxAge)
	switch {
	case err != nil || age <= 0:
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.max_age")
	case age > quota.SubscriptionMaxAge:
		cfg.Warnings = append(cfg.Warnings, "subscription_routing.max_age capped at "+quota.SubscriptionMaxAge.String())
	default:
		c.MaxAge = age
	}
	if grace, err := time.ParseDuration(body.ResetGrace); err == nil && grace >= 0 {
		c.ResetGrace = grace
	} else {
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.reset_grace")
	}
	c.Groups = make(map[string]bool, len(body.Groups))
	for _, key := range body.Groups {
		c.Groups[key] = true
	}
	c.ProtectedChannels = make(map[string]bool, len(body.ProtectedChannels))
	for _, id := range body.ProtectedChannels {
		c.ProtectedChannels[id] = true
	}
	c.Rules = parseSubscriptionRules(body.Rules, &cfg.Warnings)
	if body.SuspectedFailures > 0 {
		c.SuspectedFailures = body.SuspectedFailures
	} else {
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.suspected_failures")
	}
	if interval, err := time.ParseDuration(body.SuspectedRecheck); err == nil && interval > 0 {
		c.SuspectedRecheck = interval
	} else {
		cfg.Warnings = append(cfg.Warnings, "invalid subscription_routing.suspected_recheck")
	}
	c.ManualOnlyModels = parseManualOnlyModels(body.ManualOnlyModels, &cfg.Warnings)
	c.Balance = parseBalanceConfig(body.Balance, &cfg.Warnings)
	c.channelBilling = cfg.ChannelBilling
	cfg.SubscriptionRouting = c
}
