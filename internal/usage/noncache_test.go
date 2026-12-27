package usage

import (
	"math"
	"testing"
)

func TestNonCacheTokensUnknownIsNotZero(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	unknown := Receipt{Coverage: CoverageUnknown}
	if NonCacheTokens(unknown) != nil {
		t.Fatal("unknown receipt counted as a non-cache total")
	}
	partial := Receipt{
		Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsUnknown,
		Input: n(10), Output: n(4),
	}
	if NonCacheTokens(partial) != nil {
		t.Fatal("unverified input semantics counted as a non-cache total")
	}
	known := Receipt{
		Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
		Input: n(10), Output: n(4),
	}
	got := NonCacheTokens(known)
	if got == nil || *got != 14 {
		t.Fatalf("known non-cache = %v, want 14", got)
	}
	known.CacheWrite = n(2)
	requireInt(t, "disjoint cache write", NonCacheTokens(known), 16)
	zero := Receipt{
		Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
		Input: n(0), Output: n(0),
	}
	got = NonCacheTokens(zero)
	if got == nil || *got != 0 {
		t.Fatalf("explicit zero = %v, want 0", got)
	}
}

func TestNonCacheReportBreakdowns(t *testing.T) {
	inclusive := Receipt{
		Version: UsageReceiptVersion, Coverage: CoverageComplete, Terminal: true,
		InputSemantics: SemanticsIncludesCacheRead, Input: n(10398112), CacheRead: n(10208351),
		CacheWrite: n(0), Output: n(37838), Reasoning: n(12355),
	}
	disjoint := terminal(100, 25)
	disjoint.CacheRead, disjoint.CacheWrite, disjoint.Total = n(400), n(50), n(575)
	gemini := Receipt{
		Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsIncludesCacheRead,
		Input: n(40), CacheRead: n(10), Output: n(5),
	}
	partial := gemini
	partial.CacheRead = nil
	requireInt(t, "Codex output includes reasoning", NonCacheTokens(inclusive), 227599)
	requireInt(t, "Claude cache creation", NonCacheTokens(*disjoint), 175)
	requireInt(t, "Gemini cached prompt", NonCacheTokens(gemini), 35)
	got := SummarizeTasks(Graph{
		Cards: []Card{{ID: "dev", ObjectiveID: "obj", Kind: "dev", Status: statusMerged}},
		Attempts: []Attempt{
			{ID: "a", CardID: "dev", Receipt: &inclusive},
			{ID: "b", CardID: "dev", Receipt: disjoint},
			{ID: "c", CardID: "dev", Receipt: &gemini},
			{ID: "d", CardID: "dev", Receipt: &partial},
		},
	}).Total
	requireInt(t, "known", got.KnownNonCacheTokens, 227809)
	requireCoverage(t, "non-cache", got.NonCacheCoverage, 3, 4, 75)
	if got.NonCacheTokens != nil || got.Tokens.Reasoning != nil || got.Tokens.CacheWrite != nil {
		t.Fatalf("missing components became known: %+v", got)
	}
}

func TestNonCacheRejectsAmbiguityAndOverflow(t *testing.T) {
	for name, change := range map[string]func(*Receipt){
		"overlap":         func(r *Receipt) { r.InputSemantics, r.CacheRead, r.CacheWrite = SemanticsIncludesCacheRead, n(3), n(2) },
		"negative write":  func(r *Receipt) { r.CacheWrite = n(-1) },
		"write overflow":  func(r *Receipt) { r.CacheWrite = n(math.MaxInt64) },
		"output overflow": func(r *Receipt) { r.CacheWrite = n(math.MaxInt64 - 10) },
		"partial":         func(r *Receipt) { r.Coverage = CoveragePartial },
		"conflict":        func(r *Receipt) { r.Disagreement = true },
	} {
		r := terminal(10, 5)
		change(r)
		if NonCacheTokens(*r) != nil {
			t.Errorf("%s counted as known", name)
		}
	}
}
