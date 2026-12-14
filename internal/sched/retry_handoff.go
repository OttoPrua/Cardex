package sched

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	// RetryHandoffVersion is the summary document version.
	RetryHandoffVersion = 1
	// RetryHandoffMaxBytes is the initial cap. Lower-priority fields are
	// dropped in a fixed order until the document fits. Paths, locators, and
	// check indexes go before warning tokens. A document that dropped a field
	// keeps a truncated marker. The core coordinates are kept only when they
	// themselves fit; otherwise nothing is returned.
	RetryHandoffMaxBytes = 2 << 10

	retryShortEvidenceMax = 16 << 10
	retryStageEvidenceMax = 256 << 10
)

// Closed decision reasons. They are tokens, never echoes of caller prose.
const (
	RetryReasonSameCandidate       = "same_verified_candidate"
	RetryReasonCandidateChanged    = "candidate_changed"
	RetryReasonCandidateUnverified = "candidate_unverified"
	RetryReasonSourceCardMismatch  = "source_card_mismatch"
	RetryReasonCrossObjective      = "cross_objective"
	RetryReasonAttemptCanceled     = "attempt_canceled"
	RetryReasonAttemptSealed       = "attempt_sealed"
	RetryReasonAttemptHeld         = "attempt_held"
	RetryReasonAttemptIncomplete   = "attempt_incomplete"
	RetryReasonUnauthorized        = "attempt_unauthorized"
	RetryReasonEvidenceMissing     = "evidence_unavailable"
	RetryReasonEvidenceDamaged     = "short_evidence_damaged"
	RetryReasonOverBudget          = "over_budget"
	RetryReasonKindNotRetry        = "kind_not_retry"
)

// Attempt dispositions that cannot become acceptance evidence.
const (
	RetryDispositionCanceled   = "canceled"
	RetryDispositionSealed     = "sealed"
	RetryDispositionHeld       = "held"
	RetryDispositionIncomplete = "incomplete"
)

// RetryHandoff is a bounded machine summary of one re-dispatch.
// It carries commit coordinates, check indexes, and closed tokens only.
// Transcripts, prompts, logs, error paragraphs, and author prose are not fields.
// Truncated is set only after a field is dropped to fit, and is omitted when
// every fact fits so an untrimmed summary stays byte-identical.
type RetryHandoff struct {
	Version       int            `json:"version"`
	SourceAttempt string         `json:"source_attempt"`
	TargetCard    string         `json:"target_card"`
	RetryReason   string         `json:"retry_reason"`
	Base          string         `json:"base"`
	Candidate     string         `json:"candidate"`
	Truncated     bool           `json:"truncated,omitempty"`
	VerifiedPaths []string       `json:"verified_paths,omitempty"`
	Checks        []RetryCheck   `json:"checks,omitempty"`
	Locators      []RetryLocator `json:"locators,omitempty"`
	Remaining     []string       `json:"remaining,omitempty"`
	Unverified    []string       `json:"unverified,omitempty"`
}

// RetryCheck is one acceptance index and its exit state. The command text
// stays on the card; copying it would repeat historical free text.
type RetryCheck struct {
	Index int    `json:"index"`
	State string `json:"state"`
}

// RetryLocator is a TK-05 coordinate with the binding columns removed.
// Those columns already have to match the summary's candidate.
type RetryLocator struct {
	CheckIndex int    `json:"check_index"`
	Package    string `json:"package,omitempty"`
	Test       string `json:"test,omitempty"`
	Path       string `json:"path,omitempty"`
	Line       int    `json:"line,omitempty"`
	Confidence string `json:"confidence"`
}

// HandoffDecision is the eligibility result. An ineligible decision has no
// handoff body, so a historical pass cannot leak out through the zero summary.
type HandoffDecision struct {
	Eligible bool          `json:"eligible"`
	Reason   string        `json:"reason"`
	Bytes    int           `json:"bytes,omitempty"`
	Handoff  *RetryHandoff `json:"handoff,omitempty"`
}

