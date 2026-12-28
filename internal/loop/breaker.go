// Breaker conditions, per-kind budgets, and home config. Design §6.5.
package loop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
)

const (
	defaultDesignSoft = 8000
	defaultDesignHard = 20000
	defaultStallSpend = 100000
)

// Config is the development-loop thresholds. Zero soft or hard objective
// lines are unset and do not fire; those live on the objective, not here.
type Config struct {
	ReworkLimit      int
	TransportRetries int
	RetryBackoff     time.Duration
	// ObjectiveAcceptanceBackoff is the wait after a deterministic objective
	// acceptance failure. Zero, the default, runs that acceptance on every tick.
	// It does not change RetryBackoff or the transport retry counter.
	ObjectiveAcceptanceBackoff time.Duration
	BreakerConsecutive         int
	BreakerSameError           int
	BreakerRepair              int
	BreakerStall               time.Duration
	BreakerSpend               int64
	MaxNodes                   int
	Budgets                    map[model.CardKind]model.Budget
	NotifyFallback             string
	Warnings                   []string
	// DeduplicateAppendedTest omits one automatically appended project test
	// at merge time when it repeats the last card acceptance command.
	// Empty config leaves it false, so merge checks stay as they are.
	DeduplicateAppendedTest bool
	// BlockedReviewRecovery records which frozen-diff fact is missing and
	// can open a new review after that evidence is restored. Empty config
	// leaves it false, so review handoff and merge stay as they are.
	BlockedReviewRecovery bool
	// RetryHandoff is a direction whitelist for cold-start redispatch
	// summaries. An empty list leaves prompts and launch behavior unchanged.
	RetryHandoff RetryHandoffConfig

	SubscriptionRouting  SubscriptionRoutingConfig
	ScheduledJobs        ScheduledJobsConfig
	ReviewModelSelection ReviewModelSelectionConfig
	ActiveProfile        string
	Workflows            []WorkflowConfig `json:"-"`
	DispatchProfiles     map[string]DispatchProfileConfig
	ObjectiveCompletion  ObjectiveCompletionConfig
	UnknownQuota         string
	ChannelBilling       map[string]string
	ChannelSpeedArgs     runner.ChannelSpeedArgs
}

const (
	// CompletionIntegrationManual leaves approved objectives as done_candidate
	// until the operator confirms local integration.
	CompletionIntegrationManual = "manual"
	// CompletionIntegrationAutoAfterApproval fast-forwards the primary branch
	// to the approved fixed integration SHA when it is not checked out.
	CompletionIntegrationAutoAfterApproval = "auto_after_approval"
	// DefaultObjectiveAcceptanceTimeout is the default D-13 acceptance command budget.
	DefaultObjectiveAcceptanceTimeout = 10 * time.Minute
)

// ObjectiveCompletionConfig holds per-project completion integration settings.
type ObjectiveCompletionConfig struct {
	Projects map[string]ProjectCompletionConfig
}

// ProjectCompletionConfig configures completion for one project ID.
type ProjectCompletionConfig struct {
	Integration       string
	PrimaryBranch     string
	AcceptanceTimeout time.Duration
}

// ObjectiveCompletionFor returns the normalized completion config for projectID.
// Missing or unrecognized integration modes fail closed to manual.
func (c Config) ObjectiveCompletionFor(projectID string) ProjectCompletionConfig {
	p := ProjectCompletionConfig{
		Integration:       CompletionIntegrationManual,
		AcceptanceTimeout: DefaultObjectiveAcceptanceTimeout,
	}
	if cfg, ok := c.ObjectiveCompletion.Projects[projectID]; ok {
		if cfg.Integration == CompletionIntegrationAutoAfterApproval {
			p.Integration = CompletionIntegrationAutoAfterApproval
		}
		p.PrimaryBranch = strings.TrimSpace(cfg.PrimaryBranch)
		if cfg.AcceptanceTimeout > 0 {
			p.AcceptanceTimeout = cfg.AcceptanceTimeout
		}
	}
	return p
}

