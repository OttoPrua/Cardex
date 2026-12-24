package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
	usagepkg "github.com/OttoPrua/Cardex/internal/usage"
)

func TestUsageReportCompletedChainAndReadOnly(t *testing.T) {
	home := usageReportTestHome(t)
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "cost")
	started := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	for _, card := range []model.Card{
		{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged},
		{ID: "repair", Objective: "o1", Kind: model.KindRepair, Status: model.CardDone, Deps: []string{"dev"}},
		{ID: "review", Objective: "o1", Kind: model.KindReview, Status: model.CardDone, Deps: []string{"repair"}},
	} {
		card := card
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:review", Type: "loop.review_bind", TS: started, Data: []byte(`{"design":"repair"}`)}); err != nil {
		t.Fatal(err)
	}
	attempts := []struct {
		id, card, outcome string
		index             int
		input, output     int64
		acceptanceMS      int64
	}{
		{"failed", "dev", string(model.OutcomeTestsFailed), 0, 10, 1, 1100},
		{"repair-attempt", "repair", string(model.OutcomePassed), 0, 20, 2, 2200},
		{"review-attempt", "review", string(model.OutcomePassed), 0, 30, 3, 3300},
		{"merged", "dev", string(model.OutcomePassed), 1, 40, 4, 4400},
	}
	for i, item := range attempts {
		attempt := model.Attempt{ID: item.id, Card: item.card, Index: item.index, Outcome: model.Outcome(item.outcome), StartedAt: started.Add(time.Duration(i) * time.Hour)}
		createUsageReportAttempt(t, ctx, db, attempt, knownUsageReceipt(item.input, item.output))
		writeUsageReportSummary(t, home, attempt, item.acceptanceMS)
	}

	before := snapshotHome(t, home)
	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report", "--objective", "o1"})
	if code != 0 || stderr != "" {
		t.Fatalf("usage report: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	var report usagepkg.TaskReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if report.CompletedTasks != 1 || len(report.Tasks) != 1 || report.Total.AttemptCount != 4 {
		t.Fatalf("report=%+v", report)
	}
	task := report.Tasks[0]
	requireUsageInt(t, "total tokens", task.TotalTokens, 110)
	requireUsageInt(t, "input", task.Tokens.Input, 100)
	requireUsageInt(t, "output", task.Tokens.Output, 10)
	requireUsageInt(t, "non-cache", task.NonCacheTokens, 110)
	requireUsageSeconds(t, "acceptance", task.AcceptanceSeconds, 11)
	if task.TokenCoverage.Percent == nil || *task.TokenCoverage.Percent != 100 || task.TokenCoverage.KnownAttempts != 4 || task.TokenCoverage.TotalAttempts != 4 {
		t.Fatalf("coverage=%+v", task.TokenCoverage)
	}

	code, filteredRaw, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1", "--since", started.Add(3 * time.Hour).Format(time.RFC3339), "--until", started.Add(4 * time.Hour).Format(time.RFC3339), "--json"})
	if code != 0 || stderr != "" {
		t.Fatalf("filtered report: %d %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(filteredRaw), &report); err != nil {
		t.Fatal(err)
	}
	if report.CompletedTasks != 1 || report.Total.AttemptCount != 1 {
		t.Fatalf("filtered=%+v", report)
	}
	requireUsageInt(t, "filtered input", report.Total.Tokens.Input, 40)
	requireUsageSeconds(t, "filtered acceptance", report.Total.AcceptanceSeconds, 4.4)

	code, text, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1"})
	if code != 0 || stderr != "" || !strings.Contains(text, "completed_tasks=1") || !strings.Contains(text, "non_cache_coverage=100% (4/4)") {
		t.Fatalf("text report: %d %s\n%s", code, stderr, text)
	}
}

func TestUsageReportPartialUnknownStaysUnknown(t *testing.T) {
	home := usageReportTestHome(t)
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "cost")
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	card := model.Card{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	createUsageReportAttempt(t, ctx, db, model.Attempt{ID: "known", Card: "dev", Outcome: model.OutcomePassed, StartedAt: started}, knownUsageReceipt(10, 1))
	input, total := int64(20), int64(20)
	partial := runner.UsageReceipt{
		Version: runner.UsageReceiptVersion, Source: "fixture", Scope: runner.UsageScopeSingleTurn,
		InputSemantics: runner.InputSemanticsDisjointFromCache, Coverage: usagepkg.CoveragePartial,
		Total: &total, Input: &input, Terminal: true,
	}
	createUsageReportAttempt(t, ctx, db, model.Attempt{ID: "partial", Card: "dev", Index: 1, Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}, partial)

	before := snapshotHome(t, home)
	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report"})
	if code != 0 || stderr != "" {
		t.Fatalf("usage report: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	var report usagepkg.TaskReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	task := report.Total
	requireUsageInt(t, "input", task.Tokens.Input, 30)
	requireUsageInt(t, "known output", task.Tokens.KnownOutput, 1)
	requireUsageInt(t, "known non-cache", task.KnownNonCacheTokens, 11)
	if task.Tokens.Output != nil || task.NonCacheTokens != nil || task.AcceptanceSeconds != nil || task.KnownAcceptanceSeconds != nil {
		t.Fatalf("unknown values were filled: %+v", task)
	}
	if task.NonCacheCoverage.Percent == nil || *task.NonCacheCoverage.Percent != 50 || task.NonCacheCoverage.KnownAttempts != 1 || task.NonCacheCoverage.TotalAttempts != 2 {
		t.Fatalf("non-cache coverage=%+v", task.NonCacheCoverage)
	}
	if strings.Contains(raw, `"output":0`) || strings.Contains(raw, `"non_cache_tokens":0`) || strings.Contains(raw, `"acceptance_seconds":0`) {
		t.Fatalf("unknown JSON was zero-filled: %s", raw)
	}
}

func TestUsageReportMissingHomeAndFlags(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-home")
	t.Setenv("CARDEX_HOME", missing)
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "go-build"))
	code, _, stderr := callCLI(t, []string{"--home", missing, "usage", "report"})
	if code != 1 || !strings.Contains(stderr, "database does not exist") {
		t.Fatalf("missing home: %d %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("usage report created home: %v", err)
	}
	code, _, _ = callCLI(t, []string{"usage", "report", "--since", "yesterday"})
	if code != 2 {
		t.Fatalf("invalid since exit=%d", code)
	}
	code, _, _ = callCLI(t, []string{"usage", "report", "--since", "2026-07-02T00:00:00Z", "--until", "2026-07-01T00:00:00Z"})
	if code != 2 {
		t.Fatalf("invalid range exit=%d", code)
	}
	code, out, stderr := callCLI(t, []string{"usage", "--help"})
	if code != 0 || stderr != "" || !strings.Contains(out, "report") || !strings.Contains(out, "--objective") {
		t.Fatalf("help: %d %s\n%s", code, stderr, out)
	}
}

func usageReportTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(t.TempDir(), "go-build"))
	return home
}

