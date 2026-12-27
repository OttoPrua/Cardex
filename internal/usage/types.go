package usage

// Receipt is the #98 usage receipt shape. Nil component pointers mean the
// provider did not report that field. They are not zeros. Total is the legacy
// ParseUsage total kept for reconciliation. When Scope is
// cumulative_thread_last, the component fields are the verified thread
// snapshot, not that legacy total.
//
// ToolCalls is retained so existing receipts still unmarshal. It is a count,
// not a token total, and Summarize never adds it to a token component.
type Receipt struct {
	Version        int    `json:"version,omitempty"`
	Source         string `json:"source,omitempty"`
	Scope          string `json:"scope,omitempty"`
	InputSemantics string `json:"input_semantics,omitempty"`
	Coverage       string `json:"coverage,omitempty"`
	Total          *int64 `json:"total"`
	Input          *int64 `json:"input"`
	Output         *int64 `json:"output"`
	CacheRead      *int64 `json:"cache_read"`
	CacheWrite     *int64 `json:"cache_write"`
	Reasoning      *int64 `json:"reasoning"`
	ProviderTurns  *int64 `json:"provider_turns"`
	ToolCalls      *int64 `json:"tool_calls"`
	Terminal       bool   `json:"terminal"`
	Disagreement   bool   `json:"disagreement"`
}

const UsageReceiptVersion = 1

const (
	SemanticsUnknown           = "unknown"
	SemanticsIncludesCacheRead = "includes_cache_read"
	SemanticsDisjointFromCache = "disjoint_from_cache"
)

const (
	CoverageUnknown  = "unknown"
	CoverageTotal    = "total_only"
	CoverageComplete = "complete"
	CoverageConflict = "conflict"
	CoveragePartial  = "partial"
)

const (
	ToolReportVersion = 1
	ToolSourceTrusted = "trusted_runner_events"
)

const (
	ScopeSingleTurn           = "single_turn"
	ScopeCumulativeThreadLast = "cumulative_thread_last"
)

const (
	QualityUnknown  = "unknown"
	QualityPartial  = "partial"
	QualityConflict = "conflict"
	QualityTerminal = "terminal"
)

const (
	EvidenceNormal    = ""
	EvidenceStrict    = "strict"
	EvidenceSynthetic = "synthetic"
)

const (
	kindRepair   = "repair"
	kindRebase   = "rebase"
	kindReview   = "review"
	kindDesign   = "design"
	kindResearch = "research"
	statusMerged = "merged"
)

// Card is the lineage needed to attribute cost. Deps[0] is the immediate
// predecessor for repair and rebase, matching merge-queue root resolution.
type Card struct {
	ID          string   `json:"id"`
	ObjectiveID string   `json:"objective_id"`
	Kind        string   `json:"kind"`
	Deps        []string `json:"deps,omitempty"`
	Status      string   `json:"status,omitempty"`
}

