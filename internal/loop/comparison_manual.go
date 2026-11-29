package loop

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

var errManualComparisonProof = errors.New("manual integration is not currently authorized; check the exact pending handoff")
var errManualComparisonLanding = errors.New("exact local integration is not currently verified; check the exact pending handoff and try again when the repository is idle")

type manualComparisonRecord struct {
	model.ManualInstruction
	Checkpoint workspace.OptionalManualCheckpoint `json:"primary_reflog_checkpoint"`
}

func (r manualComparisonRecord) position() manualComparisonRecord {
	r.Question = ""
	// Presentation never replaces or invalidates a durable Git position.
	// Matching an existing question still uses the arm's actual version.
	r.PromptVersion = 0
	return r
}

type manualComparisonState struct {
	prepare, arm, blocked manualComparisonRecord
	rejected              bool
	checkedConfirmations  int
}

func (s *snap) manualComparisonState(ctx context.Context, db *store.Store, parent string) (manualComparisonState, error) {
	var state manualComparisonState
	history, _, _ := model.OptionalReceiptHistory(s.obj.ID, s.receipts)
	receipt := history[parent]
	if receipt.Question == "" {
		return state, errManualComparisonProof
	}
	owned, err := db.OptionalParentOwnedBy(ctx, parent, s.obj.ID)
	if err != nil {
		return state, err
	}
	if !owned {
		return state, errManualComparisonProof
	}
	events, err := db.OptionalCompletionEventSequence(ctx, s.obj.ID)
	if err != nil {
		return state, err
	}
	childClaims := make(map[string]int)
	earlierDecisions := make(map[string]bool)
	parentSeen := false
	for _, e := range events {
		var slot *manualComparisonRecord
		switch e.Type {
		case model.EventOptionalComparisonCompletion:
			// The scoped receipt already passed lineage and global ownership.
			parentSeen = parentSeen || model.OptionalParentIdentity(e.Data).UniquelyNames(parent)
			continue
		case model.EventOptionalManualPrepare:
			slot = &state.prepare
		case model.EventOptionalManualHandoff:
			slot = &state.arm
		case model.EventOptionalManualArmBlocked:
			slot = &state.blocked
		case model.EventManualIntegrationDecision:
			d, valid := model.ParseHistoricalManualDecision(e.Data)
			if !valid {
				return state, errManualComparisonProof
			}
			if d.Question != state.arm.Question {
				earlierDecisions[d.Question] = true
				continue
			}
			state.rejected = state.rejected || d.Answer == "reject"
			if d.LandingProof != "" {
				if d.LandingProof != state.arm.Proof() {
					return state, errManualComparisonProof
				}
				state.checkedConfirmations++
			}
			continue
		default:
			continue
		}
		var r manualComparisonRecord
		if !model.UniqueHistoricalJSON(e.Data) || json.Unmarshal(e.Data, &r) != nil || history[r.Approval].Question == "" {
			return state, errManualComparisonProof
		}
		arm := e.Type == model.EventOptionalManualHandoff
		var claims model.HistoricalIdentity
		if arm {
			claims = model.ManualQuestionIdentity(e.Data)
			// Count all claims, including records that cannot authorize
			// their own instruction. Uniqueness is a separate invariant.
			for _, id := range claims.IDs {
				childClaims[id] += claims.ClaimWeight(id)
			}
		}
		if r.Approval != parent {
			continue
		} // a different known non-writing parent cannot arm this one
		if !parentSeen || receipt.Acceptance == nil || r.Acceptance != *receipt.Acceptance ||
			!r.ValidPosition() || !r.Checkpoint.Valid() || slot.Approval != "" ||
			(slot != &state.prepare && state.prepare.Approval == "") ||
			(arm && (!claims.UniquelyNames(r.Question) || r.Question == parent || earlierDecisions[r.Question])) || (!arm && r.Question != "") {
			return state, errManualComparisonProof
		}
		*slot = r
	}
	if !parentSeen || (state.arm.Approval != "" && (state.arm.position() != state.prepare.position() || childClaims[state.arm.Question] != 1)) ||
		(state.blocked.Approval != "" && (state.blocked.position() != state.prepare.position() || state.arm.Approval != "")) {
		return state, errManualComparisonProof
	}
	if state.arm.Question != "" {
		count, owner, err := db.OptionalManualQuestionClaims(ctx, state.arm.Question)
		if err != nil {
			return state, err
		}
		if count != 1 || owner != "objective:"+s.obj.ID || state.checkedConfirmations > 1 {
			return state, errManualComparisonProof
		}
	}
	return state, nil
}

