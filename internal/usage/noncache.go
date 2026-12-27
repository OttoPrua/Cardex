package usage

import "math"

// NonCacheTokens measures a complete terminal breakdown, independently of
// the legacy total (which may include several cumulative snapshots).
// Reasoning is an output detail. Only disjoint cache writes are extra input.
func NonCacheTokens(r Receipt) *int64 {
	if !r.Terminal || r.Disagreement || r.Coverage != CoverageComplete || hasNegative(r) {
		return nil
	}
	uncached, ok := uncachedOf(r)
	if !ok || r.Output == nil || (r.Reasoning != nil && *r.Reasoning > *r.Output) {
		return nil
	}
	if r.CacheWrite != nil && *r.CacheWrite > 0 {
		// includes_cache_read alone cannot prove whether writes overlap input.
		if r.InputSemantics != SemanticsDisjointFromCache || *r.CacheWrite > math.MaxInt64-uncached {
			return nil
		}
		uncached += *r.CacheWrite
	}
	if *r.Output > math.MaxInt64-uncached {
		return nil
	}
	n := uncached + *r.Output
	return &n
}
