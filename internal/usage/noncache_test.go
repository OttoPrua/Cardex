package usage

import "testing"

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
	withCacheWrite := known
	withCacheWrite.CacheWrite = n(2)
	if NonCacheTokens(withCacheWrite) != nil {
		t.Fatal("unverified cache write counted as a non-cache total")
	}
	zero := Receipt{
		Coverage: CoverageComplete, Terminal: true, InputSemantics: SemanticsDisjointFromCache,
		Input: n(0), Output: n(0),
	}
	got = NonCacheTokens(zero)
	if got == nil || *got != 0 {
		t.Fatalf("explicit zero = %v, want 0", got)
	}
}
