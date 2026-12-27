package store

import (
	"context"
	"fmt"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
)

func prepareObjective(o *model.Objective) error {
	if o == nil {
		return fmt.Errorf("nil objective")
	}
	id, err := ensureID(o.ID, "o")
	if err != nil {
		return err
	}
	o.ID = id
	if !o.Mode.Valid() {
		return invalid("mode", o.Mode)
	}
	if !o.FreezeMode.Valid() {
		return invalid("freeze_mode", o.FreezeMode)
	}
	if !o.Status.Valid() {
		return invalid("status", o.Status)
	}
	o.Acceptance.Commands = normStrings(o.Acceptance.Commands)
	o.Acceptance.Checklist = normStrings(o.Acceptance.Checklist)
	if err := normReview("objective review", &o.Review, true); err != nil {
		return err
	}
	return normEvents(&o.Events)
}

func (s *Store) CreateObjective(ctx context.Context, o *model.Objective) error {
	if err := prepareObjective(o); err != nil {
		return err
	}
	hardRules, err := normalizeHardRules(o.HardRules)
	if err != nil {
		return err
	}
	o.HardRules = hardRules
	rules, err := mustJSON(hardRules)
	if err != nil {
		return err
	}
	raw, err := mustJSON(o.Acceptance)
	if err != nil {
		return err
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO objectives(id, project_id, title, acceptance, soft_tokens, hard_tokens, priority, mode, freeze_mode, origin, status, integration_branch, channel, model, review, events, hard_rules) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, o.Project, o.Title, raw, o.Budget.SoftTokens, o.Budget.HardTokens, o.Priority, string(o.Mode), string(o.FreezeMode), o.Origin, string(o.Status), o.IntegrationBranch, o.Channel, o.Model, o.Review, o.Events, rules)
	return err
}

func (s *Store) GetObjective(ctx context.Context, id string) (model.Objective, error) {
	row := s.q(ctx).QueryRowContext(ctx, objectiveSelect+` WHERE id=?`, id)
	return scanObjective(row)
}

func (s *Store) UpdateObjective(ctx context.Context, o *model.Objective) error {
	if o == nil || o.ID == "" {
		return fmt.Errorf("objective id required")
	}
	if !o.Mode.Valid() || !o.FreezeMode.Valid() || !o.Status.Valid() {
		return fmt.Errorf("invalid objective enum")
	}
	if err := normReview("objective review", &o.Review, true); err != nil {
		return err
	}
	if err := normEvents(&o.Events); err != nil {
		return err
	}
	o.Acceptance.Commands = normStrings(o.Acceptance.Commands)
	o.Acceptance.Checklist = normStrings(o.Acceptance.Checklist)
	hardRules, err := normalizeHardRules(o.HardRules)
	if err != nil {
		return err
	}
	o.HardRules = hardRules
	rules, err := mustJSON(hardRules)
	if err != nil {
		return err
	}
	raw, err := mustJSON(o.Acceptance)
	if err != nil {
		return err
	}
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		var project, ref, rawBefore string
		if err := s.q(tx).QueryRowContext(tx, `SELECT project_id,integration_branch,acceptance FROM objectives WHERE id=?`, o.ID).Scan(&project, &ref, &rawBefore); err != nil {
			return err
		}
		var before model.Acceptance
		changed := !unambiguousOptionalAcceptance(rawBefore) || parseJSON(rawBefore, &before) != nil || project != o.Project || model.ComparisonIntegrationRef(ref) != model.ComparisonIntegrationRef(o.IntegrationBranch) ||
			!slices.Equal(normStrings(before.Commands), o.Acceptance.Commands) || !slices.Equal(normStrings(before.Checklist), o.Acceptance.Checklist)
		res, err := s.q(tx).ExecContext(tx, `UPDATE objectives SET project_id=?, title=?, acceptance=?, soft_tokens=?, hard_tokens=?, priority=?, mode=?, freeze_mode=?, origin=?, status=?, integration_branch=?, channel=?, model=?, review=?, events=?, hard_rules=? WHERE id=?`,
			o.Project, o.Title, raw, o.Budget.SoftTokens, o.Budget.HardTokens, o.Priority, string(o.Mode), string(o.FreezeMode), o.Origin, string(o.Status), o.IntegrationBranch, o.Channel, o.Model, o.Review, o.Events, rules, o.ID)
		if err := rowsAffected(res, err); err != nil {
			return err
		}
		if changed {
			return s.recordComparisonScope(tx, "objective", o.ID)
		}
		return nil
	})
}

