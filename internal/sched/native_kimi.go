package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const (
	kimiKeyEnv         = "CARDEX_API_KIMI_USAGE_KEY"
	kimiAPISource      = "Kimi Code API key"
	kimiSessionMinutes = 5 * 60
	kimiWeeklyMinutes  = 7 * 24 * 60
	kimiMonthlyMinutes = 30 * 24 * 60
)

func collectKimi(ctx context.Context, cfg loop.KimiCollectorConfig, maxAge time.Duration) (*quota.Subscription, string) {
	key, status := nativeAPIKey(kimiKeyEnv, cfg.APIKeyFile)
	if status != "" {
		return nil, status
	}
	host := "https://api.kimi.com"
	if cfg.Region == "global" {
		host = "https://api.kimi.ai"
	}
	return fetchKimiUsage(ctx, host, key, maxAge)
}

func fetchKimiUsage(ctx context.Context, host, key string, maxAge time.Duration) (*quota.Subscription, string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+"/coding/v1/usages", nil)
	if err != nil {
		return nil, "collector_failed"
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, "collector_timeout"
		}
		return nil, "collector_failed"
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		sub, status := parseKimiUsage(resp.Body, time.Now(), maxAge)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, "collector_timeout"
		}
		return sub, status
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, "collector_unauthorized"
	case http.StatusTooManyRequests:
		return nil, "collector_rate_limited"
	default:
		return nil, "collector_failed"
	}
}

type kimiRateWindow struct {
	UsedPercent float64    `json:"usedPercent"`
	Minutes     int        `json:"windowMinutes,omitempty"`
	ResetAt     *time.Time `json:"resetsAt,omitempty"`
}

type kimiRatioPool struct {
	UsedRatio *float64 `json:"used_ratio"`
	ResetTime string   `json:"reset_time"`
}

func (p kimiRatioPool) window(minutes int) *kimiRateWindow {
	if p.UsedRatio == nil || *p.UsedRatio < 0 {
		return nil
	}
	return &kimiRateWindow{math.Min(1, *p.UsedRatio) * 100, minutes, kimiReset(p.ResetTime)}
}

type kimiCountWindow struct {
	Limit          json.RawMessage `json:"limit"`
	Used           json.RawMessage `json:"used"`
	Remaining      json.RawMessage `json:"remaining"`
	ResetTime      string          `json:"resetTime"`
	ResetAt        string          `json:"resetAt"`
	ResetTimeSnake string          `json:"reset_time"`
	ResetAtSnake   string          `json:"reset_at"`
}

func kimiCount(raw json.RawMessage) (float64, bool) {
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	value, err := n.Float64()
	return value, err == nil && value >= 0 && value == math.Trunc(value)
}

func (w kimiCountWindow) window(minutes int) *kimiRateWindow {
	limit, ok := kimiCount(w.Limit)
	if !ok || limit == 0 {
		return nil
	}
	used, ok := kimiCount(w.Used)
	if !ok {
		remaining, valid := kimiCount(w.Remaining)
		if !valid || remaining > limit {
			return nil
		}
		used = limit - remaining
	}
	reset := kimiReset(w.ResetTime, w.ResetAt, w.ResetTimeSnake, w.ResetAtSnake)
	return &kimiRateWindow{math.Min(1, used/limit) * 100, minutes, reset}
}

func kimiReset(values ...string) *time.Time {
	for _, raw := range values {
		if reset, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return &reset
		}
	}
	return nil
}

func kimiPreferredWindow(ratio, counts *kimiRateWindow) *kimiRateWindow {
	if ratio == nil {
		return counts
	}
	if counts != nil && counts.Minutes == ratio.Minutes && counts.UsedPercent > ratio.UsedPercent &&
		counts.ResetAt != nil && ratio.ResetAt != nil {
		delta := counts.ResetAt.Sub(*ratio.ResetAt)
		if delta >= -2*time.Second && delta <= 2*time.Second {
			return counts
		}
	}
	return ratio
}

func parseKimiUsage(r io.Reader, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var payload struct {
		Usage  kimiCountWindow `json:"usage"`
		Usages struct {
			Session kimiRatioPool `json:"limit_5h"`
			Weekly  kimiRatioPool `json:"limit_7d"`
			Monthly kimiRatioPool `json:"limit_month_total"`
		} `json:"usages"`
		Limits []struct {
			Window *struct {
				Duration int    `json:"duration"`
				Unit     string `json:"timeUnit"`
			} `json:"window"`
			Detail kimiCountWindow `json:"detail"`
		} `json:"limits"`
	}
	raw, err := io.ReadAll(io.LimitReader(r, collectorMaxOutput+1))
	if err != nil || len(raw) > collectorMaxOutput || json.Unmarshal(raw, &payload) != nil {
		return nil, "invalid_snapshot"
	}
	weekly := kimiPreferredWindow(payload.Usages.Weekly.window(kimiWeeklyMinutes), payload.Usage.window(kimiWeeklyMinutes))
	var sessionCounts *kimiRateWindow
	if len(payload.Limits) > 0 {
		limit := payload.Limits[0]
		minutes := kimiSessionMinutes
		if w := limit.Window; w != nil {
			minutes = 0
			factor := map[string]int{"TIME_UNIT_MINUTE": 1, "TIME_UNIT_HOUR": 60, "TIME_UNIT_DAY": 24 * 60}[w.Unit]
			if factor > 0 && w.Duration > 0 && w.Duration <= math.MaxInt/factor {
				minutes = w.Duration * factor
			}
		}
		sessionCounts = limit.Detail.window(minutes)
	}
	session := kimiPreferredWindow(payload.Usages.Session.window(kimiSessionMinutes), sessionCounts)
	monthly := payload.Usages.Monthly.window(kimiMonthlyMinutes)
	if weekly == nil && session == nil && monthly == nil {
		return nil, "invalid_snapshot"
	}
	usage := map[string]any{"updatedAt": now, "primary": weekly, "secondary": session}
	if monthly != nil {
		usage["extraRateWindows"] = []map[string]any{{"id": "kimi-monthly", "title": "Total usage", "window": monthly}}
	}
	raw, err = json.Marshal([]map[string]any{{
		"provider": "kimi", "source": kimiAPISource, "usage": usage,
		"rateWindowLabels": map[string]string{"primary": "7-day usage", "secondary": "5-hour usage"},
	}})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(raw), "kimi", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	return &sub, sub.State
}
