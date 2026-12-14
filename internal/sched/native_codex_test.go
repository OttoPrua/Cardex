package sched

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func writeFakeCodex(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "codex")
	script := `#!/bin/sh
set -eu
[ "$*" = "-s read-only -a never app-server" ]
[ -z "${CARDEX_API_CODEX_TEST+x}" ]
[ "${CODEX_HOME:-}" = "$FAKE_CODEX_HOME" ]
IFS= read -r first
case "$first" in *'"id":1,"method":"initialize"'*) ;; *) exit 6 ;; esac
printf '%s\n' '{"id":1,"result":{}}'
IFS= read -r note
case "$note" in *'"method":"initialized"'*) ;; *) exit 7 ;; esac
IFS= read -r request
[ "$request" = '{"id":2,"method":"account/rateLimits/read"}' ]
` + body
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNativeCodexAppServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake app-server")
	}
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "profile"))
	t.Setenv("FAKE_CODEX_HOME", os.Getenv("CODEX_HOME"))
	t.Setenv("CARDEX_API_CODEX_TEST", "not-for-the-child")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(time.Hour)
	const privateMarker = "private-response-marker"
	success := fmt.Sprintf(`{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":25,"windowDurationMins":10080,"resetsAt":%d},"secondary":{"usedPercent":50,"windowDurationMins":300},"credits":{"balance":"12.5"}},"accountId":%q}}`,
		reset.Unix(), privateMarker)
	for _, tc := range []struct {
		name, output, status string
	}{
		{"success", "printf '%s\n' '{\"method\":\"account/updated\",\"params\":{}}' '" + success + "'\n", "known"},
		{"not_logged_in", "printf '%s\n' '{\"id\":2,\"error\":{\"code\":-32600,\"message\":\"codex account authentication required to read rate limits\"}}'\n", "collector_unauthorized"},
		{"invalid_JSON", "printf '%s\n' '{'\n", "invalid_snapshot"},
		{"wrong_id", "printf '%s\n' '{\"id\":3,\"result\":{}}'\n", "invalid_snapshot"},
		{"oversized_stdout", "head -c 2097152 /dev/zero\n", "invalid_snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeCodex(t, dir, tc.output)
			got, status := collectCodex(t.Context(), quota.SubscriptionMaxAge)
			if status != tc.status || (got != nil) != (tc.status == "known") {
				t.Fatalf("status = %s, want %s; snapshot returned = %v", status, tc.status, got != nil)
			}
			if got == nil {
				return
			}
			if got.Provider != "codex" || got.Source != "codex-cli" || len(got.Windows) != 2 ||
				got.Credits == nil || *got.Credits != 12.5 || got.CreditsAt.Before(now) {
				t.Fatal("unexpected Codex snapshot metadata or credits")
			}
			primary, secondary := got.Windows[0], got.Windows[1]
			if primary.ID != "primary" || primary.Period != "5h" || primary.Remaining == nil || *primary.Remaining != .5 ||
				secondary.ID != "secondary" || secondary.Period != "weekly" || secondary.Remaining == nil ||
				*secondary.Remaining != .75 || !secondary.ResetAt.Equal(reset) {
				t.Fatalf("unexpected normalized windows: %+v", got.Windows)
			}
			raw, err := json.Marshal(got)
			if err != nil || strings.Contains(string(raw), privateMarker) {
				t.Fatal("raw RPC data was not discarded")
			}
		})
	}
}

func TestNativeCodexAppServerTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake app-server")
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("FAKE_CODEX_HOME", os.Getenv("CODEX_HOME"))
	path := writeFakeCodex(t, t.TempDir(), "/bin/sleep 8 &\nwait\n")
	start := time.Now()
	got, status := fetchCodexUsage(t.Context(), path, os.Environ(), 200*time.Millisecond, quota.SubscriptionMaxAge)
	if got != nil || status != "collector_timeout" || time.Since(start) > 4*time.Second {
		t.Fatalf("timeout status = %s, elapsed = %s", status, time.Since(start))
	}
}

func TestNativeCodexMappingAndMissingBinaryFallback(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	home, db, _ := newHome(t)
	ctx := t.Context()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if loop.LoadConfig(home).ScheduledJobs.NativeCodex.Enabled {
		t.Fatal("native Codex is enabled by default")
	}
	now := time.Now().UTC()
	source := filepath.Join(home, "external.json")
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":25,"windowMinutes":300}}}]`, now.Format(time.RFC3339Nano))
	if err := os.WriteFile(source, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"file":%q,"native":{"codex":{"enabled":true}}}}}`, source)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 0 {
		t.Fatalf("unconfirmed mapping was considered: %+v %v", report, err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	report, err = RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" ||
		report.Results[0].FallbackReason != "collector_missing" {
		t.Fatalf("unexpected missing Codex report: %+v %v", report, err)
	}
}

func TestNativeCodexCreditsOnlyPreservesWindows(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	aged := now.Add(-time.Minute)
	initial, status := parseCodexLimits(json.RawMessage(`{"rateLimits":{"primary":{"usedPercent":80,"windowDurationMins":10080},"credits":{"balance":"9"}}}`), aged, quota.SubscriptionMaxAge)
	if status != "known" || initial == nil {
		t.Fatalf("initial Codex window: %s", status)
	}
	if err := quota.SaveSubscription(home, "", "codex", *initial); err != nil {
		t.Fatal(err)
	}
	credits, status := parseCodexLimits(json.RawMessage(`{"rateLimits":{"credits":{"balance":"0"}}}`), now, quota.SubscriptionMaxAge)
	if status != "unavailable" || credits == nil || !credits.CapturedAt.IsZero() || !credits.CreditsAt.Equal(now) {
		t.Fatal("credit-only snapshot incorrectly dated its usage")
	}
	if saved, err := quota.SaveCollectedSubscription(home, "", "codex", *credits, now, quota.SubscriptionMaxAge); err != nil || !saved {
		t.Fatalf("could not save new balance: %v", err)
	}
	got, err := quota.ReadSubscriptionWithAge(home, "", "codex", now, quota.SubscriptionMaxAge)
	if err != nil || got == nil || !got.CapturedAt.Equal(aged) || len(got.Windows) != 1 || got.Windows[0].ID != "secondary" ||
		got.Credits == nil || *got.Credits != 0 || !got.CreditsAt.Equal(now) {
		t.Fatalf("timestamps/cadence were not preserved: %+v %v", got, err)
	}
}
