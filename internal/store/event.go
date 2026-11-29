package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// CreateEvent appends an event. Events cannot be updated or deleted.
func (s *Store) CreateEvent(ctx context.Context, e *model.Event) error {
	return s.AppendEvent(ctx, e)
}

// AppendEvent inserts one event row.
func (s *Store) AppendEvent(ctx context.Context, e *model.Event) error {
	if e == nil {
		return fmt.Errorf("nil event")
	}
	id, err := ensureID(e.ID, "e")
	if err != nil {
		return err
	}
	e.ID = id
	if e.TS.IsZero() {
		e.TS = time.Now().UTC()
	}
	if len(e.Data) == 0 {
		e.Data = json.RawMessage(`{}`)
	}
	_, err = s.q(ctx).ExecContext(ctx, `INSERT INTO events(id, ts, entity, event_type, data) VALUES (?,?,?,?,?)`,
		e.ID, formatTime(e.TS), e.Entity, e.Type, string(e.Data))
	return err
}

// UpdateEvent is rejected. The event table is append-only.
func (s *Store) UpdateEvent(context.Context, *model.Event) error { return ErrAppendOnly }

// DeleteEvent is rejected. The event table is append-only.
func (s *Store) DeleteEvent(context.Context, string) error { return ErrAppendOnly }

func (s *Store) GetEvent(ctx context.Context, id string) (model.Event, error) {
	row := s.q(ctx).QueryRowContext(ctx, `SELECT id, ts, entity, event_type, data FROM events WHERE id=?`, id)
	return scanEvent(row)
}

func (s *Store) ListEvents(ctx context.Context, entity string) ([]model.Event, error) {
	q := `SELECT id, ts, entity, event_type, data FROM events`
	var args []any
	if entity != "" {
		q += ` WHERE entity=?`
		args = append(args, entity)
	}
	q += ` ORDER BY ts, id`
	rows, err := s.q(ctx).QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Event{}
	for rows.Next() {
		item, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func scanEvent(sc scanner) (model.Event, error) {
	var e model.Event
	var ts, data string
	if err := sc.Scan(&e.ID, &ts, &e.Entity, &e.Type, &data); err != nil {
		return e, err
	}
	var err error
	if e.TS, err = parseTime(ts); err != nil {
		return e, err
	}
	if data == "" {
		data = `{}`
	}
	e.Data = json.RawMessage(data)
	return e, nil
}

// AppendEventOnce stores an idempotent, deterministic event. Only an existing
// event with the same primary key is ignored; other database errors propagate.
func (s *Store) AppendEventOnce(ctx context.Context, e model.Event) (bool, error) {
	if e.ID == "" || e.TS.IsZero() || len(e.Data) == 0 {
		return false, fmt.Errorf("event ID, timestamp, and data required")
	}
	res, err := s.q(ctx).ExecContext(ctx, `INSERT INTO events(id, ts, entity, event_type, data)
		VALUES (?,?,?,?,?) ON CONFLICT(id) DO NOTHING`, e.ID, formatTime(e.TS), e.Entity, e.Type, string(e.Data))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListEventsByType reads the supplied event types to reconstruct a local view.
func (s *Store) ListEventsByType(ctx context.Context, types ...string) ([]model.Event, error) {
	if len(types) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(types))
	for _, typ := range types {
		args = append(args, typ)
	}
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT id, ts, entity, event_type, data
		FROM events WHERE event_type IN (`+strings.Repeat("?,", len(types)-1)+`?) ORDER BY ts,id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Event{}
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEventsWithoutReceipt selects pending outbox events. Receipt keys are the
// supplied prefix followed by the original event ID.
func (s *Store) ListEventsWithoutReceipt(ctx context.Context, eventType, receiptPrefix string, otherTypes ...string) ([]model.Event, error) {
	args := []any{eventType}
	for _, typ := range otherTypes {
		args = append(args, typ)
	}
	args = append(args, receiptPrefix)
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT e.id, e.ts, e.entity, e.event_type, e.data
		FROM events e WHERE e.event_type IN (`+strings.Repeat("?,", len(otherTypes))+`?) AND NOT EXISTS (
			SELECT 1 FROM events receipt WHERE receipt.id = ? || e.id
		) ORDER BY e.ts,e.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListScopedEventsWithoutReceipt uses the existing entity/type index to
// enumerate one typed work queue, not the history of attempts or events.
func (s *Store) ListScopedEventsWithoutReceipt(ctx context.Context, entity, eventType, receiptPrefix string) ([]model.Event, error) {
	rows, err := s.q(ctx).QueryContext(ctx, `SELECT e.id,e.ts,e.entity,e.event_type,e.data FROM events e
		WHERE e.entity=? AND e.event_type=? AND NOT EXISTS (SELECT 1 FROM events receipt WHERE receipt.id=? || e.id)
		ORDER BY e.ts,e.id`, entity, eventType, receiptPrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
