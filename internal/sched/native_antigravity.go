package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/quota"
)

const unsupportedAGYVersion = "unsupported_cli_version"

var agyVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func collectAntigravity(ctx context.Context, maxAge time.Duration) (*quota.Subscription, string) {
	binary, env, status := nativeRPCBinary(ctx, "agy")
	if status != "" {
		return nil, status
	}
	return fetchAntigravityUsage(ctx, binary, env, 95*time.Second, maxAge)
}

func fetchAntigravityUsage(ctx context.Context, binary string, env []string, timeout, maxAge time.Duration) (*quota.Subscription, string) {
	version, status := runAGY(ctx, binary, env, "", 3*time.Second, "--version")
	if status != "" {
		return nil, status
	}
	if !supportsAGYUsage(strings.TrimSpace(string(version))) {
		return nil, unsupportedAGYVersion
	}
	dir, err := os.MkdirTemp("", "cardex-agy-usage-")
	if err != nil {
		return nil, "collector_failed"
	}
	defer os.RemoveAll(dir)
	for _, name := range []string{"open", "xdg-open"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			return nil, "collector_failed"
		}
	}
	path := dir
	for _, entry := range env {
		if key, val, ok := strings.Cut(entry, "="); ok && strings.EqualFold(key, "PATH") && val != "" {
			path = dir + string(os.PathListSeparator) + val
		}
	}
	env = append(append([]string(nil), env...), "PATH="+path, "BROWSER="+filepath.Join(dir, "open"))
	out, status := runAGY(ctx, binary, env, dir, timeout, "-p", "/usage", "--output-format", "json", "--print-timeout", "90s")
	if status != "" {
		return nil, status
	}
	return parseAGYReport(out, time.Now().UTC(), maxAge)
}

func supportsAGYUsage(version string) bool {
	if !agyVersionPattern.MatchString(version) {
		return false
	}
	var parts [3]uint64
	for i, part := range strings.Split(version, ".") {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return false
		}
		parts[i] = n
	}
	return parts[0] > 1 || parts[0] == 1 && (parts[1] > 1 || parts[1] == 1 && parts[2] >= 11)
}

func runAGY(ctx context.Context, binary string, env []string, dir string, timeout time.Duration, args ...string) ([]byte, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := nativeCollectorCommand(ctx, binary, args, env)
	cmd.Dir = dir
	stderr := new(limitedOutput)
	cmd.Stderr = stderr
	out, err := boundedOutput(cmd)
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, "collector_timeout"
	case errors.Is(err, os.ErrNotExist):
		return nil, "collector_missing"
	case err != nil:
		msg := strings.ToLower(string(stderr.Bytes()))
		for _, marker := range []string{"not logged in", "not signed in", "unauthenticated", "authentication required", "login required", "please log in", "please sign in"} {
			if strings.Contains(msg, marker) {
				return nil, "collector_unauthorized"
			}
		}
		return nil, "collector_failed"
	default:
		return out, ""
	}
}

type agyRemaining struct {
	Fraction      *float64 `json:"remaining_fraction"`
	CamelFraction *float64 `json:"remainingFraction"`
}

type agyQuotaBucket struct {
	ID            string `json:"id"`
	BucketID      string `json:"bucket_id"`
	CamelBucketID string `json:"bucketId"`
	Name          string `json:"name"`
	DisplayName   string `json:"display_name"`
	CamelName     string `json:"displayName"`
	Reset         string `json:"reset_time"`
	CamelReset    string `json:"resetTime"`
	Window        string `json:"window"`
	Disabled      bool   `json:"disabled"`
	agyRemaining
	Remaining *struct {
		agyRemaining
		Case  string   `json:"case"`
		Value *float64 `json:"value"`
	} `json:"remaining"`
}

func (b agyQuotaBucket) fraction() *float64 {
	if b.Fraction != nil {
		return b.Fraction
	}
	if b.CamelFraction != nil {
		return b.CamelFraction
	}
	if r := b.Remaining; r != nil {
		if r.Fraction != nil {
			return r.Fraction
		}
		if r.CamelFraction != nil {
			return r.CamelFraction
		}
		if r.Case == "remainingFraction" {
			return r.Value
		}
	}
	return nil
}

func agyQuotaLabel(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func agyQuotaMinutes(window, id, name string) int {
	values := []string{window}
	if strings.TrimSpace(window) == "" {
		values = []string{id, name}
	}
	minutes := 0
	for _, value := range values {
		value = strings.TrimSuffix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "_", "-"), " limit")
		for _, alias := range []string{"session", "5h", "5-hour", "five hour", "five-hour"} {
			if value == alias || strings.HasSuffix(value, "-"+alias) {
				return 300
			}
		}
		if value == "weekly" || strings.HasSuffix(value, "-weekly") {
			minutes = 10080
		}
	}
	return minutes
}

func parseAGYReport(out []byte, now time.Time, maxAge time.Duration) (*quota.Subscription, string) {
	var report struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name        string           `json:"name"`
					DisplayName string           `json:"display_name"`
					CamelName   string           `json:"displayName"`
					Buckets     []agyQuotaBucket `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal(out, &report) != nil || report.Status != "SUCCESS" || report.Command.Name != "usage" {
		return nil, "invalid_snapshot"
	}
	var windows []map[string]any
	seen := make(map[string]bool)
	for _, group := range report.Command.Data.Groups {
		title := agyQuotaLabel(group.DisplayName, group.CamelName, group.Name, "Quota")
		for _, bucket := range group.Buckets {
			id := agyQuotaLabel(bucket.BucketID, bucket.CamelBucketID, bucket.ID)
			if id == "" || seen[id] {
				return nil, "invalid_snapshot"
			}
			seen[id] = true
			label := agyQuotaLabel(bucket.DisplayName, bucket.CamelName, bucket.Name, id)
			window := map[string]any{"windowMinutes": agyQuotaMinutes(bucket.Window, id, label)}
			if at, err := time.Parse(time.RFC3339Nano, agyQuotaLabel(bucket.Reset, bucket.CamelReset)); err == nil {
				window["resetsAt"] = at
			}
			fraction := bucket.fraction()
			known := !bucket.Disabled && fraction != nil && *fraction >= 0 && *fraction <= 1
			if known {
				window["usedPercent"] = (1 - *fraction) * 100
			}
			windows = append(windows, map[string]any{
				"id": "antigravity-quota-summary-" + id, "title": title + " " + label, "usageKnown": known, "window": window,
			})
		}
	}
	if len(windows) == 0 {
		return nil, "invalid_snapshot"
	}
	normalized, err := json.Marshal([]map[string]any{{
		"provider": "antigravity", "source": "cli",
		"usage": map[string]any{"updatedAt": now, "extraRateWindows": windows},
	}})
	if err != nil {
		return nil, "invalid_snapshot"
	}
	sub, err := quota.ParseCodexBarWithAge(bytes.NewReader(normalized), "antigravity", now, maxAge)
	if err != nil {
		return nil, "invalid_snapshot"
	}
	for _, w := range sub.Windows {
		if w.ID == "" {
			return nil, "invalid_snapshot"
		}
	}
	return &sub, sub.State
}