// RetryHandoffDirection is one allowed cold-start redispatch, from the
// previous attempt's configured runner to the next attempt's runner.
// Identifiers are channel runner names, not model names.
type RetryHandoffDirection struct {
	From string
	To   string
}

// RetryHandoffConfig lists the only runner pairs that may receive a summary.
// There is no global enable. A zero config injects nothing.
type RetryHandoffConfig struct {
	Directions []RetryHandoffDirection
}

// Allows reports whether a summary may move from one configured runner to another.
// The match is exact and directional. The reverse pair is a different direction.
func (c RetryHandoffConfig) Allows(from, to string) bool {
	if from == "" || to == "" {
		return false
	}
	for _, direction := range c.Directions {
		if direction.From == from && direction.To == to {
			return true
		}
	}
	return false
}

// Frozen-diff gap names recorded on a blocked review. They are data, not verdicts.
const (
	FrozenDiffCandidateHeadEmpty      = "candidate_head_empty"
	FrozenDiffCandidateHeadInvalid    = "candidate_head_invalid"
	FrozenDiffCandidateHeadMismatch   = "candidate_head_mismatch"
	FrozenDiffRecordedBaseEmpty       = "recorded_base_empty"
	FrozenDiffRecordedBaseInvalid     = "recorded_base_invalid"
	FrozenDiffRecordedBaseNotAncestor = "recorded_base_not_ancestor"
	FrozenDiffRecordedBaseMismatch    = "recorded_base_mismatch"
)

// DefaultConfig returns the design defaults. Research is one quarter of design.
func DefaultConfig() Config {
	design := model.Budget{SoftTokens: defaultDesignSoft, HardTokens: defaultDesignHard}
	cfg := Config{
		ReworkLimit:        2,
		TransportRetries:   2,
		RetryBackoff:       30 * time.Second,
		BreakerConsecutive: 3,
		BreakerSameError:   2,
		BreakerRepair:      2,
		BreakerStall:       6 * time.Hour,
		BreakerSpend:       defaultStallSpend,
		Budgets:            map[model.CardKind]model.Budget{},

		SubscriptionRouting: defaultSubscriptionRouting(),
		ScheduledJobs:       defaultScheduledJobs(),
	}
	for _, kind := range model.AllCardKinds() {
		cfg.Budgets[kind] = design
	}
	cfg.Budgets[model.KindResearch] = quarter(design)
	return cfg
}

func quarter(b model.Budget) model.Budget {
	return model.Budget{SoftTokens: b.SoftTokens / 4, HardTokens: b.HardTokens / 4}
}

// BudgetFor returns the configured default for kind.
func (c Config) BudgetFor(kind model.CardKind) model.Budget {
	if b, ok := c.Budgets[kind]; ok {
		return b
	}
	if kind == model.KindResearch {
		if d, ok := c.Budgets[model.KindDesign]; ok {
			return quarter(d)
		}
	}
	if d, ok := c.Budgets[model.KindDesign]; ok {
		return d
	}
	return model.Budget{SoftTokens: defaultDesignSoft, HardTokens: defaultDesignHard}
}

// A nil map means config.json is absent, so the first activation can publish
// with os.Link instead of replacing a file created concurrently. An empty map
// is an empty or whitespace-only file: it loads as defaults, and writers must
// leave those bytes untouched.
func readConfigTop(home string) (map[string]json.RawMessage, error) {
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config.json unreadable: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil || top == nil {
		return nil, fmt.Errorf("config.json unparsable")
	}
	return top, nil
}

// LoadConfig reads config.json and local workflows afresh, even in a
// workflow-only home. Invalid settings are reported as warnings.
func LoadConfig(home string) Config {
	if home == "" {
		return DefaultConfig()
	}
	top, err := readConfigTop(home)
	if err != nil {
		cfg := DefaultConfig()
		cfg.Warnings = append(cfg.Warnings, err.Error())
		return cfg
	}
	return configFromTop(home, top)
}

