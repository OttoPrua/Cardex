package usage

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestEmptyGraphIsEmpty(t *testing.T) {
	got := Summarize(Graph{})
	if len(got.Roots) != 0 || len(got.Shared) != 0 || got.CompletedTasks != 0 || got.Unknown.AttemptCount != 0 || got.Unknown.CardCount != 0 {
		t.Fatalf("empty graph changed the report: %+v", got)
	}
	again := Summarize(Graph{SharedKinds: nil})
	if len(again.Roots) != len(got.Roots) || again.CompletedTasks != got.CompletedTasks {
		t.Fatal("nil shared kinds changed the empty report")
	}
}

func TestRootChainFixtureCountsOneCompletedTask(t *testing.T) {
	var graph Graph
	if err := json.Unmarshal(readFixture(t, "root_chain.json"), &graph); err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(graph)
	if err != nil {
		t.Fatal(err)
	}
	got := Summarize(graph)
	after, err := json.Marshal(graph)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("Summarize mutated the graph")
	}

	if got.CompletedTasks != 2 {
		t.Fatalf("completed tasks = %d, want 2 (design and the repair chain are not extra tasks)", got.CompletedTasks)
	}
	if len(got.Roots) != 2 {
		t.Fatalf("roots = %d, want dev-1 and dev-2", len(got.Roots))
	}
	chain := got.Roots[0]
	if chain.RootCardID != "dev-1" || !chain.Merged || !chain.Complete {
		t.Fatalf("dev-1 chain = %+v", chain)
	}
	if chain.CardCount != 4 || chain.RepairCount != 2 || chain.ReviewCount != 1 || chain.RebaseCount != 0 {
		t.Fatalf("lineage counts = cards %d repair %d review %d rebase %d", chain.CardCount, chain.RepairCount, chain.ReviewCount, chain.RebaseCount)
	}
	if chain.AttemptCount != 5 || chain.RetryCount != 1 || chain.TerminalAttempts != 5 || chain.UnknownAttempts != 0 {
		t.Fatalf("attempts = %+v", chain)
	}
	requireInt(t, "chain input", chain.Input, 43)
	requireInt(t, "chain uncached", chain.UncachedInput, 43)
	requireInt(t, "chain output", chain.Output, 8)
	if chain.Reasoning != nil || chain.CacheRead != nil || chain.CacheWrite != nil {
		t.Fatalf("absent components must stay nil: %+v", chain.Tokens)
	}
	if chain.Reconciliation.Comparable != 1 || chain.Reconciliation.Matched != 1 || chain.Reconciliation.Diverged != 0 {
		t.Fatalf("reconciliation = %+v", chain.Reconciliation)
	}
	stageInput := map[string]int64{}
	for _, stage := range chain.ByStage {
		if stage.Tokens.Input == nil {
			t.Fatalf("stage %s missing input", stage.Kind)
		}
		stageInput[stage.Kind] = *stage.Tokens.Input
	}
	if stageInput["dev"] != 22 || stageInput["repair"] != 12 || stageInput["review"] != 9 {
		t.Fatalf("stages = %+v", stageInput)
	}

	other := got.Roots[1]
	if other.RootCardID != "dev-2" || !other.Merged || other.RepairCount != 0 || other.ReviewCount != 0 {
		t.Fatalf("dev-2 = %+v", other)
	}
	requireInt(t, "dev-2 input", other.Input, 4)
	if other.Attempts[0].Quality != QualityTerminal {
		t.Fatalf("no_output attempt dropped: %+v", other.Attempts[0])
	}

	if len(got.Shared) != 1 || got.Shared[0].ObjectiveID != "obj" || len(got.Shared[0].Kinds) != 1 || got.Shared[0].Kinds[0] != kindDesign {
		t.Fatalf("shared = %+v", got.Shared)
	}
	requireInt(t, "shared input", got.Shared[0].Input, 1000)
	if sum, ok := ordinaryKnownInput(got); !ok || sum != 1047 {
		t.Fatalf("known input sum = %d ok %v, want 1047", sum, ok)
	}
}

