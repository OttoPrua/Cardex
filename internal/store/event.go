package store

import (
	"context"
	"database/sql"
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

// LatestQuestionEventTimes returns the newest parsed timestamp for each
// question entity. It reads entity and ts only, so unrelated event payloads
// stay out of the management poll. RFC3339Nano text is not lexicographic, so
// the latest value is chosen after parsing.
func (s *Store) LatestQuestionEventTimes(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.q(ctx).QueryContext(ctx, latestQuestionEventTimesSQL, "question:", "question;")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var entity, ts string
		if err := rows.Scan(&entity, &ts); err != nil {
			return nil, err
		}
		id, ok := strings.CutPrefix(entity, "question:")
		if !ok || id == "" {
			continue
		}
		parsed, err := parseTime(ts)
		if err != nil {
			return nil, err
		}
		if parsed.After(out[id]) {
			out[id] = parsed
		}
	}
	return out, rows.Err()
}

const latestQuestionEventTimesSQL = `SELECT entity, ts FROM events WHERE entity >= ? AND entity < ?`

// formatTime writes UTC RFC3339Nano. Drop the final Z when sorting so
// .1Z precedes .11Z. On a shared clock tick the append-only table's rowid
// preserves write order (e.g. host_finish before workspace_commit), unlike
// the randomly generated event ID.
const eventTimeOrder = ` ORDER BY rtrim(ts, 'Z'), rowid`

func (s *Store) ListEvents(ctx context.Context, entity string) ([]model.Event, error) {
	q := `SELECT id, ts, entity, event_type, data FROM events`
	var args []any
	if entity != "" {
		q += ` WHERE entity=?`
		args = append(args, entity)
	}
	q += eventTimeOrder
	return s.listEvents(ctx, q, args...)
}

// EventLookup selects a subset of events. Empty fields leave that dimension
// unrestricted. Results keep ListEvents order: timestamp, then append order.
// Since is exclusive and Until is exclusive, matching question --since.
// RFC3339Nano text is not lexicographic, so the window is applied after parsing.
type EventLookup struct {
	Objective string
	Entity    string
	Prefix    string
	Types     []string
	Since     time.Time
	Until     time.Time
}

// ListEventsLookup reads only the events named by lookup. Objective, entity,
// and prefix filters use the existing events_entity_type index. Unrelated
// payloads stay unread.
func (s *Store) ListEventsLookup(ctx context.Context, lookup EventLookup) ([]model.Event, error) {
	var (
		events []model.Event
		err    error
	)
	switch {
	case lookup.Objective != "":
		events, err = s.ListObjectiveEvents(ctx, lookup.Objective)
	case lookup.Entity != "":
		events, err = s.ListEvents(ctx, lookup.Entity)
	case lookup.Prefix != "":
		events, err = s.listEventsByPrefix(ctx, lookup.Prefix)
	case len(lookup.Types) > 0:
		events, err = s.ListEventsByTypes(ctx, lookup.Types...)
	default:
		events, err = s.ListEvents(ctx, "")
	}
	if err != nil {
		return nil, err
	}
	return filterEvents(events, lookup), nil
}

// ListObjectiveEvents returns the events DevStep needs for one objective:
// that objective's cards, attempts, questions, nodes, and objective row,
// plus global manager, notice, channel, and comparison-scope history.
// Events for another objective's entities are omitted. Ordering matches
// ListEvents. Stall-notice timestamp handling is unchanged.
func (s *Store) ListObjectiveEvents(ctx context.Context, objectiveID string) ([]model.Event, error) {
	if objectiveID == "" {
		return nil, fmt.Errorf("objective id required")
	}
	noticeStart, noticeEnd := prefixBounds("notice:")
	channelStart, channelEnd := prefixBounds("channel:")
	managerStart, managerEnd := prefixBounds("manager:")
	scopeStart, scopeEnd := prefixBounds(comparisonScopeNamespace)
	cardStart, cardEnd := prefixBounds("card:")
	attemptStart, attemptEnd := prefixBounds("attempt:")
	questionStart, questionEnd := prefixBounds("question:")
	nodeStart, nodeEnd := prefixBounds("node:")
	objectiveStart, objectiveEnd := prefixBounds("objective:")
	return s.listEvents(ctx, listObjectiveEventsSQL,
		"objective:"+objectiveID,
		objectiveID,
		objectiveID,
		objectiveID,
		objectiveID,
		noticeStart, noticeEnd,
		channelStart, channelEnd,
		managerStart, managerEnd,
		scopeStart, scopeEnd,
		cardStart, cardEnd,
		attemptStart, attemptEnd,
		questionStart, questionEnd,
		nodeStart, nodeEnd,
		objectiveStart, objectiveEnd,
	)
}