// PresentManualQuestion projects an actionable prompt only from its current,
// unique receipt and read-only Git proof. It changes neither store nor Git.
func PresentManualQuestion(ctx context.Context, db *store.Store, q model.Question) model.Question {
	hide := func() model.Question {
		q.Kind = model.QuestionManualIntegration
		switch q.Answer {
		case "confirm", "reject", model.OptionalManualHeld, model.OptionalManualRetired:
			q.Text = q.Answer
		default:
			q.Answer = model.OptionalManualHeld
			q.Text = "Manual integration is not currently verifiable. Do not integrate."
		}
		q.Options = nil
		return q
	}
	actionable := false
	err := db.WithTx(ctx, func(tx context.Context) error {
		current, err := db.GetQuestion(tx, q.ID)
		if err != nil {
			return err
		}
		q = current
		count, owner, err := db.OptionalManualQuestionClaims(tx, q.ID)
		if err != nil {
			return err
		}
		if count == 0 && q.Kind != model.QuestionManualIntegration {
			actionable = true // ordinary, unclaimed question
			return nil
		}
		if current.Answer != "" || count != 1 || owner != "objective:"+current.Objective {
			return nil
		}
		s, err := loadSnap(tx, db, current.Objective)
		if err != nil {
			return err
		}
		receipt, marked := s.comparisonCompletionReceipt()
		parent, _, approved := s.doneApproval()
		if !marked || receipt.Acceptance == nil || parent.ID != receipt.Question || !approved ||
			s.obj.Status != model.ObjectiveDoneCandidate || s.comparisonNeedsReconciliation(tx, db) ||
			s.hasEvent("question:"+receipt.Question, comparisonApprovalInvalidated) {
			return nil
		}
		state, err := s.manualComparisonState(tx, db, receipt.Question)
		if err != nil || state.rejected || state.checkedConfirmations != 0 || !state.arm.Matches(current, s.obj.ID) {
			return err
		}
		st := step{ctx: tx, db: db, home: db.Home(), snap: s, now: clockFrom(tx)}
		scope, err := st.storedComparisonScope()
		if err != nil || scope.Scope != state.arm.Acceptance.Scope || scope.Ref != state.arm.Acceptance.Ref {
			return err
		}
		custody, known := s.comparisonCustodyReceipt(receipt)
		if !known || len(receipt.Cards) != len(custody.Cards) {
			return nil
		}
		ready, excluded, err := st.comparisonGraphReady(custody)
		if err != nil || !ready {
			return err
		}
		for _, id := range excluded {
			if !slices.Contains(custody.Cards, id) {
				return nil
			}
		}
		if current, state := st.currentComparisonAcceptance(scope); state != comparisonRefExact || current != *receipt.Acceptance {
			return nil
		}
		if err := st.verifyManualComparisonPromptPosition(state.arm); err != nil {
			return nil // a read surface cannot clear a hold or retire approval
		}
		q, actionable = current, true
		return nil
	})
	if err != nil || !actionable {
		return hide()
	}
	return q
}

