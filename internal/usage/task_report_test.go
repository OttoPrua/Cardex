package usage

import (
	"math"
	"strconv"
	"strings"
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

func TestTaskReportCumulativeSnapshotKeepsLegacyTotalUnknown(t *testing.T) {
	receipt := terminal(140, 15)
	receipt.Scope = ScopeCumulativeThreadLast
	receipt.Total = n(265)
	got := SummarizeTasks(Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{{
			ID: "cumulative", CardID: "dev", Receipt: receipt,
			Legacy: &LegacyUsage{Tokens: 265, Source: "fixture", Confidence: 1},
		}},
	})
	task := got.Total
	if task.TotalTokens != nil || task.KnownTotalTokens != nil {
		t.Fatalf("cumulative legacy total was counted: total=%v known=%v", task.TotalTokens, task.KnownTotalTokens)
	}
	requireCoverage(t, "cumulative tokens", task.TokenCoverage, 0, 1, 0)
	requireInt(t, "snapshot input", task.Tokens.Input, 140)
	requireInt(t, "snapshot non-cache", task.NonCacheTokens, 155)
}

func TestTaskReportNonCacheRequiresVerifiedTerminalReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Receipt)
	}{
		{name: "missing cache read", mutate: func(r *Receipt) { r.InputSemantics = SemanticsIncludesCacheRead }},
		{name: "reasoning exceeds output", mutate: func(r *Receipt) { r.Reasoning = n(2) }},
		{name: "non-terminal", mutate: func(r *Receipt) { r.Terminal = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := terminal(10, 1)
			tc.mutate(receipt)
			got := SummarizeTasks(Graph{
				Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
				Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: receipt}},
			})
			if got.Total.NonCacheTokens != nil || got.Total.KnownNonCacheTokens != nil {
				t.Fatalf("unverified non-cache total was reported: %+v", got.Total)
			}
			requireCoverage(t, "non-cache", got.Total.NonCacheCoverage, 0, 1, 0)
		})
	}
}

func TestTaskReportExcludesStrictAndSyntheticEvidence(t *testing.T) {
	ordinary := taskAttempt("ordinary", "dev", 0, "passed", 10, 1, 1000, 1100)
	strict := taskAttempt("strict", "dev", 1, "passed", 100, 10, 2000, 2200)
	strict.Evidence = EvidenceStrict
	synthetic := taskAttempt("synthetic", "dev", 2, "passed", 1000, 100, 4000, 4400)
	synthetic.Evidence = EvidenceSynthetic
	got := SummarizeTasks(Graph{
		Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{ordinary, strict, synthetic},
	})
	task := got.Total
	if task.AttemptCount != 1 {
		t.Fatalf("ordinary attempt count=%d", task.AttemptCount)
	}
	requireInt(t, "ordinary total", task.TotalTokens, 11)
	requireInt(t, "ordinary input", task.Tokens.Input, 10)
	requireSeconds(t, "ordinary acceptance", task.AcceptanceSeconds, 1.1)
	requireSeconds(t, "ordinary test", task.TestSeconds, 1)
	requireCoverage(t, "ordinary tokens", task.TokenCoverage, 1, 1, 100)
	requireCoverage(t, "ordinary tests", task.TestCoverage, 1, 1, 100)
}

func TestUsageAcceptanceTestEvidence(t *testing.T) {
	for _, command := range []string{
		"go build ./... && go test ./b",
		"./run_tests.sh",
		"tmp=$(mktemp -d); CARDEX_HOME=$tmp go test ./b",
	} {
		total, tests, unknown := AcceptanceDurations([]AcceptanceCommand{
			{"go test ./a", n(500)}, {command, n(1000)}, {"pytest", n(250)},
		})
		requireInt(t, command, total, 1750)
		if tests != nil || !unknown {
			t.Errorf("%q: tests=%v unknown=%t, want unknown", command, tests, unknown)
		}
	}
	_, tests, unknown := AcceptanceDurations([]AcceptanceCommand{
		{"go test -c", n(500)}, {"pytest --collect-only", n(500)}, {"go build ./...", n(500)},
	})
	if tests != nil || unknown {
		t.Errorf("non-tests: tests=%v unknown=%t, want no tests", tests, unknown)
	}
	for name, cmds := range map[string][]AcceptanceCommand{
		"mixed":    {{"go build ./... && go test ./...", n(1000)}},
		"opaque":   {{"./run_tests.sh", n(1000)}},
		"missing":  {{"go test ./...", n(500)}, {"pytest", nil}},
		"negative": {{"go test ./...", n(-1)}},
		"overflow": {{"go test ./...", n(math.MaxInt64)}, {"pytest", n(1)}},
	} {
		if _, tests, unknown := AcceptanceDurations(cmds); tests != nil || !unknown {
			t.Errorf("%s: tests=%v unknown=%t, want unknown", name, tests, unknown)
		}
	}
	total, tests, unknown := AcceptanceDurations([]AcceptanceCommand{{"go vet ./...", nil}, {"env CI=1 go test ./...", n(0)}})
	if total != nil || tests == nil || *tests != 0 || unknown {
		t.Fatalf("independent zero test: total=%v tests=%v unknown=%t", total, tests, unknown)
	}
}

