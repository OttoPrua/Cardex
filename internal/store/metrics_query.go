package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// CardIndex is the card identity needed to attribute attempts to a design node.
// It omits bodies and other large fields.
type CardIndex struct {
	ID        string
	Objective string
	Node      string
	Kind      model.CardKind
	Tier      model.Tier
	Status    model.CardStatus
}

// DesignRoundNote is the stored progress flag from loop.design_round.
// The round summary is left in the database.
type DesignRoundNote struct {
	Node     string
	Card     string
	Progress bool
	At       time.Time
}

// ListCardIndex returns card identity without bodies.
func (s *Store) ListCardIndex(ctx context.Context, objectiveID string) ([]CardIndex, error) {
	q := `SELECT id, objective_id, node_id, kind, tier, status FROM cards`
	var args []any
	if objectiveID != "" {
		q += ` WHERE objective_id=?`
		args = append(args, objectiveID)
	}
	q += ` ORDER BY id`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CardIndex{}
	for rows.Next() {
		var item CardIndex
		var kind, tier, status string
		if err := rows.Scan(&item.ID, &item.Objective, &item.Node, &kind, &tier, &status); err != nil {
			return nil, err
		}
		item.Kind = model.CardKind(kind)
		translated, err := model.TranslateLegacyTier(model.Tier(tier))
		if err != nil {
			return nil, err
		}
		item.Tier = translated
		item.Status = model.CardStatus(status)
		out = append(out, item)
	}
	return out, rows.Err()
}

// ListDesignRoundNotes reads loop.design_round rows and keeps only the card
// and progress flag. Unrelated event payloads stay unread.
func (s *Store) ListDesignRoundNotes(ctx context.Context) ([]DesignRoundNote, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT entity, ts, data FROM events WHERE event_type=?`, "loop.design_round")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DesignRoundNote{}
	for rows.Next() {
		var entity, ts, data string
		if err := rows.Scan(&entity, &ts, &data); err != nil {
			return nil, err
		}
		node, ok := strings.CutPrefix(entity, "node:")
		if !ok || node == "" {
			continue
		}
		at, err := parseTime(ts)
		if err != nil {
			return nil, err
		}
		var rec struct {
			Card     string `json:"card"`
			Progress bool   `json:"progress"`
		}
		if json.Unmarshal([]byte(data), &rec) != nil || rec.Card == "" {
			continue
		}
		out = append(out, DesignRoundNote{Node: node, Card: rec.Card, Progress: rec.Progress, At: at})
	}
	return out, rows.Err()
}

// ListObjectiveFacts returns stored shared research facts for one objective
// or for every objective. A missing table is reported separately so a
// read-only inspect of an old store can mark reuse unavailable.
func (s *Store) ListObjectiveFacts(ctx context.Context, objectiveID string) ([]model.ObjectiveFact, error) {
	q := `SELECT objective_id, fact_key, question_text, answer, evidence, cited_paths, confidence, commit_sha, source_node_id, source_card_id, status, updated_at FROM objective_facts`
	var args []any
	if objectiveID != "" {
		q += ` WHERE objective_id=?`
		args = append(args, objectiveID)
	}
	q += ` ORDER BY objective_id, fact_key`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		if isMissingTable(err) {
			return nil, ErrObjectiveFactsUnavailable
		}
		return nil, err
	}
	defer rows.Close()
	out := []model.ObjectiveFact{}
	for rows.Next() {
		var f model.ObjectiveFact
		var cited, updated string
		if err := rows.Scan(&f.ObjectiveID, &f.FactKey, &f.QuestionText, &f.Answer, &f.Evidence, &cited, &f.Confidence, &f.Commit, &f.SourceNodeID, &f.SourceCardID, &f.Status, &updated); err != nil {
			return nil, err
		}
		if err := parseJSON(cited, &f.CitedPaths); err != nil {
			return nil, err
		}
		f.UpdatedAt, err = parseTime(updated)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ErrObjectiveFactsUnavailable means this store has no objective_facts table.
var ErrObjectiveFactsUnavailable = fmt.Errorf("objective_facts table is unavailable")

func isMissingTable(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table")
}
