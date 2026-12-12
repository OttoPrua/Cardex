// Package usage summarizes the deduplicated cost of one original task and the
// cards that follow it: rework attempts, repair, review, and rebase.
//
// Summarize is a pure function. It does not read process configuration, the
// scheduler, the store, or a provider API. An empty graph returns an empty
// report, and this package does not change attempt usage, budgets, routing, or
// scorecard decisions. When no graph is supplied, callers observe no new
// behavior from the rest of Cardex.
//
// Token components stay separate. A cumulative thread snapshot is counted
// once, tool-call counts and tool byte totals are not provider tokens, and
// strict or synthetic evidence is not added to ordinary totals.
package usage
