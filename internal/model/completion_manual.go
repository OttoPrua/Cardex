package model

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	EventOptionalComparisonCompletion = "objective_optional_comparison_completion"
	EventOptionalApprovalInvalidated  = "objective_optional_comparison_approval_invalidated"
	EventOptionalGitEntry             = "objective_optional_comparison_git_entry"
	EventOptionalGitEntryClosed       = "objective_optional_comparison_git_entry_closed"
	EventOptionalManualPrepare        = "objective_optional_comparison_manual_prepare"
	EventOptionalManualHandoff        = "objective_optional_comparison_manual_handoff"
	EventOptionalManualArmBlocked     = "objective_optional_comparison_manual_arm_blocked"
	EventOptionalManualIntegration    = "objective_optional_comparison_manual_verified"
	EventOptionalManualNoChange       = "objective_optional_comparison_manual_no_change_verified"
	EventManualIntegrationDecision    = "objective_optional_comparison_manual_decision"
	ManualLandingProofV1              = "exact_local_landing_before_confirmation_v1"
	ManualNoChangeProofV1             = "exact_local_no_change_before_confirmation_v1"
	ManualInstructionPromptV1         = 1
	OptionalManualRetired             = "superseded (approval no longer current)"
	OptionalManualHeld                = "held (objective work is not ready for integration)"
)

// ManualIntegrationDecision records which affirmative path was used. An
// older answer stored without this proof marker is not an attested landing.
type ManualIntegrationDecision struct {
	Question     string `json:"question"`
	Answer       string `json:"answer"`
	LandingProof string `json:"landing_proof,omitempty"`
}

// ParseHistoricalManualDecision accepts only an unambiguous, identifiable
// decision. Older confirmations without a proof marker remain readable.
func ParseHistoricalManualDecision(raw []byte) (ManualIntegrationDecision, bool) {
	var decision ManualIntegrationDecision
	if !UniqueHistoricalJSON(raw) || json.Unmarshal(raw, &decision) != nil ||
		!ComparisonReceiptID(decision.Question) || (decision.Answer != "confirm" && decision.Answer != "reject") ||
		(decision.LandingProof != "" && (decision.Answer != "confirm" || (decision.LandingProof != ManualLandingProofV1 && decision.LandingProof != ManualNoChangeProofV1))) {
		return ManualIntegrationDecision{}, false
	}
	return decision, true
}

type OptionalAcceptance struct {
	Ref   string `json:"integration_ref"`
	OID   string `json:"integration_commit"`
	Scope string `json:"acceptance_scope_sha256"`
}

func ExactComparisonOID(oid string) bool {
	if (len(oid) != 40 && len(oid) != 64) || oid != strings.ToLower(oid) {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil
}

func (p OptionalAcceptance) Valid() bool {
	return strings.HasPrefix(p.Ref, "refs/heads/") && len(p.Ref) > len("refs/heads/") &&
		ExactComparisonOID(p.OID) && len(p.Scope) == 64 && ExactComparisonOID(p.Scope)
}

func (p OptionalAcceptance) Question() string {
	return "Objective acceptance passed at exact integration commit " + p.OID + "; approve this commit for manual integration. CardeX will not move the primary branch."
}

func (p OptionalAcceptance) MatchesParent(text string) bool {
	return text == p.Question() || text == "Objective acceptance passed at exact integration commit "+p.OID+"; approve this commit for a local primary fast-forward."
}

func ComparisonIntegrationRef(ref string) string {
	if ref != "" && !strings.HasPrefix(ref, "refs/heads/") {
		return "refs/heads/" + ref
	}
	return ref
}

func ComparisonApproved(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "approve", "approved", "yes":
		return true
	}
	return false
}

// ComparisonSelectedApproval is restricted to exact marked approvals. The
// native answer writer selects one of these exact stored choices; a legacy
// affirmative value unsupported by the current choices is not authority.
func ComparisonSelectedApproval(q Question) bool {
	return ComparisonApproved(q.Answer) && slices.Contains(q.Options, q.Answer)
}

