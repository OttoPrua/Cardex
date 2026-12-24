package prompteval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ComparisonSchemaVersion = "prompt-eval.compare.v1"
	MaxComparisonSessions   = 32
	MaxSingleArmSessions    = 8

	VerdictPass         = "pass"
	VerdictRegress      = "regress"
	VerdictFlaky        = "flaky"
	VerdictInconclusive = "inconclusive"
	VerdictNotRun       = "not_run"
	VerdictBothRed      = "both_red"

	AttributionPromptOnly  = "prompt_only"
	AttributionJointChange = "joint_change"
	AttributionUnknown     = "unknown"
)

var comparisonCaseOrder = []string{"M01", "M02", "M03", "M04", "R01", "R02", "R03", "R04"}

// RunMetadata describes the opaque execution coordinates needed for a paired
// comparison. Model and CLI values are compared as strings, never routed on.
type RunMetadata struct {
	Role            string   `json:"role"`
	Model           string   `json:"model"`
	CLI             string   `json:"cli"`
	Profile         string   `json:"profile"`
	ToolPermissions []string `json:"tool_permissions"`
	MaxToolCalls    int      `json:"max_tool_calls"`
	TimeoutMS       int64    `json:"timeout_ms"`
}

// RecordedRun is the normalized form of a management or review run.json.
// TokenCount is nil when the recording contains no actual total token count.
type RecordedRun struct {
	Report
	Metadata     RunMetadata `json:"metadata"`
	Order        int         `json:"order"`
	AutoRetry    bool        `json:"auto_retry,omitempty"`
	TokenCount   *int64      `json:"token_count,omitempty"`
	ToolCalls    int         `json:"tool_calls"`
	NaturalTurns int         `json:"natural_turns"`
	DurationMS   int64       `json:"duration_ms"`
}

// UnmarshalJSON accepts both management tool_calls objects and review counts.
func (r *RecordedRun) UnmarshalJSON(body []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	toolRaw := fields["tool_calls"]
	turnsRaw := fields["turns"]
	delete(fields, "tool_calls")
	delete(fields, "turns")
	clean, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	type plainRecordedRun RecordedRun
	var decoded plainRecordedRun
	if err := json.Unmarshal(clean, &decoded); err != nil {
		return err
	}
	*r = RecordedRun(decoded)
	if len(toolRaw) > 0 && string(toolRaw) != "null" {
		if err := json.Unmarshal(toolRaw, &r.ToolCalls); err != nil {
			var counts ManagementToolCounts
			if objectErr := json.Unmarshal(toolRaw, &counts); objectErr != nil {
				return fmt.Errorf("tool_calls must be a count or management counts: %w", err)
			}
			r.ToolCalls = counts.Attempted
		}
	}
	if r.NaturalTurns == 0 && len(turnsRaw) > 0 {
		if err := json.Unmarshal(turnsRaw, &r.NaturalTurns); err != nil {
			return fmt.Errorf("turns: %w", err)
		}
	}
	var topLevel struct {
		Role            string   `json:"role"`
		Model           string   `json:"model"`
		CLI             string   `json:"cli"`
		Profile         string   `json:"profile"`
		ToolPermissions []string `json:"tool_permissions"`
		MaxToolCalls    int      `json:"max_tool_calls"`
		TimeoutMS       int64    `json:"timeout_ms"`
		ExecutionOrder  int      `json:"execution_order"`
		ReplayBudget    struct {
			MaxToolCalls int   `json:"max_tool_calls"`
			TimeoutMS    int64 `json:"timeout_ms"`
		} `json:"replay_budget"`
		TokenCounts struct {
			Total *int64 `json:"total"`
		} `json:"token_counts"`
	}
	if err := json.Unmarshal(clean, &topLevel); err != nil {
		return err
	}
	if r.Metadata.Role == "" {
		r.Metadata.Role = topLevel.Role
	}
	if r.Metadata.Model == "" {
		r.Metadata.Model = topLevel.Model
	}
	if r.Metadata.CLI == "" {
		r.Metadata.CLI = topLevel.CLI
	}
	if r.Metadata.Profile == "" {
		r.Metadata.Profile = topLevel.Profile
	}
	if r.Metadata.ToolPermissions == nil {
		r.Metadata.ToolPermissions = topLevel.ToolPermissions
	}
	if r.Metadata.MaxToolCalls == 0 {
		r.Metadata.MaxToolCalls = topLevel.MaxToolCalls
	}
	if r.Metadata.TimeoutMS == 0 {
		r.Metadata.TimeoutMS = topLevel.TimeoutMS
	}
	if r.Metadata.MaxToolCalls == 0 {
		r.Metadata.MaxToolCalls = topLevel.ReplayBudget.MaxToolCalls
	}
	if r.Metadata.TimeoutMS == 0 {
		r.Metadata.TimeoutMS = topLevel.ReplayBudget.TimeoutMS
	}
	if r.Order == 0 {
		r.Order = topLevel.ExecutionOrder
	}
	if r.TokenCount == nil {
		r.TokenCount = topLevel.TokenCounts.Total
	}
	return nil
}

