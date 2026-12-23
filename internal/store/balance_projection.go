package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// BalanceAttemptRow is the narrow projection needed to compute live
// BalanceOccupancy without scanning full attempts, cards, or per-card
// SingleShot rows inside a write transaction.
type BalanceAttemptRow struct {
	AttemptID string
	CardID    string
	Channel   string
	Model     string

	RouteReason model.RouteReason
	Outcome     model.Outcome
	EndedAt     time.Time
	Exited      bool
	UsageSource string

	CardFound bool
	Kind      model.CardKind
	Tier      model.Tier

	SingleShotEnabled     bool
	SingleShotStopped     bool
	SingleShotHostClaimed bool
}

// ListBalanceAttempts returns all currently open attempts plus any ended
// attempts with ended_at >= since. It executes two simple indexed queries
// (hitting attempts_open_v20 and attempts_ended_v20) and merges them in Go
// by attempt ID.
func (s *Store) ListBalanceAttempts(ctx context.Context, since time.Time) ([]BalanceAttemptRow, error) {
	const selectCols = `SELECT
		a.id,
		a.card_id,
		a.channel,
		a.model,
		a.route_reason,
		a.outcome,
		a.ended_at,
		a.exited,
		a.usage,
		c.id,
		c.kind,
		c.tier,
		ss.card_id,
		ss.stopped,
		ss.host_claimed
	FROM attempts AS a
	LEFT JOIN cards AS c ON c.id = a.card_id
	LEFT JOIN single_shot_spikes AS ss ON ss.card_id = a.card_id `

	openQuery := selectCols + `WHERE a.outcome = '' AND a.exited = 0 AND a.ended_at = ''`
	sinceKey := strings.TrimSuffix(formatTime(since), "Z")
	endedQuery := selectCols + `WHERE a.ended_at <> '' AND rtrim(a.ended_at, 'Z') >= ?`

	seen := map[string]struct{}{}
	out := []BalanceAttemptRow{}

	appendRows := func(query string, args ...any) error {
		rows, err := s.q(ctx).QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			row, err := scanBalanceAttemptRow(rows)
			if err != nil {
				return err
			}
			if _, dup := seen[row.AttemptID]; dup {
				continue
			}
			seen[row.AttemptID] = struct{}{}
			out = append(out, row)
		}
		return rows.Err()
	}

	if err := appendRows(openQuery); err != nil {
		return nil, err
	}
	if err := appendRows(endedQuery, sinceKey); err != nil {
		return nil, err
	}
	return out, nil
}

func scanBalanceAttemptRow(sc scanner) (BalanceAttemptRow, error) {
	var r BalanceAttemptRow
	var reason, outcome, ended, usage string
	var exited int
	var cardID, cardKind, cardTier, ssCardID sql.NullString
	var ssStopped, ssHostClaimed sql.NullInt64

	if err := sc.Scan(
		&r.AttemptID,
		&r.CardID,
		&r.Channel,
		&r.Model,
		&reason,
		&outcome,
		&ended,
		&exited,
		&usage,
		&cardID,
		&cardKind,
		&cardTier,
		&ssCardID,
		&ssStopped,
		&ssHostClaimed,
	); err != nil {
		return r, err
	}

	if err := parseJSON(reason, &r.RouteReason); err != nil {
		return r, err
	}
	var err error
	if r.RouteReason, err = translateRouteTiers(r.RouteReason); err != nil {
		return r, err
	}
	if r.RouteReason.Candidates == nil {
		r.RouteReason.Candidates = []model.RouteCandidate{}
	}
	if r.RouteReason.Filtered == nil {
		r.RouteReason.Filtered = []model.FilteredCandidate{}
	}
	if r.RouteReason.Scores == nil {
		r.RouteReason.Scores = []model.RouteScore{}
	}

	var u model.Usage
	if err := parseJSON(usage, &u); err != nil {
		return r, err
	}
	r.UsageSource = u.Source

	if r.EndedAt, err = parseTime(ended); err != nil {
		return r, err
	}
	r.Exited = exited != 0
	r.Outcome = model.Outcome(outcome)

	if cardID.Valid && cardID.String != "" {
		r.CardFound = true
		r.Kind = model.CardKind(cardKind.String)
		r.Tier = model.Tier(cardTier.String)
	}
	if ssCardID.Valid && ssCardID.String != "" {
		r.SingleShotEnabled = true
		r.SingleShotStopped = ssStopped.Valid && ssStopped.Int64 != 0
		r.SingleShotHostClaimed = ssHostClaimed.Valid && ssHostClaimed.Int64 != 0
	}
	return r, nil
}