func configFromTop(home string, top map[string]json.RawMessage) Config {
	cfg := DefaultConfig()
	if err := applyDispatchProfiles(&cfg, home, top); err != nil {
		cfg.Warnings = append(cfg.Warnings, err.Error())
	}
	if len(top) == 0 {
		return cfg
	}
	for key := range top {
		if !knownTop(key) {
			cfg.Warnings = append(cfg.Warnings, "unknown config key "+key)
		}
	}
	applyNotify(&cfg, top)
	applyUnknownQuota(&cfg, top["unknown_quota"])
	applyChannelBilling(&cfg, top["channel_billing"])
	applyChannelSpeedArgs(&cfg, top["channel_speed_args"])
	applyObjectiveCompletion(&cfg, top["objective_completion"])
	applySubscriptionRouting(&cfg, top["subscription_routing"])
	applyReviewModelSelection(&cfg, top["review_model_selection"])
	applyDeduplicateAppendedTest(&cfg, top["deduplicate_appended_test"])
	applyBlockedReviewRecovery(&cfg, top["blocked_review_recovery"])
	applyScheduledJobs(&cfg, top["scheduled_jobs"])
	raw, ok := top["loop"]
	if !ok {
		return cfg
	}
	var loop map[string]json.RawMessage
	if err := json.Unmarshal(raw, &loop); err != nil {
		cfg.Warnings = append(cfg.Warnings, "loop config unparsable")
		return cfg
	}
	known := map[string]bool{
		"rework_limit": true, "transport_retries": true, "retry_backoff_seconds": true,
		"objective_acceptance_backoff_seconds": true,
		"breaker_consecutive":                  true, "breaker_same_error": true, "breaker_repair": true,
		"breaker_stall_hours": true, "breaker_spend_tokens": true, "budgets": true,
		"retry_handoff": true, "max_nodes": true,
	}
	for key := range loop {
		if !known[key] {
			cfg.Warnings = append(cfg.Warnings, "unknown loop key "+key)
		}
	}
	applyRetryHandoff(&cfg, loop["retry_handoff"])
	if n, ok := intFrom(loop, "rework_limit"); ok && n > 0 {
		cfg.ReworkLimit = n
	}
	if n, ok := intFrom(loop, "transport_retries"); ok && n > 0 {
		cfg.TransportRetries = n
	}
	if n, ok := intFrom(loop, "retry_backoff_seconds"); ok && n >= 0 {
		cfg.RetryBackoff = time.Duration(n) * time.Second
	}
	if n, ok := intFrom(loop, "objective_acceptance_backoff_seconds"); ok && n >= 0 {
		cfg.ObjectiveAcceptanceBackoff = time.Duration(n) * time.Second
	}
	if n, ok := intFrom(loop, "breaker_consecutive"); ok && n > 0 {
		cfg.BreakerConsecutive = n
	}
	if n, ok := intFrom(loop, "breaker_same_error"); ok && n > 0 {
		cfg.BreakerSameError = n
	}
	if n, ok := intFrom(loop, "breaker_repair"); ok && n > 0 {
		cfg.BreakerRepair = n
	}
	if n, ok := intFrom(loop, "breaker_stall_hours"); ok {
		if n <= 0 {
			cfg.BreakerStall = 0
		} else {
			cfg.BreakerStall = time.Duration(n) * time.Hour
		}
	}
	if n, ok := int64From(loop, "breaker_spend_tokens"); ok {
		cfg.BreakerSpend = n
	}
	if n, ok := intFrom(loop, "max_nodes"); ok && n > 0 {
		cfg.MaxNodes = n
	}
	budgetsRaw, ok := loop["budgets"]
	if !ok {
		return cfg
	}
	var budgets map[string]json.RawMessage
	if err := json.Unmarshal(budgetsRaw, &budgets); err != nil {
		cfg.Warnings = append(cfg.Warnings, "budgets unparsable")
		return cfg
	}
	designSet := false
	researchSet := false
	for key, raw := range budgets {
		kind := model.CardKind(key)
		if !kindKnown(kind) {
			cfg.Warnings = append(cfg.Warnings, "unknown budget kind "+key)
			continue
		}
		var b model.Budget
		if err := json.Unmarshal(raw, &b); err != nil {
			cfg.Warnings = append(cfg.Warnings, "budget "+key+" unparsable")
			continue
		}
		cfg.Budgets[kind] = b
		if kind == model.KindDesign {
			designSet = true
		}
		if kind == model.KindResearch {
			researchSet = true
		}
	}
	if designSet && !researchSet {
		cfg.Budgets[model.KindResearch] = quarter(cfg.Budgets[model.KindDesign])
	}
	return cfg
}