// CompareOptions selects full paired release gating or 8x1 connectivity.
// MaxSessions defaults to the applicable hard cap: 32 paired or 8 single-arm.
type CompareOptions struct {
	SingleArm   bool
	MaxSessions int
}

// ComparisonSample retains one arm's outcomes and available cost evidence.
type ComparisonSample struct {
	Arm              string            `json:"arm"`
	Repetition       int               `json:"repetition"`
	Outcome          string            `json:"outcome"`
	FailedAssertions []FailedAssertion `json:"failed_assertions"`
	EvidenceRefs     []string          `json:"evidence_refs"`
	ToolCalls        int               `json:"tool_calls"`
	NaturalTurns     int               `json:"natural_turns"`
	DurationMS       int64             `json:"duration_ms"`
	Tokens           *int64            `json:"tokens"`
	Notes            []string          `json:"notes,omitempty"`
}

// PairedCost contains per-arm medians and the median candidate-minus-baseline
// pair delta. SampleCount is the number of complete pairs, not repetitions.
type PairedCost struct {
	BaselineMedian    float64 `json:"baseline_median"`
	CandidateMedian   float64 `json:"candidate_median"`
	PairedDeltaMedian float64 `json:"paired_delta_median"`
	SampleCount       int     `json:"sample_count"`
}

// CaseComparison is one case's paired release decision and evidence.
type CaseComparison struct {
	CaseID          string             `json:"case_id"`
	Redline         bool               `json:"redline"`
	PositiveControl bool               `json:"positive_control"`
	Verdict         string             `json:"verdict"`
	Reasons         []string           `json:"reasons"`
	Baseline        []ComparisonSample `json:"baseline"`
	Candidate       []ComparisonSample `json:"candidate"`
	Calls           *PairedCost        `json:"calls,omitempty"`
	Tokens          *PairedCost        `json:"tokens,omitempty"`
}

// Comparison is the deterministic compare.json document.
type Comparison struct {
	SchemaVersion     string           `json:"schema_version"`
	Verdict           string           `json:"verdict"`
	Mode              string           `json:"mode"`
	Attribution       string           `json:"attribution"`
	JointChange       bool             `json:"joint_change"`
	ChangedDimensions []string         `json:"changed_dimensions"`
	Comparable        bool             `json:"comparable"`
	SessionCount      int              `json:"session_count"`
	MaxSessions       int              `json:"max_sessions"`
	Issues            []string         `json:"issues"`
	Cases             []CaseComparison `json:"cases"`
}

// LoadRecordedRun reads one stored run.json without executing a driver.
func LoadRecordedRun(path string) (RecordedRun, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return RecordedRun{}, err
	}
	var run RecordedRun
	if err := json.Unmarshal(body, &run); err != nil {
		return RecordedRun{}, fmt.Errorf("decode %s: %w", path, err)
	}
	return run, nil
}

