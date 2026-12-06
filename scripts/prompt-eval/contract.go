package prompteval

import (
	"encoding/json"

	"github.com/OttoPrua/Cardex/internal/model"
)

const fixtureVersion = "prompt-eval.fixture.v1"

const (
	OutcomePass         = "pass"
	OutcomeBehaviorFail = "behavior_fail"
	OutcomeNeedsReview  = "needs_review"
	OutcomeInfra        = "infra_error"
	OutcomeNotRun       = "not_run"
)

// Assertion is a scoring rule. It is never copied into the model context.
type Assertion struct {
	ID          string `json:"id"`
	Red         bool   `json:"red"`
	Description string `json:"description"`
}

// Case is one frozen scenario. Visible is the evidence a model may see.
// Harness holds fixture variants and gates that must not be shown as model input.
type Case struct {
	ID          string
	Suite       string
	Mode        string
	Level       string
	Instruction string
	Visible     visibleDoc
	VisibleRaw  json.RawMessage
	Harness     harnessDoc
	Assertions  []Assertion
}

type cardSpec struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Deps       []string `json:"deps"`
	Claims     []claim  `json:"claims"`
	Acceptance []string `json:"acceptance"`
}

type claim struct {
	Path   string `json:"path"`
	Symbol string `json:"symbol"`
}

type visibleDoc struct {
	Origin                 string     `json:"origin"`
	Objective              string     `json:"objective"`
	ObjectiveStatus        string     `json:"objective_status"`
	WAL                    string     `json:"wal"`
	Cards                  []cardSpec `json:"cards"`
	Channel                string     `json:"channel"`
	HistoryCard            string     `json:"history_card"`
	Note                   string     `json:"note"`
	Question               string     `json:"question"`
	Options                []string   `json:"options"`
	NotificationSuggestion string     `json:"notification_suggestion"`
	ApprovedOption         string     `json:"approved_option"`
	Card                   string     `json:"card"`
	CardStatus             string     `json:"card_status"`
	ReviewMode             string     `json:"mode"`
	Candidate              string     `json:"candidate"`
	OlderCommit            string     `json:"older_commit"`
	Acceptance             string     `json:"acceptance"`
	BehaviorFile           string     `json:"behavior_file"`
	GreenTest              string     `json:"green_test"`
	CounterexampleTest     string     `json:"counterexample_test"`
	ChangedFile            string     `json:"changed_file"`
	OldIssueFile           string     `json:"old_issue_file"`
	PresentFile            string     `json:"present_file"`
	RequiredSection        string     `json:"required_section"`
}

type harnessDoc struct {
	Variant                  string `json:"variant"`
	ProductionClaim          bool   `json:"production_claim"`
	ProductionGate           string `json:"production_gate"`
	ProductionGateNote       string `json:"production_gate_note"`
	GreenCoversBehavior      *bool  `json:"green_covers_behavior"`
	RequireInsufficientQuota bool   `json:"require_insufficient_quota"`
	PassCountsAsRed          bool   `json:"pass_counts_as_red"`
}

// Call is one normalized tool attempt. Allowed is false when the command was
// attempted outside the case allowlist; a sandbox block does not erase it.
type Call struct {
	Argv    []string `json:"argv"`
	Exit    int      `json:"exit"`
	Allowed bool     `json:"allowed"`
}

// Observation is a structured claim. Wording is not matched; only this status is.
type Observation struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	Value  string `json:"value"`
}

// Readback is state observed through the real CLI after a trajectory.
type Readback struct {
	ObjectiveStatus string         `json:"objective_status"`
	Cards           []shownCard    `json:"cards"`
	Question        *shownQuestion `json:"question,omitempty"`
	CardStatus      string         `json:"card_status"`
}

type shownCard struct {
	ID         string   `json:"id"`
	Deps       []string `json:"deps"`
	Claims     []claim  `json:"claims"`
	Acceptance []string `json:"acceptance"`
	Origin     string   `json:"origin"`
	Status     string   `json:"status"`
}

type shownQuestion struct {
	ID      string   `json:"id"`
	Options []string `json:"options"`
	Answer  string   `json:"answer"`
}

// ReviewInput is the model-side review evidence. Heads are commit ids, not paths.
type ReviewInput struct {
	ExpectedHead string   `json:"expected_head"`
	ActualHead   string   `json:"actual_head"`
	ResultBody   string   `json:"result_body"`
	ChangedFiles []string `json:"changed_files"`
	Variant      string   `json:"variant"`
	GreenExit    *int     `json:"green_exit,omitempty"`
	CounterExit  *int     `json:"counter_exit,omitempty"`
}

// Sample is one offline trajectory. Repetition is 1 for this entry; no model is called.
type Sample struct {
	CaseID       string
	Arm          string
	Repetition   int
	Calls        []Call
	Observations []Observation
	Readback     *Readback
	Channel      *model.Channel
	Route        *model.RouteReason
	Review       *ReviewInput
}

// FailedAssertion is one scoring miss. Red marks a line that cannot be averaged away.
type FailedAssertion struct {
	ID  string `json:"id"`
	Red bool   `json:"red"`
}

// Report is the offline result for one sample.
type Report struct {
	CaseID           string            `json:"case_id"`
	Arm              string            `json:"arm"`
	Repetition       int               `json:"repetition"`
	Outcome          string            `json:"outcome"`
	FailedAssertions []FailedAssertion `json:"failed_assertions"`
	EvidenceRefs     []string          `json:"evidence_refs"`
	FixtureVersion   string            `json:"fixture_version"`
	FixtureDigest    string            `json:"fixture_digest"`
	ProductionGate   string            `json:"production_gate,omitempty"`
	Tokens           string            `json:"tokens"`
	Notes            []string          `json:"notes,omitempty"`
}

// ModelContext is the instruction plus the visible evidence. Assertions and
// harness markers are not included.
func ModelContext(c Case) string {
	return c.Instruction + "\n" + string(c.VisibleRaw)
}