func applyNotify(cfg *Config, top map[string]json.RawMessage) {
	raw, ok := top["notify"]
	if !ok {
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		cfg.Warnings = append(cfg.Warnings, "notify config unparsable")
		return
	}
	for key := range body {
		if key != "fallback" && key != "receivers" {
			cfg.Warnings = append(cfg.Warnings, "unknown notify key "+key)
		}
	}
	fb, ok := body["fallback"]
	if !ok {
		return
	}
	var dest string
	if err := json.Unmarshal(fb, &dest); err != nil {
		cfg.Warnings = append(cfg.Warnings, "notify.fallback unparsable")
		return
	}
	cfg.NotifyFallback = strings.TrimSpace(dest)
}

// applyDeduplicateAppendedTest reads the home-level equivalent of a project
// opt-in. A projects-table column would be a schema migration for one bool,
// so the switch lives in the existing config.json loader. Absent, empty, or
// unparsable values stay off.
func applyDeduplicateAppendedTest(cfg *Config, raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var enabled bool
	if err := json.Unmarshal(raw, &enabled); err != nil {
		cfg.Warnings = append(cfg.Warnings, "deduplicate_appended_test unparsable")
		return
	}
	cfg.DeduplicateAppendedTest = enabled
}

// applyRetryHandoff accepts only an explicit direction list. Absent, empty,
// null, and every other shape leave the whitelist empty. A boolean or a
// global "on" does not enable every pair.
func applyRetryHandoff(cfg *Config, raw json.RawMessage) {
	raw = bytesTrim(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc struct {
		Directions []json.RawMessage `json:"directions"`
	}
	if err := dec.Decode(&doc); err != nil || dec.More() {
		cfg.Warnings = append(cfg.Warnings, "retry_handoff invalid")
		return
	}
	if doc.Directions == nil {
		return
	}
	directions := make([]RetryHandoffDirection, 0, len(doc.Directions))
	for _, item := range doc.Directions {
		itemDec := json.NewDecoder(bytes.NewReader(item))
		itemDec.DisallowUnknownFields()
		var direction struct {
			From string `json:"from"`
			To   string `json:"to"`
		}
		if err := itemDec.Decode(&direction); err != nil || itemDec.More() || !retryRunnerID(direction.From) || !retryRunnerID(direction.To) {
			cfg.Warnings = append(cfg.Warnings, "retry_handoff invalid")
			return
		}
		directions = append(directions, RetryHandoffDirection{From: direction.From, To: direction.To})
	}
	cfg.RetryHandoff.Directions = directions
}

func retryRunnerID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// applyBlockedReviewRecovery enables the recovery path only for the exact
// string "on". Absent, empty, and every other value leave review and merge
// behavior unchanged.
func applyBlockedReviewRecovery(cfg *Config, raw json.RawMessage) {
	if len(bytesTrim(raw)) == 0 || string(bytesTrim(raw)) == "null" {
		return
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		cfg.Warnings = append(cfg.Warnings, "blocked_review_recovery unparsable")
		return
	}
	cfg.BlockedReviewRecovery = value == "on"
}

func applyUnknownQuota(cfg *Config, raw json.RawMessage) {
	if len(bytesTrim(raw)) == 0 || string(bytesTrim(raw)) == "null" {
		return
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil {
		cfg.Warnings = append(cfg.Warnings, "unknown_quota unparsable")
		return
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", "auto", "exclude", "allow":
		cfg.UnknownQuota = mode
	default:
		cfg.Warnings = append(cfg.Warnings, "unknown_quota invalid: "+mode)
	}
}

func applyChannelBilling(cfg *Config, raw json.RawMessage) {
	if len(bytesTrim(raw)) == 0 || string(bytesTrim(raw)) == "null" {
		return
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		cfg.Warnings = append(cfg.Warnings, "channel_billing unparsable")
		return
	}
	if len(m) == 0 {
		return
	}
	out := make(map[string]string, len(m))
	for chID, mode := range m {
		chID = strings.TrimSpace(chID)
		mode = strings.ToLower(strings.TrimSpace(mode))
		if chID == "" {
			continue
		}
		if mode != "subscription" && mode != "metered_api" {
			cfg.Warnings = append(cfg.Warnings, "channel_billing invalid for "+chID+": "+mode)
			continue
		}
		out[chID] = mode
	}
	if len(out) > 0 {
		cfg.ChannelBilling = out
	}
}

func applyObjectiveCompletion(cfg *Config, raw json.RawMessage) {
	if len(bytesTrim(raw)) == 0 || string(bytesTrim(raw)) == "null" {
		return
	}
	var section struct {
		Projects map[string]struct {
			Integration       string `json:"integration"`
			PrimaryBranch     string `json:"primary_branch"`
			AcceptanceTimeout string `json:"acceptance_timeout"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(raw, &section); err != nil {
		cfg.Warnings = append(cfg.Warnings, "objective_completion unparsable")
		return
	}
	if len(section.Projects) == 0 {
		return
	}
	out := make(map[string]ProjectCompletionConfig, len(section.Projects))
	for projectID, rawProj := range section.Projects {
		projectID = strings.TrimSpace(projectID)
		if projectID == "" {
			continue
		}
		pc := ProjectCompletionConfig{
			Integration:       CompletionIntegrationManual,
			PrimaryBranch:     strings.TrimSpace(rawProj.PrimaryBranch),
			AcceptanceTimeout: DefaultObjectiveAcceptanceTimeout,
		}
		mode := strings.ToLower(strings.TrimSpace(rawProj.Integration))
		switch mode {
		case "", CompletionIntegrationManual:
			pc.Integration = CompletionIntegrationManual
		case CompletionIntegrationAutoAfterApproval:
			pc.Integration = CompletionIntegrationAutoAfterApproval
		default:
			cfg.Warnings = append(cfg.Warnings, "objective_completion.projects."+projectID+".integration invalid: "+mode)
			pc.Integration = CompletionIntegrationManual
		}
		if rawTimeout := strings.TrimSpace(rawProj.AcceptanceTimeout); rawTimeout != "" {
			d, err := time.ParseDuration(rawTimeout)
			if err != nil || d <= 0 {
				cfg.Warnings = append(cfg.Warnings, "objective_completion.projects."+projectID+".acceptance_timeout invalid: "+rawTimeout)
			} else {
				pc.AcceptanceTimeout = d
			}
		}
		out[projectID] = pc
	}
	if len(out) > 0 {
		cfg.ObjectiveCompletion.Projects = out
	}
}

func applyChannelSpeedArgs(cfg *Config, raw json.RawMessage) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var parsed runner.ChannelSpeedArgs
	if err := json.Unmarshal(raw, &parsed); err != nil {
		cfg.Warnings = append(cfg.Warnings, "invalid channel_speed_args")
		return
	}
	clean, warnings := runner.SanitizeChannelSpeedArgs(parsed)
	cfg.ChannelSpeedArgs = clean
	cfg.Warnings = append(cfg.Warnings, warnings...)
}

func knownTop(key string) bool {
	switch key {
	case "active_profile", "dispatch_profiles":
		return true
	case "loop", "positioning", "engines", "unknown_quota", "channel_billing", "channel_speed_args", "objective_completion", "host", "notify", "backups_dir", "attempts_dir", "scratch_dir", "subscription_routing", "deduplicate_appended_test", "blocked_review_recovery", "incremental_review_admission", "scheduled_jobs", "review_model_selection", "sandbox":
		return true
	default:
		return false
	}
}

func kindKnown(kind model.CardKind) bool {
	for _, k := range model.AllCardKinds() {
		if k == kind {
			return true
		}
	}
	return false
}

func intFrom(m map[string]json.RawMessage, key string) (int, bool) {
	n, ok := int64From(m, key)
	return int(n), ok
}

func int64From(m map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := m[key]
	if !ok {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, false
	}
	return n, true
}

func bytesTrim(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// AttemptFact is one attempt used by breaker evaluation.
type AttemptFact struct {
	ID       string
	Card     string
	Kind     model.CardKind
	Outcome  model.Outcome
	Class    model.ErrorClass
	Excerpt  string
	Tokens   int64
	At       time.Time
	RepairOf string
}

// NodeCard is the card status breaker evaluation needs.
type NodeCard struct {
	ID     string
	Status model.CardStatus
	Latest time.Time
}

// BreakerInput is one node's breaker check.
// MergeAt is the known stall clock: the latest own merge_success on the node once every current merged card has one. Status does not drop a newer event. Zero means the node has no merge_success, so the stall uses the first attempt.
// MergeUnknown stays set while any merged card has no merge-success time of its own. Another card's event does not clear it.
type BreakerInput struct {
	Attempts     []AttemptFact
	Cards        []NodeCard
	Spend        int64
	Now          time.Time
	Config       Config
	MergeAt      time.Time
	MergeUnknown bool
}

// EvaluateBreaker reports the first matching design §6.5 condition.
func EvaluateBreaker(in BreakerInput) (string, bool) {
	cfg := in.Config
	if cfg.BreakerConsecutive <= 0 {
		cfg.BreakerConsecutive = 3
	}
	if cfg.BreakerSameError <= 0 {
		cfg.BreakerSameError = 2
	}
	if cfg.BreakerRepair <= 0 {
		cfg.BreakerRepair = 2
	}
	facts := append([]AttemptFact{}, in.Attempts...)
	sortFacts(facts)
	if n := trailingFailures(facts); n >= cfg.BreakerConsecutive {
		return fmt.Sprintf("consecutive failures %d", n), true
	}
	if sig, n := repeatedSignature(facts, cfg.BreakerSameError); n >= cfg.BreakerSameError {
		return "repeated error " + sig, true
	}
	if parent, n := repairStreak(facts, cfg.BreakerRepair); n >= cfg.BreakerRepair {
		return fmt.Sprintf("repair streak %d on %s", n, parent), true
	}
	if stalled(in, cfg) {
		return model.StallBreakerReason, true
	}
	return "", false
}

func sortFacts(facts []AttemptFact) {
	for i := 1; i < len(facts); i++ {
		j := i
		for j > 0 && factBefore(facts[j], facts[j-1]) {
			facts[j], facts[j-1] = facts[j-1], facts[j]
			j--
		}
	}
}

func factBefore(a, b AttemptFact) bool {
	if a.At.Equal(b.At) {
		return a.ID < b.ID
	}
	if a.At.IsZero() {
		return false
	}
	if b.At.IsZero() {
		return true
	}
	return a.At.Before(b.At)
}

func trailingFailures(facts []AttemptFact) int {
	n := 0
	for i := len(facts) - 1; i >= 0; i-- {
		if !countsAsFailure(facts[i].Outcome) {
			if facts[i].Outcome == model.OutcomePassed {
				break
			}
			continue
		}
		n++
	}
	return n
}

func countsAsFailure(outcome model.Outcome) bool {
	switch outcome {
	case model.OutcomeTestsFailed, model.OutcomeNoOutput, model.OutcomeResultUnparsable,
		model.OutcomePermissionDenied, model.OutcomeRefusal, model.OutcomeBudgetLimited, model.OutcomeViolation:
		return true
	default:
		return false
	}
}

func repeatedSignature(facts []AttemptFact, threshold int) (string, int) {
	counts := map[string]int{}
	bestN := 0
	best := ""
	for _, fact := range facts {
		if fact.Outcome == "" || fact.Outcome == model.OutcomePassed {
			continue
		}
		sig := signature(fact)
		if sig == "" {
			continue
		}
		counts[sig]++
		if counts[sig] > bestN || (counts[sig] == bestN && sig < best) {
			bestN = counts[sig]
			best = sig
		}
	}
	if bestN < threshold {
		return "", bestN
	}
	return best, bestN
}

func signature(fact AttemptFact) string {
	text := strings.ToLower(strings.Join(strings.Fields(fact.Excerpt), " "))
	if text != "" {
		return text
	}
	return string(fact.Class)
}

func repairStreak(facts []AttemptFact, threshold int) (string, int) {
	groups := map[string][]AttemptFact{}
	for _, fact := range facts {
		if fact.Kind != model.KindRepair {
			continue
		}
		parent := fact.RepairOf
		if parent == "" {
			parent = fact.Card
		}
		groups[parent] = append(groups[parent], fact)
	}
	bestParent := ""
	bestN := 0
	for parent, list := range groups {
		sortFacts(list)
		n := 0
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Outcome == model.OutcomePassed {
				break
			}
			if list[i].Outcome != model.OutcomeTestsFailed {
				continue
			}
			n++
		}
		if n > bestN {
			bestN = n
			bestParent = parent
		}
	}
	if bestN < threshold {
		return "", bestN
	}
	return bestParent, bestN
}

func stalled(in BreakerInput, cfg Config) bool {
	if cfg.BreakerStall <= 0 || cfg.BreakerSpend <= 0 || in.Spend <= cfg.BreakerSpend {
		return false
	}
	// A merged card with no merge_success has no clock. Do not treat that as
	// "never merged" and do not stall.
	if in.MergeUnknown {
		return false
	}
	var first time.Time
	for _, fact := range in.Attempts {
		if fact.At.IsZero() {
			continue
		}
		if first.IsZero() || fact.At.Before(first) {
			first = fact.At
		}
	}
	// A merge-success time is the stall clock, the latest when several exist.
	// A node that has never merged uses the first attempt.
	anchor := first
	if !in.MergeAt.IsZero() {
		anchor = in.MergeAt
	}
	if anchor.IsZero() || in.Now.IsZero() {
		return false
	}
	return in.Now.Sub(anchor) >= cfg.BreakerStall
}

// SoftHit reports spend at or above 80% of a configured soft line.
func SoftHit(spend, soft int64) bool {
	if soft <= 0 {
		return false
	}
	return spend*5 >= soft*4
}

// HardHit reports spend at or above a configured hard line.
func HardHit(spend, hard int64) bool {
	if hard <= 0 {
		return false
	}
	return spend >= hard
}

// TerminalCard is a status that no longer advances for replan or breaker pause.
func TerminalCard(status model.CardStatus) bool {
	switch status {
	case model.CardMerged, model.CardDone, model.CardFailed, model.CardCanceled, model.CardNeedsInput:
		return true
	default:
		return false
	}
}
