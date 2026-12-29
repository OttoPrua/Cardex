package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

type routeConfigDiagnostics struct {
	ConfigWarnings []string `json:"config_warnings,omitempty"`
	BalanceMode    string   `json:"balance_mode"`
}

func configDiagnostics(cfg loop.Config) routeConfigDiagnostics {
	return routeConfigDiagnostics{ConfigWarnings: cfg.Warnings, BalanceMode: cfg.SubscriptionRouting.Balance.Mode}
}

func (d routeConfigDiagnostics) writeWarnings(stdout io.Writer) {
	if len(d.ConfigWarnings) != 0 {
		fmt.Fprintf(stdout, "config_warnings (balance_mode=%s)\n", d.BalanceMode)
		for _, warning := range d.ConfigWarnings {
			fmt.Fprintf(stdout, "  %s\n", warning)
		}
	}
}

type routeSubscription struct {
	quota.SubscriptionStatus
	channelHealthDiagnostic
	BillingBasis   string `json:"billing_basis"`
	TelemetryState string `json:"telemetry_state"`
}

func routeSubscriptions(home string, cfg loop.Config, channels []model.Channel, statuses []quota.SubscriptionStatus) []routeSubscription {
	c := cfg.SubscriptionRouting
	if statuses == nil {
		statuses = quota.SubscriptionStatuses(home, channels, time.Now(), c.MaxAge, c.DefaultRedline)
	}
	byID := make(map[string]model.Channel, len(channels))
	for _, ch := range channels {
		byID[ch.ID] = ch
	}
	out := make([]routeSubscription, 0, len(statuses))
	for _, s := range statuses {
		ch := byID[s.Channel]
		d := routeSubscription{SubscriptionStatus: s, channelHealthDiagnostic: healthDiagnostic(ch)}
		// Mapping is checked independently of freshness, including when the snapshot is absent.
		confirmed := s.Mapping == "confirmed" && s.UnknownWhy != quota.ReasonMappingChanged && s.UnknownWhy != quota.ReasonProviderMismatch
		mode := route.ClassifyChannelBilling(ch, cfg.ChannelBilling, confirmed)
		switch mode {
		case route.BillingSubscription:
			d.BillingBasis = "confirmed_subscription"
			if cfg.ChannelBilling[ch.ID] == string(route.BillingSubscription) {
				d.BillingBasis = "explicit_subscription"
			}
		case route.BillingUnknown:
			d.BillingBasis = "unknown_billing"
		default:
			d.BillingBasis = string(mode)
		}
		switch {
		case s.State == string(quota.SignalUsable):
			d.TelemetryState = "usable"
		case s.UnknownWhy == quota.ReasonMissing:
			d.TelemetryState = "missing_snapshot"
			if mode == route.BillingSubscription && s.Mapping == quota.ReasonUnconfirmed && !expectsBalanceWindow(c.Balance, ch) {
				d.TelemetryState = "unmeasured"
			}
		default:
			d.TelemetryState = "fault:" + s.UnknownWhy
		}
		out = append(out, d)
	}
	return out
}

// Without a confirmation or snapshot, a provider-qualified pool cannot match.
func expectsBalanceWindow(balance loop.BalanceConfig, ch model.Channel) bool {
	names := ch.Models
	if len(names) == 0 {
		names = []string{""}
	}
	for _, name := range names {
		pools := balance.PoolsFor(ch.ID, "", route.SubscriptionModelName(name, ch.ID))
		if len(pools) > 0 && len(pools[0].Windows) > 0 {
			return true
		}
	}
	return false
}

func writeRouteDiagnostics(stdout io.Writer, cfg routeConfigDiagnostics, statuses []routeSubscription) {
	cfg.writeWarnings(stdout)
	for _, s := range statuses {
		fmt.Fprintf(stdout, "channel %s billing_basis=%s telemetry_state=%s", s.Channel, s.BillingBasis, s.TelemetryState)
		if s.RecoveryCommand != "" {
			fmt.Fprintf(stdout, " %s recovery_command=%s", s.description(), s.RecoveryCommand)
		}
		fmt.Fprintln(stdout)
	}
}

