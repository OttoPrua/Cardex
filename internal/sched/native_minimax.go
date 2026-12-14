package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const (
	miniMaxKeyEnv      = "CARDEX_API_MINIMAX_USAGE_KEY"
	miniMaxKeyMaxBytes = 4096
)

func collectMiniMax(ctx context.Context, cfg loop.MiniMaxCollectorConfig, maxAge time.Duration) (*quota.Subscription, string) {
	key, status := miniMaxAPIKey(cfg.APIKeyFile)
	if status != "" {
		return nil, status
	}
	host := "https://api.minimax.io"
	if cfg.Region == "cn" {
		host = "https://api.minimaxi.com"
	}
	return fetchMiniMaxUsage(ctx, host, key, maxAge)
}

func miniMaxAPIKey(path string) (string, string) {
	key := os.Getenv(miniMaxKeyEnv)
	if path != "" {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return "", "collector_missing"
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > miniMaxKeyMaxBytes {
			return "", "collector_failed"
		}
		f, err := os.Open(path)
		if err != nil {
			return "", "collector_failed"
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, miniMaxKeyMaxBytes+1))
		if err != nil || len(b) > miniMaxKeyMaxBytes {
			return "", "collector_failed"
		}
		key = string(b)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", "collector_missing"
	}
	if len(key) > miniMaxKeyMaxBytes || strings.ContainsAny(key, "\r\n") {
		return "", "collector_failed"
	}
	return key, ""
}

func fetchMiniMaxUsage(ctx context.Context, host, key string, maxAge time.Duration) (*quota.Subscription, string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	paths := []string{"/v1/token_plan/remains", "/v1/api/openplatform/coding_plan/remains"}
	for i, path := range paths {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+path, nil)
		if err != nil {
			return nil, "collector_failed"
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MM-API-Source", "CardeX")
		resp, err := client.Do(req)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, "collector_timeout"
			}
			return nil, "collector_failed"
		}
		switch resp.StatusCode {
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			if i == 0 {
				resp.Body.Close()
				continue
			}
		case http.StatusOK:
			sub, status := parseMiniMaxUsage(resp.Body, time.Now(), maxAge)
			resp.Body.Close()
			return sub, status
		case http.StatusUnauthorized, http.StatusForbidden:
			resp.Body.Close()
			return nil, "collector_unauthorized"
		case http.StatusTooManyRequests:
			resp.Body.Close()
			return nil, "collector_rate_limited"
		}
		resp.Body.Close()
		return nil, "collector_failed"
	}
	return nil, "collector_failed"
}

type miniMaxNumber string

func (n *miniMaxNumber) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return err
		}
		*n = miniMaxNumber(s)
	} else {
		*n = miniMaxNumber(raw)
	}
	return nil
}

func (n miniMaxNumber) number() float64 {
	v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(string(n)), "%"), 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return v
}

func (n miniMaxNumber) epoch() time.Time {
	v := n.number()
	if v > 1e12 && v < 253402300800000 {
		return time.UnixMilli(int64(v))
	}
	if v > 1e9 && v < 1e12 {
		return time.Unix(int64(v), 0)
	}
	return time.Time{}
}

type miniMaxWindow struct {
	total, remaining, remainingPercent, usedPercent, totalPercent miniMaxNumber
	start, end, resetIn, status                                   miniMaxNumber
}

type miniMaxRow struct {
	Model                  string        `json:"model_name"`
	Total                  miniMaxNumber `json:"current_interval_total_count"`
	Remaining              miniMaxNumber `json:"current_interval_usage_count"`
	RemainingPercent       miniMaxNumber `json:"current_interval_remaining_percent"`
	UsedPercent            miniMaxNumber `json:"current_interval_used_percent"`
	TotalPercent           miniMaxNumber `json:"current_interval_total_percent"`
	Start                  miniMaxNumber `json:"start_time"`
	End                    miniMaxNumber `json:"end_time"`
	ResetIn                miniMaxNumber `json:"remains_time"`
	Status                 miniMaxNumber `json:"current_interval_status"`
	WeeklyTotal            miniMaxNumber `json:"current_weekly_total_count"`
	WeeklyRemaining        miniMaxNumber `json:"current_weekly_usage_count"`
	WeeklyRemainingPercent miniMaxNumber `json:"current_weekly_remaining_percent"`
	WeeklyUsedPercent      miniMaxNumber `json:"current_weekly_used_percent"`
	WeeklyTotalPercent     miniMaxNumber `json:"current_weekly_total_percent"`
	WeeklyStart            miniMaxNumber `json:"weekly_start_time"`
	WeeklyEnd              miniMaxNumber `json:"weekly_end_time"`
	WeeklyResetIn          miniMaxNumber `json:"weekly_remains_time"`
	WeeklyStatus           miniMaxNumber `json:"current_weekly_status"`
}

