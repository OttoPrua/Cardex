package sched

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func writeFakeAGY(t *testing.T, dir, version, body string) string {
	t.Helper()
	path := filepath.Join(dir, "agy")
	script := `#!/bin/sh
set -eu
[ -z "${CARDEX_API_AGY_TEST+x}" ]
[ "${AGY_CLI_DISABLE_AUTO_UPDATE:-}" = true ]
if [ "$*" = "--version" ]; then
    printf '%s\n' '` + version + `'
    exit
fi
[ "$*" = "-p /usage --output-format json --print-timeout 90s" ]
[ -x "$BROWSER" ]
"$BROWSER" && exit 6
printf '%s\n' called > "$FAKE_AGY_CALL"
` + body
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeAntigravityCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake agy CLI")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CARDEX_API_AGY_TEST", "not-for-child")
	t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "false")
	t.Setenv("FAKE_AGY_CALL", filepath.Join(dir, "usage"))
	reset := time.Now().UTC().Truncate(time.Second).Add(3 * time.Hour)
	success := fmt.Sprintf(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.2,"reset_time":%q},
			{"bucket_id":"gemini-5h limit","remaining":{"case":"remainingFraction","value":0.75}},
			{"id":"unlabelled","window":"unknown","remaining_fraction":0.9,"reset_time":%q}]},
		{"displayName":"Claude/GPT","buckets":[
			{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.8,"resetTime":%q},
			{"id":"3p-5h","disabled":true,"remaining_fraction":0.0}]}]}}}`,
		reset.Format(time.RFC3339), reset.Format(time.RFC3339), reset.Format(time.RFC3339))
	for _, tc := range []struct {
		name, version, body, status string
		called                      bool
	}{
		{"success", "1.1.11", "printf '%s\n' '" + success + "'\n", "known", true},
		{"old_version", "1.1.10", "exit 10\n", unsupportedAGYVersion, false},
		{"unknown_version", "1.2.0-rc.1", "exit 10\n", unsupportedAGYVersion, false},
		{"not_logged_in", "1.2.0", "printf '%s\n' 'Please sign in' >&2\nexit 1\n", "collector_unauthorized", true},
		{"bad_json", "1.2.0", "printf '%s\n' '{'\n", "invalid_snapshot", true},
		{"not_usage_report", "2.0.0", "printf '%s\n' '{\"status\":\"SUCCESS\",\"command\":{\"name\":\"prompt\"}}'\n", "invalid_snapshot", true},
		{"oversized_output", "1.2.0", "head -c 2097152 /dev/zero\n", "collector_failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeAGY(t, dir, tc.version, tc.body)
			_ = os.Remove(os.Getenv("FAKE_AGY_CALL"))
			got, status := collectAntigravity(t.Context(), quota.SubscriptionMaxAge)
			_, err := os.Stat(os.Getenv("FAKE_AGY_CALL"))
			if status != tc.status || (err == nil) != tc.called || (got != nil) != (tc.status == "known") {
				t.Fatalf("status=%q, called=%v, got snapshot=%v; want %q, called=%v", status, err == nil, got != nil, tc.status, tc.called)
			}
			if got == nil {
				return
			}
			if got.Provider != "antigravity" || got.Source != "cli" || len(got.Windows) != 7 {
				t.Fatalf("unexpected snapshot: %+v", got)
			}
			for i, slot := range []string{"primary", "secondary"} {
				w := got.Windows[i]
				if w.ID != slot || w.Period != "weekly" || !w.ResetAt.Equal(reset) {
					t.Fatalf("unexpected representative: %+v", w)
				}
			}
			for i, want := range []struct {
				id, period string
				remaining  float64
				reset      time.Time
			}{
				{"gemini-weekly", "weekly", .2, reset},
				{"gemini-5h limit", "5h", .75, time.Time{}},
				{"unlabelled", "", .9, reset},
				{"3p-weekly", "weekly", .8, reset},
				{"3p-5h", "5h", -1, time.Time{}},
			} {
				w := got.Windows[i+2]
				if w.ID != "antigravity-quota-summary-"+want.id || w.Period != want.period || !w.ResetAt.Equal(want.reset) ||
					(w.Remaining != nil) != (want.remaining >= 0) || w.Remaining != nil && math.Abs(*w.Remaining-want.remaining) > 1e-12 {
					t.Fatalf("unexpected window: %+v; want %+v", w, want)
				}
			}
		})
	}
	if got := os.Getenv("AGY_CLI_DISABLE_AUTO_UPDATE"); got != "false" {
		t.Fatalf("collector changed parent updater setting: %q", got)
	}
}

func TestNativeAntigravityCodexBarWindowParity(t *testing.T) {
	now := time.Now().UTC()
	report := []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini 4 Argon","buckets":[{"id":"gemini-argon-wtu-weekly","window":"weekly","remaining_fraction":0.07}]},
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.8},
			{"id":"gemini-5h limit","remaining_fraction":0.5}]},
		{"name":"Claude and GPT","buckets":[
			{"id":"3p-weekly","window":"weekly","remaining_fraction":0.27},
			{"id":"3p-5h","window":"5h","remaining_fraction":0.01,"disabled":true}]}]}}}`)
	got, status := parseAGYReport(report, now, quota.SubscriptionMaxAge)
	if got == nil || status != "known" {
		t.Fatalf("unexpected snapshot status %q", status)
	}
	want := map[string]struct {
		minutes   int
		remaining float64
	}{
		"primary":   {300, .5},
		"secondary": {10080, .27},
		"antigravity-quota-summary-gemini-weekly":           {10080, .8},
		"antigravity-quota-summary-gemini-5h limit":         {300, .5},
		"antigravity-quota-summary-gemini-argon-wtu-weekly": {10080, .07},
		"antigravity-quota-summary-3p-weekly":               {10080, .27},
		"antigravity-quota-summary-3p-5h":                   {300, -1},
	}
	for _, w := range got.Windows {
		expected, ok := want[w.ID]
		if !ok || w.WindowMinutes != expected.minutes || (w.Remaining == nil) != (expected.remaining < 0) ||
			w.Remaining != nil && math.Abs(*w.Remaining-expected.remaining) > 1e-12 {
			t.Fatalf("unexpected window %+v", w)
		}
		delete(want, w.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing CodexBar window IDs: %v", want)
	}
}

func TestNativeAntigravityTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake agy CLI")
	}
	dir := t.TempDir()
	t.Setenv("FAKE_AGY_CALL", filepath.Join(dir, "usage"))
	binary := writeFakeAGY(t, dir, "1.1.11", "/bin/sleep 8 &\nwait\n")
	start := time.Now()
	got, status := fetchAntigravityUsage(t.Context(), binary, os.Environ(), 200*time.Millisecond, quota.SubscriptionMaxAge)
	if got != nil || status != "collector_timeout" || time.Since(start) > 4*time.Second {
		t.Fatalf("timeout status=%q, elapsed=%v", status, time.Since(start))
	}
}

func TestNativeAntigravityMappingAndVersionFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake agy CLI")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("FAKE_AGY_CALL", filepath.Join(bin, "usage"))
	home, db, _ := newHome(t)
	ctx := t.Context()
	ch := model.Channel{ID: "agy", Runner: model.RunnerAGY, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if loop.LoadConfig(home).ScheduledJobs.NativeAntigravity.Enabled {
		t.Fatal("native Antigravity enabled by default")
	}
	now := time.Now().UTC()
	source := filepath.Join(home, "external.json")
	raw := fmt.Sprintf(`[{"provider":"antigravity","source":"cli","usage":{"updatedAt":%q,"extraRateWindows":[{"id":"antigravity-quota-summary-gemini-weekly","window":{"usedPercent":10,"windowMinutes":10080}}]}}]`, now.Format(time.RFC3339Nano))
	if err := os.WriteFile(source, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"file":%q,"native":{"antigravity":{"enabled":true}}}}}`, source)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if report, err := RunNativeSchedule(ctx, home, UsageImportJob); err != nil || len(report.Results) != 0 {
		t.Fatalf("unconfirmed mapping was considered: %+v %v", report, err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "antigravity", now); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"collector_missing", unsupportedAGYVersion} {
		if reason == unsupportedAGYVersion {
			writeFakeAGY(t, bin, "1.0.99", "exit 10\n")
		}
		report, err := RunNativeSchedule(ctx, home, UsageImportJob)
		if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" || report.Results[0].FallbackReason != reason {
			t.Fatalf("unexpected fallback (%s): %+v %v", reason, report, err)
		}
	}
	if _, err := os.Stat(os.Getenv("FAKE_AGY_CALL")); !os.IsNotExist(err) {
		t.Fatalf("old CLI was called for /usage: %v", err)
	}
}
