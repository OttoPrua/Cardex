package usage

import (
	"strconv"
	"testing"
)

func TestTaskReportIncludesWholeCompletedChain(t *testing.T) {
	cards := []Card{
		{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
		{ID: "repair", ObjectiveID: "obj", Kind: kindRepair, Deps: []string{"dev"}},
		{ID: "review", ObjectiveID: "obj", Kind: kindReview, Deps: []string{"repair"}},
	}
	attempts := []Attempt{
		taskAttempt("failed", "dev", 0, "tests_failed", 10, 1, 1000, 1100),
		taskAttempt("repair", "repair", 0, "passed", 20, 2, 2000, 2200),
		taskAttempt("review", "review", 0, "passed", 30, 3, 3000, 3300),
		taskAttempt("merged", "dev", 1, "passed", 40, 4, 4000, 4400),
	}
	got := SummarizeTasks(Graph{
		Cards:       cards,
		ReviewBinds: []ReviewBind{{ReviewCardID: "review", SubjectCardID: "repair"}},
		Attempts:    attempts,
	})
	if got.CompletedTasks != 1 || len(got.Tasks) != 1 {
		t.Fatalf("completed=%d tasks=%d", got.CompletedTasks, len(got.Tasks))
	}
	task := got.Tasks[0]
	if task.AttemptCount != 4 || got.Total.AttemptCount != 4 {
		t.Fatalf("attempts=%d total=%d", task.AttemptCount, got.Total.AttemptCount)
	}
	requireInt(t, "total tokens", task.TotalTokens, 110)
	requireInt(t, "input", task.Tokens.Input, 100)
	requireInt(t, "known input", task.Tokens.KnownInput, 100)
	requireInt(t, "output", task.Tokens.Output, 10)
	requireInt(t, "non-cache", task.NonCacheTokens, 110)
	requireCoverage(t, "tokens", task.TokenCoverage, 4, 4, 100)
	requireCoverage(t, "non-cache", task.NonCacheCoverage, 4, 4, 100)
	requireSeconds(t, "acceptance", task.AcceptanceSeconds, 11)
	requireSeconds(t, "known acceptance", got.Total.KnownAcceptanceSeconds, 11)
	requireSeconds(t, "test", task.TestSeconds, 10)
	requireSeconds(t, "aggregate test", got.Total.TestSeconds, 10)
	requireInt(t, "aggregate non-cache", got.Total.NonCacheTokens, 110)
}

func TestTaskReportKeepsPartialUsageUnknown(t *testing.T) {
	known := terminal(10, 1)
	partial := &Receipt{
		Version: UsageReceiptVersion, Coverage: CoveragePartial, Terminal: true,
		InputSemantics: SemanticsDisjointFromCache, Total: n(20), Input: n(20),
	}
	got := SummarizeTasks(Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{
			{ID: "known", CardID: "dev", Receipt: known},
			{ID: "partial", CardID: "dev", Index: 1, Receipt: partial},
		},
	})
	task := got.Tasks[0]
	requireInt(t, "total tokens", task.TotalTokens, 31)
	requireInt(t, "complete input", task.Tokens.Input, 30)
	requireInt(t, "known input", task.Tokens.KnownInput, 30)
	if task.Tokens.Output != nil || task.NonCacheTokens != nil {
		t.Fatalf("unknown totals were zero-filled: %+v non-cache=%v", task.Tokens, task.NonCacheTokens)
	}
	requireInt(t, "known output", task.Tokens.KnownOutput, 1)
	requireInt(t, "complete uncached", task.Tokens.UncachedInput, 30)
	requireInt(t, "known uncached", task.Tokens.KnownUncachedInput, 30)
	requireInt(t, "known non-cache", task.KnownNonCacheTokens, 11)
	requireCoverage(t, "tokens", task.TokenCoverage, 2, 2, 100)
	requireCoverage(t, "non-cache", task.NonCacheCoverage, 1, 2, 50)
	if task.TestSeconds != nil || task.KnownTestSeconds != nil || task.AcceptanceSeconds != nil || task.KnownAcceptanceSeconds != nil {
		t.Fatalf("unrecorded durations became known: %+v", task)
	}
	requireCoverage(t, "test", task.TestCoverage, 0, 2, 0)
}

func TestTaskReportAggregatesWithoutFillingUnknowns(t *testing.T) {
	acceptance := int64(500)
	got := SummarizeTasks(Graph{
		Cards: []Card{
			{ID: "one", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
			{ID: "two", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
		},
		Attempts: []Attempt{
			{ID: "a", CardID: "one", Receipt: terminal(10, 1), AcceptanceDurationMS: &acceptance},
			{ID: "b", CardID: "two", Receipt: terminal(20, 2)},
			{ID: "c", CardID: "two", Index: 1, Receipt: &Receipt{Coverage: CoverageUnknown}},
		},
	})
	if got.CompletedTasks != 2 || got.Total.AttemptCount != 3 {
		t.Fatalf("aggregate=%+v", got.Total)
	}
	if got.Total.Tokens.Input != nil || got.Total.Tokens.Output != nil || got.Total.TotalTokens != nil || got.Total.NonCacheTokens != nil {
		t.Fatalf("aggregate unknown was filled: %+v", got.Total)
	}
	requireInt(t, "aggregate known total", got.Total.KnownTotalTokens, 33)
	requireInt(t, "aggregate known input", got.Total.Tokens.KnownInput, 30)
	requireInt(t, "aggregate known output", got.Total.Tokens.KnownOutput, 3)
	requireInt(t, "aggregate known non-cache", got.Total.KnownNonCacheTokens, 33)
	requireCoverage(t, "aggregate tokens", got.Total.TokenCoverage, 2, 3, 200.0/3)
	requireCoverage(t, "aggregate non-cache", got.Total.NonCacheCoverage, 2, 3, 200.0/3)
	requireSeconds(t, "aggregate known acceptance", got.Total.KnownAcceptanceSeconds, 0.5)
	if got.Total.AcceptanceSeconds != nil {
		t.Fatalf("aggregate acceptance=%v", *got.Total.AcceptanceSeconds)
	}
}

func TestTaskReportCountsLegacyTotalOnce(t *testing.T) {
	got := SummarizeTasks(Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{{
			ID: "legacy", CardID: "dev",
			Legacy: &LegacyUsage{Tokens: 80, Source: "event", Confidence: 1},
		}},
	})
	task := got.Total
	requireInt(t, "legacy total", task.TotalTokens, 80)
	requireInt(t, "known legacy total", task.KnownTotalTokens, 80)
	requireCoverage(t, "legacy coverage", task.TokenCoverage, 1, 1, 100)
	if task.Tokens.Input != nil || task.NonCacheTokens != nil {
		t.Fatalf("legacy total became a component breakdown: %+v", task)
	}
}

func taskAttempt(id, card string, index int, outcome string, input, output int64, testMS, acceptanceMS int64) Attempt {
	receipt := terminal(input, output)
	stream := `{"type":"item.completed","item":{"id":"` + id + `","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":` + strconv.FormatInt(testMS, 10) + `}}`
	return Attempt{ID: id, CardID: card, Index: index, Outcome: outcome, Receipt: receipt, ToolStream: stream, AcceptanceDurationMS: &acceptanceMS}
}

func requireCoverage(t *testing.T, name string, got Coverage, known, total int, percent float64) {
	t.Helper()
	if got.KnownAttempts != known || got.TotalAttempts != total || got.Percent == nil || *got.Percent != percent {
		t.Fatalf("%s coverage=%+v", name, got)
	}
}

func requireSeconds(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s seconds=%v, want %v", name, got, want)
	}
}
