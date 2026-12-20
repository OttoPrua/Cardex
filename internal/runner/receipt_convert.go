package runner

import "github.com/OttoPrua/Cardex/internal/usage"

// ReceiptFromUsage copies a runner receipt into the usage summarizer shape.
// Nil component pointers stay unknown.
func ReceiptFromUsage(r UsageReceipt) usage.Receipt {
	return usage.Receipt{
		Version:        r.Version,
		Source:         r.Source,
		Scope:          r.Scope,
		InputSemantics: r.InputSemantics,
		Coverage:       r.Coverage,
		Total:          r.Total,
		Input:          r.Input,
		Output:         r.Output,
		CacheRead:      r.CacheRead,
		CacheWrite:     r.CacheWrite,
		Reasoning:      r.Reasoning,
		ProviderTurns:  r.ProviderTurns,
		ToolCalls:      r.ToolCalls,
		Terminal:       r.Terminal,
		Disagreement:   r.Disagreement,
	}
}

// NonCacheFromReceipt returns a verified non-cache count, or nil when unknown.
func NonCacheFromReceipt(r UsageReceipt) *int64 {
	return usage.NonCacheTokens(ReceiptFromUsage(r))
}
