package sched

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestNativeUsageServeAndProviderFailureIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("portable shell fixture")
	}
	home, db, _ := newHome(t)
	now := time.Now().UTC()
	for _, name := range []string{"codex", "grok", "kimi"} {
		ch := model.Channel{ID: name, Runner: model.RunnerName(name), Models: []string{"demo"}, Health: model.HealthOK}
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
		if name != "kimi" {
			if _, err := quota.SaveMappingConfirmation(home, ch, name, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	script := filepath.Join(home, "fake-codexbar")
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","account":"private-marker","usage":{"updatedAt":%q,"primary":{"usedPercent":40}}}]`, now.Format(time.RFC3339Nano))
	body := "#!/bin/sh\n[ \"$1\" = codex ] || { echo private-marker >&2; exit 7; }\nprintf '%s\\n' '" + raw + "'\n"
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"schedules":[],"scheduled_jobs":{"usage_import":{"enabled":true,"command":[%q,"{provider}"],"provider_every":{"codex":"11m"}}}}`, script)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := loop.LoadConfig(home)
	if cfg.ScheduledJobs.UsageEvery("codex") != 11*time.Minute || cfg.ScheduledJobs.UsageEvery("grok") != 10*time.Minute ||
		cfg.ScheduledJobs.ModelCheck.Enabled || cfg.SubscriptionRouting.MaxAge != 15*time.Minute {
		t.Fatalf("defaults/override: %+v", cfg.ScheduledJobs)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, home, "127.0.0.1:0") }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		report, err := ReadNativeReport(home, UsageImportJob)
		if err == nil {
			if len(report.Results) != 2 || report.Results[0].Provider != "codex" || report.Results[0].Status != "known" ||
				report.Results[1].Provider != "grok" || report.Results[1].Status != "collector_failed" {
				t.Fatalf("unexpected report: %+v", report)
			}
			reportBytes, err := os.ReadFile(nativeReportPath(home, UsageImportJob))
			if err != nil || strings.Contains(string(reportBytes), "private-marker") {
				t.Fatalf("report contains collector diagnostics or could not be read: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not publish report: %v", err)
		}
	}
	for _, elapsed := range []time.Duration{20 * time.Minute, time.Hour + time.Second} {
		s, err := quota.ReadSubscriptionWithAge(home, "", "codex", now.Add(elapsed), time.Hour)
		if err != nil || s == nil || (s.State == "known") != (elapsed <= time.Hour) {
			t.Fatalf("snapshot age %s: %+v, %v", elapsed, s, err)
		}
	}
}

func TestNativeSchedulesOffAndIntervals(t *testing.T) {
	home, _, _ := newHome(t)
	stop := startNativeSchedules(t.Context(), home)
	stop()
	if _, err := os.Stat(filepath.Join(home, "schedule-reports")); !os.IsNotExist(err) {
		t.Fatalf("off jobs wrote files: %v", err)
	}
	now := time.Now().UTC()
	if !usageDue(now, time.Time{}, time.Hour) || usageDue(now, now.Add(-10*time.Minute), 11*time.Minute) ||
		!usageDue(now, now.Add(-10*time.Minute), 10*time.Minute) {
		t.Fatal("incorrect due boundary")
	}
}

func TestNativeExhaustionRecheckNoExternalFallback(t *testing.T) {
	home, db, _ := newHome(t)
	t.Setenv("PATH", t.TempDir())
	now := time.Now().UTC()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(home, ch)
	if err := quota.ObserveRuntimeExhaustion(home, pool, "", now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	cfg := loop.DefaultConfig()
	if cfg.ScheduledJobs.ExhaustionEvery != 15*time.Minute {
		t.Fatalf("default=%v", cfg.ScheduledJobs.ExhaustionEvery)
	}
	file := filepath.Join(home, "external.json")
	payload := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":20}}}]`, now.Add(time.Second).Format(time.RFC3339Nano))
	if err := os.WriteFile(file, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	cfgBody := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"every":"1h","exhaustion_every":"7m","file":%q,"native":{"codex":{"enabled":true}}}}}`, file)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg = loop.LoadConfig(home)
	if cfg.ScheduledJobs.ExhaustionEvery != 7*time.Minute {
		t.Fatalf("configured interval=%v", cfg.ScheduledJobs.ExhaustionEvery)
	}
	previous := NativeReport{Results: []JobResult{{Provider: "codex", Status: "known", At: now.Add(-7 * time.Minute)}}}
	run := func(at time.Time, want string) {
		t.Helper()
		got, err := runUsageImport(t.Context(), home, db, []model.Channel{ch}, cfg, previous, at, false)
		if err != nil || len(got) != 1 || got[0].Status != want {
			t.Fatalf("status=%+v err=%v want=%s", got, err, want)
		}
	}
	run(now.Add(-time.Second), "known")
	run(now, "collector_missing")
	if !quota.ActiveExhaustion(home, pool, now).Blocks(pool, "") {
		t.Fatal("failed recheck cleared exhausted pool")
	}
	if cfg.ScheduledJobs.UsageImport.Enabled {
		t.Fatal("fixture unexpectedly enables the background schedule")
	}
	report, err := RunNativeSchedule(t.Context(), home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" ||
		report.Results[0].FallbackReason != "collector_missing" {
		t.Fatalf("manual run did not use the configured fallback: %+v, %v", report, err)
	}
	if quota.ActiveExhaustion(home, pool, now).Blocks(pool, "") {
		t.Fatal("positive manual fallback snapshot did not clear exhausted pool")
	}
	cfg.ScheduledJobs.NativeCodex.Enabled = false
	run(now, "known")
}

func TestNativeSuspectedRecheckWaitsAndReschedules(t *testing.T) {
	home, db, _ := newHome(t)
	t.Setenv("PATH", t.TempDir())
	ctx := t.Context()
	now := time.Now().UTC()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"limited"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(home, ch)
	cfg := loop.DefaultConfig()
	cfg.ScheduledJobs.NativeCodex.Enabled = true
	interval := cfg.SubscriptionRouting.SuspectedRecheck
	failedAt := now.Add(-interval)
	if err := quota.ObserveSuspectedExhaustion(home, pool, "limited", "failed", failedAt, true, false, 1, interval); err != nil {
		t.Fatal(err)
	}
	previous := NativeReport{Results: []JobResult{{Provider: "codex", Status: "previous", At: failedAt}}}
	run := func(at time.Time, want string) {
		t.Helper()
		got, err := runUsageImport(ctx, home, db, []model.Channel{ch}, cfg, previous, at, false)
		if err != nil || len(got) != 1 || got[0].Status != want {
			t.Fatalf("results=%+v err=%v want=%s", got, err, want)
		}
	}
	run(now.Add(-time.Second), "previous")
	run(now, "collector_missing")
	if states := quota.SuspectedExhaustions(home, pool); len(states) != 1 ||
		states[0].RecheckAt == nil || !states[0].RecheckAt.Equal(now.Add(interval)) {
		t.Fatalf("failed native collection did not rearm: %+v", states)
	}
}

func TestExternalUsageResumesWhenSuspectedRecheckIsDue(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	now := time.Now().UTC()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"limited"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(home, ch)
	cfg := loop.DefaultConfig()
	cfg.ScheduledJobs.CollectorFile = filepath.Join(home, "external.json")
	due := cfg.SubscriptionRouting.SuspectedRecheck
	failedAt := now.Add(-due)
	if err := quota.ObserveSuspectedExhaustion(home, pool, "limited", "failed", failedAt, true, false, 1, due); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":20}}}]`, now.Format(time.RFC3339Nano))
	if err := os.WriteFile(cfg.ScheduledJobs.CollectorFile, []byte(payload), 0600); err != nil {
		t.Fatal(err)
	}
	channels := []model.Channel{ch}
	before, err := runUsageImport(ctx, home, db, channels, cfg, NativeReport{}, now.Add(-time.Second), false)
	if err != nil || len(before) != 0 {
		t.Fatalf("collector ran before due: %+v, %v", before, err)
	}
	got, err := runUsageImport(ctx, home, db, channels, cfg, NativeReport{}, now, false)
	if err != nil || len(got) != 1 || got[0].Status != "known" {
		t.Fatalf("collector did not resume: %+v, %v", got, err)
	}
	if states := quota.SuspectedExhaustions(home, pool); len(states) != 0 {
		t.Fatalf("fresh positive snapshot did not clear mark: %+v", states)
	}
}