func TestUsageAcceptanceFallbackRespectsExecutorEvidence(t *testing.T) {
	a := taskAttempt("a", "dev", 0, "passed", 10, 1, 0, 500)
	a.AcceptanceTestMS = n(500)
	report := func(a Attempt) TaskUsage {
		return SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{a},
		}).Total
	}
	requireSeconds(t, "measured executor zero", report(a).TestSeconds, 0)
	a.ToolStream = `{"type":"turn.completed"}`
	requireSeconds(t, "no executor tests", report(a).TestSeconds, 0.5)
	for name, stream := range map[string]string{
		"interrupted":    `{"type":"thread.started"}`,
		"truncated":      `{"type":"item.completed","item":`,
		"opaque":         `{"type":"item.completed","item":{"id":"x","type":"command_execution","command":"./run_tests.sh","duration_ms":10,"aggregated_output":"ok"}}`,
		"missing timing": `{"type":"item.completed","item":{"id":"x","type":"command_execution","command":"go test ./...","aggregated_output":"ok"}}`,
	} {
		a.ToolStream = stream
		got := report(a)
		requireSeconds(t, name, got.AcceptanceSeconds, 0.5)
		requireCoverage(t, name, got.TestCoverage, 0, 1, 0)
	}
	a.ToolStream = `{"type":"turn.completed"}`
	for name, cmds := range map[string][]AcceptanceCommand{
		"mixed acceptance":       {{"go test ./a", n(500)}, {"./run_tests.sh", n(1000)}},
		"untimed test":           {{"go test ./...", nil}},
		"untimed vet and script": {{"go vet ./...", nil}, {"./run_tests.sh", n(1000)}},
		"zero duration script":   {{"./run_tests.sh", n(0)}},
	} {
		t.Run(name, func(t *testing.T) {
			a.AcceptanceDurationMS, a.AcceptanceTestMS, a.AcceptanceTestUnknown = AcceptanceDurations(cmds)
			got := report(a)
			if got.TestSeconds != nil || got.KnownTestSeconds != nil {
				t.Fatal("empty executor stream masked uncertain acceptance test time")
			}
			requireCoverage(t, name, got.TestCoverage, 0, 1, 0)
		})
	}
	a.AcceptanceDurationMS, a.AcceptanceTestMS, a.AcceptanceTestUnknown = AcceptanceDurations([]AcceptanceCommand{
		{"go vet ./...", n(500)}, {"go build ./...", n(1000)},
	})
	got := report(a)
	requireSeconds(t, "non-test acceptance", got.AcceptanceSeconds, 1.5)
	requireSeconds(t, "no tests", got.TestSeconds, 0)
	requireSeconds(t, "known no tests", got.KnownTestSeconds, 0)
	requireCoverage(t, "no tests", got.TestCoverage, 1, 1, 100)
	a.ToolStream = ""
	got = report(a)
	if got.TestSeconds != nil || got.KnownTestSeconds != nil {
		t.Fatal("non-test acceptance cannot establish zero without executor evidence")
	}
	requireCoverage(t, "no executor", got.TestCoverage, 0, 1, 0)
}