func (st *step) syncManualComparisonHold(parent string, ready bool) error {
	state, err := st.snap.manualComparisonState(st.ctx, st.db, parent)
	if err != nil || state.arm.Question == "" {
		return nil
	}
	for i, q := range st.snap.questions {
		if !state.arm.Matches(q, st.snap.obj.ID) {
			continue
		}
		ready = ready && !state.rejected && (state.checkedConfirmations == 0 || q.Answer == "confirm")
		positionHeld := false
		if ready && (q.Answer == "" || q.Answer == model.OptionalManualHeld) {
			if err := st.verifyManualComparisonPromptPosition(state.arm); err != nil {
				if errors.Is(err, workspace.ErrOptionalIntegrationChanged) {
					return st.invalidateComparisonApproval(parent, "integration_changed_before_manual_prompt")
				}
				if errors.Is(err, errManualComparisonPrimaryAdvanced) {
					return st.invalidateComparisonApproval(parent, "primary_advanced_before_manual_prompt")
				}
				ready, positionHeld = false, true
			}
		}
		switch {
		case !ready && q.Answer == "":
			q.Answer = model.OptionalManualHeld
		case ready && q.Answer == model.OptionalManualHeld:
			q.Answer = ""
		default:
			if positionHeld {
				return st.noteComparisonGitHeld(parent, "manual_prompt_position_unverified", errManualComparisonProof)
			}
			return nil
		}
		if err := st.db.UpdateQuestion(st.ctx, &q); err != nil {
			return err
		}
		st.snap.questions[i] = q
		if positionHeld {
			return st.noteComparisonGitHeld(parent, "manual_prompt_position_unverified", errManualComparisonProof)
		}
		return nil
	}
	return nil
}

var errManualComparisonPrimaryAdvanced = errors.New("verified primary fast-forward superseded manual handoff")

func (st *step) verifyManualComparisonPromptPosition(h manualComparisonRecord) error {
	ref, tip, checkpoint, err := (workspace.Git{}).CaptureOptionalManualPrimary(st.ctx, st.snap.project.RepoPath,
		h.Acceptance.Ref, h.Acceptance.OID, st.comparisonWorktreeRoot())
	if err != nil {
		return err
	}
	if ref != h.Primary {
		return errManualComparisonProof
	}
	if tip == h.Before && checkpoint == h.Checkpoint {
		return nil
	}
	if tip == h.Acceptance.OID {
		// A genuine, already landed edge may make the existing prompt
		// answerable; it must satisfy the same independent exact fence.
		if !h.NoChange {
			return st.verifyManualComparisonLanding(h)
		}
		return errManualComparisonProof
	}
	if !h.NoChange && tip != h.Before && (workspace.Git{}).VerifyOptionalManualPrimaryAdvanceAfter(
		st.ctx, st.snap.project.RepoPath, h.Primary, h.Acceptance.Ref, h.Before, tip,
		h.Acceptance.OID, h.Checkpoint, st.comparisonWorktreeRoot()) == nil {
		return errManualComparisonPrimaryAdvanced
	}
	return errManualComparisonProof
}

