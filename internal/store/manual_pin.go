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
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT entity, data FROM events WHERE event_type=? ORDER BY ts, id`, eventManualPin)
	if err != nil {
		return err
	}
	defer rows.Close()
	pins := map[string]manualPinRecord{}
	for rows.Next() {
		var entity, data string
		if err := rows.Scan(&entity, &data); err != nil {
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
		return err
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