func TestCumulativeReceiptIsNotAddedToLegacyTotal(t *testing.T) {
	var receipt Receipt
	if err := json.Unmarshal(readFixture(t, "cumulative_receipt.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.ToolCalls == nil || *receipt.ToolCalls != 7 || receipt.Input == nil || *receipt.Input != 140 {
		t.Fatalf("receipt did not keep #98 fields: %+v", receipt)
	}
	graph := Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{{
			ID: "a1", CardID: "dev",
			Legacy:  &LegacyUsage{Tokens: 265, Source: "codex", Confidence: 1},
			Receipt: &receipt,
			Readings: []Reading{
				{ID: "turn-1", Receipt: Receipt{
					Scope: ScopeSingleTurn, InputSemantics: SemanticsIncludesCacheRead, Coverage: CoverageComplete,
					Input: n(100), CacheRead: n(80), Output: n(10), Terminal: false,
				}},
				{ID: "turn-2", Cumulative: true, Receipt: receipt},
			},
		}},
	}
	// Readings take precedence over Receipt. The earlier turn is an increment
	// and must not be added to the cumulative snapshot.
	got := Summarize(graph)
	root := got.Roots[0]
	requireInt(t, "input", root.Input, 140)
	requireInt(t, "cache read", root.CacheRead, 100)
	requireInt(t, "output", root.Output, 15)
	requireInt(t, "uncached", root.UncachedInput, 40)
	if root.AttemptCount != 1 || root.Reconciliation.CumulativeExcluded != 1 || root.Reconciliation.Matched != 1 {
		t.Fatalf("cumulative accounting = attempts %d reconciliation %+v", root.AttemptCount, root.Reconciliation)
	}
	if *root.Input == 265 || *root.UncachedInput == 265 || *root.Input+*root.Output == 265 {
		t.Fatal("legacy total was used as the chain cost")
	}
	if root.Attempts[0].Input != nil && *root.Attempts[0].Input == 240 {
		t.Fatal("increment was added to the cumulative snapshot")
	}
}

func TestCumulativeSnapshotsAndDuplicateAttempts(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	snap := func(in, cache, out int64) Receipt {
		return Receipt{
			Scope: ScopeCumulativeThreadLast, InputSemantics: SemanticsIncludesCacheRead, Coverage: CoverageComplete,
			Input: n(in), CacheRead: n(cache), Output: n(out), Terminal: true,
		}
	}
	t.Run("last monotonic snapshot", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev",
			Readings: []Reading{{Receipt: snap(100, 80, 10)}, {Receipt: snap(140, 100, 15)}},
		}}})
		requireInt(t, "input", got.Roots[0].Input, 140)
		requireInt(t, "uncached", got.Roots[0].UncachedInput, 40)
	})
	t.Run("equal snapshot twice", func(t *testing.T) {
		one := snap(140, 100, 15)
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev",
			Readings: []Reading{{ID: "same", Receipt: one}, {ID: "same", Receipt: one}},
		}}})
		requireInt(t, "input", got.Roots[0].Input, 140)
	})
	t.Run("regressed snapshot conflicts", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev",
			Readings: []Reading{{Receipt: snap(140, 100, 15)}, {Receipt: snap(100, 80, 10)}},
		}}})
		root := got.Roots[0]
		if root.Input != nil || root.ConflictAttempts != 1 || root.Complete {
			t.Fatalf("regressed snapshot = %+v", root)
		}
	})
	t.Run("increments sum", func(t *testing.T) {
		turn := func(in, out int64) Receipt {
			return Receipt{
				Scope: ScopeSingleTurn, InputSemantics: SemanticsDisjointFromCache, Coverage: CoverageComplete,
				Input: n(in), Output: n(out), Terminal: true,
			}
		}
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev",
			Readings: []Reading{{ID: "t1", Receipt: turn(10, 1)}, {ID: "t2", Receipt: turn(15, 2)}},
		}}})
		requireInt(t, "input", got.Roots[0].Input, 25)
		requireInt(t, "uncached", got.Roots[0].UncachedInput, 25)
		requireInt(t, "output", got.Roots[0].Output, 3)
	})
	t.Run("same attempt id once", func(t *testing.T) {
		body := Attempt{ID: "a", CardID: "dev", Receipt: terminal(10, 1)}
		copyBody := body
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{body, copyBody}})
		if got.Roots[0].AttemptCount != 1 {
			t.Fatalf("attempt count = %d", got.Roots[0].AttemptCount)
		}
		requireInt(t, "input", got.Roots[0].Input, 10)
	})
	t.Run("conflicting duplicate", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: terminal(10, 1)},
			{ID: "a", CardID: "dev", Receipt: terminal(12, 1)},
		}})
		root := got.Roots[0]
		if root.AttemptCount != 1 || root.Input != nil || root.ConflictAttempts != 1 || root.Attempts[0].Reason != "duplicate_attempt" {
			t.Fatalf("duplicate = %+v", root)
		}
	})
	t.Run("identical blank id collapses", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{CardID: "dev", Receipt: terminal(10, 1)},
			{CardID: "dev", Receipt: terminal(10, 1)},
		}})
		requireInt(t, "input", got.Roots[0].Input, 10)
	})
}