type OptionalReceipt struct {
	Question   string              `json:"question_id"`
	Cards      []string            `json:"comparison_cards"`
	Acceptance *OptionalAcceptance `json:"acceptance,omitempty"`
	Supersedes string              `json:"supersedes_question_id,omitempty"`
}

func ComparisonReceiptID(id string) bool {
	return strings.TrimSpace(id) != "" && utf8.ValidString(id) && !strings.ContainsRune(id, '\x00')
}

// OptionalReceiptHistory proves a single cumulative supersession chain. The
// caller must supply events in durable append order.
// Malformed or shrinking marked history can never authorize any lane.
func OptionalReceiptHistory(objective string, events []Event) (map[string]OptionalReceipt, OptionalReceipt, bool) {
	history, current, marked := optionalReceiptLineage(objective, events)
	if marked && history != nil && !optionalReceiptRosterMonotonic(history) {
		return nil, OptionalReceipt{}, true
	}
	return history, current, marked
}

// OptionalReceiptRetirementOnly never proves authority. It can associate
// exact historic prompts when an otherwise attributable lineage loses a
// historical subject and therefore cannot authorize further action.
func OptionalReceiptRetirementOnly(objective string, events []Event) map[string]OptionalReceipt {
	history, _, _ := optionalReceiptLineage(objective, events)
	return history
}

func OptionalReceiptRosterRegressed(objective string, events []Event) bool {
	history := OptionalReceiptRetirementOnly(objective, events)
	return history != nil && !optionalReceiptRosterMonotonic(history)
}

func optionalReceiptRosterMonotonic(history map[string]OptionalReceipt) bool {
	for _, child := range history {
		parent := history[child.Supersedes]
		if len(parent.Cards) == 0 {
			continue
		}
		if len(child.Cards) < len(parent.Cards) {
			return false
		}
		kept := make(map[string]bool, len(child.Cards))
		for _, id := range child.Cards {
			kept[id] = true
		}
		for _, id := range parent.Cards {
			if !kept[id] {
				return false
			}
		}
	}
	return true
}

func optionalReceiptLineage(objective string, events []Event) (map[string]OptionalReceipt, OptionalReceipt, bool) {
	byID := map[string]OptionalReceipt{}
	for _, e := range events {
		if e.Type != EventOptionalComparisonCompletion || e.Entity != "objective:"+objective {
			continue
		}
		claims := OptionalParentIdentity(e.Data)
		var r OptionalReceipt
		if !UniqueHistoricalJSON(e.Data) || json.Unmarshal(e.Data, &r) != nil || !claims.UniquelyNames(r.Question) || r.Question == r.Supersedes ||
			len(r.Cards) == 0 || byID[r.Question].Question != "" || (r.Acceptance != nil && !r.Acceptance.Valid()) ||
			(r.Supersedes != "" && byID[r.Supersedes].Question == "") {
			return nil, OptionalReceipt{}, true
		}
		seen := map[string]bool{}
		for _, id := range r.Cards {
			if !ComparisonReceiptID(id) || seen[id] {
				return nil, OptionalReceipt{}, true
			}
			seen[id] = true
		}
		byID[r.Question] = r
	}
	if len(byID) == 0 {
		return nil, OptionalReceipt{}, false
	}
	superseded := map[string]bool{}
	for _, r := range byID {
		if r.Supersedes == "" {
			continue
		}
		if superseded[r.Supersedes] || byID[r.Supersedes].Question == "" {
			return nil, OptionalReceipt{}, true
		}
		superseded[r.Supersedes] = true
	}
	var current OptionalReceipt
	for _, r := range byID {
		if !superseded[r.Question] {
			if current.Question != "" {
				return nil, OptionalReceipt{}, true
			}
			current = r
		}
	}
	count := len(byID)
	for r := current; r.Question != ""; r = byID[r.Supersedes] {
		count--
		if count < 0 {
			return nil, OptionalReceipt{}, true
		}
	}
	if count != 0 {
		return nil, OptionalReceipt{}, true
	}
	return byID, current, true
}