type miniMaxResponse struct {
	Base *struct {
		Code miniMaxNumber `json:"status_code"`
	} `json:"base_resp"`
	Rows     []miniMaxRow     `json:"model_remains"`
	Services []miniMaxService `json:"services"`
	Data     *miniMaxResponse `json:"data"`
}

type miniMaxService struct {
	Type    string        `json:"service_type"`
	Window  string        `json:"window_type"`
	Range   string        `json:"time_range"`
	Usage   miniMaxNumber `json:"usage"`
	Limit   miniMaxNumber `json:"limit"`
	Percent miniMaxNumber `json:"percent"`
}

type miniMaxRateWindow struct {
	UsedPercent float64    `json:"usedPercent"`
	Minutes     int        `json:"windowMinutes,omitempty"`
	ResetAt     *time.Time `json:"resetsAt,omitempty"`
}

func (s miniMaxService) rate(now time.Time) *miniMaxRateWindow {
	used, limit := s.Usage.number(), s.Limit.number()
	if s.Type == "" || s.Window == "" || !(limit > 0 && used >= 0) {
		return nil
	}
	pct := s.Percent.number()
	if math.IsNaN(pct) {
		pct = used / limit * 100
	}
	out := &miniMaxRateWindow{UsedPercent: math.Min(100, math.Max(0, pct))}
	window := strings.ToLower(strings.TrimSpace(s.Window))
	zone := time.FixedZone("UTC+8", 8*60*60)
	_, end, _ := strings.Cut(s.Range, "-")
	end, _, _ = strings.Cut(end, "(")
	end = strings.TrimSpace(end)
	switch window {
	case "today":
		out.Minutes = 24 * 60
		if reset, err := time.ParseInLocation("2006/01/02 15:04", end, zone); err == nil {
			out.ResetAt = &reset
		}
	case "weekly":
		out.Minutes = 7 * 24 * 60
	default:
		fields := strings.Fields(window)
		if len(fields) < 2 {
			break
		}
		n, err := strconv.Atoi(fields[0])
		if err != nil || n <= 0 || n > 31*24*60 {
			break
		}
		switch fields[1] {
		case "hour", "hours", "h", "hr", "hrs":
			out.Minutes = n * 60
			if clock, err := time.Parse("15:04", end); err == nil {
				local := now.In(zone)
				reset := time.Date(local.Year(), local.Month(), local.Day(), clock.Hour(), clock.Minute(), 0, 0, zone)
				if reset.Before(now) {
					reset = reset.AddDate(0, 0, 1)
				}
				out.ResetAt = &reset
			}
		case "minute", "minutes", "min", "mins", "m":
			out.Minutes = n
		case "day", "days", "d":
			out.Minutes = n * 24 * 60
		}
	}
	return out
}