func TestMeteringClassesStayDistinct(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	base := func(attempts ...Attempt) Root {
		t.Helper()
		for i := range attempts {
			if attempts[i].CardID == "" {
				attempts[i].CardID = "dev"
			}
			if attempts[i].ID == "" {
				attempts[i].ID = string(rune('a' + i))
			}
		}
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: attempts})
		if len(got.Roots) != 1 {
			t.Fatalf("roots = %+v unknown %+v", got.Roots, got.Unknown)
		}
		return got.Roots[0]
	}

	t.Run("unknown", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{Coverage: CoverageUnknown}})
		if root.UnknownAttempts != 1 || root.Input != nil || root.Complete {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("legacy only is partial and not input", func(t *testing.T) {
		root := base(Attempt{ID: "a", Legacy: &LegacyUsage{Tokens: 80, Source: "event", Confidence: 1}})
		if root.PartialAttempts != 1 || root.Reconciliation.LegacyOnly != 1 || root.Input != nil || root.KnownInput != nil {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "legacy", root.Attempts[0].LegacyTokens, 80)
	})
	t.Run("unconfirmed legacy", func(t *testing.T) {
		for _, legacy := range []*LegacyUsage{
			{Tokens: 80, Source: "event", Confidence: 0},
			{Tokens: 80, Confidence: 1},
			{Tokens: -1, Source: "event", Confidence: 1},
		} {
			root := base(Attempt{ID: "a", Legacy: legacy})
			if root.UnknownAttempts != 1 || root.Attempts[0].LegacyTokens != nil {
				t.Fatalf("legacy %+v counted: %+v", legacy, root)
			}
		}
	})
	t.Run("terminal partial", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{
			Coverage: CoverageTotal, Terminal: true, Total: n(110), Input: n(100),
		}})
		if root.PartialAttempts != 1 || root.TerminalPartialAttempts != 1 || root.TerminalAttempts != 0 || root.Complete {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "input", root.KnownInput, 100)
		if root.Input == nil || *root.Input != 100 || root.Output != nil || root.UncachedInput != nil {
			t.Fatalf("partial components = %+v", root.Tokens)
		}
	})
	t.Run("nonterminal complete is partial", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{
			Coverage: CoverageComplete, InputSemantics: SemanticsDisjointFromCache,
			Input: n(6), Output: n(1),
		}})
		if root.PartialAttempts != 1 || root.TerminalAttempts != 0 || root.Complete {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "input", root.KnownInput, 6)
	})
	t.Run("conflict drops components", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{
			Coverage: CoverageConflict, Disagreement: true, Input: n(50), Output: n(5), Total: n(55),
		}})
		if root.ConflictAttempts != 1 || root.Input != nil || root.KnownInput != nil || root.Complete {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("complete label without output conflicts", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{Coverage: CoverageComplete, Terminal: true, Input: n(5)}})
		if root.ConflictAttempts != 1 || root.KnownInput != nil {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("terminal chain", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: terminal(4, 1)})
		if !root.Complete || root.TerminalAttempts != 1 {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "input", root.Input, 4)
	})
	t.Run("unknown attempt blocks the chain total", func(t *testing.T) {
		root := base(
			Attempt{ID: "a", Receipt: terminal(5, 1)},
			Attempt{ID: "b", Receipt: &Receipt{Coverage: CoverageUnknown}},
		)
		if root.Input != nil || root.Complete || root.UnknownAttempts != 1 {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "known", root.KnownInput, 5)
	})
	t.Run("explicit zero", func(t *testing.T) {
		root := base(Attempt{ID: "a", Receipt: &Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
			Input: n(0), Output: n(1),
		}})
		requireInt(t, "zero input", root.Input, 0)
		requireInt(t, "zero uncached", root.UncachedInput, 0)
	})
}