func knownUsageReceipt(input, output int64) runner.UsageReceipt {
	total := input + output
	return runner.UsageReceipt{
		Version: runner.UsageReceiptVersion, Source: "fixture", Scope: runner.UsageScopeSingleTurn,
		InputSemantics: runner.InputSemanticsDisjointFromCache, Coverage: runner.UsageCoverageComplete,
		Total: &total, Input: &input, Output: &output, Terminal: true,
	}
}

func createUsageReportAttempt(t *testing.T, ctx context.Context, db *store.Store, attempt model.Attempt, receipt runner.UsageReceipt) {
	t.Helper()
	attempt.Usage = model.Usage{Tokens: *receipt.Total, Source: receipt.Source, Confidence: 1}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"usage_receipt": receipt})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "host_finish", TS: attempt.StartedAt, Data: data}); err != nil {
		t.Fatal(err)
	}
}

func writeUsageReportSummary(t *testing.T, home string, attempt model.Attempt, durationMS int64) {
	t.Helper()
	path := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(harvest.Summary{AttemptID: attempt.ID, Acceptance: []harvest.AcceptanceResult{{Command: "go test ./...", Exit: 0, DurationMS: durationMS}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func requireUsageInt(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s=%v, want %d", name, got, want)
	}
}

func requireUsageSeconds(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s=%v, want %v", name, got, want)
	}
}
