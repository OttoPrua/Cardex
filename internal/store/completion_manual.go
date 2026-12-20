package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const comparisonScopeEvent = "optional_comparison_scope_changed"
const comparisonScopeNamespace = "optional-comparison-scope:"

// OptionalCompletionEventSequence reads authority records in SQLite insertion
// order. Application clocks and random event IDs are not causal.
func (s *Store) OptionalCompletionEventSequence(ctx context.Context, objective string) ([]model.Event, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT id,ts,entity,event_type,data FROM events
		WHERE entity=? AND event_type IN (?,?,?,?,?,?,?) ORDER BY rowid`, "objective:"+objective,
		model.EventOptionalManualPrepare, model.EventOptionalManualHandoff,
		model.EventOptionalManualArmBlocked, model.EventManualIntegrationDecision,
		model.EventOptionalGitEntry, model.EventOptionalGitEntryClosed, model.EventOptionalComparisonCompletion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []model.Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// OptionalManualQuestionClaims identifies historical claimants by the
// globally unique question ID, independent of mutable question fields.
func (s *Store) OptionalManualQuestionClaims(ctx context.Context, question string) (int, string, error) {
	return s.optionalQuestionClaims(ctx, question, model.EventOptionalManualHandoff)
}

// OptionalManualClaimIDs returns question IDs named by optional-manual or
// optional-comparison claim events. A management poll can skip the per-question
// claim scan when an ordinary question is absent from this set.
func (s *Store) OptionalManualClaimIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT event_type, data FROM events WHERE event_type IN (?,?)`,
		model.EventOptionalManualHandoff, model.EventOptionalComparisonCompletion)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var kind string
		var raw []byte
		if err := rows.Scan(&kind, &raw); err != nil {
			return nil, err
		}
		var claim model.HistoricalIdentity
		if kind == model.EventOptionalManualHandoff {
			claim = model.ManualQuestionIdentity(raw)
		} else {
			claim = model.OptionalParentIdentity(raw)
		}
		for _, id := range claim.IDs {
			out[id] = true
		}
	}
	return out, rows.Err()
}

// optionalQuestionClaims counts own-role claims while making any opposing
// durable role a denial. An opposing role alone does not claim this role.
func (s *Store) optionalQuestionClaims(ctx context.Context, question, role string) (int, string, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT event_type,entity,data FROM events WHERE event_type IN (?,?)`,
		model.EventOptionalManualHandoff, model.EventOptionalComparisonCompletion)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	var count, opposing int
	var owner string
	for rows.Next() {
		var kind, entity string
		var raw []byte
		if err := rows.Scan(&kind, &entity, &raw); err != nil {
			return 0, "", err
		}
		var claim model.HistoricalIdentity
		if kind == model.EventOptionalManualHandoff {
			claim = model.ManualQuestionIdentity(raw)
		} else {
			claim = model.OptionalParentIdentity(raw)
		}
		if weight := claim.ClaimWeight(question); weight != 0 {
			if kind == role {
				count += weight
				owner = entity
			} else {
				opposing += weight
			}
		}
	}
	if count != 0 && opposing != 0 {
		return count + opposing, "", rows.Err()
	}
	return count, owner, rows.Err()
}

// PriorOptionalManualApproval is only for withdrawing earlier authority.
func (s *Store) PriorOptionalManualApproval(ctx context.Context, objective string, receipt model.OptionalReceipt, events []model.Event) (bool, error) {
	if receipt.Acceptance == nil {
		return false, nil
	}
	if model.PriorOptionalManualPrepare(objective, receipt, events) {
		return true, nil
	}
	for _, h := range model.AttributedManualInstructions(objective, events) {
		if h.Approval != receipt.Question || h.Acceptance != *receipt.Acceptance {
			continue
		}
		count, owner, err := s.OptionalManualQuestionClaims(ctx, h.Question)
		if err != nil {
			return false, err
		}
		if count == 1 && owner == "objective:"+objective {
			return true, nil
		}
	}
	return false, nil
}

// Legacy empty acceptance is still interpreted as having no requirements.
func unambiguousOptionalAcceptance(raw string) bool {
	return raw == "" || model.UniqueHistoricalJSON([]byte(raw))
}

func (s *Store) ComparisonScopeEpochs(ctx context.Context, objective, project string) (int64, int64, error) {
	var a, b int64
	var acceptance string
	err := s.q(ctx).QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM events WHERE entity=? AND event_type=?),
		(SELECT count(*) FROM events WHERE entity=? AND event_type=?),
		o.acceptance FROM objectives o WHERE o.id=? AND o.project_id=?`,
		comparisonScopeNamespace+"objective:"+objective, comparisonScopeEvent,
		comparisonScopeNamespace+"project:"+project, comparisonScopeEvent, objective, project).Scan(&a, &b, &acceptance)
	if err == nil && !unambiguousOptionalAcceptance(acceptance) {
		err = errors.New("optional comparison acceptance definition is not verifiable")
	}
	return a, b, err
}

