package loop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const (
	comparisonApprovalInvalidated = model.EventOptionalApprovalInvalidated
	comparisonAcceptanceRejected  = "objective_optional_comparison_acceptance_failed"
	comparisonGitHeld             = "objective_optional_comparison_git_held"
	comparisonGitUnknown          = "objective_optional_comparison_update_unknown"
)

type comparisonAcceptancePin = model.OptionalAcceptance

func exactComparisonOID(oid string) bool { return model.ExactComparisonOID(oid) }

func (st *step) comparisonWorktreeRoot() string {
	return roots.ComparisonWorktreeRoot(st.snap.project.WorktreeRoot, st.home)
}

type comparisonRefState uint8

const (
	comparisonRefUnverified comparisonRefState = iota
	comparisonRefBusy
	comparisonRefAbsent
	comparisonRefExact
)

func (st *step) storedComparisonScope() (comparisonAcceptancePin, error) {
	obj := st.snap.obj
	ref := model.ComparisonIntegrationRef(obj.IntegrationBranch)
	objectiveEpoch, projectEpoch, err := st.db.ComparisonScopeEpochs(st.ctx, obj.ID, obj.Project)
	if err != nil {
		return comparisonAcceptancePin{}, err
	}
	raw, _ := json.Marshal(struct {
		Version, Objective, Project, Repo, Ref, WorktreeRoot string
		Commands, Checklist                                  []string
		ObjectiveEpoch, ProjectEpoch                         int64
	}{"cardex-optional-manual-v1", obj.ID, obj.Project, st.snap.project.RepoPath, ref, st.comparisonWorktreeRoot(),
		append([]string{}, obj.Acceptance.Commands...), append([]string{}, obj.Acceptance.Checklist...), objectiveEpoch, projectEpoch})
	sum := sha256.Sum256(raw)
	return comparisonAcceptancePin{Ref: ref, Scope: hex.EncodeToString(sum[:])}, nil
}

func (st *step) currentComparisonAcceptance(scope comparisonAcceptancePin) (comparisonAcceptancePin, comparisonRefState) {
	oid, present, err := workspace.ObserveOptionalAcceptanceRef(st.ctx, st.snap.project.RepoPath, scope.Ref, st.comparisonWorktreeRoot())
	if errors.Is(err, workspace.ErrOptionalRepositoryBusy) {
		return comparisonAcceptancePin{}, comparisonRefBusy
	}
	if err != nil {
		return comparisonAcceptancePin{}, comparisonRefUnverified
	}
	if !present {
		return comparisonAcceptancePin{}, comparisonRefAbsent
	}
	scope.OID = oid
	return scope, comparisonRefExact
}

func (st *step) openComparisonCandidate(pin comparisonAcceptancePin, excluded []string, previous comparisonExemption) error {
	// If the externally mutable branch advanced while tests ran, do not
	// even ask for this result; qualify the current tip on a later step.
	scope, err := st.storedComparisonScope()
	if err != nil {
		return err
	}
	if current, state := st.currentComparisonAcceptance(scope); state != comparisonRefExact || current != pin {
		return nil
	}
	return st.recordComparisonCandidate(pin, excluded, previous)
}

// The caller has verified the ref and the stored scope against pin. Keep
// this part database-only for the post-acceptance completion writer.
func (st *step) recordComparisonCandidate(pin comparisonAcceptancePin, excluded []string, previous comparisonExemption) error {
	if covered, err := st.batchCovered(pin.OID); err != nil || !covered {
		return err
	}
	if previous.Question != "" {
		if _, err := st.db.RetireComparisonInstructions(st.ctx, st.snap.obj.ID, previous.Question); err != nil {
			return err
		}
	}
	if st.snap.obj.Status != model.ObjectiveDoneCandidate {
		st.snap.obj.Status = model.ObjectiveDoneCandidate
		if err := st.saveObjective(); err != nil {
			return err
		}
	}
	// Do not reuse an unrelated pending objective question, even if it has
	// the same kind/scope. Its text wasn't an exact-commit approval request.
	id, err := st.openFreshQuestion(model.QuestionDone, st.snap.obj.ID, "objective", pin.Question(), true)
	if err != nil {
		return err
	}
	cards := slices.Clone(previous.Cards)
	for _, card := range excluded {
		if !slices.Contains(cards, card) {
			cards = append(cards, card)
		}
	}
	return st.event("objective:"+st.snap.obj.ID, objectiveComparisonExemptionEvent,
		comparisonExemption{Question: id, Cards: cards, Acceptance: &pin, Supersedes: previous.Question})
}

func (s *snap) comparisonMergeUnknown() bool {
	return s.hasEvent("objective:"+s.obj.ID, comparisonGitUnknown)
}

func (st *step) acceptanceRejectedAlready(question string, pin comparisonAcceptancePin) bool {
	for _, ev := range st.snap.eventsFor("question:"+question, comparisonAcceptanceRejected) {
		var attempted comparisonAcceptancePin
		if json.Unmarshal(ev.Data, &attempted) == nil && attempted == pin {
			return true
		}
	}
	return false
}

