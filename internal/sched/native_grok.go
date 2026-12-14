package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const nativeGrokTimeout = 15 * time.Second

func collectGrok(ctx context.Context, maxAge time.Duration) (*quota.Subscription, string) {
	binary, env, status := nativeRPCBinary(ctx, "grok")
	if status != "" {
		return nil, status
	}
	env = proc.WithoutCompatibleCredentials(env, []string{"GROK_API_KEY", "XAI_API_KEY"})
	return fetchGrokUsage(ctx, binary, env, nativeGrokTimeout, maxAge)
}

func fetchGrokUsage(ctx context.Context, binary string, env []string, timeout, maxAge time.Duration) (*quota.Subscription, string) {
	raw, status := readNativeRPC(ctx, binary, []string{"agent", "stdio"}, env, timeout,
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"1\",\"clientCapabilities\":{\"fs\":{\"readTextFile\":false,\"writeTextFile\":false},\"terminal\":false}}}\n",
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"_x.ai/billing\",\"params\":{}}\n")
	if status != "" {
		return nil, status
	}
	return parseGrokBilling(raw, time.Now().UTC(), maxAge)
}

type grokAmount struct {
	Value *float64 `json:"val"`
}

type grokBillingPeriod struct {
	Start string `json:"billingPeriodStart"`
	End   string `json:"billingPeriodEnd"`
}

func parseGrokBilling(raw json.RawMessage, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var result struct {
		Config *struct {
			Percent       *float64        `json:"creditUsagePercent"`
			Prepaid       json.RawMessage `json:"prepaidBalance"`
			OnDemandCap   *grokAmount     `json:"onDemandCap"`
			OnDemandUsed  *grokAmount     `json:"onDemandUsed"`
			CurrentPeriod *struct {
				Start string `json:"start"`
				End   string `json:"end"`
			} `json:"currentPeriod"`
			grokBillingPeriod
		} `json:"config"`
		BillingCycle *grokBillingPeriod `json:"billingCycle"`
		MonthlyLimit *grokAmount        `json:"monthlyLimit"`
		Usage        *struct {
			TotalUsed *grokAmount `json:"totalUsed"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return nil, "invalid_snapshot"
	}
	var percent *float64
	var start, end time.Time
	var walletKnown, walletEmpty bool
	if config := result.Config; config != nil {
		walletKnown, walletEmpty = parseGrokPrepaid(config.Prepaid)
		percent = config.Percent
		if percent == nil {
			percent = grokUsedPercent(config.OnDemandUsed, config.OnDemandCap)
		}
		if period := config.CurrentPeriod; period != nil {
			start, end = grokPeriodDates(period.Start, period.End)
		}
		if end.IsZero() {
			start, end = grokPeriodDates(config.Start, config.End)
		}
	}
	if percent == nil && !walletKnown && result.Usage != nil {
		percent = grokUsedPercent(result.Usage.TotalUsed, result.MonthlyLimit)
		start, end = time.Time{}, time.Time{}
		if cycle := result.BillingCycle; cycle != nil {
			start, end = grokPeriodDates(cycle.Start, cycle.End)
		}
	}
	if percent == nil && !walletKnown {
		return nil, "invalid_snapshot"
	}
	usage := map[string]any{"updatedAt": now}
	if percent != nil {
		window := map[string]any{"usedPercent": min(100, max(0, *percent))}
		if !end.IsZero() {
			window["resetsAt"] = end
			if !start.IsZero() && !start.After(now) && end.After(start) {
				window["windowMinutes"] = int(end.Sub(start) / time.Minute)
			}
		}
		usage["primary"] = window
	}
	normalized, err := json.Marshal([]map[string]any{{"provider": "grok", "source": "grok-cli", "usage": usage}})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(normalized), "grok", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	if walletEmpty && (percent == nil || (sub.State == "known" && *percent >= 100)) {
		return &sub, quota.GrokBalanceExhausted
	}
	return &sub, sub.State
}

func grokPeriodDates(start, end string) (time.Time, time.Time) {
	from, _ := time.Parse(time.RFC3339Nano, start)
	to, _ := time.Parse(time.RFC3339Nano, end)
	return from, to
}

func grokUsedPercent(used, limit *grokAmount) *float64 {
	if used == nil || used.Value == nil || limit == nil || limit.Value == nil || *limit.Value <= 0 {
		return nil
	}
	percent := min(1, max(0, *used.Value / *limit.Value)) * 100
	return &percent
}

func parseGrokPrepaid(raw json.RawMessage) (known, empty bool) {
	var wallet map[string]json.RawMessage
	if json.Unmarshal(raw, &wallet) != nil || wallet == nil {
		return false, false
	}
	if len(wallet) == 0 {
		return true, true
	}
	cents, err := strconv.ParseInt(strings.Trim(string(wallet["val"]), "\""), 10, 64)
	return err == nil && cents >= 0, err == nil && cents == 0
}