func (st *step) continueManualComparison(parent string, pin comparisonAcceptancePin) error {
	state, err := st.snap.manualComparisonState(st.ctx, st.db, parent)
	if err != nil {
		return st.noteComparisonGitHeld(parent, "manual_handoff_unverified", err)
	}
	if state.blocked.Approval != "" {
		return nil
	}
	g := workspace.Git{}
	repo, root := st.snap.project.RepoPath, st.comparisonWorktreeRoot()
	entity := "objective:" + st.snap.obj.ID
	if state.arm.Question == "" {
		ref, before, checkpoint, err := g.CaptureOptionalManualPrimary(st.ctx, repo, pin.Ref, pin.OID, root)
		if err != nil {
			if state.prepare.Approval != "" && errors.Is(err, workspace.ErrOptionalCandidateDiverged) {
				return st.event(entity, model.EventOptionalManualArmBlocked, state.prepare)
			}
			return st.holdManualComparison(parent, err)
		}
		observed := manualComparisonRecord{ManualInstruction: model.ManualInstruction{Approval: parent, Acceptance: pin, Primary: ref, Before: before, PromptVersion: model.ManualInstructionPromptV1, NoChange: before == pin.OID}, Checkpoint: checkpoint}
		if state.prepare.Approval == "" {
			if !observed.ValidPosition() || !observed.Checkpoint.Valid() {
				return st.noteComparisonGitHeld(parent, "manual_integration_preexisting_unattested", errManualComparisonProof)
			}
			// This independent writer commits preparation only. A later
			// invocation must re-observe Git before making it actionable.
			return st.event(entity, model.EventOptionalManualPrepare, observed)
		}
		if state.prepare.position() != observed.position() {
			prior := state.prepare
			if !prior.NoChange && observed.Primary == prior.Primary && observed.Before != prior.Before && observed.Before != pin.OID {
				err := g.VerifyOptionalManualPrimaryAdvanceAfter(st.ctx, repo, prior.Primary, pin.Ref,
					prior.Before, observed.Before, pin.OID, prior.Checkpoint, root)
				return st.reconcileManualPreparationAdvance(parent, prior, err)
			}
			return st.event(entity, model.EventOptionalManualArmBlocked, state.prepare)
		}
		// The new native question and arm become durable together after
		// post-preparation observation; external Git and SQLite are not atomic.
		q := model.Question{Objective: st.snap.obj.ID, Scope: st.snap.obj.ID, ScopeKind: "objective",
			Kind: model.QuestionManualIntegration, Text: observed.Text(), Options: []string{"confirm", "reject"}}
		if err := st.db.CreateQuestion(st.ctx, &q); err != nil {
			return err
		}
		observed.Question = q.ID
		return st.event(entity, model.EventOptionalManualHandoff, observed)
	}
	h := state.arm
	if h.Acceptance != pin {
		return st.noteComparisonGitHeld(parent, "manual_handoff_unverified", errManualComparisonProof)
	}
	if state.rejected || state.checkedConfirmations != 1 || !slices.ContainsFunc(st.snap.questions,
		func(q model.Question) bool { return h.Matches(q, st.snap.obj.ID) && q.Answer == "confirm" }) {
		return nil
	}
	if err := st.verifyManualComparisonDecision(h); err != nil {
		return st.holdManualComparison(parent, err)
	}
	st.snap.obj.Status = model.ObjectiveDone
	if err := st.saveObjective(); err != nil {
		return err
	}
	completion := model.EventOptionalManualIntegration
	if h.NoChange {
		completion = model.EventOptionalManualNoChange
	}
	return st.event(entity, completion, h)
}

// The independent advance observation can lose the same read-only fence
// that the first capture proved. Keep that preparation pending rather than
// writing a permanent arm block based on a transient race or unknown state.
func (st *step) reconcileManualPreparationAdvance(parent string, prior manualComparisonRecord, err error) error {
	switch {
	case err == nil:
		return st.invalidateComparisonApproval(parent, "primary_advanced_during_manual_preparation")
	case errors.Is(err, workspace.ErrOptionalCandidateDiverged):
		return st.event("objective:"+st.snap.obj.ID, model.EventOptionalManualArmBlocked, prior)
	default:
		// A verified integration change still invalidates approval. All
		// unverifiable observations hold until a later tick can recheck.
		return st.holdManualComparison(parent, err)
	}
}

func (st *step) verifyManualComparisonDecision(h manualComparisonRecord) error {
	if !h.NoChange {
		return st.verifyManualComparisonLanding(h)
	}
	ref, tip, checkpoint, err := (workspace.Git{}).CaptureOptionalManualPrimary(st.ctx, st.snap.project.RepoPath,
		h.Acceptance.Ref, h.Acceptance.OID, st.comparisonWorktreeRoot())
	if err != nil {
		return err
	}
	if ref != h.Primary || tip != h.Acceptance.OID || checkpoint != h.Checkpoint {
		return errManualComparisonProof
	}
	return nil
}

func (st *step) verifyManualComparisonLanding(h manualComparisonRecord) error {
	return (workspace.Git{}).VerifyOptionalManualLandingAfter(st.ctx, st.snap.project.RepoPath,
		h.Primary, h.Acceptance.Ref, h.Before, h.Acceptance.OID, h.Checkpoint, st.comparisonWorktreeRoot())
}