func TestTaskReportStructuredStreamDistinguishesZeroAndUnknownTests(t *testing.T) {
	t.Run("no test calls", func(t *testing.T) {
		stream := `{"type":"item.completed","item":{"id":"status","type":"command_execution","command":"git status","aggregated_output":"clean","duration_ms":20}}`
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream}},
		})
		requireSeconds(t, "zero tests", got.Total.TestSeconds, 0)
		requireSeconds(t, "known zero tests", got.Total.KnownTestSeconds, 0)
		requireCoverage(t, "zero tests", got.Total.TestCoverage, 1, 1, 100)
	})
	t.Run("one duration missing", func(t *testing.T) {
		stream := `{"type":"item.completed","item":{"id":"one","type":"command_execution","command":"go test ./one","aggregated_output":"ok","duration_ms":20}}` + "\n" +
			`{"type":"item.completed","item":{"id":"two","type":"command_execution","command":"go test ./two","aggregated_output":"ok"}}`
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream}},
		})
		if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
			t.Fatalf("partial test durations were summed: %+v", got.Total)
		}
		requireCoverage(t, "partial tests", got.Total.TestCoverage, 0, 1, 0)
	})
	t.Run("interrupted thread.started only stays unknown", func(t *testing.T) {
		stream := `{"type":"thread.started","thread_id":"th_interrupted"}`
		for _, tc := range []struct {
			name    string
			receipt *Receipt
		}{
			{name: "without receipt", receipt: nil},
			{name: "non-terminal receipt", receipt: &Receipt{Version: UsageReceiptVersion, Coverage: CoveragePartial, Terminal: false, Input: n(10)}},
			{name: "terminal receipt", receipt: terminal(10, 1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeTasks(Graph{
					Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
					Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: tc.receipt, ToolStream: stream}},
				})
				if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
					t.Fatalf("interrupted thread.started reported test seconds: %+v", got.Total)
				}
				requireCoverage(t, "interrupted thread.started", got.Total.TestCoverage, 0, 1, 0)
			})
		}
	})
	t.Run("unclosed turn.started stays unknown", func(t *testing.T) {
		stream := `{"type":"thread.started","thread_id":"th"}` + "\n" +
			`{"type":"turn.started"}` + "\n" +
			`{"type":"item.completed","item":{"id":"status","type":"command_execution","command":"git status","aggregated_output":"clean","duration_ms":20}}`
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream}},
		})
		if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
			t.Fatalf("unclosed turn reported test seconds: %+v", got.Total)
		}
		requireCoverage(t, "unclosed turn", got.Total.TestCoverage, 0, 1, 0)
	})
	t.Run("completed zero-tool turn reports zero tests", func(t *testing.T) {
		stream := `{"type":"thread.started","thread_id":"th"}` + "\n" +
			`{"type":"turn.started"}` + "\n" +
			`{"type":"turn.completed"}`
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream}},
		})
		requireSeconds(t, "completed zero-tool tests", got.Total.TestSeconds, 0)
		requireSeconds(t, "known completed zero-tool tests", got.Total.KnownTestSeconds, 0)
		requireCoverage(t, "completed zero-tool tests", got.Total.TestCoverage, 1, 1, 100)
	})
	t.Run("truncated stream after completed test call stays unknown", func(t *testing.T) {
		nonTerminal := &Receipt{
			Version: UsageReceiptVersion, Coverage: CoveragePartial, Terminal: false, Input: n(10),
		}
		for _, tc := range []struct {
			name    string
			stream  string
			receipt *Receipt
		}{
			{
				name:    "codex item without end event or receipt",
				stream:  `{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":2000}}`,
				receipt: nil,
			},
			{
				name:    "codex item with non-terminal receipt and no end event",
				stream:  `{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":2000}}`,
				receipt: nonTerminal,
			},
			{
				name: "open thread with completed test call stays unknown even with terminal receipt",
				stream: `{"type":"thread.started","thread_id":"th"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":2000}}`,
				receipt: terminal(10, 1),
			},
			{
				name: "activity after turn.completed stays unknown even with terminal receipt",
				stream: `{"type":"thread.started","thread_id":"th"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./a","aggregated_output":"ok","duration_ms":1000}}` + "\n" +
					`{"type":"turn.completed"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t2","type":"command_execution","command":"go test ./b","aggregated_output":"ok","duration_ms":2000}}`,
				receipt: terminal(10, 1),
			},
			{
				name: "truncated turn.started after turn.completed stays unknown without receipt",
				stream: `{"type":"thread.started","thread_id":"th"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./a","aggregated_output":"ok","duration_ms":1000}}` + "\n" +
					`{"type":"turn.completed"}` + "\n" +
					`{"type":"turn.started"`,
				receipt: nil,
			},
			{
				name: "truncated turn.started after turn.completed stays unknown with terminal receipt",
				stream: `{"type":"thread.started","thread_id":"th"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./a","aggregated_output":"ok","duration_ms":1000}}` + "\n" +
					`{"type":"turn.completed"}` + "\n" +
					`{"type":"turn.started"`,
				receipt: terminal(10, 1),
			},
			{
				name: "truncated item before turn.completed stays unknown",
				stream: `{"type":"thread.started","thread_id":"th"}` + "\n" +
					`{"type":"turn.started"}` + "\n" +
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./a","aggregated_output":"ok","duration_ms":1000}}` + "\n" +
					`{"type":"item.completed","item":{"id":"t2","type":"command_execution","command":"go test ./b"` + "\n" +
					`{"type":"turn.completed"}`,
				receipt: terminal(10, 1),
			},
			{
				name: "cursor completed test call without result event or terminal receipt",
				stream: `{"type":"tool_call","subtype":"started","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"go test ./..."}}}}` + "\n" +
					`{"type":"tool_call","subtype":"completed","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"go test ./..."},"result":{"success":{"stdout":"ok\n","stderr":"","exitCode":0}}}},"duration_ms":1500}`,
				receipt: nonTerminal,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeTasks(Graph{
					Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
					Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: tc.receipt, ToolStream: tc.stream}},
				})
				if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
					t.Fatalf("truncated stream reported test seconds: %+v", got.Total)
				}
				requireCoverage(t, tc.name, got.Total.TestCoverage, 0, 1, 0)
			})
		}
	})
	t.Run("completed stream with test call reports duration without terminal receipt", func(t *testing.T) {
		stream := `{"type":"thread.started","thread_id":"th"}` + "\n" +
			`{"type":"turn.started"}` + "\n" +
			`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":2500}}` + "\n" +
			`{"type":"turn.completed"}`
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", ToolStream: stream}},
		})
		requireSeconds(t, "completed stream test seconds", got.Total.TestSeconds, 2.5)
		requireSeconds(t, "completed stream known test seconds", got.Total.KnownTestSeconds, 2.5)
		requireCoverage(t, "completed stream test coverage", got.Total.TestCoverage, 1, 1, 100)
	})
}

