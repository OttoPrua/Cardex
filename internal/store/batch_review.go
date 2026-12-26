package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/OttoPrua/Cardex/internal/model"
)

// BatchReviewEvents preserves causal order even when ticks share a timestamp.
// A merge after a manual bind belongs to the next batch, even if its event
// precedes the verdict on that bind.
func (s *Store) BatchReviewEvents(ctx context.Context, objective string) ([]model.Event, error) {
	return s.listEvents(ctx, `SELECT id,ts,entity,event_type,data FROM events
		WHERE (entity IN (SELECT 'card:' || id FROM cards WHERE objective_id=?) AND event_type IN (?,?))
		   OR (entity=? AND event_type=?)
		ORDER BY rowid`, objective, "merge_success", model.EventBatchReviewBind, "objective:"+objective, model.EventBatchReviewVerdict)
}

// BatchReviewBinding distinguishes a standalone batch review from ordinary
// standalone tasks. A damaged binding must never fall back to another subject.
func (s *Store) BatchReviewBinding(ctx context.Context, card model.Card) (*model.BatchReviewBind, error) {
	if card.Kind != model.KindReview || len(card.Deps) != 0 {
		return nil, nil
	}
	events, err := s.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return nil, err
	}
	var bind *model.BatchReviewBind
	for _, e := range events {
		if e.Type != model.EventBatchReviewBind {
			continue
		}
		if bind != nil || json.Unmarshal(e.Data, &bind) != nil || bind == nil || !bind.Matches(card) {
			return nil, fmt.Errorf("invalid batch review binding for %s", card.ID)
		}
	}
	return bind, nil
}