// RetryTarget is the card about to be dispatched again.
// Acceptance is compared against evidence commands and then discarded.
type RetryTarget struct {
	Card       string
	Objective  string
	Kind       model.CardKind
	Acceptance []string
	Base       string
	Candidate  string
}

// RetrySource is the previous attempt's host record.
// AuthorClaim, ErrorExcerpt, and Prompt are accepted so a caller can pass
// the raw record through, and are never copied into the summary.
type RetrySource struct {
	Attempt      string
	Card         string
	Objective    string
	Outcome      model.Outcome
	Base         string
	Head         string
	Disposition  string
	AuthorClaim  string
	ErrorExcerpt string
	Prompt       string
}

// RetryHandoffInput is the whole fact set for one summary.
// ShortEvidence and StageEvidence are the existing harvest documents.
// PathClaims is an unordered set: a path is kept only when bound evidence
// also lists it. Nil keeps every verified evidence path. Map iteration
// order is not part of the summary.
type RetryHandoffInput struct {
	Target        RetryTarget
	Source        RetrySource
	ShortEvidence json.RawMessage
	StageEvidence json.RawMessage
	Locators      json.RawMessage
	PathClaims    map[string]struct{}
}

type retryCommand struct {
	command string
	exit    int
}

type projectedEvidence struct {
	status     evidenceStatus
	commands   []retryCommand
	paths      []string
	unverified []string
}

type evidenceStatus int

const (
	evidenceAbsent evidenceStatus = iota
	evidenceOK
	evidenceChanged
	evidenceDamaged
)

// BuildRetryHandoff returns a deterministic summary of one re-dispatch.
// It does not read the filesystem, the database, or a model, and it does not
// modify the next execution input. Callers that preview or inject the summary
// are separate cards; this function only decides whether a summary exists.
func BuildRetryHandoff(in RetryHandoffInput) (RetryHandoff, HandoffDecision) {
	if reason := retryIdentity(in); reason != "" {
		return rejectRetry(reason)
	}
	reasonToken, ok := retryReasonToken(in.Source.Outcome)
	if !ok {
		return rejectRetry(RetryReasonAttemptIncomplete)
	}
	shortEv := projectShortEvidence(in.ShortEvidence, in.Target.Base, in.Target.Candidate, in)
	stageEv := projectStageEvidence(in.StageEvidence, in)
	// A single disagreed SHA is enough to withhold every historical conclusion.
	if shortEv.status == evidenceChanged || stageEv.status == evidenceChanged {
		return rejectRetry(RetryReasonCandidateChanged)
	}
	if shortEv.status == evidenceDamaged {
		return rejectRetry(RetryReasonEvidenceDamaged)
	}
	if shortEv.status != evidenceOK && stageEv.status != evidenceOK {
		return rejectRetry(RetryReasonEvidenceMissing)
	}

	commands, conflict := selectCommands(shortEv, stageEv)
	checks, contractMismatch := alignRetryChecks(commands, in.Target.Acceptance)
	if contractMismatch || conflict {
		checks = nil
	}
	paths := selectRetryPaths(shortEv, stageEv, in.PathClaims)
	var locators []RetryLocator
	locatorDropped := false
	if !contractMismatch && !conflict {
		locators, locatorDropped = projectRetryLocators(in.Locators, in)
	}
	unverified := retryUnverified(shortEv, in, contractMismatch, conflict, locatorDropped, stageEv)
	remaining := retryRemaining(checks, in.Target.Acceptance, contractMismatch, conflict)

	handoff := RetryHandoff{
		Version:       RetryHandoffVersion,
		SourceAttempt: in.Source.Attempt,
		TargetCard:    in.Target.Card,
		RetryReason:   reasonToken,
		Base:          in.Target.Base,
		Candidate:     in.Target.Candidate,
		VerifiedPaths: paths,
		Checks:        checks,
		Locators:      locators,
		Remaining:     remaining,
		Unverified:    unverified,
	}
	fitted, raw, ok := fitRetryHandoff(handoff)
	if !ok {
		return rejectRetry(RetryReasonOverBudget)
	}
	return fitted, HandoffDecision{
		Eligible: true,
		Reason:   RetryReasonSameCandidate,
		Bytes:    len(raw),
		Handoff:  &fitted,
	}
}