// ListEventsByTypes returns events of the given types in ListEvents order.
func (s *Store) ListEventsByTypes(ctx context.Context, types ...string) ([]model.Event, error) {
	if len(types) == 0 {
		return []model.Event{}, nil
	}
	placeholders := make([]string, len(types))
	args := make([]any, len(types))
	for i, typ := range types {
		placeholders[i] = "?"
		args[i] = typ
	}
	q := `SELECT id, ts, entity, event_type, data FROM events WHERE event_type IN (` + strings.Join(placeholders, ",") + `)` + eventTimeOrder
	return s.listEvents(ctx, q, args...)
}

// ListRouteEvents returns quota_block history plus one card's events.
// Automatic routing reads those two subsets and does not need other payloads.
func (s *Store) ListRouteEvents(ctx context.Context, cardID string) ([]model.Event, error) {
	if cardID == "" {
		return s.ListEventsByTypes(ctx, "quota_block")
	}
	return s.listEvents(ctx, listRouteEventsSQL, "card:"+cardID, "quota_block")
}

func (s *Store) listEventsByPrefix(ctx context.Context, prefix string) ([]model.Event, error) {
	start, end := prefixBounds(prefix)
	return s.listEvents(ctx, `SELECT id, ts, entity, event_type, data FROM events WHERE entity >= ? AND entity < ?`+eventTimeOrder, start, end)
}

func filterEvents(events []model.Event, lookup EventLookup) []model.Event {
	needEntity := lookup.Objective != "" && lookup.Entity != ""
	needPrefix := lookup.Prefix != "" && (lookup.Objective != "" || lookup.Entity != "")
	needTypes := len(lookup.Types) > 0 && (lookup.Objective != "" || lookup.Entity != "" || lookup.Prefix != "")
	if !needEntity && !needPrefix && !needTypes && lookup.Since.IsZero() && lookup.Until.IsZero() {
		return events
	}
	types := map[string]bool{}
	for _, typ := range lookup.Types {
		types[typ] = true
	}
	out := make([]model.Event, 0, len(events))
	for _, event := range events {
		if needEntity && event.Entity != lookup.Entity {
			continue
		}
		if needPrefix && !strings.HasPrefix(event.Entity, lookup.Prefix) {
			continue
		}
		if len(lookup.Types) > 0 && !types[event.Type] {
			continue
		}
		if !lookup.Since.IsZero() && !event.TS.After(lookup.Since) {
			continue
		}
		if !lookup.Until.IsZero() && !event.TS.Before(lookup.Until) {
			continue
		}
		out = append(out, event)
	}
	return out
}

func prefixBounds(prefix string) (string, string) {
	if prefix == "" {
		return "", ""
	}
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return prefix, string(b[:i+1])
		}
	}
	return prefix, prefix + "\x00"
}

const listObjectiveEventsSQL = `SELECT id, ts, entity, event_type, data FROM events
WHERE entity = ?
   OR entity IN (SELECT 'card:' || id FROM cards WHERE objective_id = ?)
   OR entity IN (SELECT 'attempt:' || attempts.id FROM attempts JOIN cards ON cards.id = attempts.card_id WHERE cards.objective_id = ?)
   OR entity IN (SELECT 'question:' || id FROM questions WHERE objective_id = ?)
   OR entity IN (SELECT 'node:' || id FROM design_nodes WHERE objective_id = ?)
   OR (entity >= ? AND entity < ?)
   OR (entity >= ? AND entity < ?)
   OR (entity >= ? AND entity < ?)
   OR (entity >= ? AND entity < ?)
   OR (entity >= ? AND entity < ? AND substr(entity, 6) NOT IN (SELECT id FROM cards))
   OR (entity >= ? AND entity < ? AND substr(entity, 9) NOT IN (SELECT id FROM attempts))
   OR (entity >= ? AND entity < ? AND substr(entity, 10) NOT IN (SELECT id FROM questions))
   OR (entity >= ? AND entity < ? AND substr(entity, 6) NOT IN (SELECT id FROM design_nodes))
   OR (entity >= ? AND entity < ? AND substr(entity, 11) NOT IN (SELECT id FROM objectives))` + eventTimeOrder

