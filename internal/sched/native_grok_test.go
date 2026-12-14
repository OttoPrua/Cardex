package sched

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func writeFakeGrok(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "grok")
	script := `#!/bin/sh
set -eu
[ "$*" = "agent stdio" ]
[ -z "${CARDEX_API_GROK_TEST+x}${GROK_API_KEY+x}${XAI_API_KEY+x}" ]
[ "${GROK_HOME:-}" = "$FAKE_GROK_HOME" ]
IFS= read -r init
[ "$init" = '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1","clientCapabilities":{"fs":{"readTextFile":false,"writeTextFile":false},"terminal":false}}}' ]
printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"1"}}'
IFS= read -r query
[ "$query" = '{"jsonrpc":"2.0","id":2,"method":"_x.ai/billing","params":{}}' ]
` + body
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func grokBillingReply(result string) string {
	return fmt.Sprintf("printf '%%s\\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"result\":%s}'\n", result)
}

func TestNativeGrokBillingRPC(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Grok CLI")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("FAKE_GROK_HOME", os.Getenv("GROK_HOME"))
	t.Setenv("CARDEX_API_GROK_TEST", "not-in-child")
	t.Setenv("GROK_API_KEY", "not-in-child")
	t.Setenv("XAI_API_KEY", "not-in-child")
	start := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -22)
	end := start.AddDate(0, 0, 30)
	period := fmt.Sprintf(`"currentPeriod":{"start":%q,"end":%q}`, start.Format(time.RFC3339), end.Format(time.RFC3339))
	cycle := fmt.Sprintf(`"billingCycle":{"billingPeriodStart":%q,"billingPeriodEnd":%q}`, start.Format(time.RFC3339), end.Format(time.RFC3339))
	for _, tc := range []struct {
		name, body, status string
		remaining          *float64
	}{
		{"nested", grokBillingReply(`{"config":{"creditUsagePercent":25,"prepaidBalance":{},` + period + `}}`), "known", grokTestPercent(.75)},
		{"on_demand_ratio", grokBillingReply(`{"config":{"onDemandUsed":{"val":30},"onDemandCap":{"val":40},` + period + `}}`), "known", grokTestPercent(.25)},
		{"legacy", grokBillingReply(`{"monthlyLimit":{"val":50},"usage":{"totalUsed":{"val":20}},` + cycle + `}`), "known", grokTestPercent(.6)},
		{"wallet_only", grokBillingReply(`{"config":{"prepaidBalance":{"val":"200"}}}`), "unavailable", nil},
		{"wallet_empty", grokBillingReply(`{"config":{"prepaidBalance":{"val":"0"}}}`), quota.GrokBalanceExhausted, nil},
		{"malformed_wallet", grokBillingReply(`{"config":{"prepaidBalance":{"currency":"USD"}}}`), "invalid_snapshot", nil},
		{"not_logged_in", "printf '%s\n' '{\"jsonrpc\":\"2.0\",\"id\":2,\"error\":{\"code\":-32000,\"message\":\"Run grok login\"}}'\n", "collector_unauthorized", nil},
		{"invalid_JSON", "printf '%s\n' '{'\n", "invalid_snapshot", nil},
		{"wrong_id", "printf '%s\n' '{\"jsonrpc\":\"2.0\",\"id\":3,\"result\":{}}'\n", "invalid_snapshot", nil},
		{"oversized_stdout", "head -c 2097152 /dev/zero\n", "invalid_snapshot", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFakeGrok(t, dir, tc.body)
			sub, status := collectGrok(t.Context(), quota.SubscriptionMaxAge)
			if status != tc.status {
				t.Fatalf("status = %q, want %q", status, tc.status)
			}
			if tc.remaining == nil {
				if (tc.status == "unavailable" || tc.status == quota.GrokBalanceExhausted) != (sub != nil) ||
					sub != nil && (sub.State != "unavailable" || len(sub.Windows) != 0 || sub.Credits != nil) {
					t.Fatalf("invalid wallet-only or failed snapshot: %+v", sub)
				}
				return
			}
			if sub == nil || sub.Provider != "grok" || sub.Source != "grok-cli" || len(sub.Windows) != 1 {
				t.Fatalf("invalid Grok snapshot: %+v", sub)
			}
			w := sub.Windows[0]
			if w.ID != "primary" || w.Period != "monthly" || w.Remaining == nil || *w.Remaining != *tc.remaining || !w.ResetAt.Equal(end) {
				t.Fatalf("invalid billing window: %+v", w)
			}
		})
	}
}

func grokTestPercent(x float64) *float64 { return &x }

func TestNativeGrokBillingTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Grok CLI")
	}
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("FAKE_GROK_HOME", os.Getenv("GROK_HOME"))
	binary := writeFakeGrok(t, t.TempDir(), "/bin/sleep 8 &\nwait\n")
	start := time.Now()
	sub, status := fetchGrokUsage(t.Context(), binary, os.Environ(), 200*time.Millisecond, quota.SubscriptionMaxAge)
	if sub != nil || status != "collector_timeout" || time.Since(start) > 4*time.Second {
		t.Fatalf("unexpected timeout result: %s in %s", status, time.Since(start))
	}
}