func TestInputSemanticsAndComponentSeparation(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	run := func(r Receipt) Root {
		t.Helper()
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: &r}}})
		return got.Roots[0]
	}
	t.Run("includes cache", func(t *testing.T) {
		root := run(Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsIncludesCacheRead,
			Input: n(10), CacheRead: n(8), CacheWrite: n(4), Output: n(50), Reasoning: n(20),
			ProviderTurns: n(40), ToolCalls: n(99),
		})
		requireInt(t, "input", root.Input, 10)
		requireInt(t, "uncached", root.UncachedInput, 2)
		requireInt(t, "cache write", root.CacheWrite, 4)
		requireInt(t, "output", root.Output, 50)
		requireInt(t, "reasoning", root.Reasoning, 20)
		if root.AttemptCount != 1 {
			t.Fatalf("provider turns changed attempt count: %d", root.AttemptCount)
		}
	})
	t.Run("disjoint cache", func(t *testing.T) {
		root := run(Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
			Input: n(10), CacheRead: n(8), Output: n(1),
		})
		requireInt(t, "uncached", root.UncachedInput, 10)
		requireInt(t, "cache read", root.CacheRead, 8)
	})
	t.Run("unknown semantics", func(t *testing.T) {
		root := run(Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsUnknown,
			Input: n(10), CacheRead: n(8), Output: n(1),
		})
		requireInt(t, "input", root.Input, 10)
		if root.UncachedInput != nil {
			t.Fatalf("derived uncached without semantics: %d", *root.UncachedInput)
		}
	})
	t.Run("cache above input conflicts", func(t *testing.T) {
		root := run(Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsIncludesCacheRead,
			Input: n(10), CacheRead: n(12), Output: n(1),
		})
		if root.ConflictAttempts != 1 || root.Input != nil || root.UncachedInput != nil {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("negative conflicts", func(t *testing.T) {
		root := run(Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
			Input: n(-1), Output: n(1),
		})
		if root.ConflictAttempts != 1 || root.KnownInput != nil {
			t.Fatalf("%+v", root)
		}
	})
	t.Run("diverged legacy does not replace the receipt", func(t *testing.T) {
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{{
			ID: "a", CardID: "dev", Receipt: terminal(10, 1),
			Legacy: &LegacyUsage{Tokens: 99, Source: "event", Confidence: 1},
		}}})
		root := got.Roots[0]
		requireInt(t, "input", root.Input, 10)
		if root.Reconciliation.Diverged != 1 || root.Reconciliation.Matched != 0 || root.Attempts[0].LegacyMatch == nil || *root.Attempts[0].LegacyMatch {
			t.Fatalf("%+v", root.Reconciliation)
		}
	})
	t.Run("overflow", func(t *testing.T) {
		huge := Receipt{
			Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
			Input: n(math.MaxInt64), Output: n(1),
		}
		got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: &huge},
			{ID: "b", CardID: "dev", Receipt: &huge},
		}})
		root := got.Roots[0]
		if !root.Overflow || root.Input != nil || root.KnownInput != nil || root.Complete {
			t.Fatalf("%+v", root.Tokens)
		}
		requireInt(t, "output", root.KnownOutput, 2)
	})
}