func (w miniMaxWindow) rate(now time.Time, text, weekly bool) *miniMaxRateWindow {
	total, remaining := w.total.number(), w.remaining.number()
	left, used := w.remainingPercent.number(), w.usedPercent.number()
	if math.IsNaN(left) && used >= 0 {
		limit := w.totalPercent.number()
		if math.IsNaN(limit) || limit == 0 {
			limit = 100
		}
		left = 100 - used/limit*100
	}
	start, end := w.start.epoch(), w.end.epoch()
	hours := end.Sub(start).Hours()
	var minutes int
	switch {
	case weekly:
		minutes = 7 * 24 * 60
	case start.IsZero() && used >= 0, !start.IsZero() && hours >= 4 && hours <= 6:
		minutes = 5 * 60
	case !start.IsZero() && hours >= 23 && hours <= 25:
		minutes = 24 * 60
	case !start.IsZero() && hours >= 1 && hours < 23:
		minutes = int(hours) * 60
	}
	if w.status.number() == 3 {
		if text && (used >= 0 || weekly && left >= 100) {
			return &miniMaxRateWindow{Minutes: minutes}
		}
		if left >= 100 && !(total > 0 || remaining > 0) {
			return nil
		}
	}
	if math.IsNaN(left) && total > 0 && remaining >= 0 && remaining <= total {
		left = remaining / total * 100
	}
	if !(left >= 0 && left <= 100) {
		return nil
	}
	if !end.After(now) {
		seconds := w.resetIn.number()
		if seconds > 1e6 {
			seconds /= 1000
		}
		if seconds > 0 && seconds < 253402300 {
			end = now.Add(time.Duration(seconds * float64(time.Second)))
		}
	}
	out := &miniMaxRateWindow{UsedPercent: 100 - left, Minutes: minutes}
	if !end.IsZero() {
		out.ResetAt = &end
	}
	return out
}

func parseMiniMaxUsage(r io.Reader, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var payload miniMaxResponse
	raw, err := io.ReadAll(io.LimitReader(r, collectorMaxOutput+1))
	if err != nil || len(raw) > collectorMaxOutput || json.Unmarshal(raw, &payload) != nil {
		return nil, "invalid_snapshot"
	}
	base := payload.Base
	if payload.Data != nil {
		payload = *payload.Data
		if payload.Base != nil {
			base = payload.Base
		}
	}
	if base != nil {
		switch code := base.Code.number(); code {
		case 0:
		case 1004:
			return nil, "collector_unauthorized"
		default:
			return nil, "collector_failed"
		}
	}
	type rankedWindow struct {
		rank int
		rate *miniMaxRateWindow
	}
	var windows []rankedWindow
	for _, service := range payload.Services {
		if rate := service.rate(now); rate != nil {
			rank := 2
			kind := strings.ToLower(strings.TrimSpace(service.Type))
			if kind == "general" || strings.Contains(kind, "text") && strings.Contains(kind, "generation") {
				rank = 0
			}
			if strings.EqualFold(strings.TrimSpace(service.Window), "weekly") {
				rank++
			}
			windows = append(windows, rankedWindow{rank, rate})
		}
	}
	if len(windows) == 0 {
		for _, row := range payload.Rows {
			name := strings.ToLower(strings.TrimSpace(row.Model))
			if name == "" && len(payload.Rows) != 1 {
				continue
			}
			text := name == "general" || strings.Contains(name, "minimax-m") || strings.HasPrefix(name, "m2.")
			rank := 2
			if text {
				rank = 0
			}
			interval := miniMaxWindow{row.Total, row.Remaining, row.RemainingPercent, row.UsedPercent, row.TotalPercent, row.Start, row.End, row.ResetIn, row.Status}
			if rate := interval.rate(now, text, false); rate != nil {
				windows = append(windows, rankedWindow{rank, rate})
			}
			if text {
				weekly := miniMaxWindow{row.WeeklyTotal, row.WeeklyRemaining, row.WeeklyRemainingPercent, row.WeeklyUsedPercent, row.WeeklyTotalPercent,
					row.WeeklyStart, row.WeeklyEnd, row.WeeklyResetIn, row.WeeklyStatus}
				if rate := weekly.rate(now, true, true); rate != nil {
					windows = append(windows, rankedWindow{1, rate})
				}
			}
		}
	}
	if len(windows) == 0 {
		return nil, "invalid_snapshot"
	}
	slices.SortStableFunc(windows, func(a, b rankedWindow) int { return a.rank - b.rank })
	usage := map[string]any{"updatedAt": now}
	for i, id := range []string{"primary", "secondary", "tertiary"} {
		if i < len(windows) {
			usage[id] = windows[i].rate
		}
	}
	raw, err = json.Marshal([]map[string]any{{"provider": "minimax", "source": "api", "usage": usage}})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(raw), "minimax", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	return &sub, sub.State
}