func rejectRetry(reason string) (RetryHandoff, HandoffDecision) {
	return RetryHandoff{}, HandoffDecision{Eligible: false, Reason: reason}
}

// retryIdentity rejects records that cannot own a fact, before any evidence
// document is decoded. Another objective's bytes stay unread.
func retryIdentity(in RetryHandoffInput) string {
	if !retryID(in.Target.Card) || !retryID(in.Source.Attempt) || !retryID(in.Source.Card) {
		return RetryReasonEvidenceMissing
	}
	if !retryID(in.Target.Objective) || !retryID(in.Source.Objective) {
		return RetryReasonEvidenceMissing
	}
	if in.Target.Objective != in.Source.Objective {
		return RetryReasonCrossObjective
	}
	if in.Source.Card != in.Target.Card {
		return RetryReasonSourceCardMismatch
	}
	switch in.Source.Disposition {
	case RetryDispositionCanceled:
		return RetryReasonAttemptCanceled
	case RetryDispositionSealed, "archived":
		return RetryReasonAttemptSealed
	case RetryDispositionHeld:
		return RetryReasonAttemptHeld
	case RetryDispositionIncomplete:
		return RetryReasonAttemptIncomplete
	case "":
	default:
		return RetryReasonAttemptIncomplete
	}
	if in.Source.Outcome == model.OutcomePermissionDenied {
		return RetryReasonUnauthorized
	}
	if !retryKind(in.Target.Kind) {
		return RetryReasonKindNotRetry
	}
	if !harvest.IsCommitID(in.Target.Base) || !harvest.IsCommitID(in.Target.Candidate) {
		return RetryReasonCandidateUnverified
	}
	if in.Source.Base != in.Target.Base || in.Source.Head != in.Target.Candidate {
		if harvest.IsCommitID(in.Source.Head) && in.Source.Head != in.Target.Candidate {
			return RetryReasonCandidateChanged
		}
		return RetryReasonCandidateUnverified
	}
	return ""
}

func retryKind(kind model.CardKind) bool {
	return kind == model.KindDev || kind == model.KindRepair
}

func retryID(id string) bool {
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

func retryReasonToken(outcome model.Outcome) (string, bool) {
	switch outcome {
	case model.OutcomeQuotaHit:
		return "quota", true
	case model.OutcomeBudgetLimited:
		return "budget", true
	case model.OutcomeTestsFailed:
		return "tests_failed", true
	case model.OutcomeTimeout:
		return "timeout", true
	case model.OutcomeTransport:
		return "transport", true
	case model.OutcomeAuthFailed:
		return "auth_failed", true
	case model.OutcomePassed:
		return "passed", true
	case model.OutcomeNoOutput:
		return "no_output", true
	case model.OutcomeLaunchFailed:
		return "launch_failed", true
	case model.OutcomeUnavailable:
		return "unavailable", true
	case model.OutcomeResultUnparsable:
		return "result_unparsable", true
	case model.OutcomeRefusal:
		return "refusal", true
	case model.OutcomeViolation:
		return "violation", true
	default:
		return "", false
	}
}

func projectShortEvidence(raw []byte, base, head string, in RetryHandoffInput) projectedEvidence {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return projectedEvidence{status: evidenceAbsent}
	}
	if len(raw) > retryShortEvidenceMax {
		return projectedEvidence{status: evidenceDamaged}
	}
	// The harvest unknown document means the pack is missing. It has no
	// candidate and an unknown verdict, so it must not reject a summary that
	// stage evidence can still support. Any other failure stays damaged.
	if canonicalUnknownShortEvidence(raw) {
		return projectedEvidence{status: evidenceAbsent}
	}
	var peek struct {
		Base string `json:"base"`
		Head string `json:"head"`
	}
	if json.Unmarshal(raw, &peek) != nil {
		return projectedEvidence{status: evidenceDamaged}
	}
	if (peek.Base != "" || peek.Head != "") && (peek.Base != base || peek.Head != head) {
		return projectedEvidence{status: evidenceChanged}
	}
	pack, ok := harvest.ProjectShortEvidence(raw, base, head)
	if !ok || pack.Attempt != in.Source.Attempt || pack.Card != in.Target.Card || pack.Kind != in.Target.Kind {
		return projectedEvidence{status: evidenceDamaged}
	}
	commands := make([]retryCommand, 0, len(pack.Checks))
	for _, check := range pack.Checks {
		commands = append(commands, retryCommand{command: check.Command, exit: check.Exit})
	}
	items := make([]string, 0, len(pack.Unverified))
	for _, item := range pack.Unverified {
		if retryToken(item.Item) {
			items = append(items, item.Item)
		}
	}
	return projectedEvidence{status: evidenceOK, commands: commands, paths: append([]string(nil), pack.Paths...), unverified: items}
}