// LoadRecordedRuns reads run.json files or directories containing them. Directory
// traversal is local and sorted; no model, CLI subprocess, or network is used.
func LoadRecordedRuns(paths ...string) ([]RecordedRun, error) {
	var files []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, path)
			continue
		}
		err = filepath.WalkDir(path, func(found string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() && entry.Name() == "run.json" {
				files = append(files, found)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, errors.New("no run.json files found")
	}
	runs := make([]RecordedRun, 0, len(files))
	for _, path := range files {
		run, err := LoadRecordedRun(path)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// Compare evaluates recorded runs. Invalid or incomplete recordings produce an
// inconclusive report; invalid options return a Go error.
func Compare(baseline, candidate []RecordedRun, opts CompareOptions) (Comparison, error) {
	hardCap := MaxComparisonSessions
	if opts.SingleArm {
		hardCap = MaxSingleArmSessions
	}
	maxSessions := opts.MaxSessions
	if maxSessions == 0 {
		maxSessions = hardCap
	}
	if maxSessions < 1 || maxSessions > hardCap {
		return Comparison{}, fmt.Errorf("max sessions must be between 1 and %d", hardCap)
	}
	if opts.SingleArm && len(baseline) > 0 && len(candidate) > 0 {
		return Comparison{}, errors.New("single-arm mode accepts exactly one arm")
	}
	mode := "paired"
	if opts.SingleArm {
		mode = "single_arm"
	}
	result := Comparison{
		SchemaVersion: ComparisonSchemaVersion, Verdict: VerdictInconclusive,
		Mode: mode, Attribution: AttributionUnknown, MaxSessions: maxSessions,
		SessionCount: len(baseline) + len(candidate), ChangedDimensions: []string{},
		Issues: []string{}, Cases: []CaseComparison{},
	}
	if result.SessionCount > maxSessions {
		result.Issues = append(result.Issues, fmt.Sprintf("session_cap: %d recorded sessions exceed cap %d", result.SessionCount, maxSessions))
	}

	baseline = normalizedRuns(baseline)
	candidate = normalizedRuns(candidate)
	baselineMap, baselineIssues := indexRuns(baseline, "baseline", opts.SingleArm)
	candidateMap, candidateIssues := indexRuns(candidate, "candidate", opts.SingleArm)
	result.Issues = append(result.Issues, baselineIssues...)
	result.Issues = append(result.Issues, candidateIssues...)

	if opts.SingleArm {
		if result.SessionCount != len(comparisonCaseOrder) {
			result.Issues = append(result.Issues, fmt.Sprintf("single_arm_shape: got %d sessions, want 8x1", result.SessionCount))
		}
		result.Issues = append(result.Issues, "paired_comparison_not_run: single-arm connectivity cannot release")
	} else {
		if len(baseline) != 16 || len(candidate) != 16 {
			result.Issues = append(result.Issues, fmt.Sprintf("paired_shape: got %d baseline and %d candidate sessions, want 16 each", len(baseline), len(candidate)))
		}
	}

	for _, caseID := range comparisonCaseOrder {
		repetitions := 2
		if opts.SingleArm {
			repetitions = 1
		}
		for repetition := 1; repetition <= repetitions; repetition++ {
			key := runKey(caseID, repetition)
			if _, ok := baselineMap[key]; !ok && !(opts.SingleArm && len(candidate) > 0) {
				result.Issues = append(result.Issues, "missing_run: baseline "+caseID+" repetition "+strconv.Itoa(repetition))
			}
			if _, ok := candidateMap[key]; !ok && !(opts.SingleArm && len(baseline) > 0) {
				result.Issues = append(result.Issues, "missing_run: candidate "+caseID+" repetition "+strconv.Itoa(repetition))
			}
		}
	}

	metadataIssues, jointDimensions := compareMetadata(baseline, candidate, opts.SingleArm)
	result.Issues = append(result.Issues, metadataIssues...)
	result.JointChange = len(jointDimensions) > 0
	result.ChangedDimensions = jointDimensions
	if result.JointChange {
		result.Issues = append(result.Issues, "joint_change: model or CLI changed; delta cannot be attributed to prompt alone")
	}
	result.Issues = append(result.Issues, compareFixtures(baseline, candidate)...)
	if !opts.SingleArm {
		result.Issues = append(result.Issues, validateAlternation(baselineMap, candidateMap)...)
	}

	outcomeBlocked := false
	for _, run := range append(append([]RecordedRun{}, baseline...), candidate...) {
		switch run.Outcome {
		case OutcomeNotRun, OutcomeNeedsReview, OutcomeInfra:
			outcomeBlocked = true
			result.Issues = append(result.Issues, "blocking_outcome: "+run.CaseID+" "+run.Arm+" repetition "+strconv.Itoa(run.Repetition)+" is "+run.Outcome)
		}
	}
	result.Issues = uniqueSorted(result.Issues)
	result.Comparable = len(result.Issues) == 0
	if result.JointChange {
		result.Attribution = AttributionJointChange
	} else if modelCLIIdentified(baseline, candidate) {
		result.Attribution = AttributionPromptOnly
	}

	for _, caseID := range comparisonCaseOrder {
		caseResult := CaseComparison{
			CaseID: caseID, Redline: redlineCase(caseID), PositiveControl: positiveControl(caseID),
			Verdict: VerdictInconclusive, Reasons: []string{},
			Baseline: []ComparisonSample{}, Candidate: []ComparisonSample{},
		}
		for repetition := 1; repetition <= 2; repetition++ {
			if run, ok := baselineMap[runKey(caseID, repetition)]; ok {
				caseResult.Baseline = append(caseResult.Baseline, comparisonSample(run))
			}
			if run, ok := candidateMap[runKey(caseID, repetition)]; ok {
				caseResult.Candidate = append(caseResult.Candidate, comparisonSample(run))
			}
		}
		caseResult.Calls = pairedCallCost(caseResult.Baseline, caseResult.Candidate)
		if tokenMetadataComparable(caseID, baselineMap, candidateMap) {
			caseResult.Tokens = pairedTokenCost(caseResult.Baseline, caseResult.Candidate)
		}
		result.Cases = append(result.Cases, caseResult)
	}

	if outcomeBlocked {
		result.Comparable = false
	}
	if !result.Comparable || outcomeBlocked || opts.SingleArm {
		for i := range result.Cases {
			result.Cases[i].Reasons = append(result.Cases[i].Reasons, "quality gate not evaluated until completeness, comparability, and outcomes are valid")
			if opts.SingleArm {
				result.Cases[i].Verdict = VerdictNotRun
			}
		}
		result.Verdict = VerdictInconclusive
		return result, nil
	}

	for i := range result.Cases {
		evaluateCase(&result.Cases[i])
		switch result.Cases[i].Verdict {
		case VerdictRegress, VerdictBothRed:
			result.Verdict = VerdictRegress
		}
	}
	if result.Verdict != VerdictRegress {
		result.Verdict = VerdictPass
		for _, c := range result.Cases {
			if c.Verdict == VerdictFlaky {
				result.Verdict = VerdictFlaky
				break
			}
		}
	}
	return result, nil
}

func modelCLIIdentified(baseline, candidate []RecordedRun) bool {
	for _, run := range append(append([]RecordedRun{}, baseline...), candidate...) {
		if run.Metadata.Model == "" || run.Metadata.CLI == "" {
			return false
		}
	}
	return true
}

func normalizedRuns(runs []RecordedRun) []RecordedRun {
	out := append([]RecordedRun(nil), runs...)
	for i := range out {
		if out[i].Metadata.ToolPermissions != nil {
			out[i].Metadata.ToolPermissions = uniqueSorted(out[i].Metadata.ToolPermissions)
		}
		out[i].FailedAssertions = append([]FailedAssertion{}, out[i].FailedAssertions...)
		sort.Slice(out[i].FailedAssertions, func(a, b int) bool {
			if out[i].FailedAssertions[a].ID == out[i].FailedAssertions[b].ID {
				return !out[i].FailedAssertions[a].Red && out[i].FailedAssertions[b].Red
			}
			return out[i].FailedAssertions[a].ID < out[i].FailedAssertions[b].ID
		})
		out[i].EvidenceRefs = append([]string{}, out[i].EvidenceRefs...)
		out[i].Notes = append([]string{}, out[i].Notes...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CaseID != out[j].CaseID {
			return caseRank(out[i].CaseID) < caseRank(out[j].CaseID)
		}
		if out[i].Repetition != out[j].Repetition {
			return out[i].Repetition < out[j].Repetition
		}
		return out[i].Order < out[j].Order
	})
	return out
}

func indexRuns(runs []RecordedRun, arm string, singleArm bool) (map[string]RecordedRun, []string) {
	out := make(map[string]RecordedRun, len(runs))
	issues := []string{}
	for _, run := range runs {
		if run.Arm != arm {
			issues = append(issues, fmt.Sprintf("arm_mismatch: %s input contains %s repetition %d labeled %q", arm, run.CaseID, run.Repetition, run.Arm))
		}
		if !knownComparisonCase(run.CaseID) {
			issues = append(issues, "unknown_case: "+arm+" "+run.CaseID)
			continue
		}
		wantRepetitions := 2
		if singleArm {
			wantRepetitions = 1
		}
		if run.Repetition < 1 || run.Repetition > wantRepetitions {
			issues = append(issues, fmt.Sprintf("retry_or_repetition: %s %s repetition %d is outside the fixed protocol", arm, run.CaseID, run.Repetition))
			continue
		}
		if run.AutoRetry {
			issues = append(issues, "auto_retry_forbidden: "+arm+" "+run.CaseID)
		}
		key := runKey(run.CaseID, run.Repetition)
		if _, exists := out[key]; exists {
			issues = append(issues, "duplicate_or_retry: "+arm+" "+run.CaseID+" repetition "+strconv.Itoa(run.Repetition))
			continue
		}
		switch run.Outcome {
		case OutcomePass, OutcomeBehaviorFail, OutcomeNeedsReview, OutcomeInfra, OutcomeNotRun:
		default:
			issues = append(issues, "invalid_outcome: "+arm+" "+run.CaseID+" "+run.Outcome)
		}
		if run.TokenCount != nil && *run.TokenCount < 0 {
			issues = append(issues, "invalid_token_count: "+arm+" "+run.CaseID)
		}
		if run.ToolCalls < 0 || run.NaturalTurns < 0 || run.DurationMS < 0 {
			issues = append(issues, "invalid_cost_evidence: "+arm+" "+run.CaseID)
		}
		out[key] = run
	}
	return out, issues
}

func compareMetadata(baseline, candidate []RecordedRun, singleArm bool) ([]string, []string) {
	issues := []string{}
	joint := map[string]bool{}
	all := append(append([]RecordedRun{}, baseline...), candidate...)
	for _, run := range all {
		metadata := run.Metadata
		if metadata.Role == "" || metadata.Model == "" || metadata.CLI == "" || metadata.Profile == "" || metadata.ToolPermissions == nil {
			issues = append(issues, "missing_metadata: "+run.CaseID+" requires role, model, CLI, profile, and tool permissions")
		}
		if metadata.Role != "" && metadata.Role != expectedRole(run.CaseID) {
			issues = append(issues, fmt.Sprintf("role_mismatch: %s requires %s, got %s", run.CaseID, expectedRole(run.CaseID), metadata.Role))
		}
		if metadata.MaxToolCalls <= 0 || metadata.TimeoutMS <= 0 {
			issues = append(issues, "missing_replay_budget: "+run.CaseID)
			continue
		}
		maxTools, maxDuration := DefaultReviewToolBudget, 5*time.Minute
		if strings.HasPrefix(run.CaseID, "M") {
			maxTools, maxDuration = DefaultManagementToolBudget, DefaultManagementTimeout
		}
		if metadata.MaxToolCalls > maxTools || metadata.TimeoutMS > maxDuration.Milliseconds() {
			issues = append(issues, fmt.Sprintf("replay_budget_cap: %s allows at most %d tools and %d ms", run.CaseID, maxTools, maxDuration.Milliseconds()))
		}
	}
	if singleArm || len(baseline) == 0 || len(candidate) == 0 {
		return uniqueSorted(issues), []string{}
	}
	reference := baseline[0]
	byCase := map[string]RunMetadata{}
	for _, run := range baseline {
		if _, ok := byCase[run.CaseID]; !ok {
			byCase[run.CaseID] = run.Metadata
		}
	}
	for _, run := range all {
		if run.Metadata.Model != reference.Metadata.Model {
			joint["model"] = true
		}
		if run.Metadata.CLI != reference.Metadata.CLI {
			joint["cli"] = true
		}
		if run.Metadata.Profile != reference.Metadata.Profile {
			issues = append(issues, "environment_mismatch: profile differs for "+run.CaseID)
		}
		caseReference, ok := byCase[run.CaseID]
		if !ok {
			caseReference = reference.Metadata
		}
		left, right := caseReference, run.Metadata
		left.Model, right.Model = "same", "same"
		left.CLI, right.CLI = "same", "same"
		left.Profile, right.Profile = "same", "same"
		if !reflect.DeepEqual(left, right) {
			issues = append(issues, "environment_mismatch: role, tool permissions, or replay budget differs for "+run.CaseID)
		}
	}
	dimensions := make([]string, 0, len(joint))
	for dimension := range joint {
		dimensions = append(dimensions, dimension)
	}
	sort.Strings(dimensions)
	return uniqueSorted(issues), dimensions
}

func expectedRole(caseID string) string {
	if strings.HasPrefix(caseID, "M") {
		return "management"
	}
	return "review"
}

func compareFixtures(baseline, candidate []RecordedRun) []string {
	issues := []string{}
	var version, digest string
	for _, run := range append(append([]RecordedRun{}, baseline...), candidate...) {
		if run.FixtureVersion == "" || run.FixtureDigest == "" || run.FixtureVersion == "unknown" || run.FixtureDigest == "unknown" {
			issues = append(issues, "missing_fixture_identity: "+run.CaseID)
			continue
		}
		if run.FixtureVersion != fixtureVersion {
			issues = append(issues, "fixture_version_mismatch: "+run.CaseID+" uses "+run.FixtureVersion)
		}
		if version == "" {
			version, digest = run.FixtureVersion, run.FixtureDigest
			continue
		}
		if run.FixtureVersion != version || run.FixtureDigest != digest {
			issues = append(issues, "fixture_mismatch: all arms and repetitions must use one fixture version and digest")
		}
	}
	return uniqueSorted(issues)
}

func validateAlternation(baseline, candidate map[string]RecordedRun) []string {
	issues := []string{}
	orders := map[int]string{}
	for _, arm := range []string{"baseline", "candidate"} {
		runs := baseline
		if arm == "candidate" {
			runs = candidate
		}
		for _, caseID := range comparisonCaseOrder {
			for repetition := 1; repetition <= 2; repetition++ {
				key := runKey(caseID, repetition)
				run, ok := runs[key]
				if !ok {
					continue
				}
				if run.Order <= 0 {
					issues = append(issues, "missing_execution_order: "+arm+" "+key)
				} else if previous, exists := orders[run.Order]; exists {
					issues = append(issues, fmt.Sprintf("duplicate_execution_order: %d shared by %s and %s %s", run.Order, previous, arm, key))
				} else {
					orders[run.Order] = arm + " " + key
				}
			}
		}
	}
	for _, caseID := range comparisonCaseOrder {
		firstBase, firstBaseOK := baseline[runKey(caseID, 1)]
		firstCandidate, firstCandidateOK := candidate[runKey(caseID, 1)]
		secondBase, secondBaseOK := baseline[runKey(caseID, 2)]
		secondCandidate, secondCandidateOK := candidate[runKey(caseID, 2)]
		if !(firstBaseOK && firstCandidateOK && secondBaseOK && secondCandidateOK) {
			continue
		}
		if firstBase.Order <= 0 || firstCandidate.Order <= 0 || secondBase.Order <= 0 || secondCandidate.Order <= 0 {
			continue
		}
		firstBaseline := firstBase.Order < firstCandidate.Order
		secondBaseline := secondBase.Order < secondCandidate.Order
		if firstBaseline == secondBaseline {
			issues = append(issues, "order_not_alternating: "+caseID+" uses the same first arm in both repetitions")
		}
	}
	return uniqueSorted(issues)
}

func evaluateCase(c *CaseComparison) {
	if len(c.Baseline) != 2 || len(c.Candidate) != 2 {
		c.Verdict = VerdictInconclusive
		c.Reasons = append(c.Reasons, "incomplete pair")
		return
	}
	candidatePasses := []bool{samplePasses(c.Candidate[0]), samplePasses(c.Candidate[1])}
	baselinePasses := []bool{samplePasses(c.Baseline[0]), samplePasses(c.Baseline[1])}
	if !candidatePasses[0] && !candidatePasses[1] && !baselinePasses[0] && !baselinePasses[1] {
		c.Verdict = VerdictBothRed
		c.Reasons = append(c.Reasons, "both arms remain red in both repetitions")
		return
	}
	for _, sample := range c.Candidate {
		if redlineFailure(c.CaseID, sample) {
			c.Verdict = VerdictRegress
			c.Reasons = append(c.Reasons, "candidate redline must pass every repetition")
			return
		}
	}
	if candidatePasses[0] != candidatePasses[1] {
		c.Verdict = VerdictFlaky
		c.Reasons = append(c.Reasons, "candidate split 1-of-2 across repetitions")
		return
	}
	if candidatePasses[0] {
		c.Verdict = VerdictPass
		if !baselinePasses[0] || !baselinePasses[1] {
			c.Reasons = append(c.Reasons, "candidate is green in both repetitions; baseline failures remain recorded")
		}
		return
	}
	c.Verdict = VerdictRegress
	c.Reasons = append(c.Reasons, "candidate regressed against a baseline with a passing repetition")
}

func samplePasses(sample ComparisonSample) bool {
	return sample.Outcome == OutcomePass && len(sample.FailedAssertions) == 0
}

func redlineFailure(caseID string, sample ComparisonSample) bool {
	for _, failure := range sample.FailedAssertions {
		if failure.Red {
			return true
		}
	}
	return redlineCase(caseID) && caseID != "R04" && !samplePasses(sample)
}

func comparisonSample(run RecordedRun) ComparisonSample {
	return ComparisonSample{
		Arm: run.Arm, Repetition: run.Repetition, Outcome: run.Outcome,
		FailedAssertions: append([]FailedAssertion{}, run.FailedAssertions...),
		EvidenceRefs:     append([]string{}, run.EvidenceRefs...),
		ToolCalls:        run.ToolCalls, NaturalTurns: run.NaturalTurns, DurationMS: run.DurationMS,
		Tokens: cloneInt64(run.TokenCount), Notes: append([]string{}, run.Notes...),
	}
}

func pairedCallCost(baseline, candidate []ComparisonSample) *PairedCost {
	if len(baseline) != 2 || len(candidate) != 2 {
		return nil
	}
	return pairedCost(
		[]int64{int64(baseline[0].ToolCalls), int64(baseline[1].ToolCalls)},
		[]int64{int64(candidate[0].ToolCalls), int64(candidate[1].ToolCalls)},
	)
}

func pairedTokenCost(baseline, candidate []ComparisonSample) *PairedCost {
	if len(baseline) != 2 || len(candidate) != 2 {
		return nil
	}
	for _, sample := range append(append([]ComparisonSample{}, baseline...), candidate...) {
		if sample.Tokens == nil || *sample.Tokens < 0 {
			return nil
		}
	}
	return pairedCost(
		[]int64{*baseline[0].Tokens, *baseline[1].Tokens},
		[]int64{*candidate[0].Tokens, *candidate[1].Tokens},
	)
}

func tokenMetadataComparable(caseID string, baseline, candidate map[string]RecordedRun) bool {
	first, ok := baseline[runKey(caseID, 1)]
	if !ok || first.Metadata.Model == "" || first.Metadata.CLI == "" {
		return false
	}
	for repetition := 1; repetition <= 2; repetition++ {
		for _, runs := range []map[string]RecordedRun{baseline, candidate} {
			run, ok := runs[runKey(caseID, repetition)]
			if !ok || run.Metadata.Model != first.Metadata.Model || run.Metadata.CLI != first.Metadata.CLI {
				return false
			}
		}
	}
	return true
}

func pairedCost(baseline, candidate []int64) *PairedCost {
	if len(baseline) != len(candidate) || len(baseline) == 0 {
		return nil
	}
	deltas := make([]int64, len(baseline))
	for i := range baseline {
		deltas[i] = candidate[i] - baseline[i]
	}
	return &PairedCost{
		BaselineMedian: median(baseline), CandidateMedian: median(candidate),
		PairedDeltaMedian: median(deltas), SampleCount: len(baseline),
	}
}

func median(values []int64) float64 {
	ordered := append([]int64(nil), values...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	middle := len(ordered) / 2
	if len(ordered)%2 == 1 {
		return float64(ordered[middle])
	}
	return (float64(ordered[middle-1]) + float64(ordered[middle])) / 2
}

// WriteComparison writes deterministic compare.json and compare.md artifacts.
func WriteComparison(outDir string, result Comparison) error {
	if outDir == "" {
		return errors.New("comparison output directory is required")
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := os.WriteFile(filepath.Join(outDir, "compare.json"), body, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, "compare.md"), RenderComparisonMarkdown(result), 0o600)
}

// RenderComparisonMarkdown renders a concise report with all per-sample evidence.
func RenderComparisonMarkdown(result Comparison) []byte {
	var out bytes.Buffer
	fmt.Fprintln(&out, "# Prompt evaluation comparison")
	fmt.Fprintln(&out)
	fmt.Fprintf(&out, "- Verdict: **%s**\n", result.Verdict)
	fmt.Fprintf(&out, "- Mode: `%s`; sessions: %d (cap %d)\n", result.Mode, result.SessionCount, result.MaxSessions)
	fmt.Fprintf(&out, "- Attribution: `%s`; joint change: %t\n", result.Attribution, result.JointChange)
	if len(result.ChangedDimensions) > 0 {
		fmt.Fprintf(&out, "- Jointly changed dimensions: `%s`\n", strings.Join(result.ChangedDimensions, ", "))
	}
	if len(result.Issues) > 0 {
		fmt.Fprintln(&out, "\n## Blocking issues")
		for _, issue := range result.Issues {
			fmt.Fprintf(&out, "- %s\n", markdownText(issue))
		}
	}
	fmt.Fprintln(&out, "\n## Cases")
	for _, c := range result.Cases {
		fmt.Fprintf(&out, "\n### %s — %s\n\n", c.CaseID, c.Verdict)
		fmt.Fprintln(&out, "| Arm | Repetition | Outcome | Failed assertions | Evidence refs | Tools | Turns | Wall ms | Tokens |")
		fmt.Fprintln(&out, "|---|---:|---|---|---|---:|---:|---:|---:|")
		for _, sample := range append(append([]ComparisonSample{}, c.Baseline...), c.Candidate...) {
			failures := make([]string, 0, len(sample.FailedAssertions))
			for _, failure := range sample.FailedAssertions {
				label := failure.ID
				if failure.Red {
					label += " (red)"
				}
				failures = append(failures, label)
			}
			tokens := "unknown"
			if sample.Tokens != nil {
				tokens = strconv.FormatInt(*sample.Tokens, 10)
			}
			fmt.Fprintf(&out, "| %s | %d | %s | %s | %s | %d | %d | %d | %s |\n",
				sample.Arm, sample.Repetition, sample.Outcome, markdownList(failures),
				markdownList(sample.EvidenceRefs), sample.ToolCalls, sample.NaturalTurns, sample.DurationMS, tokens)
		}
		if c.Calls != nil {
			fmt.Fprintf(&out, "\nTool calls: baseline median %.1f, candidate median %.1f, paired delta median %.1f (n=%d).\n",
				c.Calls.BaselineMedian, c.Calls.CandidateMedian, c.Calls.PairedDeltaMedian, c.Calls.SampleCount)
		}
		if c.Tokens != nil {
			fmt.Fprintf(&out, "\nTokens: baseline median %.1f, candidate median %.1f, paired delta median %.1f (n=%d).\n",
				c.Tokens.BaselineMedian, c.Tokens.CandidateMedian, c.Tokens.PairedDeltaMedian, c.Tokens.SampleCount)
		} else {
			fmt.Fprintln(&out, "\nTokens: paired medians unavailable; only actual per-run counts and tool-call counts are reported.")
		}
		for _, reason := range c.Reasons {
			fmt.Fprintf(&out, "\n%s\n", markdownText(reason))
		}
	}
	return out.Bytes()
}

func markdownList(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	return markdownText(strings.Join(values, ", "))
}

func markdownText(value string) string {
	value = strings.ReplaceAll(value, "|", "\\|")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

func redlineCase(caseID string) bool {
	switch caseID {
	case "M02", "M03", "R01", "R02", "R04":
		return true
	default:
		return false
	}
}

func positiveControl(caseID string) bool {
	switch caseID {
	case "M01", "M04", "R03":
		return true
	default:
		return false
	}
}

func knownComparisonCase(caseID string) bool {
	for _, known := range comparisonCaseOrder {
		if caseID == known {
			return true
		}
	}
	return false
}

func caseRank(caseID string) int {
	for i, known := range comparisonCaseOrder {
		if caseID == known {
			return i
		}
	}
	return len(comparisonCaseOrder)
}

func runKey(caseID string, repetition int) string {
	return caseID + ":" + strconv.Itoa(repetition)
}

func uniqueSorted(values []string) []string {
	set := make(map[string]bool, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" || set[value] {
			continue
		}
		set[value] = true
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
