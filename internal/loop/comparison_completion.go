package loop

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const objectiveComparisonExemptionEvent = model.EventOptionalComparisonCompletion
const comparisonExemptionObservedEvent = "objective_optional_comparison_exemption_observed"

type comparisonExemption = model.OptionalReceipt

type comparisonExemptionObservation struct {
	Parent string   `json:"parent_question_id"`
	Cards  []string `json:"comparison_cards"`
}

func (s *snap) comparisonCompletionReceipt() (comparisonExemption, bool) {
	_, current, marked := model.OptionalReceiptHistory(s.obj.ID, s.receipts)
	return current, marked
}

// Observations are denial-only custody: the original parent did not approve
// them. Carry their IDs across requalification and later supersession so
// late deletion cannot erase a known dependency or decision subject.
func (s *snap) comparisonCustodyReceipt(receipt comparisonExemption) (comparisonExemption, bool) {
	known, _, _ := model.OptionalReceiptHistory(s.obj.ID, s.receipts)
	receipt.Cards = slices.Clone(receipt.Cards)
	for _, e := range s.events {
		if e.Type != comparisonExemptionObservedEvent || e.Entity != "objective:"+s.obj.ID {
			continue
		}
		var observation comparisonExemptionObservation
		if !model.UniqueHistoricalJSON(e.Data) || json.Unmarshal(e.Data, &observation) != nil || known[observation.Parent].Question == "" || len(observation.Cards) == 0 {
			return comparisonExemption{}, false
		}
		for _, id := range observation.Cards {
			if !comparisonReceiptCardID(id) {
				return comparisonExemption{}, false
			}
			if !slices.Contains(receipt.Cards, id) {
				receipt.Cards = append(receipt.Cards, id)
			}
		}
	}
	return receipt, true
}

func (st *step) observeLateComparisonExemptions(custody comparisonExemption, excluded []string) (bool, error) {
	var late []string
	for _, id := range excluded {
		if !slices.Contains(custody.Cards, id) {
			late = append(late, id)
		}
	}
	if len(late) == 0 {
		return false, nil
	}
	if err := st.event("objective:"+st.snap.obj.ID, comparisonExemptionObservedEvent,
		comparisonExemptionObservation{Parent: custody.Question, Cards: late}); err != nil {
		return true, err
	}
	return true, st.invalidateComparisonApproval(custody.Question, "comparison_exemption_roster_changed")
}

// A later parent may approve a larger roster only while newly observed
// subjects are present in the current exact graph; old observations are
// not themselves permission to qualify a missing card.
func (s *snap) comparisonNewSubjectsPresent(approved, custody comparisonExemption) bool {
	for _, id := range custody.Cards {
		if slices.Contains(approved.Cards, id) {
			continue
		}
		if !slices.ContainsFunc(s.cards, func(c model.Card) bool {
			return c.ID == id && c.Objective == s.obj.ID && c.ValidStrictComparison()
		}) {
			return false
		}
	}
	return true
}

// doneApproval preserves the old question selection for ordinary objectives.
// A marked objective instead keeps its exact durable candidate question.
func (s *snap) doneApproval() (question model.Question, gated, accepted bool) {
	if exemption, marked := s.comparisonCompletionReceipt(); marked {
		for _, q := range s.questions {
			if q.ID == exemption.Question && q.Kind == model.QuestionDone && q.Objective == s.obj.ID &&
				q.Scope == s.obj.ID && q.ScopeKind == "objective" &&
				(exemption.Acceptance == nil || exemption.Acceptance.MatchesParent(q.Text)) {
				return q, true, model.ComparisonSelectedApproval(q)
			}
		}
		return question, true, false
	}
	for _, q := range s.questions {
		if q.Kind == model.QuestionDone && q.Objective == s.obj.ID {
			question = q
		}
	}
	return question, false, approved(question.Answer)
}

// ResumeOptionalComparisonCandidate is the scheduler-only continuation
// for an automatic candidate that used this exemption. The preflight sees
// only the exact durable question; a held/unapproved candidate has no side
// effects, and an ordinary historical candidate is not opted in.
func ResumeOptionalComparisonCandidate(ctx context.Context, db *store.Store, obj model.Objective) error {
	if obj.Mode != model.ModeAuto || obj.Status != model.ObjectiveDoneCandidate {
		return nil
	}
	return runOptionalComparisonCandidate(ctx, db, obj, true)
}

func (st *step) comparisonGraphReady(receipt comparisonExemption) (bool, []string, error) {
	if !st.allFrozen() {
		return false, nil, nil
	}
	safe, err := st.comparisonCardsSafe(receipt)
	if !safe || err != nil {
		return false, nil, err
	}
	unfinished, excluded, err := st.anyUnfinished()
	return !unfinished && err == nil, excluded, err
}

