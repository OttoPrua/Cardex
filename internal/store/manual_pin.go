package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const eventManualPin = "manual_pin"

type manualPinRecord struct {
	Channel string `json:"channel"`
	Model   string `json:"model"`
}

func (s *Store) recordManualPin(ctx context.Context, c *model.Card) error {
	if c == nil || (c.ManualChannel == "" && c.ManualModel == "") {
		return nil
	}
	return s.SetManualPin(ctx, c)
}

// SetManualPin records the operator channel/model pin for an existing card.
// Empty channel and model clear the pin so later loads do not revive an older one.
func (s *Store) SetManualPin(ctx context.Context, c *model.Card) error {
	if c == nil || c.ID == "" {
		return fmt.Errorf("card id required")
	}
	raw, err := json.Marshal(manualPinRecord{Channel: c.ManualChannel, Model: c.ManualModel})
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{
		Entity: "card:" + c.ID,
		Type:   eventManualPin,
		Data:   raw,
	})
}

func (s *Store) loadManualPin(ctx context.Context, c *model.Card) error {
	events, err := s.ListEvents(ctx, "card:"+c.ID)
	if err != nil {
		return err
	}
	applyManualPinEvents(c, events)
	return nil
}

func (s *Store) loadManualPins(ctx context.Context, cards []model.Card) error {
	if len(cards) == 0 {
		return nil
	}
	pins := map[string]manualPinRecord{}
	for start := 0; start < len(cards); start += idBatchSize {
		end := start + idBatchSize
		if end > len(cards) {
			end = len(cards)
		}
		batch := cards[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)+1)
		args = append(args, eventManualPin)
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
			var pin manualPinRecord
			if json.Unmarshal([]byte(data), &pin) != nil {
				continue
			}
			pins[id] = pin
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
		if pin, ok := pins[cards[i].ID]; ok {
			cards[i].ManualChannel = pin.Channel
			cards[i].ManualModel = pin.Model
		}
	}
	return nil
}

func applyManualPinEvents(c *model.Card, events []model.Event) {
	for _, event := range events {
		if event.Type != eventManualPin {
			continue
		}
		var pin manualPinRecord
		if json.Unmarshal(event.Data, &pin) != nil {
			continue
		}
		c.ManualChannel = pin.Channel
		c.ManualModel = pin.Model
	}
}