func TestNativeGrokMappingFallbackAndExhaustion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Grok CLI")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("FAKE_GROK_HOME", os.Getenv("GROK_HOME"))
	home, db, _ := newHome(t)
	ctx := t.Context()
	ch := model.Channel{ID: "grok", Runner: model.RunnerGrok, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if loop.LoadConfig(home).ScheduledJobs.NativeGrok.Enabled {
		t.Fatal("native Grok is enabled by default")
	}
	now := time.Now().UTC()
	source := filepath.Join(home, "external.json")
	raw := fmt.Sprintf(`[{"provider":"grok","source":"grok-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":10,"windowMinutes":43200}}}]`, now.Format(time.RFC3339Nano))
	if err := os.WriteFile(source, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"file":%q,"native":{"grok":{"enabled":true}}}}}`, source)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 0 {
		t.Fatalf("unconfirmed mapping was considered: %+v %v", report, err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "grok", now); err != nil {
		t.Fatal(err)
	}
	report, err = RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" ||
		report.Results[0].FallbackReason != "collector_missing" {
		t.Fatalf("unexpected missing Grok report: %+v %v", report, err)
	}
	defaultFallback := "#!/bin/sh\n[ \"$*\" = 'usage --provider grok --format json --source cli' ] || exit 3\nprintf '%s\\n' '" + raw + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "codexbar"), []byte(defaultFallback), 0700); err != nil {
		t.Fatal(err)
	}
	defaultCfg := loop.DefaultConfig()
	defaultCfg.ScheduledJobs.NativeGrok.Enabled = true
	if _, status, fallback := collectUsage(ctx, defaultCfg, "grok"); status != "known" || fallback != "collector_missing" {
		t.Fatalf("default external collector did not use CLI-only source: %s, %s", status, fallback)
	}
	for _, tc := range []struct {
		result, status    string
		active, recovered bool
	}{
		{`{"config":{"prepaidBalance":{}}}`, quota.GrokBalanceExhausted, true, false},
		{`{"config":{"prepaidBalance":{"val":100}}}`, "unavailable", true, false},
		{`{"config":{"creditUsagePercent":20}}`, "known", false, true},
	} {
		writeFakeGrok(t, bin, grokBillingReply(tc.result))
		report, err = RunNativeSchedule(ctx, home, UsageImportJob)
		if err != nil || len(report.Results) != 1 || report.Results[0].Status != tc.status || report.Results[0].FallbackReason != "" {
			t.Fatalf("unexpected Grok report: %+v %v", report, err)
		}
		signals := quota.LoadSignals(home, []model.Channel{ch}, time.Now(), quota.SubscriptionMaxAge)
		if active, recovered := quota.GrokExhaustion(home, ch, signals[ch.ID]); active != tc.active || recovered != tc.recovered {
			t.Fatalf("exhaustion status %s: active=%v recovered=%v", tc.status, active, recovered)
		}
	}
	got, err := db.GetChannel(ctx, ch.ID)
	if err != nil || got.Health != ch.Health {
		t.Fatalf("collector changed health: %+v %v", got, err)
	}
}

func TestNativeGrokExhaustionRevokedWithSharedMapping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a POSIX fake Grok CLI")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("GROK_HOME", t.TempDir())
	t.Setenv("FAKE_GROK_HOME", os.Getenv("GROK_HOME"))
	writeFakeGrok(t, bin, grokBillingReply(`{"config":{"prepaidBalance":{}}}`))
	home, db, _ := newHome(t)
	ctx := t.Context()
	first := model.Channel{ID: "grok-a", Runner: model.RunnerGrok, Health: model.HealthOK, SourceGroup: "shared"}
	second := first
	second.ID = "grok-b"
	for _, ch := range []*model.Channel{&first, &second} {
		if err := db.CreateChannel(ctx, ch); err != nil {
			t.Fatal(err)
		}
	}
	cfg := `{"scheduled_jobs":{"usage_import":{"native":{"grok":{"enabled":true}}}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := quota.SaveMappingConfirmation(home, first, "grok", now); err != nil {
		t.Fatal(err)
	}
	if err := quota.SaveGrokExhaustion(home, first, now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	report, err := RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != quota.GrokBalanceExhausted {
		t.Fatalf("expected exhausted import: %+v %v", report, err)
	}
	assertActive := func(ch model.Channel, want bool) {
		t.Helper()
		if active, recovered := quota.GrokExhaustion(home, ch, quota.SubscriptionSignal{}); active != want || recovered {
			t.Fatalf("%s: active=%v, recovered=%v, want active=%v", ch.ID, active, recovered, want)
		}
	}
	assertActive(first, true)
	assertActive(second, true)
	if _, err := quota.SaveMappingConfirmation(home, first, "grok", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	assertActive(first, true)
	assertActive(second, true)
	if err := quota.RevokeMappingConfirmation(home, second); err != nil {
		t.Fatal(err)
	}
	assertActive(first, true)
	assertActive(second, false)
	if _, err := quota.SaveMappingConfirmation(home, first, "grok", now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertActive(first, true)
	assertActive(second, false)
}