// canonicalUnknownShortEvidence reports harvest.UnknownShortEvidenceJSON.
// Key order and empty base or head fields still count. Extra fields, a
// candidate SHA, or a different unverified list do not.
func canonicalUnknownShortEvidence(raw []byte) bool {
	got, ok := compactUnknownShort(raw)
	if !ok {
		return false
	}
	want, ok := compactUnknownShort(harvest.UnknownShortEvidenceJSON())
	return ok && bytes.Equal(got, want)
}

type retryUnknownShort struct {
	Version    int                 `json:"version"`
	Base       string              `json:"base,omitempty"`
	Head       string              `json:"head,omitempty"`
	Unverified []retryUnknownItem  `json:"unverified"`
	Verdict    retryUnknownVerdict `json:"verdict"`
}

type retryUnknownItem struct {
	Item   string `json:"item"`
	Reason string `json:"reason"`
}

type retryUnknownVerdict struct {
	Status string `json:"status"`
	Base   string `json:"base,omitempty"`
	Head   string `json:"head,omitempty"`
}

func compactUnknownShort(raw []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc retryUnknownShort
	if err := dec.Decode(&doc); err != nil {
		return nil, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}
	if doc.Base != "" || doc.Head != "" || doc.Verdict.Base != "" || doc.Verdict.Head != "" || doc.Verdict.Status != harvest.VerdictUnknown {
		return nil, false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, false
	}
	return out, true
}

func projectStageEvidence(raw []byte, in RetryHandoffInput) projectedEvidence {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return projectedEvidence{status: evidenceAbsent}
	}
	if len(raw) > retryStageEvidenceMax {
		return projectedEvidence{status: evidenceDamaged}
	}
	var peek struct {
		Base      string `json:"base"`
		Candidate string `json:"candidate"`
	}
	if json.Unmarshal(raw, &peek) != nil {
		return projectedEvidence{status: evidenceDamaged}
	}
	if (peek.Base != "" || peek.Candidate != "") && (peek.Base != in.Target.Base || peek.Candidate != in.Target.Candidate) {
		return projectedEvidence{status: evidenceChanged}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var record harvest.StageEvidence
	if err := dec.Decode(&record); err != nil {
		return projectedEvidence{status: evidenceDamaged}
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return projectedEvidence{status: evidenceDamaged}
	}
	// Finding sentences are not coordinates. Drop them before any later use.
	record.Review = nil
	if record.Version != 1 || record.Attempt != in.Source.Attempt || record.Card != in.Target.Card ||
		record.Kind != in.Target.Kind || record.Outcome != in.Source.Outcome ||
		record.Base != in.Target.Base || record.Candidate != in.Target.Candidate ||
		!harvest.IsCommitID(record.Base) || !harvest.IsCommitID(record.Candidate) ||
		record.Paths == nil || record.Checks == nil {
		return projectedEvidence{status: evidenceDamaged}
	}
	commands := make([]retryCommand, 0, len(record.Checks))
	for _, check := range record.Checks {
		commands = append(commands, retryCommand{command: check.Command, exit: check.Exit})
	}
	return projectedEvidence{status: evidenceOK, commands: commands, paths: append([]string(nil), record.Paths...)}
}

