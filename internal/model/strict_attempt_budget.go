package model

import "slices"

// StrictAttemptBudget is a separate opt-in ledger; legacy Budget remains the
// original token accounting and is neither migrated nor reinterpreted.
type StrictAttemptBudget struct {
	AttemptTokens   int64 `json:"attempt_non_cache_tokens"`
	ObjectiveTokens int64 `json:"objective_non_cache_tokens"`
}

// StrictBudgetReservation is the exact maximum available to one attempt.
type StrictBudgetReservation struct {
	Limit int64 `json:"limit_non_cache_tokens"`
}

// StrictBudgetSyntheticRoute permits only CardeX's in-binary offline fixture,
// never an external runner, channel binding, or live model route.
func StrictBudgetSyntheticRoute(c Card, ch Channel) bool {
	return ch.Runner == RunnerFake && ch.EngineProfile == "" && !c.StrictDeps && !c.StrictComparison() &&
		!slices.Contains(c.Requires, "browser") && !slices.Contains(c.Requires, "goal_mode")
}

// EventStrictBudgetStopped is the durable exclusion from ordinary harvest
// disposition; the older native goal budget_limited outcome remains separate.
const EventStrictBudgetStopped = "strict_attempt_budget_stopped"
