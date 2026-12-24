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
	appendUsageReportReviewPlan(t, ctx, db, "review_planned", "repair", "review", started)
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
		if item.card == "review" {
			appendUsageReportReviewPin(t, ctx, db, attempt.ID, "repair", started)
			writeUsageReportSummaryResults(t, home, attempt, []harvest.AcceptanceResult{})
		} else {
			writeUsageReportSummary(t, home, attempt, item.acceptanceMS)
		}
		writeUsageReportOutput(t, home, attempt, int64(i+1)*1000)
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
	requireUsageSeconds(t, "acceptance", task.AcceptanceSeconds, 7.7)
	requireUsageSeconds(t, "known acceptance", task.KnownAcceptanceSeconds, 7.7)
	requireUsageSeconds(t, "test", task.TestSeconds, 10)
	requireUsageSeconds(t, "known test", task.KnownTestSeconds, 10)
	if task.TestCoverage.Percent == nil || *task.TestCoverage.Percent != 100 || task.TestCoverage.KnownAttempts != 4 || task.TestCoverage.TotalAttempts != 4 {
		t.Fatalf("test coverage=%+v", task.TestCoverage)
	}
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

func TestUsageReportReviewBindingSources(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventType string
		pinned    bool
		deps      bool
	}{
		{name: "planned", eventType: "review_planned"},
		{name: "reused", eventType: "review_reused"},
		{name: "escalated", eventType: "review_escalated"},
		{name: "pinned attempt", pinned: true},
		{name: "card fallback", deps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := usageReportTestHome(t)
			mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
			mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "cost")
			db, err := store.Open(filepath.Join(home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx := context.Background()
			started := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
			for _, card := range []model.Card{
				{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged},
				{ID: "review", Objective: "o1", Kind: model.KindReview, Status: model.CardDone},
			} {
				card := card
				if card.Kind == model.KindReview && tc.deps {
					card.Deps = []string{"dev"}
				}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
			}
			if tc.eventType != "" {
				appendUsageReportReviewPlan(t, ctx, db, tc.eventType, "dev", "review", started)
			}
			dev := model.Attempt{ID: "dev-attempt", Card: "dev", Outcome: model.OutcomePassed, StartedAt: started}
			review := model.Attempt{ID: "review-attempt", Card: "review", Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}
			createUsageReportAttempt(t, ctx, db, dev, knownUsageReceipt(10, 1))
			createUsageReportAttempt(t, ctx, db, review, knownUsageReceipt(20, 2))
			if tc.pinned {
				appendUsageReportReviewPin(t, ctx, db, review.ID, "dev", started)
			}
			writeUsageReportSummaryResults(t, home, dev, []harvest.AcceptanceResult{})
			writeUsageReportSummaryResults(t, home, review, []harvest.AcceptanceResult{})

			code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report", "--objective", "o1"})
			if code != 0 || stderr != "" {
				t.Fatalf("usage report: %d %s", code, stderr)
			}
			var report usagepkg.TaskReport
			if err := json.Unmarshal([]byte(raw), &report); err != nil {
				t.Fatal(err)
			}
			if report.CompletedTasks != 1 || report.Total.AttemptCount != 2 {
				t.Fatalf("report=%+v", report)
			}
			requireUsageInt(t, "review chain tokens", report.Total.TotalTokens, 33)
			requireUsageSeconds(t, "zero-command acceptance", report.Total.AcceptanceSeconds, 0)
		})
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

func TestUsageReportAcceptanceSummarySemantics(t *testing.T) {
	home := usageReportTestHome(t)
	attempt := model.Attempt{ID: "review-attempt", Card: "review"}
	writeUsageReportSummaryResults(t, home, attempt, []harvest.AcceptanceResult{})
	if got := recordedAcceptanceDuration(home, attempt, model.Card{}); got == nil || *got != 0 {
		t.Fatalf("zero-command acceptance=%v", got)
	}
	declared := model.Card{Acceptance: []string{"go test ./..."}}
	if got := recordedAcceptanceDuration(home, attempt, declared); got != nil {
		t.Fatalf("empty declared acceptance=%v", *got)
	}
	path := harvest.SummaryPath(home, attempt)
	body := []byte(`{"attempt_id":"review-attempt","acceptance":[{"command":"go test ./...","exit":0}]}`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := recordedAcceptanceDuration(home, attempt, declared); got != nil {
		t.Fatalf("missing acceptance duration=%v", *got)
	}
	missing := model.Attempt{ID: "missing", Card: "review"}
	if got := recordedAcceptanceDuration(home, missing, model.Card{}); got != nil {
		t.Fatalf("missing summary acceptance=%v", *got)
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

func appendUsageReportReviewPlan(t *testing.T, ctx context.Context, db *store.Store, eventType, subject, review string, ts time.Time) {
	t.Helper()
	data, err := json.Marshal(map[string]string{"card": subject, "review": review})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + subject, Type: eventType, TS: ts, Data: data}); err != nil {
		t.Fatal(err)
	}
}

func appendUsageReportReviewPin(t *testing.T, ctx context.Context, db *store.Store, attemptID, subject string, ts time.Time) {
	t.Helper()
	data, err := json.Marshal(model.PinnedReviewSubject{Subject: subject})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attemptID, Type: model.ReviewSubjectEvent, TS: ts, Data: data}); err != nil {
		t.Fatal(err)
	}
}

func writeUsageReportSummary(t *testing.T, home string, attempt model.Attempt, durationMS int64) {
	t.Helper()
	writeUsageReportSummaryResults(t, home, attempt, []harvest.AcceptanceResult{{Command: "go test ./...", Exit: 0, DurationMS: durationMS}})
}

func writeUsageReportSummaryResults(t *testing.T, home string, attempt model.Attempt, acceptance []harvest.AcceptanceResult) {
	t.Helper()
	path := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(harvest.Summary{AttemptID: attempt.ID, Acceptance: acceptance})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeUsageReportOutput(t *testing.T, home string, attempt model.Attempt, durationMS int64) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"type": "item.completed",
		"item": map[string]any{
			"id": attempt.ID, "type": "command_execution", "command": "go test ./...",
			"aggregated_output": "ok", "duration_ms": durationMS,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
	if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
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