const listRouteEventsSQL = `SELECT id, ts, entity, event_type, data FROM events
WHERE entity = ? OR event_type = ?` + eventTimeOrder

// ListOpenMergeIntents reads only merge_intent events whose operation has no
// later closing event. An empty cardID selects every existing card. Results are
// grouped by card ID and keep the operation's original causal append order.
func (s *Store) ListOpenMergeIntents(ctx context.Context, cardID string) ([]model.Event, error) {
	// Only a committed snapshot can certify an append-only prefix. Recheck
	// its unique last event in SQLite on every sweep, including after CLI writes.
	if cardID == "" && ctx.Value(txKey{}) == nil {
		last := s.mergeClosedThrough.Load()
		var id string
		err := s.q(ctx).QueryRowContext(ctx, mergeClosedThroughSQL, last).Scan(&id)
		if err == nil {
			if last == nil || *last != id {
				s.mergeClosedThrough.Store(&id)
			}
			return []model.Event{}, nil
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
	}
	q := listOpenMergeIntentsSQL
	var args []any
	if cardID != "" {
		q += ` AND c.id=?`
		args = append(args, cardID)
	}
	q += listOpenMergeIntentsOrderSQL
	return s.listEvents(ctx, q, args...)
}

const listOpenMergeIntentsOrderSQL = ` ORDER BY e.entity, (SELECT MIN(first.rowid) FROM events AS first
	WHERE first.entity=e.entity AND first.event_type='merge_intent'
	AND json_valid(first.data)
	AND json_extract(first.data,'$.operation_id')=json_extract(e.data,'$.operation_id')), e.rowid`

// Keep historical payloads out of the anti-join. The partial indexes
// materialize the operation ID only for valid intents and terminal receipts.
const mergeIntentFilter = `event_type='merge_intent'
	AND json_valid(data) AND json_type(data,'$.operation_id')='text'
	AND trim(json_extract(data,'$.operation_id'))<>''`

const mergeClosedFilter = `event_type IN ('merge_success','merge_reconciled')
	AND json_valid(data) AND json_type(data,'$.operation_id')='text'
	AND (event_type='merge_success' OR json_extract(data,'$.status') IN ('aborted','reconciliation_required'))`

const unclosedMergeIntent = mergeIntentFilter + `
AND NOT EXISTS (
	SELECT 1 FROM events AS closing INDEXED BY events_merge_closed_v20
	WHERE ` + mergeClosedFilter + `
	AND closing.entity=e.entity AND closing.rowid>e.rowid
	AND json_extract(closing.data,'$.operation_id')=json_extract(e.data,'$.operation_id')
)`

// Deliberately include orphan intents in this proof. A card can appear
// without appending an event, making an old orphan actionable. CASE avoids
// walking historical operations when SQLite still has the same event tail.
const mergeClosedThroughSQL = `SELECT id FROM events WHERE rowid=(SELECT max(rowid) FROM events)
	AND CASE WHEN id=? THEN 1 ELSE NOT EXISTS (
		SELECT 1 FROM events AS e INDEXED BY events_merge_intent_v20
		WHERE ` + unclosedMergeIntent + `) END`

const listOpenMergeIntentsSQL = `SELECT e.id, e.ts, e.entity, e.event_type, e.data
FROM events AS e INDEXED BY events_merge_intent_v20
JOIN cards AS c ON c.id=substr(e.entity,6) AND e.entity='card:' || c.id
WHERE ` + unclosedMergeIntent

// EntityEventSequence reads a single entity's events in causal append order.
func (s *Store) EntityEventSequence(ctx context.Context, entity string) ([]model.Event, error) {
	return s.listEvents(ctx, `SELECT id, ts, entity, event_type, data FROM events WHERE entity=? ORDER BY rowid`, entity)
}

func (s *Store) listEvents(ctx context.Context, q string, args ...any) ([]model.Event, error) {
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
	if e.TS, err = parseTime(ts); err != nil && e.Entity != model.StallNoticeEntity {
		return e, err
	}
	// Stall history uses a separate fail-closed parser. Keep the identity
	// and raw payload so a bad timestamp protects the affected question
	// without aborting unrelated DevStep work or approvals.
	if data == "" {
		data = `{}`
	}
	e.Data = json.RawMessage(data)
	return e, nil
}