func (st *step) invalidateComparisonApproval(question, reason string) error {
	owned, err := st.db.OptionalParentOwnedBy(st.ctx, question, st.snap.obj.ID)
	if err != nil || !owned {
		return err
	}
	if _, err := st.db.RetireComparisonInstructions(st.ctx, st.snap.obj.ID, question); err != nil {
		return err
	}
	entity := "question:" + question
	if st.snap.hasEvent(entity, comparisonApprovalInvalidated) {
		return nil
	}
	return st.event(entity, comparisonApprovalInvalidated, map[string]string{"reason": reason})
}

func (st *step) prepareAcceptedComparison(approval model.Question) error {
	owned, err := st.db.OptionalParentOwnedBy(st.ctx, approval.ID, st.snap.obj.ID)
	if err != nil || !owned {
		return err
	}
	receipt, _ := st.snap.comparisonCompletionReceipt()
	entity := "question:" + approval.ID
	invalidated := st.snap.hasEvent(entity, comparisonApprovalInvalidated)
	custody, known := st.snap.comparisonCustodyReceipt(receipt)
	if !known {
		return st.syncManualComparisonHold(approval.ID, false)
	}
	if !invalidated && len(receipt.Cards) != len(custody.Cards) {
		return st.invalidateComparisonApproval(approval.ID, "comparison_exemption_roster_changed")
	}
	scope, err := st.storedComparisonScope()
	if err != nil {
		return err
	}
	// An exact native scope change is proof even when Git cannot be opened.
	if !invalidated && (receipt.Acceptance == nil || receipt.Acceptance.Ref != scope.Ref || receipt.Acceptance.Scope != scope.Scope) {
		return st.invalidateComparisonApproval(approval.ID, "acceptance_definition_changed")
	}
	ready, excluded, err := st.comparisonGraphReady(custody)
	if err != nil {
		return err
	}
	if !invalidated && !ready {
		if err := st.syncManualComparisonHold(approval.ID, false); err != nil {
			return err
		}
	}
	if ready {
		if observed, err := st.observeLateComparisonExemptions(custody, excluded); observed || err != nil {
			return err // commit custody withdrawal before any new Git proof
		}
		ready = st.snap.comparisonNewSubjectsPresent(receipt, custody)
	}
	current, state := st.currentComparisonAcceptance(scope)
	if state == comparisonRefBusy || state == comparisonRefUnverified {
		if !invalidated {
			if err := st.syncManualComparisonHold(approval.ID, false); err != nil {
				return err
			}
		}
		if state == comparisonRefBusy {
			return st.noteComparisonGitHeld(approval.ID, "acceptance_repository_busy", workspace.ErrOptionalRepositoryBusy)
		}
		return st.noteComparisonGitHeld(approval.ID, "integration_ref_unverified", workspace.ErrOptionalRefProofAmbiguous)
	}
	if !invalidated && (state != comparisonRefExact || receipt.Acceptance.OID != current.OID) {
		return st.invalidateComparisonApproval(approval.ID, "tested_candidate_no_longer_matches")
	}
	if !ready || state != comparisonRefExact {
		return nil
	}
	if invalidated {
		if st.acceptanceRejectedAlready(approval.ID, current) {
			return nil
		}
		if st.pendingComparisonTest != nil {
			// Defer external checkout & acceptance commands until after this
			// SQLite write transaction commits.
			*st.pendingComparisonTest = &pendingComparisonRequalification{
				approvalID: approval.ID,
				pin:        current,
				custody:    custody,
				excluded:   excluded,
			}
			return nil
		}
		outcome, err := st.testComparisonAcceptance(current)
		if err != nil {
			return err
		}
		switch outcome {
		case comparisonQualificationUnverified:
			return st.noteComparisonGitHeld(approval.ID, "acceptance_checkout_unverified", workspace.ErrOptionalRefProofAmbiguous)
		case comparisonQualificationRejected:
			return st.event(entity, comparisonAcceptanceRejected, current)
		case comparisonQualificationPassed:
			return st.openComparisonCandidate(current, excluded, custody)
		}
		return nil
	}
	if err := st.syncManualComparisonHold(approval.ID, true); err != nil {
		return err
	}
	if st.snap.hasEvent(entity, comparisonApprovalInvalidated) {
		return nil
	}
	return st.continueManualComparison(approval.ID, current)
}

func (st *step) noteComparisonGitHeld(question, reason string, diagnostic error) error {
	entity := "question:" + question
	for _, ev := range st.snap.eventsFor(entity, comparisonGitHeld) {
		var data map[string]string
		if json.Unmarshal(ev.Data, &data) == nil && data["reason"] == reason {
			return nil
		}
	}
	st.comparisonDiagnostic = diagnostic
	return st.event(entity, comparisonGitHeld, map[string]string{"reason": reason})
}