func selectCommands(shortEv, stageEv projectedEvidence) ([]retryCommand, bool) {
	switch {
	case shortEv.status == evidenceOK && stageEv.status == evidenceOK:
		if !sameCommands(shortEv.commands, stageEv.commands) {
			return nil, true
		}
		return shortEv.commands, false
	case shortEv.status == evidenceOK:
		return shortEv.commands, false
	case stageEv.status == evidenceOK:
		return stageEv.commands, false
	default:
		return nil, false
	}
}

func sameCommands(a, b []retryCommand) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// alignRetryChecks keeps an index only when that acceptance command is the
// one the evidence actually ran. A different contract drops every pass.
// Extra acceptance commands that were not run stay incomplete instead.
func alignRetryChecks(commands []retryCommand, acceptance []string) ([]RetryCheck, bool) {
	mismatch := len(commands) > len(acceptance)
	limit := len(commands)
	if limit > len(acceptance) {
		limit = len(acceptance)
	}
	checks := make([]RetryCheck, 0, limit)
	for i := 0; i < limit; i++ {
		if commands[i].command != acceptance[i] {
			mismatch = true
			continue
		}
		state := "failed"
		if commands[i].exit == 0 {
			state = "passed"
		}
		checks = append(checks, RetryCheck{Index: i, State: state})
	}
	if mismatch {
		return nil, true
	}
	if len(checks) == 0 {
		return nil, false
	}
	return checks, false
}