func (st *step) holdManualComparison(parent string, err error) error {
	if errors.Is(err, workspace.ErrOptionalIntegrationChanged) {
		return st.invalidateComparisonApproval(parent, "integration_changed_during_manual_verification")
	}
	return st.noteComparisonGitHeld(parent, "manual_integration_unverified", errManualComparisonProof)
}

// GuardOptionalCompletionAnswers installs the native management check in
// the same reserved writer as the answer. Bare services fail closed for
// manual decisions; all Store writers share parent retirement.
func GuardOptionalCompletionAnswers(db *store.Store, svc question.Service) question.Service {
	return question.GuardManualAnswer(svc, func(ctx context.Context, q model.Question, option string) (bool, string, error) {
		s, err := loadSnap(ctx, db, q.Objective)
		if err != nil {
			return false, "", err
		}
		receipt, marked := s.comparisonCompletionReceipt()
		parent, _, accepted := s.doneApproval()
		if !marked || receipt.Acceptance == nil || s.obj.Status != model.ObjectiveDoneCandidate ||
			s.comparisonNeedsReconciliation(ctx, db) ||
			s.hasEvent("question:"+receipt.Question, comparisonApprovalInvalidated) {
			return false, "", errManualComparisonProof
		}
		state, err := s.manualComparisonState(ctx, db, receipt.Question)
		h := state.arm
		if err != nil || (state.rejected && (q.Answer != "reject" || option != "reject")) ||
			(state.checkedConfirmations != 0 && q.Answer != "confirm") ||
			!h.Matches(q, s.obj.ID) || h.Acceptance != *receipt.Acceptance ||
			q.Answer == model.OptionalManualRetired || q.Answer == model.OptionalManualHeld {
			return false, "", errManualComparisonProof
		}
		st := step{ctx: ctx, db: db, home: db.Home(), snap: s, now: clockFrom(ctx)}
		if parent.ID != receipt.Question {
			return false, "", st.invalidateComparisonApproval(receipt.Question, "exact_parent_missing_or_unbound")
		}
		if !accepted {
			// A matching, validated arm already proved prior approval.
			return false, "", st.invalidateComparisonApproval(receipt.Question, "exact_parent_no_longer_affirmative")
		}
		scope, err := st.storedComparisonScope()
		if err != nil {
			return false, "", err
		}
		if scope.Scope != h.Acceptance.Scope || scope.Ref != h.Acceptance.Ref {
			return false, "", st.invalidateComparisonApproval(receipt.Question, "acceptance_definition_changed")
		}
		custody, known := s.comparisonCustodyReceipt(receipt)
		if !known {
			return false, "", errManualComparisonProof
		}
		if len(receipt.Cards) != len(custody.Cards) {
			return false, "", st.invalidateComparisonApproval(receipt.Question, "comparison_exemption_roster_changed")
		}
		ready, excluded, err := st.comparisonGraphReady(custody)
		if err != nil {
			return false, "", err
		}
		if !ready {
			return false, "", errManualComparisonProof
		}
		if observed, err := st.observeLateComparisonExemptions(custody, excluded); observed || err != nil {
			return false, "", err // commit withdrawal but never record this answer
		}
		if option == "confirm" {
			if err := st.verifyManualComparisonDecision(h); err != nil {
				if errors.Is(err, workspace.ErrOptionalIntegrationChanged) {
					return false, "", st.invalidateComparisonApproval(receipt.Question, "integration_changed_during_manual_confirmation")
				}
				return false, "", errManualComparisonLanding
			}
			current, state := st.currentComparisonAcceptance(scope)
			if state == comparisonRefAbsent || (state == comparisonRefExact && current != h.Acceptance) {
				return false, "", st.invalidateComparisonApproval(receipt.Question, "integration_changed_during_manual_confirmation")
			}
			if state != comparisonRefExact {
				return false, "", errManualComparisonLanding
			}
		}
		// Finalization rechecks the same read-only evidence independently.
		return true, h.Proof(), nil
	})
}
