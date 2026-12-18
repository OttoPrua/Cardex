package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func (s *Store) GetObjectiveFact(ctx context.Context, objectiveID, factKey string) (model.ObjectiveFact, bool, error) {
	var f model.ObjectiveFact
	var cited, updated string
	err := s.q(ctx).QueryRowContext(ctx,
		`SELECT objective_id, fact_key, question_text, answer, evidence, cited_paths, confidence, commit_sha, source_node_id, source_card_id, status, updated_at FROM objective_facts WHERE objective_id=? AND fact_key=?`,
		objectiveID, factKey,
	).Scan(&f.ObjectiveID, &f.FactKey, &f.QuestionText, &f.Answer, &f.Evidence, &cited, &f.Confidence, &f.Commit, &f.SourceNodeID, &f.SourceCardID, &f.Status, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ObjectiveFact{}, false, nil
	}
	if err != nil {
		return model.ObjectiveFact{}, false, err
	}
	if err := parseJSON(cited, &f.CitedPaths); err != nil {
		return model.ObjectiveFact{}, false, err
	}
	f.UpdatedAt, err = parseTime(updated)
	if err != nil {
		return model.ObjectiveFact{}, false, err
	}
	return f, true, nil
}

func (s *Store) UpsertObjectiveFact(ctx context.Context, f model.ObjectiveFact) error {
	if f.UpdatedAt.IsZero() {
		f.UpdatedAt = time.Now().UTC()
	}
	cited := f.CitedPaths
	if cited == nil {
		cited = []string{}
	}
	rawCited, err := mustJSON(cited)
	if err != nil {
		return err
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO objective_facts(
		objective_id, fact_key, question_text, answer, evidence, cited_paths, confidence, commit_sha, source_node_id, source_card_id, status, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
	ON CONFLICT(objective_id, fact_key) DO UPDATE SET
		question_text=excluded.question_text,
		answer=excluded.answer,
		evidence=excluded.evidence,
		cited_paths=excluded.cited_paths,
		confidence=excluded.confidence,
		commit_sha=excluded.commit_sha,
		source_node_id=excluded.source_node_id,
		source_card_id=excluded.source_card_id,
		status=excluded.status,
		updated_at=excluded.updated_at`,
		f.ObjectiveID, f.FactKey, f.QuestionText, f.Answer, f.Evidence, rawCited, f.Confidence, f.Commit, f.SourceNodeID, f.SourceCardID, f.Status, formatTime(f.UpdatedAt),
	)
	return err
}

func (s *Store) DeleteResearchingObjectiveFact(ctx context.Context, objectiveID, factKey, sourceCardID string) error {
	_, err := s.q(ctx).ExecContext(ctx,
		`DELETE FROM objective_facts WHERE objective_id=? AND fact_key=? AND source_card_id=? AND status='researching'`,
		objectiveID, factKey, sourceCardID,
	)
	return err
}