func TestNativeModelCheckOnlyReports(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "test", modelName: "ranked", pref: 1})
	before, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	report, err := RunNativeSchedule(ctx, home, ModelCheckJob)
	if err != nil || len(report.Results) != 2 || report.Results[1].Provider == "" ||
		report.Results[1].Channel != "test" || report.Results[1].Model != "ranked" ||
		report.Results[1].Status != "probe_unsupported" {
		t.Fatalf("unexpected report: %+v %v", report, err)
	}
	after, err := db.ListChannels(ctx)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("changed channels: %+v %v", after, err)
	}
	afterRows, err := db.ListPositioning(ctx)
	if err != nil || !reflect.DeepEqual(rows, afterRows) {
		t.Fatalf("changed positioning: %+v %v", afterRows, err)
	}
}

func TestNativeUsageMissingAndOversizedCollector(t *testing.T) {
	home := t.TempDir()
	cfg := loop.LoadConfig(home)
	cfg.ScheduledJobs.CollectorFile = filepath.Join(home, "{provider}.json")
	if got, status, _ := collectUsage(t.Context(), cfg, "codex"); got != nil || status != "collector_missing" {
		t.Fatalf("missing collector: %+v %s", got, status)
	}
	if err := os.WriteFile(filepath.Join(home, "codex.json"), []byte(strings.Repeat("x", collectorMaxOutput+1)), 0600); err != nil {
		t.Fatal(err)
	}
	if got, status, _ := collectUsage(t.Context(), cfg, "codex"); got != nil || status == "known" {
		t.Fatalf("oversized collector: %+v %s", got, status)
	}
}

func TestNativeCollectorCommandBoundsOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("portable shell fixture")
	}
	out, err := boundedOutput(exec.CommandContext(t.Context(), "head", "-c", "2097152", "/dev/zero"))
	if err == nil || len(out) > collectorMaxOutput {
		t.Fatalf("unbounded command output: %d bytes, %v", len(out), err)
	}
}

func TestNativeManualUsageRejectsInvalidCollectorConfig(t *testing.T) {
	home, _, _ := newHome(t)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"scheduled_jobs":{"usage_import":{"command":[]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunNativeSchedule(t.Context(), home, UsageImportJob); err == nil {
		t.Fatal("invalid custom collector fell back to the default")
	}
	if _, err := os.Stat(filepath.Join(home, "schedule-reports")); !os.IsNotExist(err) {
		t.Fatalf("invalid config reached scheduler: %v", err)
	}
}

func TestNativeUsageDoesNotCopyAcrossAccounts(t *testing.T) {
	home, db, _ := newHome(t)
	for _, id := range []string{"first", "second"} {
		ch := model.Channel{ID: id, Runner: model.RunnerCodex, Health: model.HealthOK}
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
		if _, err := quota.SaveMappingConfirmation(home, ch, "codex", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	report, err := RunNativeSchedule(t.Context(), home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "ambiguous_subscription_mapping" {
		t.Fatalf("ambiguous collector scope: %+v %v", report, err)
	}
}

func TestNativeUsageKeepsNewerManualSnapshot(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	remaining := .8
	if err := quota.SaveSubscription(home, "", ch.ID, quota.Subscription{
		Provider: "codex", Source: "codex-cli", CapturedAt: now, Windows: []quota.SubscriptionWindow{{ID: "primary", Remaining: &remaining, ResetAt: now.Add(time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(home, "collector.json")
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":90,"resetsAt":%q}}}]`,
		now.Add(-time.Minute).Format(time.RFC3339), now.Add(-time.Second).Format(time.RFC3339))
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"file":%q}}}`, file)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	report, err := RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "older_snapshot" {
		t.Fatalf("unexpected report: %+v %v", report, err)
	}
	stored, err := quota.ReadSubscription(home, "", ch.ID, now)
	if err != nil || stored == nil || !stored.CapturedAt.Equal(now) || stored.State != "known" ||
		len(stored.Windows) != 1 || stored.Windows[0].Remaining == nil || *stored.Windows[0].Remaining != remaining {
		t.Fatalf("manual snapshot replaced: %+v %v", stored, err)
	}

	if err := os.WriteFile(file, []byte(`[{"provider":"codex","source":"codex-cli","error":{"message":"unavailable"}}]`), 0600); err != nil {
		t.Fatal(err)
	}
	report, err = RunNativeSchedule(ctx, home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "unavailable" {
		t.Fatalf("collector error report: %+v %v", report, err)
	}
	stored, err = quota.ReadSubscription(home, "", ch.ID, now)
	if err != nil || stored == nil || stored.State != "unavailable" || len(stored.Windows) != 0 {
		t.Fatalf("collector error left quota known: %+v %v", stored, err)
	}
}