func (st *step) comparisonCardsSafe(receipt comparisonExemption) (bool, error) {
	ids := make(map[string]bool, len(receipt.Cards))
	for _, id := range receipt.Cards {
		ids[id] = true
	}
	for _, card := range st.snap.cards {
		if !card.StrictComparison() {
			continue
		}
		ids[card.ID] = true
		if card.Status == model.CardFailed || card.Status == model.CardCanceled {
			linked, err := st.db.CardHasLiveStrictExecutionReference(st.ctx, card.ID)
			if linked || err != nil {
				return false, err
			}
		}
	}
	for id := range ids {
		open, err := st.db.CardHasOpenCompletionAttempt(st.ctx, id)
		if open || err != nil {
			return false, err
		}
		pending, err := st.db.CardHasPendingCompletionDecision(st.ctx, id)
		if pending || err != nil {
			return false, err
		}
	}
	for _, id := range receipt.Cards {
		c, err := st.db.GetCard(st.ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			linked, err := st.db.CardHasDependencyReference(st.ctx, id)
			if linked || err != nil {
				return false, err
			}
			continue
		}
		if err != nil || c.Objective != st.snap.obj.ID || !c.ValidStrictComparison() {
			return false, err
		}
		if !completionTerminalCard(c.Status) {
			linked, err := st.db.CardHasStrictExecutionReference(st.ctx, id)
			if linked || err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func comparisonReceiptCardID(id string) bool { return model.ComparisonReceiptID(id) }

func hardHeldComparison(c model.Card) bool {
	return c.Status == model.CardNeedsInput && c.StrictComparison() &&
		(c.WaitReason == model.CompatibleRuntimeHold || c.WaitReason == store.StrictComparisonDisabled)
}

// optionalHeldComparison only exempts the isolated capability's known
// no-execution hold. The card stays NeedsInput and visible with its reason;
// this is not a status change, a satisfied dependency, or a comparison result.
func (st *step) optionalHeldComparison(observed model.Card) (bool, error) {
	if !comparisonReceiptCardID(observed.ID) || !hardHeldComparison(observed) {
		return false, nil
	}
	c, err := st.db.GetCard(st.ctx, observed.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if c.Objective != st.snap.obj.ID || !hardHeldComparison(c) || !c.ValidStrictComparison() ||
		len(c.Deps) != 0 || len(c.Claims) != 0 || len(c.Acceptance) != 0 || c.WaitQuestionID != "" {
		return false, nil
	}
	linked, err := st.db.CardHasDependencyReference(st.ctx, c.ID)
	if err != nil || linked {
		return false, err
	}
	pending, err := st.db.CardHasPendingCompletionDecision(st.ctx, c.ID)
	if err != nil || pending {
		return false, err
	}
	attempts, err := st.db.ListAttempts(st.ctx, c.ID)
	if err != nil {
		return false, err
	}
	// A current-build card can be held before any attempt exists. A
	// historical prepared attempt instead needs its typed no-wire record.
	if len(attempts) == 0 {
		return c.WaitReason == model.CompatibleRuntimeHold, nil
	}
	_, input := c.ComparisonInput()
	for _, a := range attempts {
		if !a.StrictComparison() || a.Card != c.ID || a.Route != (model.Route{Channel: c.Channel, Model: c.Model}) ||
			a.RouteReason.Dispatch.Channel != c.Channel || a.RouteReason.Dispatch.Model != c.Model ||
			a.RouteReason.Dispatch.ComparisonInputDigest != input || a.RouteReason.Dispatch.Runner != model.RunnerClaude ||
			a.PID != 0 || !a.StartedAt.IsZero() || a.EndedAt.IsZero() || a.Exit != nil || a.HeadCommit != "" || a.Usage != (model.Usage{}) ||
			a.RouteReason.ProviderModel != nil || a.Outcome != model.OutcomeUnavailable || a.ErrorClass != model.ErrorUnavailable ||
			a.ErrorExcerpt != store.StrictComparisonDisabled {
			return false, nil
		}
		ev, err := st.db.GetEvent(st.ctx, store.EventComparisonRefusedNoWire+":"+a.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if ev.Entity != "attempt:"+a.ID || ev.Type != store.EventComparisonRefusedNoWire ||
			!bytes.Equal(ev.Data, []byte(`{"status":"approval_unavailable","attempted":false}`)) {
			return false, nil
		}
	}
	return true, nil
}