func writeBalanceExplain(stdout io.Writer, reason model.RouteReason) {
	for _, filtered := range reason.Filtered {
		if filtered.Reason != "" {
			fmt.Fprintf(stdout, "filtered %s/%s %s\n", filtered.Channel, filtered.Model, filtered.Reason)
		}
	}
	rec := reason.Balance
	if rec == nil {
		return
	}
	pool := rec.ChosenPool
	if pool == "" {
		pool = "unmanaged"
	}
	fmt.Fprintln(stdout, "balance")
	fmt.Fprintf(stdout, "mode=%s applied=%t chosen_pool=%s\n", emptyDash(rec.Mode), rec.Applied, pool)
	fmt.Fprintf(stdout, "baseline=%s chosen=%s choice=%s\n", emptyDash(rec.Baseline), emptyDash(rec.Chosen), balanceChoiceKind(reason, rec))
	fmt.Fprintf(stdout, "bottleneck_window=%s remaining=%s available=%s reserved=%s in_flight=%s estimated_cost=%s\n",
		emptyDash(rec.BottleneckWindow), floatOrUnknown(rec.Remaining), floatOrUnknown(rec.Available),
		floatOrUnknown(rec.HardReserve), floatOrUnknown(rec.InFlightReserved), floatOrUnknown(rec.EstimatedCost))
	fmt.Fprintf(stdout, "family_reserve=%s hours_until_reset=%s tail_ramp=%s confidence=%s fallback=%s\n",
		floatOrUnknown(rec.HardReserve), floatOrUnknown(rec.HoursUntilReset), tailRampStatus(rec), emptyDash(rec.Confidence), emptyDash(rec.FallbackReason))
	if rec.Mode == "shadow" && rec.Baseline != "" && rec.Chosen != "" && rec.Baseline != rec.Chosen {
		fmt.Fprintf(stdout, "shadow_diverged baseline=%s chosen=%s\n", rec.Baseline, rec.Chosen)
	}
	for _, pool := range rec.Pools {
		fmt.Fprintf(stdout, "pool %s state=%s exclude=%s remaining=%s available=%s reserved=%s in_flight=%d weight=%g share=%g top=%s\n",
			pool.PoolID, emptyDash(pool.State), emptyDash(pool.ExcludeReason), floatOrUnknown(pool.Remaining),
			floatOrUnknown(pool.Available), floatOrUnknown(pool.HardReserve), pool.InFlightCount, pool.Weight, pool.Share, emptyDash(pool.TopCandidate))
	}
}

func balanceChoiceKind(reason model.RouteReason, rec *model.BalanceRecord) string {
	chosen := rec.Chosen
	if chosen == "" {
		chosen = rec.Baseline
	}
	if boost := reason.ResetBoost; boost != nil && boost.Applied && (boost.Chosen == chosen || balanceHasString(boost.Boosted, chosen)) {
		return "boost_priority"
	}
	for _, rule := range reason.SubscriptionRules {
		if rule.Action != "boost" {
			continue
		}
		key := rule.Channel + "/" + rule.Model
		if key == chosen || (rule.Model == "" && strings.HasPrefix(chosen, rule.Channel+"/")) {
			return "boost_priority"
		}
	}
	if rec.FallbackReason != "" {
		return "fallback"
	}
	if rec.Applied && rec.Baseline != "" && rec.Chosen != "" && rec.Baseline != rec.Chosen {
		return "weighted_balance"
	}
	if rec.Mode == "shadow" && rec.Baseline != rec.Chosen {
		return "weighted_balance_shadow"
	}
	return "baseline"
}

func tailRampStatus(rec *model.BalanceRecord) string {
	if rec.HoursUntilReset == nil || rec.HardReserve == nil {
		return "unknown"
	}
	return "recorded"
}

func floatOrUnknown(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%g", *v)
}

func balanceHasString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
