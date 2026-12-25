package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const unsentAttemptIDChunkSize = 900

// UnsentAttemptIDs returns attempts whose latest host_finish explicitly reports
// started:false. Missing, malformed, and started:true receipts are not unsent.
func (s *Store) UnsentAttemptIDs(ctx context.Context, attemptIDs []string) (map[string]bool, error) {
	unsent := map[string]bool{}
	if len(attemptIDs) == 0 {
		return unsent, nil
	}
	ids := make([]string, 0, len(attemptIDs))
	seen := make(map[string]bool, len(attemptIDs))
	for _, id := range attemptIDs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += unsentAttemptIDChunkSize {
		end := min(start+unsentAttemptIDChunkSize, len(ids))
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = "attempt:" + id
		}
		rows, err := s.q(ctx).QueryContext(ctx, `SELECT entity, data FROM events
			WHERE event_type='host_finish' AND entity IN (`+strings.Join(placeholders, ",")+`)
			ORDER BY ts, id`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var entity, data string
			if err := rows.Scan(&entity, &data); err != nil {
				rows.Close()
				return nil, err
			}
			id := strings.TrimPrefix(entity, "attempt:")
			var payload struct {
				Started *bool `json:"started"`
			}
			unsent[id] = json.Unmarshal([]byte(data), &payload) == nil && payload.Started != nil && !*payload.Started
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	for id, value := range unsent {
		if !value {
			delete(unsent, id)
		}
	}
	return unsent, nil
}

// ListActiveRecentQuotaBlocks returns quota blocks with a future reset or
// retry_after, plus observations since the routing usage window began.
func (s *Store) ListActiveRecentQuotaBlocks(ctx context.Context, since, now time.Time) ([]model.Event, error) {
	activeSince := now.Add(-time.Second)
	return s.listEvents(ctx, listActiveRecentQuotaBlocksSQL, formatTime(since), formatTime(activeSince), formatTime(activeSince))
}

const listActiveRecentQuotaBlocksSQL = `SELECT id, ts, entity, event_type, data FROM events
WHERE event_type='quota_block' AND (
	julianday(ts) >= julianday(?)
	OR (json_valid(data) AND (
		julianday(json_extract(data,'$.reset')) > julianday(?)
		OR julianday(json_extract(data,'$.retry_after')) > julianday(?)
	))
)
ORDER BY ts, id`