func TestTaskReportShellWrappedTestsAndOpaqueCalls(t *testing.T) {
	wrapStream := func(items ...string) string {
		lines := []string{
			`{"type":"thread.started","thread_id":"th"}`,
			`{"type":"turn.started"}`,
		}
		lines = append(lines, items...)
		lines = append(lines, `{"type":"turn.completed"}`)
		return strings.Join(lines, "\n")
	}

	t.Run("shell-wrapped tests count duration", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stream string
			want   float64
		}{
			{
				name: "zsh -lc go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
				),
				want: 1.25,
			},
			{
				name: "zsh -lc env prefix and escaped single quotes",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'CARDEX_HOME=/tmp/home go test -run '\\''TestFoo|TestBar'\\'' -mod=readonly ./internal/usage'","aggregated_output":"ok","duration_ms":2300}}`,
				),
				want: 2.3,
			},
			{
				name: "bash -euo pipefail -c pytest",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/bash -euo pipefail -c 'pytest -q'","aggregated_output":"ok","duration_ms":1750}}`,
				),
				want: 1.75,
			},
			{
				name: "pure test chain where every segment is a test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage && go test ./cmd/cardex'","aggregated_output":"ok","duration_ms":1800}}`,
				),
				want: 1.8,
			},
			{
				name: "env and timeout wrapped zsh -lc",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"env FOO=1 timeout 60 /bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":900}}`,
				),
				want: 0.9,
			},
			{
				name: "cmd /c wrapped go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"cmd.exe /d /s /c \"go test ./internal/usage\"","aggregated_output":"ok","duration_ms":1500}}`,
				),
				want: 1.5,
			},
			{
				name: "pwsh -Command wrapped go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"pwsh -NoProfile -Command 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1600}}`,
				),
				want: 1.6,
			},
			{
				name: "local_shell_call argv array wrapped go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"local_shell_call","command":["/bin/zsh","-lc","go test ./internal/usage"],"output":"ok","duration_ms":1250}}`,
				),
				want: 1.25,
			},
			{
				name: "cursor shellToolCall wrapped go test",
				stream: strings.Join([]string{
					`{"type":"tool_call","subtype":"started","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"/bin/zsh -lc 'go test ./internal/usage'"}}}}`,
					`{"type":"tool_call","subtype":"completed","call_id":"c1","tool_call":{"shellToolCall":{"args":{"command":"/bin/zsh -lc 'go test ./internal/usage'"},"result":{"success":{"stdout":"ok\n","stderr":"","exitCode":0}}}},"duration_ms":1250}`,
					`{"type":"result","num_turns":1}`,
				}, "\n"),
				want: 1.25,
			},
			{
				name: "claude tool_use Bash wrapped go test",
				stream: strings.Join([]string{
					`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"u1","name":"Bash","input":{"command":"/bin/zsh -lc 'go test ./internal/usage'"}}]}}`,
					`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"u1","content":"ok","duration_ms":1250}]}}`,
					`{"type":"result","num_turns":1}`,
				}, "\n"),
				want: 1.25,
			},
			{
				name: "shell-wrapped test alongside known non-test shell command",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"s1","type":"command_execution","command":"/bin/zsh -lc 'git -C /repo status'","aggregated_output":"clean","duration_ms":20}}`,
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
				),
				want: 1.25,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeTasks(Graph{
					Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
					Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tc.stream}},
				})
				requireSeconds(t, "test seconds", got.Total.TestSeconds, tc.want)
				requireSeconds(t, "known test seconds", got.Total.KnownTestSeconds, tc.want)
				requireCoverage(t, "test coverage", got.Total.TestCoverage, 1, 1, 100)
			})
		}
	})

	t.Run("shell-wrapped known non-test reports zero", func(t *testing.T) {
		stream := wrapStream(
			`{"type":"item.completed","item":{"id":"s1","type":"command_execution","command":"/bin/zsh -lc 'git -C /repo status'","aggregated_output":"clean","duration_ms":25}}`,
		)
		got := SummarizeTasks(Graph{
			Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: stream}},
		})
		requireSeconds(t, "zero test seconds", got.Total.TestSeconds, 0)
		requireSeconds(t, "known zero test seconds", got.Total.KnownTestSeconds, 0)
		requireCoverage(t, "zero test coverage", got.Total.TestCoverage, 1, 1, 100)
	})

	t.Run("heredoc containing test command text never produces positive test duration", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			stream  string
			wantNil bool
		}{
			{
				name: "cat single-quoted heredoc with go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"cat <<'EOF'\ngo test ./...\nEOF","aggregated_output":"go test ./...\n","duration_ms":1500}}`,
				),
			},
			{
				name: "zsh wrapped cat unquoted heredoc with go test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"/bin/zsh -lc 'cat <<EOF\ngo test ./...\nEOF'","aggregated_output":"go test ./...\n","duration_ms":1500}}`,
				),
			},
			{
				name: "tab-stripped heredoc redirected to file",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"cat <<-'EOF' > notes.txt\n\tgo test ./...\n\tEOF","aggregated_output":"","duration_ms":1500}}`,
				),
			},
			{
				name: "unquoted heredoc with command substitution stays unknown",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"cat <<EOF\n$(go test ./...)\nEOF","aggregated_output":"ok\n","duration_ms":1500}}`,
				),
				wantNil: true,
			},
			{
				name: "bash stdin heredoc stays unknown",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"bash <<'EOF'\ngo test ./...\nEOF","aggregated_output":"ok\n","duration_ms":1500}}`,
				),
				wantNil: true,
			},
			{
				name: "unclosed heredoc stays unknown",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"h1","type":"command_execution","command":"cat <<'EOF'\ngo test ./...","aggregated_output":"","duration_ms":1500}}`,
				),
				wantNil: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeTasks(Graph{
					Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
					Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tc.stream}},
				})
				if got.Total.TestSeconds != nil && *got.Total.TestSeconds > 0 {
					t.Fatalf("heredoc produced positive test seconds: %v", *got.Total.TestSeconds)
				}
				if got.Total.KnownTestSeconds != nil && *got.Total.KnownTestSeconds > 0 {
					t.Fatalf("heredoc produced positive known test seconds: %v", *got.Total.KnownTestSeconds)
				}
				if tc.wantNil {
					if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
						t.Fatalf("expected unknown test seconds, got %+v", got.Total)
					}
					requireCoverage(t, tc.name, got.Total.TestCoverage, 0, 1, 0)
				} else {
					requireSeconds(t, "heredoc zero test seconds", got.Total.TestSeconds, 0)
					requireSeconds(t, "heredoc known zero test seconds", got.Total.KnownTestSeconds, 0)
					requireCoverage(t, tc.name, got.Total.TestCoverage, 1, 1, 100)
				}
			})
		}
	})

	t.Run("calls that cannot exclude tests or confirm test duration stay unknown", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stream string
		}{
			{
				name: "short-circuit skipped test after false &&",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc1","type":"command_execution","command":"false && go test ./...","aggregated_output":"","duration_ms":1250}}`,
				),
			},
			{
				name: "shell-wrapped short-circuit skipped test after false &&",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc2","type":"command_execution","command":"/bin/zsh -lc 'false && go test ./internal/usage'","aggregated_output":"","duration_ms":1250}}`,
				),
			},
			{
				name: "short-circuit skipped test after true ||",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc3","type":"command_execution","command":"true || go test ./...","aggregated_output":"","duration_ms":1250}}`,
				),
			},
			{
				name: "conditional guard before test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc4","type":"command_execution","command":"test -f /nonexistent && go test ./...","aggregated_output":"","duration_ms":1250}}`,
				),
			},
			{
				name: "if-false branch containing test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc5","type":"command_execution","command":"if false; then go test ./...; fi","aggregated_output":"","duration_ms":1250}}`,
				),
			},
			{
				name: "cd && pytest cannot confirm execution or isolate duration",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc6","type":"command_execution","command":"/bin/bash -euo pipefail -c 'cd /repo && pytest -q'","aggregated_output":"ok","duration_ms":1750}}`,
				),
			},
			{
				name: "multi-segment setup with trap and go test mixes non-test work",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc7","type":"command_execution","command":"/bin/zsh -lc 'TEST_ROOT=$(mktemp -d \"${TMPDIR:-/tmp}/cardex-acc.XXXXXXXX\"); trap '\\''rm -rf \"$TEST_ROOT\"'\\'' EXIT; mkdir -p \"$TEST_ROOT/home\"; CARDEX_HOME=\"$TEST_ROOT/home\" go test -mod=readonly ./internal/usage'","aggregated_output":"ok","duration_ms":2300}}`,
				),
			},
			{
				name: "sleep && go test mixes non-test duration",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc8","type":"command_execution","command":"sleep 1 && go test ./...","aggregated_output":"ok","duration_ms":1500}}`,
				),
			},
			{
				name: "go build && go test mixes build and test duration",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc9","type":"command_execution","command":"go build ./... && go test ./...","aggregated_output":"ok","duration_ms":1500}}`,
				),
			},
			{
				name: "piped test command mixes downstream duration",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc10","type":"command_execution","command":"go test ./... | tee out.log","aggregated_output":"ok","duration_ms":1500}}`,
				),
			},
			{
				name: "backgrounded test command duration is unattributed",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc11","type":"command_execution","command":"go test ./... &","aggregated_output":"","duration_ms":15}}`,
				),
			},
			{
				name: "bash -nc syntax check does not execute test",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"sc12","type":"command_execution","command":"bash -nc 'go test ./...'","aggregated_output":"","duration_ms":50}}`,
				),
			},
			{
				name: "shell-wrapped custom script",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/zsh -lc './scripts/test.sh'","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "shell-wrapped dynamic variable command",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/zsh -lc \"$CMD\"","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "shell executing script file",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/bash scripts/verify.sh","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "local relative test binary",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"./test","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "make custom target",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"make check","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "npm custom script",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"npm run check","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "empty shell command",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "unknown mcp tool",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"mcp_tool_call","tool":"custom_verifier","result":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "command substitution in non-test command",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"echo $(./run_checks.sh)","aggregated_output":"ok","duration_ms":1250}}`,
				),
			},
			{
				name: "known test plus opaque script in same attempt",
				stream: wrapStream(
					`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
					`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/zsh -lc './scripts/extra.sh'","aggregated_output":"ok","duration_ms":800}}`,
				),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := SummarizeTasks(Graph{
					Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
					Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: terminal(10, 1), ToolStream: tc.stream}},
				})
				if got.Total.TestSeconds != nil || got.Total.KnownTestSeconds != nil {
					t.Fatalf("opaque call reported test seconds: %+v", got.Total)
				}
				requireCoverage(t, tc.name, got.Total.TestCoverage, 0, 1, 0)
			})
		}
	})

	t.Run("partial coverage across known shell-wrapped test and opaque attempt", func(t *testing.T) {
		knownStream := wrapStream(
			`{"type":"item.completed","item":{"id":"t1","type":"command_execution","command":"/bin/zsh -lc 'go test ./internal/usage'","aggregated_output":"ok","duration_ms":1250}}`,
		)
		opaqueStream := wrapStream(
			`{"type":"item.completed","item":{"id":"o1","type":"command_execution","command":"/bin/zsh -lc './scripts/verify.sh'","aggregated_output":"ok","duration_ms":900}}`,
		)
		got := SummarizeTasks(Graph{
			Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{
				{ID: "a0", CardID: "dev", Index: 0, Receipt: terminal(10, 1), ToolStream: knownStream},
				{ID: "a1", CardID: "dev", Index: 1, Receipt: terminal(20, 2), ToolStream: opaqueStream},
			},
		})
		if got.Total.TestSeconds != nil {
			t.Fatalf("expected unknown full test_seconds, got %v", *got.Total.TestSeconds)
		}
		requireSeconds(t, "known test seconds", got.Total.KnownTestSeconds, 1.25)
		requireCoverage(t, "partial test coverage", got.Total.TestCoverage, 1, 2, 50)
	})
}

