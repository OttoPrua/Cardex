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
	"unicode"

	"github.com/OttoPrua/Cardex/internal/quota"
)

const unsupportedAGYVersion = "unsupported_cli_version"
const agyQuotaPrefix = "antigravity-quota-summary-"

var agyVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
var agySessionAliases = [...]string{"session", "5h", "5-hour", "five hour", "five-hour"}

func collectAntigravity(ctx context.Context, maxAge time.Duration) (*quota.Subscription, string) {
	binary, env, status := nativeRPCBinary(ctx, "agy")
	if status != "" {
		return nil, status
	}
	return fetchAntigravityUsage(ctx, binary, env, 95*time.Second, maxAge)
}

func fetchAntigravityUsage(ctx context.Context, binary string, env []string, timeout, maxAge time.Duration) (*quota.Subscription, string) {
	env = append(append([]string(nil), env...), "AGY_CLI_DISABLE_AUTO_UPDATE=true")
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
	env = append(env, "PATH="+path, "BROWSER="+filepath.Join(dir, "open"))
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
		value = normalizeAGYCadence(value)
		for _, alias := range agySessionAliases {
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

func normalizeAGYCadence(value string) string {
	return strings.TrimSuffix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "_", "-"), " limit")
}

type agyRateWindow struct {
	UsedPercent *float64   `json:"usedPercent,omitempty"`
	Minutes     int        `json:"windowMinutes"`
	Reset       *time.Time `json:"resetsAt,omitempty"`
}

type agyNamedWindow struct {
	ID     string        `json:"id"`
	Title  string        `json:"title"`
	Known  bool          `json:"usageKnown"`
	Window agyRateWindow `json:"window"`
}

func (w agyNamedWindow) slot() string {
	id, title := strings.ToLower(w.ID), strings.ToLower(w.Title)
	switch {
	case strings.Contains(id, "gemini"):
		return "primary"
	case strings.Contains(id, "3p") || strings.Contains(id, "third-party"):
		return "secondary"
	case strings.Contains(title, "gemini"):
		return "primary"
	case strings.Contains(title, "claude") || strings.Contains(title, "gpt"):
		return "secondary"
	}
	return ""
}

func (w agyNamedWindow) ordinaryGemini() bool {
	name, ok := strings.CutPrefix(normalizeAGYCadence(w.ID), agyQuotaPrefix+"gemini-")
	if !ok {
		return false
	}
	for _, alias := range agySessionAliases {
		if name == alias {
			return true
		}
	}
	return name == "weekly"
}

func (w agyNamedWindow) preferredTo(other agyNamedWindow) bool {
	if w.ordinaryGemini() != other.ordinaryGemini() {
		return w.ordinaryGemini()
	}
	if *w.Window.UsedPercent != *other.Window.UsedPercent {
		return *w.Window.UsedPercent > *other.Window.UsedPercent
	}
	return strings.ToLower(w.Title) < strings.ToLower(other.Title)
}

func agyGroupTitle(title string) string {
	lower := strings.ToLower(title)
	if strings.Contains(lower, "gemini") && !strings.ContainsFunc(title, unicode.IsNumber) {
		return "Gemini"
	}
	if strings.Contains(lower, "claude") || strings.Contains(lower, "gpt") {
		return "Claude/GPT"
	}
	return title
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
	var windows []agyNamedWindow
	slots := make(map[string]agyNamedWindow)
	seen := make(map[string]bool)
	for _, group := range report.Command.Data.Groups {
		title := agyGroupTitle(agyQuotaLabel(group.DisplayName, group.CamelName, group.Name, "Quota"))
		for _, bucket := range group.Buckets {
			id := agyQuotaLabel(bucket.BucketID, bucket.CamelBucketID, bucket.ID)
			if id == "" || seen[id] {
				return nil, "invalid_snapshot"
			}
			seen[id] = true
			label := agyQuotaLabel(bucket.DisplayName, bucket.CamelName, bucket.Name, id)
			window := agyRateWindow{Minutes: agyQuotaMinutes(bucket.Window, id, label)}
			switch window.Minutes {
			case 300:
				label = "5-hour"
			case 10080:
				label = "weekly"
			}
			if at, err := time.Parse(time.RFC3339Nano, agyQuotaLabel(bucket.Reset, bucket.CamelReset)); err == nil {
				window.Reset = &at
			}
			fraction := bucket.fraction()
			known := !bucket.Disabled && fraction != nil && *fraction >= 0 && *fraction <= 1
			if known {
				used := 100 - *fraction*100
				window.UsedPercent = &used
			}
			named := agyNamedWindow{ID: agyQuotaPrefix + id, Title: title + " " + label, Known: known, Window: window}
			windows = append(windows, named)
			if slot := named.slot(); known && slot != "" {
				if old, ok := slots[slot]; !ok || named.preferredTo(old) {
					slots[slot] = named
				}
			}
		}
	}
	if len(windows) == 0 {
		return nil, "invalid_snapshot"
	}
	usage := map[string]any{"updatedAt": now, "extraRateWindows": windows}
	for slot, representative := range slots {
		usage[slot] = representative.Window
	}
	normalized, err := json.Marshal([]map[string]any{{
		"provider": "antigravity", "source": "cli",
		"usage":            usage,
		"rateWindowLabels": map[string]string{"primary": "Gemini Models", "secondary": "Claude and GPT"},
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