// ManualInstruction describes positively attributable local application
// metadata. Its presence is sufficient only to retire a prompt; it does not
// prove an arm, an operator decision, or Git integration.
type ManualInstruction struct {
	Approval      string             `json:"approval_question_id"`
	Question      string             `json:"confirmation_question_id"`
	Acceptance    OptionalAcceptance `json:"acceptance"`
	Primary       string             `json:"primary_ref"`
	Before        string             `json:"primary_before"`
	PromptVersion int                `json:"prompt_version,omitempty"`
	NoChange      bool               `json:"no_change,omitempty"`
}

func (h ManualInstruction) ValidPosition() bool {
	return ComparisonReceiptID(h.Approval) && h.Acceptance.Valid() &&
		(h.Primary == "refs/heads/main" || h.Primary == "refs/heads/master") &&
		ExactComparisonOID(h.Before) && len(h.Before) == len(h.Acceptance.OID) && (h.Before == h.Acceptance.OID) == h.NoChange &&
		(h.PromptVersion == 0 || h.PromptVersion == ManualInstructionPromptV1)
}

func (h ManualInstruction) Proof() string {
	if h.NoChange {
		return ManualNoChangeProofV1
	}
	return ManualLandingProofV1
}

func (h ManualInstruction) Text() string {
	if h.NoChange {
		return "No Git integration required: " + h.Primary + " already equals the exact approved commit " + h.Acceptance.OID + ". Do not change Git. Confirm only if this handoff is pending and you want to complete without Git changes."
	}
	if h.PromptVersion == ManualInstructionPromptV1 {
		return "Manual integration required for " + h.Primary + ". Fast-forward only from expected old commit " + h.Before +
			" to exact approved commit " + h.Acceptance.OID + ". CardeX will not change Git. Stop and recheck if the current primary differs from the expected old commit, this handoff is not pending, or the objective is blocked. Confirm only after you have integrated that exact commit yourself."
	}
	return "Manual integration required for approved commit " + h.Acceptance.OID + " into " + h.Primary +
		". CardeX will not change Git. Recheck that this handoff is pending and the objective is unblocked before integrating. Confirm only after you have integrated that exact commit yourself."
}

func (h ManualInstruction) Matches(q Question, objective string) bool {
	return q.ID == h.Question && q.Objective == objective && q.Scope == objective && q.ScopeKind == "objective" &&
		q.Kind == QuestionManualIntegration && q.Text == h.Text() && slices.Equal(q.Options, []string{"confirm", "reject"})
}

// HistoricalIdentity counts all recognized field occurrences independently
// of valid identifiers. Invalid occurrences never confer authority.
type HistoricalIdentity struct {
	IDs    []string
	Fields int
}

func (h HistoricalIdentity) UniquelyNames(id string) bool {
	return h.Fields == 1 && len(h.IDs) == 1 && h.IDs[0] == id
}

// ClaimWeight is zero for an unrelated ID, one for an unambiguous claim,
// and at least two when the record names the ID but cannot prove uniqueness.
func (h HistoricalIdentity) ClaimWeight(id string) int {
	if !slices.Contains(h.IDs, id) {
		return 0
	}
	if h.UniquelyNames(id) {
		return 1
	}
	return 2
}

func ManualQuestionIdentity(raw []byte) HistoricalIdentity {
	return historicalIdentity(raw, "confirmation_question_id")
}

func OptionalParentIdentity(raw []byte) HistoricalIdentity {
	return historicalIdentity(raw, "question_id")
}