func TestToolBytesAreNotTokens(t *testing.T) {
	var payload map[string]any
	if err := json.Unmarshal(readFixture(t, "cumulative_receipt.json"), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["tool_result_bytes"].(float64) != 500000 {
		t.Fatal("fixture lost the tool byte field")
	}
	var receipt Receipt
	if err := json.Unmarshal(readFixture(t, "cumulative_receipt.json"), &receipt); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var round map[string]any
	if err := json.Unmarshal(encoded, &round); err != nil {
		t.Fatal(err)
	}
	if _, ok := round["tool_result_bytes"]; ok {
		t.Fatal("tool bytes became a receipt field")
	}
	got := Summarize(Graph{
		Cards:    []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev"}},
		Attempts: []Attempt{{ID: "a", CardID: "dev", Receipt: &receipt}},
	})
	requireInt(t, "input", got.Roots[0].Input, 140)
	if got.Roots[0].Input != nil && *got.Roots[0].Input >= 500000 {
		t.Fatal("tool bytes entered the token total")
	}
}

func TestReviewAndRepairAttribution(t *testing.T) {
	dev1 := Card{ID: "dev-1", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	dev2 := Card{ID: "dev-2", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	t.Run("subject mismatch", func(t *testing.T) {
		got := Summarize(Graph{
			Cards:       []Card{dev1, dev2, {ID: "rv", ObjectiveID: "obj", Kind: kindReview, Deps: []string{"dev-2"}, Status: statusMerged}},
			ReviewBinds: []ReviewBind{{ReviewCardID: "rv", SubjectCardID: "dev-1"}},
			Attempts: []Attempt{
				{ID: "d1", CardID: "dev-1", Receipt: terminal(1, 1)},
				{ID: "d2", CardID: "dev-2", Receipt: terminal(2, 1)},
				{ID: "r", CardID: "rv", Receipt: terminal(9, 1)},
			},
		})
		if got.CompletedTasks != 2 || got.Roots[0].ReviewCount != 0 || got.Roots[1].ReviewCount != 0 {
			t.Fatalf("mismatch created a review task: %+v", got.Roots)
		}
		requireInt(t, "dev-1", got.Roots[0].Input, 1)
		requireInt(t, "dev-2", got.Roots[1].Input, 2)
		requireInt(t, "unknown", got.Unknown.KnownInput, 9)
		if got.Unknown.Input != nil || got.Unknown.Attempts[0].Reason != "review_subject_mismatch" {
			t.Fatalf("unknown = %+v", got.Unknown)
		}
	})
	t.Run("unbound", func(t *testing.T) {
		got := Summarize(Graph{
			Cards:    []Card{dev1, {ID: "rv", ObjectiveID: "obj", Kind: kindReview, Deps: []string{"dev-1"}}},
			Attempts: []Attempt{{ID: "r", CardID: "rv", Receipt: terminal(3, 1)}},
		})
		if len(got.Roots) != 1 || got.Roots[0].ReviewCount != 0 || got.Unknown.Attempts[0].Reason != "review_unbound" {
			t.Fatalf("%+v unknown %+v", got.Roots, got.Unknown)
		}
	})
	t.Run("bound review follows repair to the root", func(t *testing.T) {
		got := Summarize(Graph{
			Cards: []Card{
				{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: "ready"},
				{ID: "fix", ObjectiveID: "obj", Kind: kindRepair, Status: statusMerged, Deps: []string{"  dev  "}},
				{ID: "rv", ObjectiveID: "obj", Kind: kindReview, Deps: []string{"fix"}},
			},
			ReviewBinds: []ReviewBind{
				{ReviewCardID: "rv", SubjectCardID: "fix"},
				{ReviewCardID: "rv", SubjectCardID: "fix"},
			},
			Attempts: []Attempt{
				{ID: "d", CardID: "dev", Index: 0, Outcome: "tests_failed", Receipt: terminal(2, 1)},
				{ID: "f", CardID: "fix", Index: 0, Outcome: "passed", Receipt: terminal(3, 1)},
				{ID: "r", CardID: "rv", Receipt: terminal(4, 1)},
			},
		})
		if got.CompletedTasks != 0 || len(got.Roots) != 1 {
			t.Fatalf("completed %d roots %+v", got.CompletedTasks, got.Roots)
		}
		root := got.Roots[0]
		if root.RepairCount != 1 || root.ReviewCount != 1 || root.Merged {
			t.Fatalf("%+v", root)
		}
		requireInt(t, "input", root.Input, 9)
	})
	t.Run("disagreeing binds", func(t *testing.T) {
		got := Summarize(Graph{
			Cards:       []Card{dev1, dev2, {ID: "rv", Kind: kindReview, ObjectiveID: "obj", Deps: []string{"dev-1"}}},
			ReviewBinds: []ReviewBind{{ReviewCardID: "rv", SubjectCardID: "dev-1"}, {ReviewCardID: "rv", SubjectCardID: "dev-2"}},
			Attempts:    []Attempt{{ID: "r", CardID: "rv", Receipt: terminal(4, 1)}},
		})
		if got.Unknown.Attempts[0].Reason != "review_subject_mismatch" {
			t.Fatalf("%+v", got.Unknown)
		}
	})
	t.Run("missing subject", func(t *testing.T) {
		got := Summarize(Graph{
			Cards:       []Card{{ID: "rv", Kind: kindReview, ObjectiveID: "obj"}},
			ReviewBinds: []ReviewBind{{ReviewCardID: "rv", SubjectCardID: "missing"}},
			Attempts:    []Attempt{{ID: "r", CardID: "rv", Receipt: terminal(4, 1)}},
		})
		if got.Unknown.Attempts[0].Reason != "review_subject_missing" {
			t.Fatalf("%+v", got.Unknown)
		}
	})
	t.Run("rebase stays on the root", func(t *testing.T) {
		got := Summarize(Graph{
			Cards: []Card{
				dev1,
				{ID: "base", Kind: kindRebase, ObjectiveID: "obj", Status: statusMerged, Deps: []string{"dev-1"}},
			},
			Attempts: []Attempt{{ID: "b", CardID: "base", Receipt: terminal(6, 1)}},
		})
		if got.CompletedTasks != 1 || got.Roots[0].RebaseCount != 1 {
			t.Fatalf("%+v", got)
		}
		requireInt(t, "input", got.Roots[0].Input, 6)
	})
	t.Run("cycle and broken chain", func(t *testing.T) {
		got := Summarize(Graph{
			Cards: []Card{
				{ID: "a", Kind: kindRepair, ObjectiveID: "obj", Deps: []string{"b"}},
				{ID: "b", Kind: kindRepair, ObjectiveID: "obj", Deps: []string{"a"}},
				{ID: "c", Kind: kindRepair, ObjectiveID: "obj"},
				{ID: "d", Kind: kindRepair, ObjectiveID: "obj", Deps: []string{"gone"}},
			},
			Attempts: []Attempt{
				{ID: "aa", CardID: "a", Receipt: terminal(1, 1)},
				{ID: "cc", CardID: "c", Receipt: terminal(2, 1)},
				{ID: "dd", CardID: "d", Receipt: terminal(3, 1)},
			},
		})
		if len(got.Roots) != 0 || got.CompletedTasks != 0 {
			t.Fatalf("chain became a task: %+v", got.Roots)
		}
		reasons := map[string]string{}
		for _, card := range got.Unknown.Cards {
			reasons[card.ID] = card.Reason
		}
		if reasons["a"] != "cycle" || reasons["b"] != "cycle" || reasons["c"] != "broken_chain" || reasons["d"] != "card_missing" {
			t.Fatalf("reasons = %+v", reasons)
		}
		requireInt(t, "unknown", got.Unknown.KnownInput, 6)
	})
	t.Run("missing card attempt", func(t *testing.T) {
		got := Summarize(Graph{Attempts: []Attempt{{ID: "z", CardID: "nope", Receipt: terminal(8, 1)}}})
		if len(got.Roots) != 0 || got.Unknown.Attempts[0].Reason != "card_missing" {
			t.Fatalf("%+v", got.Unknown)
		}
		requireInt(t, "unknown", got.Unknown.KnownInput, 8)
	})
}

func TestSharedKindsStayOffTheRoot(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "o1", Kind: "dev", Status: statusMerged}
	design := Card{ID: "design", ObjectiveID: "o1", Kind: kindDesign, Status: statusMerged}
	research := Card{ID: "research", ObjectiveID: "o1", Kind: kindResearch, Status: statusMerged}
	plan := Card{ID: "plan", ObjectiveID: "o2", Kind: "plan", Status: statusMerged}
	got := Summarize(Graph{
		Cards: []Card{dev, design, research, plan},
		Attempts: []Attempt{
			{ID: "d", CardID: "dev", Receipt: terminal(10, 1)},
			{ID: "g", CardID: "design", Receipt: terminal(100, 1)},
			{ID: "s", CardID: "research", Receipt: terminal(20, 1)},
			{ID: "p", CardID: "plan", Receipt: terminal(7, 1)},
		},
	})
	if got.CompletedTasks != 2 {
		t.Fatalf("completed = %d, want dev and plan", got.CompletedTasks)
	}
	var devRoot, planRoot *Root
	for i := range got.Roots {
		switch got.Roots[i].RootCardID {
		case "dev":
			devRoot = &got.Roots[i]
		case "plan":
			planRoot = &got.Roots[i]
		case "design", "research":
			t.Fatalf("shared kind became a root: %s", got.Roots[i].RootCardID)
		}
	}
	if devRoot == nil || planRoot == nil {
		t.Fatalf("roots = %+v", got.Roots)
	}
	requireInt(t, "dev", devRoot.Input, 10)
	requireInt(t, "plan", planRoot.Input, 7)
	if planRoot.ObjectiveID != "o2" {
		t.Fatalf("plan objective = %s", planRoot.ObjectiveID)
	}
	if len(got.Shared) != 1 || got.Shared[0].ObjectiveID != "o1" {
		t.Fatalf("shared = %+v", got.Shared)
	}
	requireInt(t, "shared", got.Shared[0].Input, 120)

	explicit := Summarize(Graph{Cards: []Card{design}, SharedKinds: []string{}, Attempts: []Attempt{
		{ID: "g", CardID: "design", Receipt: terminal(5, 1)},
	}})
	if explicit.CompletedTasks != 1 || len(explicit.Roots) != 1 || explicit.Roots[0].RootCardID != "design" {
		t.Fatalf("empty shared list still hid design: %+v", explicit)
	}
}

func TestEvidenceStaysSplit(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}
	got := Summarize(Graph{
		Cards: []Card{dev},
		Attempts: []Attempt{
			{ID: "n", CardID: "dev", Receipt: terminal(10, 1)},
			{ID: "s", CardID: "dev", Evidence: EvidenceStrict, Receipt: terminal(500, 1)},
			{ID: "y", CardID: "dev", Evidence: " synthetic ", Receipt: terminal(7, 1)},
			{ID: "alias", CardID: "dev", Evidence: "normal", Receipt: terminal(1, 1)},
		},
	})
	root := got.Roots[0]
	requireInt(t, "ordinary", root.Input, 11)
	if root.Strict == nil || root.Synthetic == nil {
		t.Fatalf("missing evidence buckets: %+v", root)
	}
	requireInt(t, "strict", root.Strict.Input, 500)
	requireInt(t, "synthetic", root.Synthetic.Input, 7)
	if root.AttemptCount != 4 || root.TerminalAttempts != 2 {
		t.Fatalf("counts = attempts %d terminal %d", root.AttemptCount, root.TerminalAttempts)
	}
	sum, ok := ordinaryKnownInput(got)
	if !ok || sum != 11 {
		t.Fatalf("ordinary sum = %d", sum)
	}
}

func TestRetriesCountExtraAttempts(t *testing.T) {
	dev := Card{ID: "dev", ObjectiveID: "obj", Kind: "dev"}
	got := Summarize(Graph{Cards: []Card{dev}, Attempts: []Attempt{
		{ID: "a", CardID: "dev", Index: 0, Outcome: "tests_failed", Receipt: terminal(1, 1)},
		{ID: "b", CardID: "dev", Index: 1, Outcome: "tests_failed", Receipt: terminal(1, 1)},
		{ID: "c", CardID: "dev", Index: 2, Outcome: "passed", Receipt: terminal(1, 1)},
	}})
	if got.Roots[0].RetryCount != 2 || got.Roots[0].AttemptCount != 3 {
		t.Fatalf("%+v", got.Roots[0])
	}
	requireInt(t, "input", got.Roots[0].Input, 3)
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func terminal(in, out int64) *Receipt {
	return &Receipt{
		Version:        UsageReceiptVersion,
		Scope:          ScopeSingleTurn,
		InputSemantics: SemanticsDisjointFromCache,
		Coverage:       CoverageComplete,
		Input:          n(in),
		Output:         n(out),
		Total:          n(in + out),
		Terminal:       true,
	}
}

func n(v int64) *int64 { return &v }

func requireInt(t *testing.T, name string, got *int64, want int64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s is nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %d, want %d", name, *got, want)
	}
}

func ordinaryKnownInput(report Report) (int64, bool) {
	var sum int64
	add := func(tokens Tokens) bool {
		if tokens.Overflow || tokens.KnownInput == nil {
			return !tokens.Overflow
		}
		if *tokens.KnownInput > math.MaxInt64-sum {
			return false
		}
		sum += *tokens.KnownInput
		return true
	}
	for _, root := range report.Roots {
		if !add(root.Tokens) {
			return 0, false
		}
	}
	for _, shared := range report.Shared {
		if !add(shared.Tokens) {
			return 0, false
		}
	}
	if !add(report.Unknown.Tokens) {
		return 0, false
	}
	return sum, true
}