// recordComparisonScope changes durable authority and retires only exact
// associated pending instructions inside the existing native write tx.
func (s *Store) recordComparisonScope(ctx context.Context, kind, id string) error {
	if err := s.AppendEvent(ctx, &model.Event{Entity: comparisonScopeNamespace + kind + ":" + id, Type: comparisonScopeEvent}); err != nil {
		return err
	}
	predicate := "q.objective_id=?"
	if kind == "project" {
		predicate = "q.objective_id IN (SELECT id FROM objectives WHERE project_id=?)"
	}
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT DISTINCT q.objective_id FROM questions q WHERE `+predicate+
		` AND q.kind=? AND q.answer IN ('',?)`, id, model.QuestionManualIntegration, model.OptionalManualHeld)
	if err != nil {
		return err
	}
	defer rows.Close()
	var objectives []string
	for rows.Next() {
		var objective string
		if err := rows.Scan(&objective); err != nil {
			return err
		}
		objectives = append(objectives, objective)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, objective := range objectives {
		if _, err := s.RetireComparisonInstructions(ctx, objective, ""); err != nil {
			return err
		}
	}
	return nil
}

// RetireComparisonInstructions can only deactivate positively attributed
// prompts. An incomplete arm is not thereby trusted for any other purpose.
func (s *Store) RetireComparisonInstructions(ctx context.Context, objective, parent string) (bool, error) {
	var related bool
	err := s.WithWriteTx(ctx, func(tx context.Context) error {
		events, err := s.OptionalCompletionEventSequence(tx, objective)
		if err != nil {
			return err
		}
		related, err = s.retireComparisonInstructions(tx, objective, parent, events)
		return err
	})
	return related, err
}

func (s *Store) retireComparisonInstructions(ctx context.Context, objective, parent string, events []model.Event) (bool, error) {
	links := model.AttributedManualInstructions(objective, events)
	if len(links) == 0 {
		return false, nil
	}
	questions, err := s.ListQuestions(ctx, objective)
	if err != nil {
		return false, err
	}
	related := false
	for _, q := range questions {
		h, ok := links[q.ID]
		if !ok || (parent != "" && h.Approval != parent) || !h.Matches(q, objective) {
			continue
		}
		count, owner, err := s.OptionalManualQuestionClaims(ctx, q.ID)
		if err != nil {
			return false, err
		}
		if count != 1 || owner != "objective:"+objective {
			continue
		}
		parentOwned, err := s.OptionalParentOwnedBy(ctx, h.Approval, objective)
		if err != nil {
			return false, err
		}
		if !parentOwned {
			continue
		}
		related = true
		if q.Answer != "" && q.Answer != model.OptionalManualHeld {
			continue
		}
		res, err := s.q(ctx).ExecContext(ctx, `UPDATE questions SET answer=? WHERE id=? AND answer=?`, model.OptionalManualRetired, q.ID, q.Answer)
		if err := rowsAffected(res, err); err != nil {
			return false, err
		}
	}
	return related, nil
}

// revokeComparisonParent is called under the authoritative question writer.
// A nil next records a native deletion, not a transient lookup failure.
func (s *Store) revokeComparisonParent(ctx context.Context, id string, next *model.Question, creating bool) error {
	// The question ID is the receipt key. The current row can be missing or
	// imported with a damaged scope, kind or text; never use it to choose
	// which objective owns a potentially live, historically pinned parent.
	objective, receipt, events, err := s.comparisonParentHistory(ctx, id)
	if err != nil || receipt.Acceptance == nil {
		return err
	}
	var old model.Question
	var oldOptions string
	err = s.q(ctx).QueryRowContext(ctx, `SELECT objective_id,scope,scope_kind,kind,text,answer,options FROM questions WHERE id=?`, id).
		Scan(&old.Objective, &old.Scope, &old.ScopeKind, &old.Kind, &old.Text, &old.Answer, &oldOptions)
	oldMissing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !oldMissing {
		return err
	}
	if creating && !oldMissing {
		// A colliding INSERT cannot change the existing decision. Keep
		// that ordinary uniqueness error without revoking the live row.
		return nil
	}
	oldOwned := err == nil && comparisonParentScope(&old) && old.Objective == objective && receipt.Acceptance.MatchesParent(old.Text)
	newOwned := comparisonParentScope(next) && next.Objective == objective && receipt.Acceptance.MatchesParent(next.Text)
	if oldOwned && newOwned && old.Text == next.Text && model.ComparisonApproved(old.Answer) &&
		model.ComparisonSelectedApproval(*next) {
		if err := parseJSON(oldOptions, &old.Options); err == nil &&
			model.ComparisonSelectedApproval(old) && sameComparisonChoices(oldOptions, next.Options) {
			return nil
		}
	}
	advanced, err := s.PriorOptionalManualApproval(ctx, objective, receipt, events)
	if err != nil {
		return err
	}
	// A genuine first prompt can receive a decision. A native delete of
	// an exact parent still records a tombstone even before approval.
	if !advanced && (!oldOwned || (next != nil && !model.ComparisonApproved(old.Answer))) {
		return nil
	}
	if _, err := s.retireComparisonInstructions(ctx, objective, id, events); err != nil {
		return err
	}
	reason := "exact_parent_approval_withdrawn"
	if next == nil {
		reason = "exact_parent_deleted"
	} else if oldMissing {
		reason = "exact_parent_missing_before_recreation"
	}
	return s.recordComparisonParentRevocation(ctx, id, reason)
}

// OptionalParentClaimOwner identifies all durable parent claims before any
// workflow reads or mutates authority. It does not validate receipt content.
func (s *Store) OptionalParentClaimOwner(ctx context.Context, id string) (string, int, error) {
	count, entity, err := s.optionalQuestionClaims(ctx, id, model.EventOptionalComparisonCompletion)
	objective, named := strings.CutPrefix(entity, "objective:")
	if !named || !model.ComparisonReceiptID(objective) {
		return "", count, err // a recognizable claimant may not have a verifiable owner
	}
	return objective, count, err
}

func (s *Store) OptionalParentOwnedBy(ctx context.Context, id, objective string) (bool, error) {
	owner, count, err := s.OptionalParentClaimOwner(ctx, id)
	return count == 1 && owner != "" && owner == objective, err
}

func (s *Store) comparisonParentHistory(ctx context.Context, id string) (string, model.OptionalReceipt, []model.Event, error) {
	objective, count, err := s.OptionalParentClaimOwner(ctx, id)
	if err != nil {
		return "", model.OptionalReceipt{}, nil, err
	}
	if count > 1 || (count == 1 && objective == "") {
		return "", model.OptionalReceipt{}, nil, errors.New("optional completion parent history has ambiguous objective ownership")
	}
	if count == 0 {
		return "", model.OptionalReceipt{}, nil, nil
	}
	events, err := s.OptionalCompletionEventSequence(ctx, objective)
	if err != nil {
		return "", model.OptionalReceipt{}, nil, err
	}
	history := model.OptionalReceiptRetirementOnly(objective, events)
	return objective, history[id], events, nil
}

func comparisonParentScope(q *model.Question) bool {
	return q != nil && q.Kind == model.QuestionDone && q.Objective != "" && q.Scope == q.Objective && q.ScopeKind == "objective"
}

func (s *Store) recordComparisonParentRevocation(ctx context.Context, id, reason string) error {
	entity := "question:" + id
	prior, err := s.ListEvents(ctx, entity)
	if err != nil {
		return err
	}
	for _, e := range prior {
		if e.Type == model.EventOptionalApprovalInvalidated {
			return nil
		}
	}
	data, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{Entity: entity, Type: model.EventOptionalApprovalInvalidated, Data: data})
}

// Menus are compared as sets of exact native inputs, since rendering order
// and duplicate entries do not change the options the writer can select.
func sameComparisonChoices(old string, next []string) bool {
	var previous []string
	if err := parseJSON(old, &previous); err != nil {
		return false
	}
	newChoices := slices.Clone(next)
	slices.Sort(previous)
	slices.Sort(newChoices)
	return slices.Equal(slices.Compact(previous), slices.Compact(newChoices))
}