func (s *Store) DeleteObjective(ctx context.Context, id string) error {
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		res, err := s.q(tx).ExecContext(tx, `DELETE FROM objectives WHERE id=?`, id)
		if err := rowsAffected(res, err); err != nil {
			return err
		}
		return s.recordComparisonScope(tx, "objective", id)
	})
}

func (s *Store) ListObjectives(ctx context.Context, projectID string) ([]model.Objective, error) {
	if projectID != "" {
		return s.listObjectives(ctx, " WHERE project_id=?", projectID)
	}
	return s.listObjectives(ctx, "")
}

// ListSchedulingObjectives omits historical acceptance and hard-rule payloads.
// Re-read between scheduler phases since the preceding phase may change status.
func (s *Store) ListSchedulingObjectives(ctx context.Context) ([]model.Objective, error) {
	return s.listObjectives(ctx, schedulingObjectivesWhere, model.ObjectiveActive, model.ObjectiveDoneCandidate)
}

const schedulingObjectivesWhere = " WHERE status IN (?,?)"

// PersistentMergeWaitReason identifies isolated cards awaiting approval.
const PersistentMergeWaitReason = "persistent_merge_error"
const mergeWork = `status='merge_queued'
	OR (status='needs_input' AND wait_reason='` + PersistentMergeWaitReason + `')
	OR (status='merged' AND kind IN ('repair','rebase'))`

const mergeObjectivesWhere = ` WHERE status IN ('active','done_candidate') AND id IN (
	SELECT objective_id FROM cards WHERE status IN ('merge_queued','needs_input','merged') AND (` + mergeWork + `)
	UNION ALL SELECT id FROM objectives WHERE status='active' AND mode='manual' AND review='batch')`

// ListMergeObjectives includes isolated approvals and interrupted repair
// chains even with an empty queue. Manual batches also need a review step.
func (s *Store) ListMergeObjectives(ctx context.Context) ([]model.Objective, error) {
	return s.listObjectives(ctx, mergeObjectivesWhere)
}

func (s *Store) HasObjectives(ctx context.Context) (bool, error) {
	var found bool
	err := s.q(ctx).QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM objectives)`).Scan(&found)
	return found, err
}

const objectiveSelect = `SELECT id, project_id, title, acceptance, soft_tokens, hard_tokens, priority, mode, freeze_mode, origin, status, integration_branch, channel, model, review, events, hard_rules FROM objectives`

func (s *Store) listObjectives(ctx context.Context, where string, args ...any) ([]model.Objective, error) {
	q := objectiveSelect + where + ` ORDER BY id`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Objective{}
	for rows.Next() {
		item, err := scanObjective(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanObjective(sc scanner) (model.Objective, error) {
	var o model.Objective
	var acceptance, mode, freeze, status, rules string
	if err := sc.Scan(&o.ID, &o.Project, &o.Title, &acceptance, &o.Budget.SoftTokens, &o.Budget.HardTokens, &o.Priority, &mode, &freeze, &o.Origin, &status, &o.IntegrationBranch, &o.Channel, &o.Model, &o.Review, &o.Events, &rules); err != nil {
		return o, err
	}
	if err := parseJSON(acceptance, &o.Acceptance); err != nil {
		return o, err
	}
	o.Acceptance.Commands = normStrings(o.Acceptance.Commands)
	o.Acceptance.Checklist = normStrings(o.Acceptance.Checklist)
	o.Mode = model.ObjectiveMode(mode)
	o.FreezeMode = model.FreezeMode(freeze)
	o.Status = model.ObjectiveStatus(status)
	if err := parseJSON(rules, &o.HardRules); err != nil {
		return o, err
	}
	return o, nil
}
