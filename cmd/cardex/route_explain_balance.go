package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

func writeBalanceExplain(stdout io.Writer, reason model.RouteReason) {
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
	for _, filtered := range reason.Filtered {
		if filtered.Reason == "manual_only" || filtered.Reason == "balance_reserve" || filtered.Reason == "pool_concurrency" || filtered.Reason == "unknown_quota" {
			fmt.Fprintf(stdout, "filtered %s/%s %s\n", filtered.Channel, filtered.Model, filtered.Reason)
		}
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
