package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/OttoPrua/Cardex/internal/quota"
)

const nativeCodexTimeout = 15 * time.Second

func collectCodex(ctx context.Context, maxAge time.Duration) (*quota.Subscription, string) {
	binary, env, status := nativeRPCBinary(ctx, "codex")
	if status != "" {
		return nil, status
	}
	return fetchCodexUsage(ctx, binary, env, nativeCodexTimeout, maxAge)
}

func fetchCodexUsage(ctx context.Context, binary string, env []string, timeout, maxAge time.Duration) (*quota.Subscription, string) {
	raw, status := readNativeRPC(ctx, binary, []string{"-s", "read-only", "-a", "never", "app-server"}, env, timeout,
		"{\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":\"cardex\",\"version\":\"1\"}}}\n",
		"{\"method\":\"initialized\",\"params\":{}}\n{\"id\":2,\"method\":\"account/rateLimits/read\"}\n")
	if status != "" {
		return nil, status
	}
	return parseCodexLimits(raw, time.Now().UTC(), maxAge)
}

type codexRPCWindow struct {
	UsedPercent *float64 `json:"usedPercent"`
	Minutes     int      `json:"windowDurationMins"`
	ResetAt     *int64   `json:"resetsAt"`
}

func decodeCodexWindow(raw json.RawMessage) *codexRPCWindow {
	var w codexRPCWindow
	if json.Unmarshal(raw, &w) != nil || w.UsedPercent == nil || *w.UsedPercent < 0 || *w.UsedPercent > 100 || w.Minutes < 0 {
		return nil
	}
	return &w
}

func parseCodexLimits(raw json.RawMessage, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var result struct {
		RateLimits *struct {
			Primary   json.RawMessage `json:"primary"`
			Secondary json.RawMessage `json:"secondary"`
			Credits   json.RawMessage `json:"credits"`
		} `json:"rateLimits"`
	}
	if json.Unmarshal(raw, &result) != nil || result.RateLimits == nil {
		return nil, "invalid_snapshot"
	}
	limits := result.RateLimits
	primary, secondary := decodeCodexWindow(limits.Primary), decodeCodexWindow(limits.Secondary)
	const week = 7 * 24 * 60
	if (primary != nil && primary.Minutes == week && (secondary == nil || secondary.Minutes != week)) ||
		(primary == nil && secondary != nil && secondary.Minutes != week) {
		primary, secondary = secondary, primary
	}

	normalized := map[string]any{"provider": "codex", "source": "codex-cli"}
	if primary != nil || secondary != nil {
		usage := map[string]any{"updatedAt": now}
		for id, w := range map[string]*codexRPCWindow{"primary": primary, "secondary": secondary} {
			if w == nil {
				continue
			}
			window := map[string]any{"usedPercent": w.UsedPercent, "windowMinutes": w.Minutes}
			if w.ResetAt != nil && *w.ResetAt > 0 && *w.ResetAt < 253402300800 {
				window["resetsAt"] = time.Unix(*w.ResetAt, 0).UTC()
			}
			usage[id] = window
		}
		normalized["usage"] = usage
	}
	var credits struct {
		Balance string `json:"balance"`
	}
	if json.Unmarshal(limits.Credits, &credits) == nil {
		if balance, err := strconv.ParseFloat(credits.Balance, 64); err == nil && balance >= 0 && !math.IsInf(balance, 0) {
			normalized["credits"] = map[string]any{"remaining": balance, "updatedAt": now, "balanceReadSucceeded": true}
		}
	}
	if normalized["usage"] == nil && normalized["credits"] == nil {
		return nil, "invalid_snapshot"
	}
	sanitized, err := json.Marshal([]map[string]any{normalized})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(sanitized), "codex", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	return &sub, sub.State
}