func TestTaskReportPerAttemptReviewPinAndLegacyCompatibility(t *testing.T) {
	cards := []Card{
		{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
		{ID: "review", ObjectiveID: "obj", Kind: kindReview, Deps: []string{"dev"}},
	}
	got := SummarizeTasks(Graph{
		Cards:       cards,
		ReviewBinds: []ReviewBind{{ReviewCardID: "review", SubjectCardID: "dev"}},
		Attempts: []Attempt{
			taskAttempt("dev-a0", "dev", 0, "passed", 10, 1, 1000, 1100),
			// Historical unpinned attempt uses card-level ReviewBinds.
			taskAttempt("rev-legacy", "review", 0, "passed", 20, 2, 2000, 2200),
			// Standalone pinned attempt is excluded from dev.
			{
				ID: "rev-standalone", CardID: "review", Index: 1, Outcome: "passed",
				Receipt: terminal(500, 50), AcceptanceDurationMS: n(5000),
				ToolStream: `{"type":"item.completed","item":{"id":"rs","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":9000}}`,
				ReviewPin:  &ReviewPin{SubjectCardID: "review", Standalone: true},
			},
			// Bound pinned retry is included on dev.
			{
				ID: "rev-bound", CardID: "review", Index: 2, Outcome: "passed",
				Receipt: terminal(30, 3), AcceptanceDurationMS: n(3300),
				ToolStream: `{"type":"item.completed","item":{"id":"rb","type":"command_execution","command":"go test ./...","aggregated_output":"ok","duration_ms":3000}}`,
				ReviewPin:  &ReviewPin{SubjectCardID: "dev"},
			},
		},
	})
	if got.CompletedTasks != 1 || got.Total.AttemptCount != 3 {
		t.Fatalf("got=%+v", got)
	}
	requireInt(t, "total tokens", got.Total.TotalTokens, 66)
	requireInt(t, "non-cache", got.Total.NonCacheTokens, 66)
	requireSeconds(t, "acceptance", got.Total.AcceptanceSeconds, 6.6)
	requireSeconds(t, "test", got.Total.TestSeconds, 6)
}

func TestTaskReportBlankAttemptIDsKeepAcceptanceSeparate(t *testing.T) {
	got := SummarizeTasks(Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{
			{ID: "", CardID: "dev", Receipt: terminal(10, 1), AcceptanceDurationMS: n(100)},
			{ID: "", CardID: "dev", Index: 1, Receipt: terminal(20, 2), AcceptanceDurationMS: n(200)},
		},
	})
	requireSeconds(t, "blank-ID acceptance", got.Total.AcceptanceSeconds, 0.3)
	requireCoverage(t, "blank-ID acceptance", got.Total.AcceptanceCoverage, 2, 2, 100)
}