func selectRetryPaths(shortEv, stageEv projectedEvidence, claims map[string]struct{}) []string {
	shortPaths := validPathSet(shortEv)
	stagePaths := validPathSet(stageEv)
	allowed := map[string]struct{}{}
	switch {
	case shortEv.status == evidenceOK && stageEv.status == evidenceOK:
		for path := range shortPaths {
			if _, ok := stagePaths[path]; ok {
				allowed[path] = struct{}{}
			}
		}
	case shortEv.status == evidenceOK:
		allowed = shortPaths
	case stageEv.status == evidenceOK:
		allowed = stagePaths
	}
	if claims != nil {
		for path := range allowed {
			if _, ok := claims[path]; !ok {
				delete(allowed, path)
			}
		}
	}
	out := make([]string, 0, len(allowed))
	for path := range allowed {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

func validPathSet(ev projectedEvidence) map[string]struct{} {
	set := map[string]struct{}{}
	if ev.status != evidenceOK {
		return set
	}
	for _, path := range ev.paths {
		if model.ValidFailurePath(path) {
			set[path] = struct{}{}
		}
	}
	return set
}

func projectRetryLocators(raw []byte, in RetryHandoffInput) ([]RetryLocator, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, false
	}
	bound := model.FailureLocateBound{
		Phase:         model.FailurePhaseAcceptance,
		SourceCard:    in.Target.Card,
		AttemptID:     in.Source.Attempt,
		CandidateHead: in.Target.Candidate,
		TestedHead:    in.Target.Candidate,
		AcceptanceLen: len(in.Target.Acceptance),
	}
	items, ok := model.ProjectFailureLocators(raw, bound)
	if !ok {
		return nil, true
	}
	out := make([]RetryLocator, 0, len(items))
	for _, item := range items {
		if !item.CandidateAlone() || item.CheckIndex < 0 || item.CheckIndex >= len(in.Target.Acceptance) {
			continue
		}
		loc := RetryLocator{
			CheckIndex: item.CheckIndex,
			Package:    item.Package,
			Test:       item.Test,
			Line:       item.Line,
			Confidence: string(item.Confidence),
		}
		if item.Path != "" {
			if !model.ValidFailurePath(item.Path) {
				continue
			}
			loc.Path = item.Path
		}
		out = append(out, loc)
	}
	slices.SortFunc(out, func(a, b RetryLocator) int {
		if a.CheckIndex != b.CheckIndex {
			return a.CheckIndex - b.CheckIndex
		}
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if c := strings.Compare(a.Test, b.Test); c != 0 {
			return c
		}
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		return strings.Compare(a.Confidence, b.Confidence)
	})
	out = slices.CompactFunc(out, func(a, b RetryLocator) bool { return a == b })
	if len(out) == 0 {
		return nil, false
	}
	return out, false
}

func retryUnverified(shortEv projectedEvidence, in RetryHandoffInput, contractMismatch, conflict, locatorDropped bool, stageEv projectedEvidence) []string {
	set := map[string]struct{}{}
	if shortEv.status == evidenceOK {
		for _, item := range shortEv.unverified {
			if retryToken(item) {
				set[item] = struct{}{}
			}
		}
	}
	if contractMismatch {
		set["acceptance_contract"] = struct{}{}
	}
	if conflict {
		set["check_conflict"] = struct{}{}
	}
	if locatorDropped {
		set["failure_locator"] = struct{}{}
	}
	if stageEv.status == evidenceDamaged && shortEv.status == evidenceOK {
		set["stage_evidence"] = struct{}{}
	}
	if strings.TrimSpace(in.Source.AuthorClaim) != "" {
		set["author_claim"] = struct{}{}
	}
	return sortedTokens(set)
}

func retryRemaining(checks []RetryCheck, acceptance []string, contractMismatch, conflict bool) []string {
	if contractMismatch || conflict {
		return nil
	}
	set := map[string]struct{}{}
	for _, check := range checks {
		if check.State == "failed" {
			set["acceptance_failed"] = struct{}{}
		}
	}
	if len(checks) < len(acceptance) {
		set["acceptance_incomplete"] = struct{}{}
	}
	return sortedTokens(set)
}

func sortedTokens(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for token := range set {
		out = append(out, token)
	}
	slices.Sort(out)
	return out
}

func retryToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// fitRetryHandoff drops the lowest-priority material first: verified paths,
// then locator coordinates, then check indexes, then unverified tokens, then
// remaining problem types. Warning tokens stay while any path, locator, or
// check is still present. A trimmed summary sets Truncated and keeps that
// marker with the core coordinates. Those coordinates stay until the core
// itself cannot fit, in which case no summary is produced.
func fitRetryHandoff(h RetryHandoff) (RetryHandoff, []byte, bool) {
	raw, err := json.Marshal(h)
	if err != nil {
		return RetryHandoff{}, nil, false
	}
	if len(raw) <= RetryHandoffMaxBytes {
		return h, raw, true
	}
	h.Truncated = true
	for {
		switch {
		case shrinkStrings(&h.VerifiedPaths):
		case shrinkLocators(&h.Locators):
		case shrinkChecks(&h.Checks):
		case shrinkStrings(&h.Unverified):
		case shrinkStrings(&h.Remaining):
		default:
			return RetryHandoff{}, nil, false
		}
		raw, err = json.Marshal(h)
		if err != nil {
			return RetryHandoff{}, nil, false
		}
		if len(raw) <= RetryHandoffMaxBytes {
			return h, raw, true
		}
	}
}

func shrinkStrings(s *[]string) bool {
	if len(*s) == 0 {
		return false
	}
	*s = (*s)[:len(*s)-1]
	if len(*s) == 0 {
		*s = nil
	}
	return true
}

func shrinkLocators(s *[]RetryLocator) bool {
	if len(*s) == 0 {
		return false
	}
	*s = (*s)[:len(*s)-1]
	if len(*s) == 0 {
		*s = nil
	}
	return true
}

func shrinkChecks(s *[]RetryCheck) bool {
	if len(*s) == 0 {
		return false
	}
	*s = (*s)[:len(*s)-1]
	if len(*s) == 0 {
		*s = nil
	}
	return true
}
