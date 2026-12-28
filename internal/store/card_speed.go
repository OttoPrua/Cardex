package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const eventCardSpeedSet = "card_speed_set"

type cardSpeedRecord struct {
	Speed string `json:"speed"`
}

// SetCardSpeed records the card speed as an event. Empty clears it.
// Only "" and "fast" are accepted. Schema is unchanged.
func (s *Store) SetCardSpeed(ctx context.Context, cardID, speed string) error {
	if cardID == "" {
		return fmt.Errorf("card id required")
	}
	normalized, err := model.NormalizeSpeed(speed)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(cardSpeedRecord{Speed: normalized})
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{
		Entity: "card:" + cardID,
		Type:   eventCardSpeedSet,
		Data:   raw,
	})
}

func (s *Store) loadCardSpeed(ctx context.Context, c *model.Card) error {
	if c == nil || c.ID == "" {
		return nil
	}
	events, err := s.ListEvents(ctx, "card:"+c.ID)
	if err != nil {
		return err
	}
	applyCardSpeedEvents(c, events)
	return nil
}

func (s *Store) loadCardSpeeds(ctx context.Context, cards []model.Card) error {
	if len(cards) == 0 {
		return nil
	}
	speeds := map[string]string{}
	for start := 0; start < len(cards); start += idBatchSize {
		end := start + idBatchSize
		if end > len(cards) {
			end = len(cards)
		}
		batch := cards[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		args = append(args, eventCardSpeedSet)
		for i, c := range batch {
			placeholders[i] = "?"
			args = append(args, "card:"+c.ID)
		}
		query := `SELECT entity, data FROM events WHERE event_type=? AND entity IN (` + strings.Join(placeholders, ",") + `)` + eventTimeOrder
		rows, err := s.q(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var entity, data string
			if err := rows.Scan(&entity, &data); err != nil {
				_ = rows.Close()
				return err
			}
			id, ok := strings.CutPrefix(entity, "card:")
			if !ok || id == "" {
				continue
			}
			var rec cardSpeedRecord
			if json.Unmarshal([]byte(data), &rec) != nil {
				continue
			}
			speeds[id] = rec.Speed
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for i := range cards {
		if speed, ok := speeds[cards[i].ID]; ok {
			cards[i].Speed = keptSpeed(speed)
		}
	}
	return nil
}

func applyCardSpeedEvents(c *model.Card, events []model.Event) {
	for _, event := range events {
		if event.Type != eventCardSpeedSet {
			continue
		}
		var rec cardSpeedRecord
		if json.Unmarshal(event.Data, &rec) != nil {
			continue
		}
		c.Speed = keptSpeed(rec.Speed)
	}
}

// keptSpeed normalizes valid values and keeps any other non-empty text so a bad record fails closed later.
func keptSpeed(raw string) string {
	speed, err := model.NormalizeSpeed(raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return speed
}
