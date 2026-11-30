package model

// BudgetUsageStatus distinguishes an exact non-cache count from unavailable
// or unusable evidence. Unknown must never be read as a zero-token attempt.
type BudgetUsageStatus string

const (
	BudgetUsageVersion = 1

	BudgetUsageKnown    BudgetUsageStatus = "known"
	BudgetUsageUnknown  BudgetUsageStatus = "unknown"
	BudgetUsageConflict BudgetUsageStatus = "conflict"
	BudgetUsageInvalid  BudgetUsageStatus = "invalid"
	BudgetUsageOverflow BudgetUsageStatus = "overflow"
)

// BudgetUsage is evidence after an attempt, not an execution limit, billing
// receipt, or replacement for Usage.Tokens. The raw fields carry the source's
// own semantics. Nil denotes missing/unusable evidence; 0 denotes a reported
// or contract-derived zero.
type BudgetUsage struct {
	Version    int               `json:"version"`
	Source     string            `json:"source,omitempty"`
	Status     BudgetUsageStatus `json:"status"`
	Terminal   bool              `json:"terminal"`
	Total      *int64            `json:"total"`
	Input      *int64            `json:"input"`
	Output     *int64            `json:"output"`
	CacheRead  *int64            `json:"cache_read"`
	CacheWrite *int64            `json:"cache_write"`
	Reasoning  *int64            `json:"reasoning"`
	NonCache   *int64            `json:"non_cache"`
}
