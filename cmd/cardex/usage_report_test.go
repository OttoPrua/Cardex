package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/stallwake"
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

func TestUsageReportManagerAttribution(t *testing.T) {
	home := usageReportTestHome(t)
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	for _, id := range []string{"o1", "o2"} {
		mustHome(t, home, "objective", "add", "--id", id, "--project", "p1", "--title", "cost", "--origin", "file:private-manager")
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetLifecycleWake(func() {}) // Drive the outbox locally without sending notifications.
	ctx := context.Background()
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for id, objective := range map[string]string{"a": "o1", "b": "o1", "c": "o2"} {
		card := model.Card{ID: id, Objective: objective, Kind: model.KindDev, Status: model.CardMerged}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		createUsageReportAttempt(t, ctx, db, model.Attempt{ID: id + "-run", Card: id, Outcome: model.OutcomePassed, StartedAt: start}, knownUsageReceipt(10, 1))
	}
	createUsageReportAttempt(t, ctx, db, model.Attempt{ID: "a-retry", Card: "a", Index: 1, Outcome: model.OutcomePassed, StartedAt: start}, knownUsageReceipt(10, 1))
	mustHome(t, home, "wait", "a", "--until", "merged", "--timeout", "1s", "--origin", "file:private-manager")
	for _, command := range []string{"card-list", "card-list", "objective-show"} {
		if err := db.AddReads(ctx, "file:other-manager", command, []string{"a", "b", "c"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateQuestion(ctx, &model.Question{
		ID: "q1", Objective: "o1", Kind: model.QuestionCustom,
		Deliveries: []model.Delivery{
			{At: start, Adapter: "sched", Destination: "private-manager"},
			{At: start, Adapter: "file", StallEpisode: "marker"},
			{At: end, Adapter: "notify"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	event := func(entity, kind string, data any, at time.Time) {
		t.Helper()
		body, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: entity, Type: kind, Data: body, TS: at}); err != nil {
			t.Fatal(err)
		}
	}
	event("notice:n", "notice_due", map[string]string{"objective": "o2", "episode": "one"}, start)
	event("notice:n", "notice_delivered", map[string]string{"episode": "one"}, end)
	event("notice:n", "notice_due", map[string]string{"objective": "o2", "episode": "two"}, end)
	pins := []string{strings.Repeat("a", 64)}
	notice := model.StallNotice{Objective: "o1", Node: "n", Question: "stall", Episode: "ep", Destinations: pins}
	queued := start.Add(-time.Hour)
	batch := stallwake.Batch{Objective: "o1", Destinations: pins, Items: []stallwake.Item{{StallNotice: notice, At: queued}}}
	batch.ID = stallwake.BatchID(batch)
	event(model.StallNoticeEntity, model.EventStallNotice, notice, queued)
	event(model.StallNoticeEntity, stallwake.EventBatched, batch, queued)
	event(model.StallNoticeEntity, stallwake.EventDelivered, batch.ID, start)
	event(model.StallNoticeEntity, stallwake.EventDelivered, batch.ID, end)
	digest := store.LifecycleDigestBatch{Objective: "o2", Group: "merged", Pin: pins[0], Members: []int64{10, 11}}
	if err := db.ClaimLifecycleDigestBatch(ctx, &digest, end); err != nil {
		t.Fatal(err)
	}
	if err := db.FinishLifecycleDigestBatch(ctx, digest, store.LifecycleDelivered, start); err != nil {
		t.Fatal(err)
	}
	before := snapshotHome(t, home)
	read := func(flags ...string) usagepkg.TaskReport {
		t.Helper()
		code, raw, stderr := callCLI(t, append([]string{"--home", home, "--json", "usage", "report"}, flags...))
		if code != 0 || stderr != "" || strings.Contains(raw, "private-manager") {
			t.Fatalf("manager output: %d %s", code, stderr)
		}
		var wire struct {
			Total struct{ Manager map[string]json.RawMessage }
		}
		if err := json.Unmarshal([]byte(raw), &wire); err != nil || string(wire.Total.Manager["uncached_input"]) != "null" {
			t.Fatalf("manager tokens must be explicitly null: %v %s", err, wire.Total.Manager["uncached_input"])
		}
		var report usagepkg.TaskReport
		if err := json.Unmarshal([]byte(raw), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	all := read()
	if len(all.ManagerByObjective) != 2 || all.Total.Manager == nil || all.Tasks[0].Manager != nil {
		t.Fatalf("manager scope: %+v", all)
	}
	o1, o2 := all.ManagerByObjective["o1"], all.ManagerByObjective["o2"]
	requireUsageInt(t, "o1 reads", o1.ReadCalls, 7)
	requireUsageInt(t, "o1 polls", o1.PollCalls, 1)
	requireUsageInt(t, "o1 notifications", o1.WakeCount, 3)
	requireUsageInt(t, "o2 reads", o2.ReadCalls, 3)
	requireUsageInt(t, "o2 notifications", o2.WakeCount, 2)
	total := all.Total.Manager
	requireUsageInt(t, "total reads", total.ReadCalls, 10)
	requireUsageInt(t, "total notifications", total.WakeCount, 5)
	if total.UncachedInput != nil || total.ManagerTurns != nil || total.Coverage != usagepkg.CoveragePartial ||
		o1.PollsPerCompletedTask == nil || *o1.PollsPerCompletedTask != 0.5 ||
		total.PollsPerCompletedTask == nil || *total.PollsPerCompletedTask != 1.0/3 {
		t.Fatalf("manager totals: %+v %+v", total, o1)
	}
	single := read("--objective", "o1")
	if len(single.ManagerByObjective) != 1 || single.Total.Manager == nil {
		t.Fatalf("objective filter: %+v", single)
	}
	requireUsageInt(t, "filtered reads", single.Total.Manager.ReadCalls, 7)
	window := read("--since", start.Format(time.RFC3339), "--until", end.Format(time.RFC3339)).Total.Manager
	if window == nil || window.ReadCalls != nil || window.PollCalls != nil || window.PollsPerCompletedTask != nil {
		t.Fatalf("window included undated reads: %+v", window)
	}
	requireUsageInt(t, "timestamped notifications", window.WakeCount, 3)
	code, out, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1"})
	if code != 0 || stderr != "" || !strings.Contains(out, "manager\tobjective=o1\tread_calls=7\tpoll_calls=1\tpolls_per_completed_task=0.5\twake_count=3\tuncached_input=unknown") {
		t.Fatalf("text: %d %s %s", code, stderr, out)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))

	// An ordinary delivery may lack a hop event. The lease and retry time
	// do not timestamp the send, even when other wakes have valid receipts.
	rows, err := db.ListLifecycle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, row := range rows {
		if row.Objective == "o1" && row.Done == 0 {
			id = row.ID
			break
		}
	}
	claim, err := db.ClaimLifecycle(ctx, id, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishLifecycle(ctx, id, claim.Attempts, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	all = read()
	requireUsageInt(t, "all o1 wakes", all.ManagerByObjective["o1"].WakeCount, 4)
	requireUsageInt(t, "all wakes", all.Total.Manager.WakeCount, 6)
	flags := []string{"--since", start.Format(time.RFC3339), "--until", end.Format(time.RFC3339)}
	checkUndated := func() {
		t.Helper()
		report := read(flags...)
		if report.ManagerByObjective["o1"].WakeCount != nil || report.Total.Manager.WakeCount != nil {
			t.Error("undated delivery produced a known window count")
		}
		requireUsageInt(t, "unaffected o2 wakes", report.ManagerByObjective["o2"].WakeCount, 1)
	}
	checkUndated()
	code, out, stderr = callCLI(t, []string{"--home", home, "usage", "report", "--since", start.Format(time.RFC3339)})
	if code != 0 || stderr != "" || strings.Count(out, "wake_count=unknown") != 2 {
		t.Fatalf("want unknown wakes for o1 and total: %d %s %s", code, stderr, out)
	}
	key := strconv.FormatInt(id, 10)
	hop := map[string]string{"hop": "fixture"}
	event(key, "lifecycle_hop_delivered", hop, start)
	checkUndated()
	event("lifecycle:"+key, "lifecycle_hop_delivered", hop, start)
	requireUsageInt(t, "timestamped lifecycle wake", read(flags...).Total.Manager.WakeCount, 4)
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

func TestUsageReportAcceptanceFallback(t *testing.T) {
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
	start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for i, tc := range []struct {
		id     string
		engine runner.Runner
		raw    string
		runs   []harvest.AcceptanceResult
	}{
		{"no-output", runner.Codex{}, `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":50,"cache_write_input_tokens":0,"output_tokens":20,"reasoning_output_tokens":9}}`,
			[]harvest.AcceptanceResult{{Command: "go vet ./...", DurationMS: 500}, {Command: "go test ./...", DurationMS: 1250}, {Command: "pytest -q", Exit: 1, DurationMS: 750}}},
		{"no-tool-tests", runner.Claude{}, `{"type":"result","usage":{"input_tokens":100,"cache_read_input_tokens":400,"cache_creation_input_tokens":50,"output_tokens":25}}`,
			[]harvest.AcceptanceResult{{Command: "npx vitest run", DurationMS: 1500}}},
	} {
		a := model.Attempt{ID: tc.id, Card: card.ID, Index: i, Outcome: model.OutcomePassed, StartedAt: start.Add(time.Duration(i) * time.Hour)}
		raw := []byte(tc.raw)
		receipt := runner.DescribeUsage(tc.engine, raw, tc.engine.ParseUsage(raw))
		if runner.NonCacheFromReceipt(receipt) != nil {
			t.Fatal("reporting changed strict settlement")
		}
		createUsageReportAttempt(t, ctx, db, a, receipt)
		writeUsageReportSummaryResults(t, home, a, tc.runs)
		if i == 1 {
			path := filepath.Join(filepath.Dir(harvest.SummaryPath(home, a)), "output.log")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report"})
	if code != 0 || stderr != "" {
		t.Fatalf("usage report: %d %s", code, stderr)
	}
	var report usagepkg.TaskReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	requireUsageInt(t, "reported non-cache", report.Total.NonCacheTokens, 245)
	requireUsageSeconds(t, "all acceptance", report.Total.AcceptanceSeconds, 4)
	requireUsageSeconds(t, "test subset", report.Total.TestSeconds, 3.5)
	requireUsageSeconds(t, "known test subset", report.Tasks[0].KnownTestSeconds, 3.5)
	if report.Total.TestCoverage.KnownAttempts != 2 || report.Total.NonCacheCoverage.KnownAttempts != 2 {
		t.Fatalf("incomplete coverage: %+v", report.Total)
	}
}

func usageReportAcceptanceAttempt(t *testing.T, commands []string) (string, model.Attempt) {
	t.Helper()
	home := usageReportTestHome(t)
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "cost")
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	card := model.Card{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged, Acceptance: commands}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "run", Card: card.ID, Outcome: model.OutcomePassed, StartedAt: time.Now()}
	createUsageReportAttempt(t, ctx, db, a, knownUsageReceipt(10, 1))
	return home, a
}

func checkUsageReportTestTime(t *testing.T, home string, known int) {
	t.Helper()
	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report"})
	if code != 0 || stderr != "" {
		t.Fatalf("usage report: %d %s", code, stderr)
	}
	var report usagepkg.TaskReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Tasks) != 1 {
		t.Fatalf("got %d tasks, want 1", len(report.Tasks))
	}
	for _, task := range []usagepkg.TaskUsage{report.Tasks[0], report.Total} {
		cov := task.TestCoverage
		if cov.KnownAttempts != known || cov.TotalAttempts != 1 || cov.Percent == nil || *cov.Percent != float64(known*100) {
			t.Fatalf("test coverage=%+v, want %d/1", cov, known)
		}
		if known == 1 {
			requireUsageSeconds(t, "no tests", task.TestSeconds, 0)
			requireUsageSeconds(t, "known no tests", task.KnownTestSeconds, 0)
		} else if task.TestSeconds != nil || task.KnownTestSeconds != nil {
			t.Fatalf("unknown test seconds were filled: %+v", task)
		}
	}
}

func TestUsageReportAcceptanceWithoutExecutorTests(t *testing.T) {
	home, a := usageReportAcceptanceAttempt(t, nil)
	writeUsageReportSummaryResults(t, home, a, []harvest.AcceptanceResult{
		{Command: "go vet ./...", DurationMS: 500}, {Command: "go build ./...", DurationMS: 1000},
	})
	checkUsageReportTestTime(t, home, 0) // Missing output.log.
	path := harvest.SummaryPath(home, a)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "output.log"), []byte(`{"type":"turn.completed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	checkUsageReportTestTime(t, home, 1)
	if err := os.WriteFile(path, []byte(`{"acceptance":[{"command":"go test ./...","duration_ms":null}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	checkUsageReportTestTime(t, home, 0)
}

func TestUsageReportUnrecordedAcceptance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		commands []string
		known    int
	}{
		{"test", []string{"go test ./..."}, 0},
		{"script", []string{"go vet ./...", "./run_tests.sh"}, 0},
		{"non-test", []string{"go vet ./...", "go build ./..."}, 1},
		{"empty", nil, 1},
	} {
		for _, summary := range []struct{ name, body string }{
			{"missing", ""},
			{"corrupt", `{"acceptance":[`},
			{"mismatch", `{"attempt_id":"other","acceptance":[{"command":"go vet ./...","duration_ms":100}]}`},
			{"null", `{"acceptance":null}`},
			{"empty", `{"acceptance":[]}`},
		} {
			t.Run(tc.name+"/"+summary.name, func(t *testing.T) {
				home, a := usageReportAcceptanceAttempt(t, tc.commands)
				path := harvest.SummaryPath(home, a)
				dir := filepath.Dir(path)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "output.log"), []byte(`{"type":"turn.completed"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if summary.body != "" {
					if err := os.WriteFile(path, []byte(summary.body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				checkUsageReportTestTime(t, home, tc.known)
			})
		}
	}
}

func TestUsageReportAcceptanceSummarySemantics(t *testing.T) {
	recordedAcceptanceDuration := func(home string, attempt model.Attempt, card model.Card) *int64 {
		total, _, _ := recordedAcceptanceDurations(home, attempt, card)
		return total
	}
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

	// Multi-command card stopping early on acceptance_deadline retains executed duration.
	deadlineAttempt := model.Attempt{ID: "deadline-attempt", Card: "dev"}
	writeUsageReportSummaryResults(t, home, deadlineAttempt, []harvest.AcceptanceResult{
		{Command: "go test ./pkg1", Exit: 124, DurationMS: 2500, Stop: "acceptance_deadline"},
	})
	twoCommands := model.Card{Acceptance: []string{"go test ./pkg1", "go test ./pkg2"}}
	requireUsageInt(t, "deadline early stop", recordedAcceptanceDuration(home, deadlineAttempt, twoCommands), 2500)

	// Multi-command card stopping early on exit 127 retains executed duration.
	exit127Attempt := model.Attempt{ID: "exit127-attempt", Card: "dev"}
	writeUsageReportSummaryResults(t, home, exit127Attempt, []harvest.AcceptanceResult{
		{Command: "missing-cmd", Exit: 127, DurationMS: 350},
	})
	requireUsageInt(t, "exit 127 early stop", recordedAcceptanceDuration(home, exit127Attempt, twoCommands), 350)

	// Blank entries in card.Acceptance do not discard recorded durations or zero-command runs.
	blankCard := model.Card{Acceptance: []string{"  ", "go test ./pkg1", "\t"}}
	blankAttempt := model.Attempt{ID: "blank-cmd-attempt", Card: "dev"}
	writeUsageReportSummaryResults(t, home, blankAttempt, []harvest.AcceptanceResult{
		{Command: "go test ./pkg1", Exit: 0, DurationMS: 1200},
	})
	requireUsageInt(t, "blank acceptance entries", recordedAcceptanceDuration(home, blankAttempt, blankCard), 1200)

	allBlankCard := model.Card{Acceptance: []string{" ", "\t"}}
	allBlankAttempt := model.Attempt{ID: "all-blank-attempt", Card: "dev"}
	writeUsageReportSummaryResults(t, home, allBlankAttempt, []harvest.AcceptanceResult{})
	requireUsageInt(t, "all-blank acceptance entries", recordedAcceptanceDuration(home, allBlankAttempt, allBlankCard), 0)

	// Updated acceptance command list does not drop historical attempt duration.
	updatedCard := model.Card{Acceptance: []string{"go test ./pkg1", "go test ./pkg2", "go vet ./..."}}
	requireUsageInt(t, "updated card acceptance", recordedAcceptanceDuration(home, blankAttempt, updatedCard), 1200)
}

func TestUsageReportCrossObjectiveReviewMatchesUnfiltered(t *testing.T) {
	home := usageReportTestHome(t)
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo)
	mustHome(t, home, "objective", "add", "--id", "o-dev", "--project", "p1", "--title", "dev")
	mustHome(t, home, "objective", "add", "--id", "o-rev", "--project", "p1", "--title", "review")
	mustHome(t, home, "objective", "add", "--id", "o-other", "--project", "p1", "--title", "other")
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	started := time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC)

	for _, card := range []model.Card{
		{ID: "dev", Objective: "o-dev", Kind: model.KindDev, Status: model.CardMerged, Acceptance: []string{"go test ./a", "go test ./b"}},
		{ID: "cross-rev", Objective: "o-rev", Kind: model.KindReview, Status: model.CardDone, Deps: []string{"dev"}},
		{ID: "other-dev", Objective: "o-other", Kind: model.KindDev, Status: model.CardMerged},
	} {
		card := card
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
	}
	appendUsageReportReviewPlan(t, ctx, db, "review_planned", "dev", "cross-rev", started)

	devAttempt := model.Attempt{ID: "dev-a1", Card: "dev", Outcome: model.OutcomePassed, StartedAt: started}
	revAttempt := model.Attempt{ID: "rev-a1", Card: "cross-rev", Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}
	otherAttempt := model.Attempt{ID: "other-a1", Card: "other-dev", Outcome: model.OutcomePassed, StartedAt: started.Add(2 * time.Hour)}
	createUsageReportAttempt(t, ctx, db, devAttempt, knownUsageReceipt(100, 10))
	createUsageReportAttempt(t, ctx, db, revAttempt, knownUsageReceipt(40, 4))
	createUsageReportAttempt(t, ctx, db, otherAttempt, knownUsageReceipt(500, 50))
	appendUsageReportReviewPin(t, ctx, db, revAttempt.ID, "dev", started.Add(time.Hour))
	writeUsageReportSummaryResults(t, home, devAttempt, []harvest.AcceptanceResult{
		{Command: "go test ./a", Exit: 124, DurationMS: 1500, Stop: "acceptance_deadline"},
	})
	writeUsageReportSummaryResults(t, home, revAttempt, []harvest.AcceptanceResult{})
	writeUsageReportSummaryResults(t, home, otherAttempt, []harvest.AcceptanceResult{})
	writeUsageReportOutput(t, home, devAttempt, 2000)
	writeUsageReportOutput(t, home, revAttempt, 1000)
	writeUsageReportOutput(t, home, otherAttempt, 9000)

	code, allRaw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report"})
	if code != 0 || stderr != "" {
		t.Fatalf("unfiltered usage report: %d %s", code, stderr)
	}
	var allReport usagepkg.TaskReport
	if err := json.Unmarshal([]byte(allRaw), &allReport); err != nil {
		t.Fatal(err)
	}

	code, objRaw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report", "--objective", "o-dev"})
	if code != 0 || stderr != "" {
		t.Fatalf("filtered usage report: %d %s", code, stderr)
	}
	var objReport usagepkg.TaskReport
	if err := json.Unmarshal([]byte(objRaw), &objReport); err != nil {
		t.Fatal(err)
	}

	if allReport.CompletedTasks != 2 || objReport.CompletedTasks != 1 || len(objReport.Tasks) != 1 {
		t.Fatalf("all=%+v obj=%+v", allReport, objReport)
	}
	var allDev usagepkg.TaskUsage
	found := false
	for _, task := range allReport.Tasks {
		if task.RootCardID == "dev" {
			allDev = task
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("dev missing from unfiltered report: %+v", allReport)
	}
	objDev := objReport.Tasks[0]
	allDevJSON, err := json.Marshal(allDev)
	if err != nil {
		t.Fatal(err)
	}
	objDevJSON, err := json.Marshal(objDev)
	if err != nil {
		t.Fatal(err)
	}
	if string(allDevJSON) != string(objDevJSON) {
		t.Fatalf("filtered task differs from unfiltered:\nfiltered:   %s\nunfiltered: %s", objDevJSON, allDevJSON)
	}
	if objDev.AttemptCount != 2 {
		t.Fatalf("expected 2 attempts (dev + cross-objective review), got %d", objDev.AttemptCount)
	}
	requireUsageInt(t, "cross-objective total tokens", objDev.TotalTokens, 154)
	requireUsageInt(t, "cross-objective non-cache", objDev.NonCacheTokens, 154)
	requireUsageSeconds(t, "cross-objective acceptance", objDev.AcceptanceSeconds, 1.5)
	requireUsageSeconds(t, "cross-objective test", objDev.TestSeconds, 3)
}

func TestUsageReportReviewPinNegatesEventBinds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		eventType string
		pins      []model.PinnedReviewSubject
	}{
		{
			name:      "standalone pin negates review_planned",
			eventType: "review_planned",
			pins:      []model.PinnedReviewSubject{{Subject: "review", Standalone: true}},
		},
		{
			name:      "standalone pin negates review_reused",
			eventType: "review_reused",
			pins:      []model.PinnedReviewSubject{{Subject: "dev", Standalone: true}},
		},
		{
			name:      "conflicting pins negate review_planned",
			eventType: "review_planned",
			pins: []model.PinnedReviewSubject{
				{Subject: "dev", Standalone: false},
				{Subject: "other", Standalone: false},
			},
		},
		{
			name:      "conflicting pins negate review_reused",
			eventType: "review_reused",
			pins: []model.PinnedReviewSubject{
				{Subject: "dev", Standalone: false},
				{Subject: "dev", Standalone: true},
			},
		},
		{
			name:      "outside-set pin negates loop.review_bind",
			eventType: "loop.review_bind",
			pins:      []model.PinnedReviewSubject{{Subject: "missing-card", Standalone: false}},
		},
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
			started := time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)

			for _, card := range []model.Card{
				{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged},
				{ID: "review", Objective: "o1", Kind: model.KindReview, Status: model.CardDone},
			} {
				card := card
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
			}
			if tc.eventType == "loop.review_bind" {
				data, err := json.Marshal(map[string]string{"subject_card_id": "dev"})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{Entity: "card:review", Type: "loop.review_bind", TS: started, Data: data}); err != nil {
					t.Fatal(err)
				}
			} else {
				appendUsageReportReviewPlan(t, ctx, db, tc.eventType, "dev", "review", started)
			}

			dev := model.Attempt{ID: "dev-a1", Card: "dev", Outcome: model.OutcomePassed, StartedAt: started}
			rev := model.Attempt{ID: "rev-a1", Card: "review", Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}
			createUsageReportAttempt(t, ctx, db, dev, knownUsageReceipt(10, 1))
			createUsageReportAttempt(t, ctx, db, rev, knownUsageReceipt(200, 20))
			for i, pin := range tc.pins {
				data, err := json.Marshal(pin)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{
					Entity: "attempt:" + rev.ID, Type: model.ReviewSubjectEvent,
					TS: started.Add(time.Hour + time.Duration(i)*time.Second), Data: data,
				}); err != nil {
					t.Fatal(err)
				}
			}

			code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report", "--objective", "o1"})
			if code != 0 || stderr != "" {
				t.Fatalf("usage report: %d %s", code, stderr)
			}
			var report usagepkg.TaskReport
			if err := json.Unmarshal([]byte(raw), &report); err != nil {
				t.Fatal(err)
			}
			if report.CompletedTasks != 1 || report.Total.AttemptCount != 1 {
				t.Fatalf("negated review attempt was counted: %+v", report)
			}
			requireUsageInt(t, "dev-only total tokens", report.Total.TotalTokens, 11)
		})
	}
}

func TestUsageReportReviewStandaloneThenBoundRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		reviewObj      string
		reviewDeps     []string
		planEvent      string
		includeLegacy  bool
		wantAttempts   int
		wantTotalToken int64
		wantAcceptSec  float64
		wantTestSec    float64
	}{
		{
			name:           "standalone then bound retry with card bind",
			reviewObj:      "o1",
			reviewDeps:     []string{"dev"},
			planEvent:      "review_reused",
			wantAttempts:   2,
			wantTotalToken: 44,
			wantAcceptSec:  1,
			wantTestSec:    4,
		},
		{
			name:           "cross-objective standalone then bound retry without card bind",
			reviewObj:      "o2",
			wantAttempts:   2,
			wantTotalToken: 44,
			wantAcceptSec:  1,
			wantTestSec:    4,
		},
		{
			name:           "historical unpinned attempt keeps compatibility beside pinned attempts",
			reviewObj:      "o1",
			reviewDeps:     []string{"dev"},
			planEvent:      "review_planned",
			includeLegacy:  true,
			wantAttempts:   3,
			wantTotalToken: 99,
			wantAcceptSec:  1,
			wantTestSec:    5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := usageReportTestHome(t)
			mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
			mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "cost")
			mustHome(t, home, "objective", "add", "--id", "o2", "--project", "p1", "--title", "review")
			db, err := store.Open(filepath.Join(home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx := context.Background()
			started := time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC)

			for _, card := range []model.Card{
				{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged},
				{ID: "review", Objective: tc.reviewObj, Kind: model.KindReview, Status: model.CardDone, Deps: tc.reviewDeps},
			} {
				card := card
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
			}
			if tc.planEvent != "" {
				appendUsageReportReviewPlan(t, ctx, db, tc.planEvent, "dev", "review", started.Add(time.Hour))
			}

			dev := model.Attempt{ID: "dev-a1", Card: "dev", Outcome: model.OutcomePassed, StartedAt: started}
			createUsageReportAttempt(t, ctx, db, dev, knownUsageReceipt(10, 1))
			writeUsageReportSummary(t, home, dev, 1000)
			writeUsageReportOutput(t, home, dev, 1500)

			nextIdx := 0
			if tc.includeLegacy {
				revLegacy := model.Attempt{ID: "rev-legacy", Card: "review", Index: nextIdx, Outcome: model.OutcomePassed, StartedAt: started.Add(30 * time.Minute)}
				nextIdx++
				createUsageReportAttempt(t, ctx, db, revLegacy, knownUsageReceipt(50, 5))
				writeUsageReportSummaryResults(t, home, revLegacy, []harvest.AcceptanceResult{})
				writeUsageReportOutput(t, home, revLegacy, 1000)
			}

			revStandalone := model.Attempt{ID: "rev-standalone", Card: "review", Index: nextIdx, Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}
			nextIdx++
			revBound := model.Attempt{ID: "rev-bound", Card: "review", Index: nextIdx, Outcome: model.OutcomePassed, StartedAt: started.Add(2 * time.Hour)}
			createUsageReportAttempt(t, ctx, db, revStandalone, knownUsageReceipt(200, 20))
			createUsageReportAttempt(t, ctx, db, revBound, knownUsageReceipt(30, 3))

			standaloneData, err := json.Marshal(model.PinnedReviewSubject{Subject: "review", Standalone: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{
				Entity: "attempt:" + revStandalone.ID, Type: model.ReviewSubjectEvent,
				TS: revStandalone.StartedAt, Data: standaloneData,
			}); err != nil {
				t.Fatal(err)
			}
			appendUsageReportReviewPin(t, ctx, db, revBound.ID, "dev", revBound.StartedAt)

			writeUsageReportSummary(t, home, revStandalone, 9000)
			writeUsageReportSummaryResults(t, home, revBound, []harvest.AcceptanceResult{})
			writeUsageReportOutput(t, home, revStandalone, 8000)
			writeUsageReportOutput(t, home, revBound, 2500)

			for _, args := range [][]string{
				{"--home", home, "--json", "usage", "report", "--objective", "o1"},
				{"--home", home, "--json", "usage", "report"},
			} {
				code, raw, stderr := callCLI(t, args)
				if code != 0 || stderr != "" {
					t.Fatalf("usage report %v: %d %s", args, code, stderr)
				}
				var report usagepkg.TaskReport
				if err := json.Unmarshal([]byte(raw), &report); err != nil {
					t.Fatal(err)
				}
				if report.CompletedTasks != 1 || len(report.Tasks) != 1 || report.Total.AttemptCount != tc.wantAttempts {
					t.Fatalf("args=%v report=%+v", args, report)
				}
				requireUsageInt(t, "total tokens", report.Total.TotalTokens, tc.wantTotalToken)
				requireUsageInt(t, "non-cache", report.Total.NonCacheTokens, tc.wantTotalToken)
				requireUsageSeconds(t, "acceptance", report.Total.AcceptanceSeconds, tc.wantAcceptSec)
				requireUsageSeconds(t, "test", report.Total.TestSeconds, tc.wantTestSec)
			}
		})
	}
}

func TestUsageReportInterruptedThreadStartedLeavesTestUnknown(t *testing.T) {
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
	started := time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC)
	attempt := model.Attempt{ID: "interrupted", Card: "dev", Outcome: model.OutcomeTimeout, StartedAt: started}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"type":"thread.started","thread_id":"th_1"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "usage", "report", "--objective", "o1"})
	if code != 0 || stderr != "" {
		t.Fatalf("usage report: %d %s", code, stderr)
	}
	var report usagepkg.TaskReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if report.CompletedTasks != 1 || report.Total.AttemptCount != 1 {
		t.Fatalf("report=%+v", report)
	}
	if report.Total.TestSeconds != nil || report.Total.KnownTestSeconds != nil {
		t.Fatalf("interrupted attempt reported test seconds: %+v", report.Total)
	}
	if report.Total.TestCoverage.KnownAttempts != 0 || report.Total.TestCoverage.TotalAttempts != 1 || report.Total.TestCoverage.Percent == nil || *report.Total.TestCoverage.Percent != 0 {
		t.Fatalf("test coverage=%+v", report.Total.TestCoverage)
	}
}

func TestUsageReportTruncatedTestStreamInRetryChainLeavesTestUnknown(t *testing.T) {
	for _, tc := range []struct {
		name               string
		nonTerminalReceipt bool
	}{
		{name: "without receipt", nonTerminalReceipt: false},
		{name: "with non-terminal receipt", nonTerminalReceipt: true},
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
			card := model.Card{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			started := time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC)

			truncated := model.Attempt{ID: "dev-truncated", Card: "dev", Index: 0, Outcome: model.OutcomeTimeout, StartedAt: started}
			if tc.nonTerminalReceipt {
				input, total := int64(10), int64(10)
				nonTerm := runner.UsageReceipt{
					Version: runner.UsageReceiptVersion, Source: "fixture", Scope: runner.UsageScopeSingleTurn,
					InputSemantics: runner.InputSemanticsDisjointFromCache, Coverage: usagepkg.CoveragePartial,
					Total: &total, Input: &input, Terminal: false,
				}
				createUsageReportAttempt(t, ctx, db, truncated, nonTerm)
			} else {
				if err := db.CreateAttempt(ctx, &truncated); err != nil {
					t.Fatal(err)
				}
			}
			truncatedPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, truncated)), "output.log")
			if err := os.MkdirAll(filepath.Dir(truncatedPath), 0o755); err != nil {
				t.Fatal(err)
			}
			truncatedStream := `{"type":"item.completed","item":{"id":"t-trunc","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":2000}}` + "\n"
			if err := os.WriteFile(truncatedPath, []byte(truncatedStream), 0o600); err != nil {
				t.Fatal(err)
			}

			completed := model.Attempt{ID: "dev-passed", Card: "dev", Index: 1, Outcome: model.OutcomePassed, StartedAt: started.Add(time.Hour)}
			createUsageReportAttempt(t, ctx, db, completed, knownUsageReceipt(40, 4))
			completedPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, completed)), "output.log")
			if err := os.MkdirAll(filepath.Dir(completedPath), 0o755); err != nil {
				t.Fatal(err)
			}
			completedStream := strings.Join([]string{
				`{"type":"thread.started","thread_id":"th_ok"}`,
				`{"type":"turn.started"}`,
				`{"type":"item.completed","item":{"id":"t-ok","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":3000}}`,
				`{"type":"turn.completed"}`,
			}, "\n") + "\n"
			if err := os.WriteFile(completedPath, []byte(completedStream), 0o600); err != nil {
				t.Fatal(err)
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
			if report.CompletedTasks != 1 || len(report.Tasks) != 1 || report.Total.AttemptCount != 2 {
				t.Fatalf("report=%+v", report)
			}
			task := report.Tasks[0]
			if task.TestSeconds != nil || report.Total.TestSeconds != nil {
				t.Fatalf("truncated attempt produced complete test seconds: task=%+v total=%+v", task, report.Total)
			}
			requireUsageSeconds(t, "task known test", task.KnownTestSeconds, 3)
			requireUsageSeconds(t, "total known test", report.Total.KnownTestSeconds, 3)
			if task.TestCoverage.KnownAttempts != 1 || task.TestCoverage.TotalAttempts != 2 || task.TestCoverage.Percent == nil || *task.TestCoverage.Percent != 50 {
				t.Fatalf("task test coverage=%+v", task.TestCoverage)
			}
			if report.Total.TestCoverage.KnownAttempts != 1 || report.Total.TestCoverage.TotalAttempts != 2 || report.Total.TestCoverage.Percent == nil || *report.Total.TestCoverage.Percent != 50 {
				t.Fatalf("total test coverage=%+v", report.Total.TestCoverage)
			}
			if strings.Contains(raw, `"test_seconds":`) {
				t.Fatalf("unknown test_seconds should be omitted in JSON: %s", raw)
			}

			code, text, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1"})
			if code != 0 || stderr != "" || !strings.Contains(text, "test_seconds=unknown\tknown_test_seconds=3") {
				t.Fatalf("text report: %d %s\n%s", code, stderr, text)
			}
		})
	}
}

func TestUsageReportTruncatedJSONAfterTurnCompletedLeavesTestUnknown(t *testing.T) {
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
	started := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	attempt := model.Attempt{ID: "dev-trunc-next-turn", Card: "dev", Index: 0, Outcome: model.OutcomeTimeout, StartedAt: started}
	createUsageReportAttempt(t, ctx, db, attempt, knownUsageReceipt(20, 2))
	logPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	stream := strings.Join([]string{
		`{"type":"thread.started","thread_id":"th_1"}`,
		`{"type":"turn.started"}`,
		`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":1000}}`,
		`{"type":"turn.completed"}`,
		`{"type":"turn.started"`,
	}, "\n")
	if err := os.WriteFile(logPath, []byte(stream), 0o600); err != nil {
		t.Fatal(err)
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
	if report.CompletedTasks != 1 || len(report.Tasks) != 1 || report.Total.AttemptCount != 1 {
		t.Fatalf("report=%+v", report)
	}
	task := report.Tasks[0]
	if task.TestSeconds != nil || task.KnownTestSeconds != nil || report.Total.TestSeconds != nil || report.Total.KnownTestSeconds != nil {
		t.Fatalf("truncated stream after turn.completed reported test seconds: task=%+v total=%+v", task, report.Total)
	}
	if task.TestCoverage.KnownAttempts != 0 || task.TestCoverage.TotalAttempts != 1 || task.TestCoverage.Percent == nil || *task.TestCoverage.Percent != 0 {
		t.Fatalf("task test coverage=%+v", task.TestCoverage)
	}
	if report.Total.TestCoverage.KnownAttempts != 0 || report.Total.TestCoverage.TotalAttempts != 1 || report.Total.TestCoverage.Percent == nil || *report.Total.TestCoverage.Percent != 0 {
		t.Fatalf("total test coverage=%+v", report.Total.TestCoverage)
	}
	if strings.Contains(raw, `"test_seconds":`) || strings.Contains(raw, `"known_test_seconds":`) {
		t.Fatalf("unknown test_seconds should be omitted in JSON: %s", raw)
	}
}

func TestUsageReportShellWrappedTestAndOpaqueCalls(t *testing.T) {
	t.Run("shell-wrapped test command counts duration", func(t *testing.T) {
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
		started := time.Date(2026, 7, 9, 0, 0, 0, 0, time.UTC)
		attempt := model.Attempt{ID: "dev-zsh-test", Card: "dev", Index: 0, Outcome: model.OutcomePassed, StartedAt: started}
		createUsageReportAttempt(t, ctx, db, attempt, knownUsageReceipt(20, 2))
		logPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			t.Fatal(err)
		}
		stream := strings.Join([]string{
			`{"type":"thread.started","thread_id":"th_1"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
			`{"type":"item.completed","item":{"id":"t2","type":"command_execution","command":"go test -c ./internal/usage","duration_ms":2500}}`,
			`{"type":"item.completed","item":{"id":"t3","type":"command_execution","command":"pytest --collect-only","duration_ms":3750}}`,
			`{"type":"item.completed","item":{"id":"t4","type":"command_execution","command":"python -m pytest --co","duration_ms":4250}}`,
			`{"type":"turn.completed"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(logPath, []byte(stream), 0o600); err != nil {
			t.Fatal(err)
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
		if report.CompletedTasks != 1 || len(report.Tasks) != 1 || report.Total.AttemptCount != 1 {
			t.Fatalf("report=%+v", report)
		}
		requireUsageSeconds(t, "task test seconds", report.Tasks[0].TestSeconds, 1.25)
		requireUsageSeconds(t, "task known test seconds", report.Tasks[0].KnownTestSeconds, 1.25)
		requireUsageSeconds(t, "total test seconds", report.Total.TestSeconds, 1.25)
		requireUsageSeconds(t, "total known test seconds", report.Total.KnownTestSeconds, 1.25)
		if report.Total.TestCoverage.KnownAttempts != 1 || report.Total.TestCoverage.TotalAttempts != 1 || report.Total.TestCoverage.Percent == nil || *report.Total.TestCoverage.Percent != 100 {
			t.Fatalf("test coverage=%+v", report.Total.TestCoverage)
		}

		code, text, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1"})
		if code != 0 || stderr != "" || !strings.Contains(text, "test_seconds=1.25\tknown_test_seconds=1.25") {
			t.Fatalf("text report: %d %s\n%s", code, stderr, text)
		}
	})

	t.Run("opaque command that cannot exclude tests stays unknown", func(t *testing.T) {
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
		started := time.Date(2026, 7, 9, 1, 0, 0, 0, time.UTC)
		attempt := model.Attempt{ID: "dev-opaque", Card: "dev", Index: 0, Outcome: model.OutcomePassed, StartedAt: started}
		createUsageReportAttempt(t, ctx, db, attempt, knownUsageReceipt(20, 2))
		logPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			t.Fatal(err)
		}
		stream := strings.Join([]string{
			`{"type":"thread.started","thread_id":"th_2"}`,
			`{"type":"turn.started"}`,
			`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/zsh -lc './scripts/custom_check.sh'","aggregated_output":"ok","duration_ms":1250}}`,
			`{"type":"turn.completed"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(logPath, []byte(stream), 0o600); err != nil {
			t.Fatal(err)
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
		if report.Total.TestSeconds != nil || report.Total.KnownTestSeconds != nil {
			t.Fatalf("opaque attempt reported test seconds: %+v", report.Total)
		}
		if report.Total.TestCoverage.KnownAttempts != 0 || report.Total.TestCoverage.TotalAttempts != 1 || report.Total.TestCoverage.Percent == nil || *report.Total.TestCoverage.Percent != 0 {
			t.Fatalf("test coverage=%+v", report.Total.TestCoverage)
		}
		if strings.Contains(raw, `"test_seconds":`) || strings.Contains(raw, `"known_test_seconds":`) {
			t.Fatalf("unknown test_seconds should be omitted in JSON: %s", raw)
		}

		code, text, stderr := callCLI(t, []string{"--home", home, "usage", "report", "--objective", "o1"})
		if code != 0 || stderr != "" || !strings.Contains(text, "test_seconds=unknown\tknown_test_seconds=unknown") {
			t.Fatalf("text report: %d %s\n%s", code, stderr, text)
		}
	})

	t.Run("short-circuit skipped test and heredoc with test text do not produce positive known test duration", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			cmd     string
			wantNil bool
		}{
			{name: "short-circuit skipped test", cmd: "false && go test ./...", wantNil: true},
			{name: "heredoc text containing go test", cmd: "cat <<'EOF'\ngo test ./...\nEOF", wantNil: false},
			{name: "unquoted heredoc with cmdsub", cmd: "cat <<EOF\n$(go test ./...)\nEOF", wantNil: true},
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
				card := model.Card{ID: "dev", Objective: "o1", Kind: model.KindDev, Status: model.CardMerged}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				started := time.Date(2026, 7, 9, 2, 0, 0, 0, time.UTC)
				attempt := model.Attempt{ID: "dev-shell", Card: "dev", Index: 0, Outcome: model.OutcomePassed, StartedAt: started}
				createUsageReportAttempt(t, ctx, db, attempt, knownUsageReceipt(20, 2))
				logPath := filepath.Join(filepath.Dir(harvest.SummaryPath(home, attempt)), "output.log")
				if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
					t.Fatal(err)
				}
				itemJSON, err := json.Marshal(map[string]any{
					"type": "item.completed",
					"item": map[string]any{
						"id":                "s1",
						"type":              "command_execution",
						"command":           tc.cmd,
						"aggregated_output": "",
						"duration_ms":       1500,
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				stream := strings.Join([]string{
					`{"type":"thread.started","thread_id":"th_3"}`,
					`{"type":"turn.started"}`,
					string(itemJSON),
					`{"type":"turn.completed"}`,
				}, "\n") + "\n"
				if err := os.WriteFile(logPath, []byte(stream), 0o600); err != nil {
					t.Fatal(err)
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
				if report.Total.TestSeconds != nil && *report.Total.TestSeconds > 0 {
					t.Fatalf("fabricated positive test_seconds: %v", *report.Total.TestSeconds)
				}
				if report.Total.KnownTestSeconds != nil && *report.Total.KnownTestSeconds > 0 {
					t.Fatalf("fabricated positive known_test_seconds: %v", *report.Total.KnownTestSeconds)
				}
				if tc.wantNil {
					if report.Total.TestSeconds != nil || report.Total.KnownTestSeconds != nil {
						t.Fatalf("expected unknown test seconds, got %+v", report.Total)
					}
					if strings.Contains(raw, `"test_seconds":`) || strings.Contains(raw, `"known_test_seconds":`) {
						t.Fatalf("unknown test_seconds should be omitted in JSON: %s", raw)
					}
				} else {
					requireUsageSeconds(t, "heredoc zero test seconds", report.Total.TestSeconds, 0)
					requireUsageSeconds(t, "heredoc known zero test seconds", report.Total.KnownTestSeconds, 0)
				}
			})
		}
	})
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