func TestTaskReportMultiReadingPartialUnverifiedAndLegacyFallback(t *testing.T) {
	t.Run("partial cache write keeps non-cache unknown", func(t *testing.T) {
		first := *terminal(10, 1)
		first.CacheWrite = n(5)
		second := *terminal(20, 2)
		got := SummarizeTasks(Graph{
			Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{
				ID: "a", CardID: "dev",
				Readings: []Reading{
					{ID: "r1", Receipt: first},
					{ID: "r2", Receipt: second},
				},
			}},
		})
		task := got.Total
		if task.NonCacheTokens != nil || task.KnownNonCacheTokens != nil {
			t.Fatalf("partial cache_write reported non-cache: %+v", task)
		}
		requireCoverage(t, "partial cache_write non-cache", task.NonCacheCoverage, 0, 1, 0)
		requireInt(t, "total tokens", task.TotalTokens, 33)
		requireInt(t, "input", task.Tokens.Input, 30)
		requireInt(t, "output", task.Tokens.Output, 3)
	})

	t.Run("partial reasoning keeps non-cache unknown", func(t *testing.T) {
		first := *terminal(10, 1)
		first.Reasoning = n(0)
		second := *terminal(20, 2)
		got := SummarizeTasks(Graph{
			Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{
				ID: "a", CardID: "dev",
				Readings: []Reading{
					{ID: "r1", Receipt: first},
					{ID: "r2", Receipt: second},
				},
			}},
		})
		task := got.Total
		if task.NonCacheTokens != nil || task.KnownNonCacheTokens != nil {
			t.Fatalf("partial reasoning reported non-cache: %+v", task)
		}
		requireCoverage(t, "partial reasoning non-cache", task.NonCacheCoverage, 0, 1, 0)
	})

	t.Run("missing reading total does not fall back to legacy", func(t *testing.T) {
		first := *terminal(10, 1)
		second := *terminal(20, 2)
		second.Total = nil
		got := SummarizeTasks(Graph{
			Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{
				ID: "a", CardID: "dev",
				Readings: []Reading{
					{ID: "r1", Receipt: first},
					{ID: "r2", Receipt: second},
				},
				Legacy: &LegacyUsage{Tokens: 999, Source: "fixture", Confidence: 1},
			}},
		})
		task := got.Total
		if task.TotalTokens != nil || task.KnownTotalTokens != nil {
			t.Fatalf("missing reading total fell back to legacy: total=%v known=%v", task.TotalTokens, task.KnownTotalTokens)
		}
		requireCoverage(t, "missing reading total", task.TokenCoverage, 0, 1, 0)
		requireInt(t, "verified non-cache", task.NonCacheTokens, 33)
	})

	t.Run("increment overflow does not fall back to legacy", func(t *testing.T) {
		first := Receipt{
			Version: UsageReceiptVersion, Scope: ScopeSingleTurn,
			InputSemantics: SemanticsDisjointFromCache, Coverage: CoverageComplete, Terminal: true,
			Total: n(math.MaxInt64), Input: n(math.MaxInt64), Output: n(1),
		}
		second := *terminal(1, 2)
		got := SummarizeTasks(Graph{
			Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
			Attempts: []Attempt{{
				ID: "a", CardID: "dev",
				Readings: []Reading{
					{ID: "r1", Receipt: first},
					{ID: "r2", Receipt: second},
				},
				Legacy: &LegacyUsage{Tokens: 500, Source: "fixture", Confidence: 1},
			}},
		})
		task := got.Total
		if task.TotalTokens != nil || task.KnownTotalTokens != nil || task.NonCacheTokens != nil || task.KnownNonCacheTokens != nil {
			t.Fatalf("overflowed readings fell back to legacy or non-cache: %+v", task)
		}
		if !task.Tokens.Overflow {
			t.Fatalf("expected tokens overflow: %+v", task.Tokens)
		}
		requireCoverage(t, "overflowed tokens", task.TokenCoverage, 0, 1, 0)
		requireCoverage(t, "overflowed non-cache", task.NonCacheCoverage, 0, 1, 0)
	})
}

