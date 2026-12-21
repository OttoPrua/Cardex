package usage

// NonCacheTokens returns a verified non-cache token count from a receipt.
// Cache reads never count. Cache writes and reasoning count only when the
// receipt already proved they are disjoint from input and output. A missing,
// conflicting, or unverified field stays unknown; it is not treated as zero.
func NonCacheTokens(r Receipt) *int64 {
	if r.Disagreement || r.Coverage == CoverageConflict || r.Coverage == CoverageUnknown || !r.Terminal {
		return nil
	}
	if hasNegative(r) || cacheExceedsInput(r) {
		return nil
	}
	uncached, ok := uncachedOf(r)
	if !ok || r.Output == nil {
		return nil
	}
	if r.CacheWrite != nil || r.Reasoning != nil {
		// Current receipts do not certify whether those buckets overlap
		// input or output. Leave the non-cache amount unknown.
		return nil
	}
	if *r.Output > (1<<63-1)-uncached {
		return nil
	}
	n := uncached + *r.Output
	return &n
}