// LegacyUsage is the stored attempt.Usage total. Confidence at or below zero,
// an empty source, or a negative total is not confirmed.
type LegacyUsage struct {
	Tokens     int64   `json:"tokens"`
	Source     string  `json:"source,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
}

// Reading is one usage observation inside an attempt. Readings that share an
// ID are the same observation. A cumulative reading is a running snapshot;
// later snapshots replace earlier ones and are not added to increments.
type Reading struct {
	ID         string  `json:"id,omitempty"`
	Cumulative bool    `json:"cumulative,omitempty"`
	Receipt    Receipt `json:"receipt"`
}

// Attempt is one executor run. Receipt is shorthand for a single reading.
// When Readings is non-empty, Receipt is ignored.
type Attempt struct {
	ID       string       `json:"id"`
	CardID   string       `json:"card_id"`
	Index    int          `json:"index"`
	Outcome  string       `json:"outcome,omitempty"`
	Evidence string       `json:"evidence,omitempty"`
	Readings []Reading    `json:"readings,omitempty"`
	Receipt  *Receipt     `json:"receipt,omitempty"`
	Legacy   *LegacyUsage `json:"legacy,omitempty"`
	// ToolStream is the executor's structured event capture. Empty leaves
	// tool attribution unset, so Summarize matches the report it produced
	// before this field existed. The capture is not a model transcript to
	// be mined for JSON.
	ToolStream string `json:"tool_stream,omitempty"`
	// AcceptanceDurationMS is the sum of recorded acceptance command durations.
	// Nil means the summary or at least one duration was not recorded.
	AcceptanceDurationMS *int64 `json:"acceptance_duration_ms,omitempty"`
	// AcceptanceTestMS is the timed test subset, absent if none was recorded.
	AcceptanceTestMS *int64 `json:"acceptance_test_ms,omitempty"`
	// AcceptanceTestUnknown marks possible tests without an isolated duration.
	AcceptanceTestUnknown bool `json:"acceptance_test_unknown,omitempty"`
	// ReviewPin overrides card-level ReviewBinds for a review attempt. Nil
	// preserves the historical card-level ReviewBinds compatibility path.
	ReviewPin *ReviewPin `json:"review_pin,omitempty"`
}

// ReviewPin is the attempt-level subject binding fixed when a review attempt
// started. When present on a review attempt, it overrides card-level
// ReviewBinds and mutable card dependencies for that attempt.
type ReviewPin struct {
	SubjectCardID string `json:"subject_card_id,omitempty"`
	Standalone    bool   `json:"standalone,omitempty"`
	Invalid       bool   `json:"invalid,omitempty"`
}

// ReviewBind is the stored subject binding for a review card. The subject
// and the review's first dependency must name the same card.
type ReviewBind struct {
	ReviewCardID  string `json:"review_card_id"`
	SubjectCardID string `json:"subject_card_id"`
}

// Graph is the whole input. SharedKinds bills those kinds once on the
// objective instead of copying them onto every root. A nil slice means design
// and research. A non-nil empty slice shares nothing.
type Graph struct {
	Cards       []Card       `json:"cards,omitempty"`
	Attempts    []Attempt    `json:"attempts,omitempty"`
	ReviewBinds []ReviewBind `json:"review_binds,omitempty"`
	SharedKinds []string     `json:"shared_kinds,omitempty"`
	// Managers contains objective-level store counters, never per-attempt costs.
	Managers map[string]ManagerAttribution `json:"managers,omitempty"`
}

// Tokens holds provider token components. The unqualified fields are set only
// when every attempt in the group contributed that component. Known fields
// sum the attempts that did report it. Nil means unknown, not zero. Overflow
// clears both rather than wrapping.
type Tokens struct {
	Input         *int64 `json:"input,omitempty"`
	UncachedInput *int64 `json:"uncached_input,omitempty"`
	CacheRead     *int64 `json:"cache_read,omitempty"`
	CacheWrite    *int64 `json:"cache_write,omitempty"`
	Output        *int64 `json:"output,omitempty"`
	Reasoning     *int64 `json:"reasoning,omitempty"`

	KnownInput         *int64 `json:"known_input,omitempty"`
	KnownUncachedInput *int64 `json:"known_uncached_input,omitempty"`
	KnownCacheRead     *int64 `json:"known_cache_read,omitempty"`
	KnownCacheWrite    *int64 `json:"known_cache_write,omitempty"`
	KnownOutput        *int64 `json:"known_output,omitempty"`
	KnownReasoning     *int64 `json:"known_reasoning,omitempty"`
	Overflow           bool   `json:"overflow,omitempty"`
}

// Metering counts attempts by evidence quality. Terminal is a complete
// terminal receipt. TerminalPartial is a terminal receipt whose breakdown is
// still incomplete, and those attempts are also included in Partial.
type Metering struct {
	Unknown         int `json:"unknown"`
	Partial         int `json:"partial"`
	Conflict        int `json:"conflict"`
	Terminal        int `json:"terminal"`
	TerminalPartial int `json:"terminal_partial"`
}

// EvidenceCost is strict or synthetic usage kept out of ordinary totals.
type EvidenceCost struct {
	AttemptCount int `json:"attempt_count"`
	Tokens
	Metering Metering    `json:"metering"`
	Tools    *ToolReport `json:"tools,omitempty"`
}

// Stage is one card kind inside a root chain.
type Stage struct {
	Kind      string        `json:"kind"`
	Attempts  int           `json:"attempts"`
	Retries   int           `json:"retries"`
	Tokens    Tokens        `json:"tokens"`
	Metering  Metering      `json:"metering"`
	Strict    *EvidenceCost `json:"strict,omitempty"`
	Synthetic *EvidenceCost `json:"synthetic,omitempty"`
	Tools     *ToolReport   `json:"tools,omitempty"`
}

// Reconciliation compares each attempt's legacy total with its receipt total.
// CumulativeExcluded counts snapshots whose legacy total was not added on top
// of the thread snapshot. LegacyOnly counts confirmed totals that have no
// receipt total to compare.
type Reconciliation struct {
	Comparable         int `json:"comparable"`
	Matched            int `json:"matched"`
	Diverged           int `json:"diverged"`
	CumulativeExcluded int `json:"cumulative_excluded"`
	LegacyOnly         int `json:"legacy_only"`
}

// AttemptView is one counted attempt after deduplication.
type AttemptView struct {
	ID            string      `json:"id"`
	CardID        string      `json:"card_id,omitempty"`
	ObjectiveID   string      `json:"objective_id,omitempty"`
	Stage         string      `json:"stage,omitempty"`
	Evidence      string      `json:"evidence,omitempty"`
	Quality       string      `json:"quality"`
	Reason        string      `json:"reason,omitempty"`
	Terminal      bool        `json:"terminal,omitempty"`
	Cumulative    bool        `json:"cumulative,omitempty"`
	Input         *int64      `json:"input,omitempty"`
	UncachedInput *int64      `json:"uncached_input,omitempty"`
	CacheRead     *int64      `json:"cache_read,omitempty"`
	CacheWrite    *int64      `json:"cache_write,omitempty"`
	Output        *int64      `json:"output,omitempty"`
	Reasoning     *int64      `json:"reasoning,omitempty"`
	LegacyTokens  *int64      `json:"legacy_tokens,omitempty"`
	ReceiptTotal  *int64      `json:"receipt_total,omitempty"`
	LegacyMatch   *bool       `json:"legacy_match,omitempty"`
	Tools         *ToolReport `json:"tools,omitempty"`

	overflow              bool
	totalTokens           *int64
	nonCacheTokens        *int64
	acceptanceDurationMS  *int64
	acceptanceTestMS      *int64
	acceptanceTestUnknown bool
}

// Root is one original task. Repair, review, and rebase cards in the chain
// are not separate completed tasks. Merged is true only when this root card
// itself is merged.
type Root struct {
	ObjectiveID  string `json:"objective_id"`
	RootCardID   string `json:"root_card_id"`
	CardCount    int    `json:"card_count"`
	AttemptCount int    `json:"attempt_count"`
	RetryCount   int    `json:"retry_count"`
	RepairCount  int    `json:"repair_count"`
	ReviewCount  int    `json:"review_count"`
	RebaseCount  int    `json:"rebase_count"`

	MeasuredAttempts        int `json:"measured_attempts"`
	UnknownAttempts         int `json:"unknown_attempts"`
	PartialAttempts         int `json:"partial_attempts"`
	ConflictAttempts        int `json:"conflict_attempts"`
	TerminalAttempts        int `json:"terminal_attempts"`
	TerminalPartialAttempts int `json:"terminal_partial_attempts"`

	ByStage  []Stage       `json:"by_stage"`
	Attempts []AttemptView `json:"attempts"`

	Tokens
	Strict         *EvidenceCost  `json:"strict,omitempty"`
	Synthetic      *EvidenceCost  `json:"synthetic,omitempty"`
	Reconciliation Reconciliation `json:"reconciliation"`
	Complete       bool           `json:"complete"`
	Merged         bool           `json:"merged"`
	Tools          *ToolReport    `json:"tools,omitempty"`
}

// Shared is objective-level cost that is not copied onto each root.
type Shared struct {
	ObjectiveID  string   `json:"objective_id"`
	Kinds        []string `json:"kinds"`
	CardCount    int      `json:"card_count"`
	AttemptCount int      `json:"attempt_count"`
	Tokens
	Metering       Metering       `json:"metering"`
	Strict         *EvidenceCost  `json:"strict,omitempty"`
	Synthetic      *EvidenceCost  `json:"synthetic,omitempty"`
	Reconciliation Reconciliation `json:"reconciliation"`
	Attempts       []AttemptView  `json:"attempts"`
	Complete       bool           `json:"complete"`
	Tools          *ToolReport    `json:"tools,omitempty"`
}

// UnattributedCard is a card that could not be tied to one root.
type UnattributedCard struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// Unknown is cost whose task chain could not be determined.
type Unknown struct {
	Cards        []UnattributedCard `json:"cards"`
	Attempts     []AttemptView      `json:"attempts"`
	CardCount    int                `json:"card_count"`
	AttemptCount int                `json:"attempt_count"`
	Tokens
	Metering       Metering       `json:"metering"`
	Strict         *EvidenceCost  `json:"strict,omitempty"`
	Synthetic      *EvidenceCost  `json:"synthetic,omitempty"`
	Reconciliation Reconciliation `json:"reconciliation"`
	Tools          *ToolReport    `json:"tools,omitempty"`
}

// ToolCategoryStat counts one tool class. ResultBytes is set only when every
// call in the class reported a result size. KnownResultBytes sums the calls
// that did. Nil is unknown, not zero. RepeatedBytes counts later source reads
// whose content version and range were confirmed identical. Commands, paths,
// source, credentials, and result bodies are not retained.
type ToolCategoryStat struct {
	Calls            int64  `json:"calls"`
	ResultBytes      *int64 `json:"result_bytes,omitempty"`
	KnownResultBytes *int64 `json:"known_result_bytes,omitempty"`
	DurationMS       *int64 `json:"duration_ms,omitempty"`
	RepeatedBytes    *int64 `json:"repeated_bytes,omitempty"`
}

// ToolCategories is the fixed executor tool vocabulary.
type ToolCategories struct {
	Search     *ToolCategoryStat `json:"search,omitempty"`
	SourceRead *ToolCategoryStat `json:"source_read,omitempty"`
	Diff       *ToolCategoryStat `json:"diff,omitempty"`
	Test       *ToolCategoryStat `json:"test,omitempty"`
	Build      *ToolCategoryStat `json:"build,omitempty"`
	WriteEdit  *ToolCategoryStat `json:"write/edit,omitempty"`
	Wait       *ToolCategoryStat `json:"wait,omitempty"`
	Other      *ToolCategoryStat `json:"other,omitempty"`
}

// ManagerAttribution has partial coverage. Reads are per-card observations
// and polls are the wait subset, not individual timer ticks. WakeCount counts
// recorded notifications, which cannot establish manager turns or tokens.
type ManagerAttribution struct {
	Coverage              string   `json:"coverage"`
	ReadCalls             *int64   `json:"read_calls,omitempty"`
	WakeCount             *int64   `json:"wake_count,omitempty"`
	PollsPerCompletedTask *float64 `json:"polls_per_completed_task,omitempty"`
	ManagerTurns          *int64   `json:"manager_turns,omitempty"`
	ToolCalls             *int64   `json:"tool_calls,omitempty"`
	ReceiptCalls          *int64   `json:"receipt_calls,omitempty"`
	SummaryCalls          *int64   `json:"summary_calls,omitempty"`
	VerifyCalls           *int64   `json:"verify_calls,omitempty"`
	PollCalls             *int64   `json:"poll_calls,omitempty"`
	EmptyWakes            *int64   `json:"empty_wakes,omitempty"`
	DuplicateWakes        *int64   `json:"duplicate_wakes,omitempty"`
	UncachedInput         *int64   `json:"uncached_input"`
}

// ToolReport is low-sensitivity tool attribution for one attempt or rollup.
// Tool result bytes are not provider tokens. AttributedInput is set only
// when a verified event directly assigns input tokens to a tool. Input that
// cannot be assigned is UnattributedInput. Coverage unknown means the stream
// had no structured tool protocol.
type ToolReport struct {
	Version                int                `json:"version"`
	Source                 string             `json:"source"`
	Coverage               string             `json:"coverage"`
	ToolCalls              int64              `json:"tool_calls"`
	ProviderTurns          *int64             `json:"provider_turns,omitempty"`
	Categories             *ToolCategories    `json:"categories,omitempty"`
	ToolResultBytes        *int64             `json:"tool_result_bytes,omitempty"`
	KnownResultBytes       *int64             `json:"known_result_bytes,omitempty"`
	AttributedInput        *int64             `json:"attributed_input_tokens,omitempty"`
	UnattributedInput      *int64             `json:"unattributed_input_tokens,omitempty"`
	KnownUnattributedInput *int64             `json:"known_unattributed_input_tokens,omitempty"`
	UnclassifiedBPS        *int64             `json:"unclassified_bps,omitempty"`
	Overflow               bool               `json:"overflow,omitempty"`
	Manager                ManagerAttribution `json:"manager"`

	streamCompleted       bool
	streamUnclosed        bool
	interrupted           bool
	mayHaveUncountedTests bool
}

// Report is the deduplicated chain summary. CompletedTasks counts each merged
// root once. Successor cards in that chain do not add to the count.
type Report struct {
	Roots          []Root   `json:"roots"`
	Shared         []Shared `json:"shared"`
	Unknown        Unknown  `json:"unknown"`
	CompletedTasks int      `json:"completed_tasks"`
}
