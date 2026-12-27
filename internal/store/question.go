package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
)

func prepareQuestion(q *model.Question) error {
	if q == nil {
		return fmt.Errorf("nil question")
	}
	id, err := ensureID(q.ID, "q")
	if err != nil {
		return err
	}
	q.ID = id
	if !q.Kind.Valid() {
		return invalid("question kind", q.Kind)
	}
	q.Options = normStrings(q.Options)
	if q.Deliveries == nil {
		q.Deliveries = []model.Delivery{}
	}
	return nil
}

func (s *Store) CreateQuestion(ctx context.Context, q *model.Question) error {
	explicitID := q != nil && q.ID != ""
	if err := prepareQuestion(q); err != nil {
		return err
	}
	options, err := mustJSON(q.Options)
	if err != nil {
		return err
	}
	deliveries, err := mustJSON(q.Deliveries)
	if err != nil {
		return err
	}
	insert := func(ctx context.Context) error {
		_, err := s.q(ctx).ExecContext(ctx, `INSERT INTO questions(id, objective_id, scope, scope_kind, kind, text, options, answer, deliveries) VALUES (?,?,?,?,?,?,?,?,?)`,
			q.ID, q.Objective, q.Scope, q.ScopeKind, string(q.Kind), q.Text, options, q.Answer, deliveries)
		return err
	}
	if !explicitID {
		return insert(ctx)
	}
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.revokeComparisonParent(tx, q.ID, q, true); err != nil {
			return err
		}
		return insert(tx)
	})
}

func (s *Store) GetQuestion(ctx context.Context, id string) (model.Question, error) {
	row := s.q(ctx).QueryRowContext(ctx, questionSelect+` WHERE id=?`, id)
	return scanQuestion(row)
}

func (s *Store) UpdateQuestion(ctx context.Context, q *model.Question) error {
	if q == nil || q.ID == "" {
		return fmt.Errorf("question id required")
	}
	if !q.Kind.Valid() {
		return invalid("question kind", q.Kind)
	}
	q.Options = normStrings(q.Options)
	if q.Deliveries == nil {
		q.Deliveries = []model.Delivery{}
	}
	options, err := mustJSON(q.Options)
	if err != nil {
		return err
	}
	deliveries, err := mustJSON(q.Deliveries)
	if err != nil {
		return err
	}
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.revokeComparisonParent(tx, q.ID, q, false); err != nil {
			return err
		}
		res, err := s.q(tx).ExecContext(tx, `UPDATE questions SET objective_id=?, scope=?, scope_kind=?, kind=?, text=?, options=?, answer=?, deliveries=? WHERE id=?`,
			q.Objective, q.Scope, q.ScopeKind, string(q.Kind), q.Text, options, q.Answer, deliveries, q.ID)
		return rowsAffected(res, err)
	})
}

// RecordFirstQuestionDelivery records a successful first handoff without
// rewriting the question or its decision. The transport runs outside the
// writer transaction, so only a still-matching prompt receives its receipt.
func (s *Store) RecordFirstQuestionDelivery(ctx context.Context, delivered model.Question, receipt model.Delivery) error {
	if delivered.ID == "" {
		return fmt.Errorf("question id required")
	}
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		current, err := s.GetQuestion(tx, delivered.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(current.Deliveries) != 0 || current.Objective != delivered.Objective ||
			current.Scope != delivered.Scope || current.ScopeKind != delivered.ScopeKind ||
			current.Kind != delivered.Kind || current.Text != delivered.Text ||
			!slices.Equal(current.Options, delivered.Options) {
			return nil
		}
		data, err := mustJSON([]model.Delivery{receipt})
		if err != nil {
			return err
		}
		// No semantic fields are written, so no parent-retirement check is
		// needed. The reserved writer serializes competing first receipts.
		res, err := s.q(tx).ExecContext(tx, `UPDATE questions SET deliveries=? WHERE id=?`, data, delivered.ID)
		return rowsAffected(res, err)
	})
}

func (s *Store) DeleteQuestion(ctx context.Context, id string) error {
	return s.WithWriteTx(ctx, func(tx context.Context) error {
		if err := s.revokeComparisonParent(tx, id, nil, false); err != nil {
			return err
		}
		res, err := s.q(tx).ExecContext(tx, `DELETE FROM questions WHERE id=?`, id)
		return rowsAffected(res, err)
	})
}

const questionSelect = `SELECT id, objective_id, scope, scope_kind, kind, text, options, answer, deliveries FROM questions`

// FindPendingCardQuestion matches the card scope across objectives, since a
// review can ask about a card that belongs to a different objective.
func (s *Store) FindPendingCardQuestion(ctx context.Context, cardID string) (*model.Question, error) {
	row := s.q(ctx).QueryRowContext(ctx, questionSelect+`
		WHERE scope=? AND scope_kind IN ('card', '') AND answer='' ORDER BY id LIMIT 1`, cardID)
	question, err := scanQuestion(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &question, nil
}

func (s *Store) ListQuestions(ctx context.Context, objectiveID string) ([]model.Question, error) {
	q := questionSelect
	var args []any
	if objectiveID != "" {
		q += ` WHERE objective_id=?`
		args = append(args, objectiveID)
	}
	q += ` ORDER BY id`
	return s.listQuestions(ctx, q, args...)
}

// An unanswered member can still require its answered peers for a pinned
// wake retry. Both wake protocols bind every member to the same objective.
// Keep that snapshot intact while omitting entirely settled objectives.
const notificationQuestionsSQL = questionSelect + ` WHERE objective_id IN
	(SELECT objective_id FROM questions WHERE answer='') ORDER BY id`

func (s *Store) ListNotificationQuestions(ctx context.Context) ([]model.Question, error) {
	return s.listQuestions(ctx, notificationQuestionsSQL)
}

// Keep answers to node decisions (including reopen, freeze and old stall
// episodes). Disposition and completion use the full question history.
const stepQuestionsSQL = questionSelect + ` WHERE objective_id=?1 AND
	(answer='' OR scope IN (SELECT id FROM design_nodes WHERE objective_id=?1)) ORDER BY id`

func (s *Store) ListStepQuestions(ctx context.Context, objective string) ([]model.Question, error) {
	return s.listQuestions(ctx, stepQuestionsSQL, objective)
}

func (s *Store) listQuestions(ctx context.Context, q string, args ...any) ([]model.Question, error) {
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Question{}
	for rows.Next() {
		item, err := scanQuestion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanQuestion(sc scanner) (model.Question, error) {
	var q model.Question
	var kind, options, deliveries string
	if err := sc.Scan(&q.ID, &q.Objective, &q.Scope, &q.ScopeKind, &kind, &q.Text, &options, &q.Answer, &deliveries); err != nil {
		return q, err
	}
	q.Kind = model.QuestionKind(kind)
	if err := parseJSON(options, &q.Options); err != nil {
		return q, err
	}
	if err := parseJSON(deliveries, &q.Deliveries); err != nil {
		return q, err
	}
	q.Options = normStrings(q.Options)
	if q.Deliveries == nil {
		q.Deliveries = []model.Delivery{}
	}
	return q, nil
}