func TestTaskReportSingleComponentOverflowPreservesOtherComponents(t *testing.T) {
	huge := func(input, output, cacheRead int64) *Receipt {
		return &Receipt{
			Version: UsageReceiptVersion, Scope: ScopeSingleTurn,
			InputSemantics: SemanticsIncludesCacheRead, Coverage: CoverageComplete, Terminal: true,
			Total: n(input), Input: n(input), CacheRead: n(cacheRead), Output: n(output),
		}
	}
	got := SummarizeTasks(Graph{
		Cards: []Card{
			{ID: "t1", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
			{ID: "t2", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
			{ID: "t3", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
		},
		Attempts: []Attempt{
			{ID: "a1", CardID: "t1", Receipt: huge(math.MaxInt64, 1, 100)},
			{ID: "a2", CardID: "t2", Receipt: huge(10, 2, 5)},
			{ID: "a3", CardID: "t3", Receipt: huge(20, 3, 7)},
		},
	})
	if got.CompletedTasks != 3 || !got.Total.Tokens.Overflow {
		t.Fatalf("expected 3 tasks with overflow: %+v", got.Total)
	}
	if got.Total.Tokens.Input != nil || got.Total.Tokens.KnownInput != nil {
		t.Fatalf("overflowed input should stay nil: %+v", got.Total.Tokens)
	}
	requireInt(t, "preserved uncached_input", got.Total.Tokens.UncachedInput, math.MaxInt64-82)
	requireInt(t, "preserved known uncached_input", got.Total.Tokens.KnownUncachedInput, math.MaxInt64-82)
	requireInt(t, "preserved cache_read", got.Total.Tokens.CacheRead, 112)
	requireInt(t, "preserved known cache_read", got.Total.Tokens.KnownCacheRead, 112)
	requireInt(t, "preserved output", got.Total.Tokens.Output, 6)
	requireInt(t, "preserved known output", got.Total.Tokens.KnownOutput, 6)

	// Task-internal overflow must also preserve non-overflowed components when
	// aggregated with a subsequent task, without resurrecting KnownInput.
	internal := SummarizeTasks(Graph{
		Cards: []Card{
			{ID: "t1", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
			{ID: "t2", ObjectiveID: "obj", Kind: "dev", Status: statusMerged},
		},
		Attempts: []Attempt{
			{ID: "a1", CardID: "t1", Receipt: huge(math.MaxInt64, 4, 10)},
			{ID: "a2", CardID: "t1", Index: 1, Receipt: huge(1, 5, 1)},
			{ID: "a3", CardID: "t2", Receipt: huge(10, 6, 2)},
		},
	})
	if !internal.Total.Tokens.Overflow {
		t.Fatalf("expected internal overflow: %+v", internal.Total.Tokens)
	}
	if internal.Total.Tokens.Input != nil || internal.Total.Tokens.KnownInput != nil {
		t.Fatalf("internal overflowed input resurrected: %+v", internal.Total.Tokens)
	}
	requireInt(t, "internal preserved output", internal.Total.Tokens.Output, 15)
	requireInt(t, "internal preserved cache_read", internal.Total.Tokens.CacheRead, 13)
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