// UniqueHistoricalJSON refuses structurally ambiguous JSON for authority.
// It leaves separate thin claim extraction available for denial-only counting.
func UniqueHistoricalJSON(raw []byte) bool {
	if !json.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return uniqueHistoricalValue(dec)
}

func uniqueHistoricalValue(dec *json.Decoder) bool {
	token, err := dec.Token()
	if err != nil {
		return false
	}
	switch token {
	case json.Delim('{'):
		var keys []string
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return false
			}
			for _, existing := range keys {
				if strings.EqualFold(name, existing) {
					return false
				}
			}
			keys = append(keys, name)
			if !uniqueHistoricalValue(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		for dec.More() {
			if !uniqueHistoricalValue(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		return true
	}
}

func historicalIdentity(raw []byte, field string) HistoricalIdentity {
	if !json.Valid(raw) {
		return HistoricalIdentity{}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return HistoricalIdentity{}
	}
	var result HistoricalIdentity
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return HistoricalIdentity{}
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return HistoricalIdentity{}
		}
		name, _ := key.(string)
		if !strings.EqualFold(name, field) {
			continue
		}
		result.Fields++
		var id string
		if json.Unmarshal(value, &id) == nil && ComparisonReceiptID(id) {
			result.IDs = append(result.IDs, id)
		}
	}
	return result
}

func AttributedManualInstructions(objective string, events []Event) map[string]ManualInstruction {
	history := OptionalReceiptRetirementOnly(objective, events)
	links := map[string]ManualInstruction{}
	parents, questions := map[string]int{}, map[string]int{}
	issued := map[string]bool{}
	for _, e := range events {
		if e.Entity != "objective:"+objective {
			continue
		}
		if e.Type == EventOptionalComparisonCompletion {
			claim := OptionalParentIdentity(e.Data)
			for _, id := range claim.IDs {
				if claim.UniquelyNames(id) && history[id].Question != "" {
					issued[id] = true
				}
			}
			continue
		}
		if e.Type != EventOptionalManualHandoff {
			continue
		}
		claims := ManualQuestionIdentity(e.Data)
		for _, id := range claims.IDs {
			questions[id] += claims.ClaimWeight(id)
		}
		var h ManualInstruction
		if !UniqueHistoricalJSON(e.Data) || json.Unmarshal(e.Data, &h) != nil || !claims.UniquelyNames(h.Question) ||
			!h.ValidPosition() || h.Question == h.Approval {
			continue
		}
		r, known := history[h.Approval]
		if !known || !issued[h.Approval] || r.Acceptance == nil || *r.Acceptance != h.Acceptance {
			continue
		}
		parents[h.Approval]++
		links[h.Question] = h
	}
	for id, h := range links {
		if parents[h.Approval] != 1 || questions[id] != 1 {
			delete(links, id)
		}
	}
	return links
}

// PriorOptionalManualPrepare is revocation-only historical evidence.
// It cannot authorize a landing or attest a checkpoint.
func PriorOptionalManualPrepare(objective string, receipt OptionalReceipt, events []Event) bool {
	if receipt.Acceptance == nil {
		return false
	}
	issued := false
	for _, e := range events {
		if e.Entity != "objective:"+objective {
			continue
		}
		if e.Type == EventOptionalComparisonCompletion {
			issued = issued || (UniqueHistoricalJSON(e.Data) && OptionalParentIdentity(e.Data).UniquelyNames(receipt.Question))
			continue
		}
		if !issued || e.Type != EventOptionalManualPrepare {
			continue
		}
		var r struct {
			ManualInstruction
			Checkpoint string `json:"primary_reflog_checkpoint"`
		}
		if UniqueHistoricalJSON(e.Data) && json.Unmarshal(e.Data, &r) == nil && r.ValidPosition() && r.Question == "" && r.Checkpoint != "" &&
			r.Approval == receipt.Question && r.Acceptance == *receipt.Acceptance {
			return true
		}
	}
	return false
}
