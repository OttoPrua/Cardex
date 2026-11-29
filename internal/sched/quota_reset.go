package sched

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func isCursorRouteWait(err error) bool {
	return errors.Is(err, route.ErrQuotaResetHold) || errors.Is(err, quota.ErrCursorCapacityDeferred)
}

// The route snapshot may predate a classifier or a different card's harvest.
// Check again before a prepared attempt can start; never treat a quota deferral
// as a failed launch or rewrite its pin.
func currentCursorQuotaHold(ctx context.Context, db *store.Store, attempt model.Attempt, now time.Time) (cursor, held bool, err error) {
	rt := attempt.Route
	ch, err := db.GetChannel(ctx, rt.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return false, false, err
	}
	if quota.CursorReservationChanged(attempt, ch) {
		return false, false, errors.New("Cursor dispatch account changed before start; choose the route again")
	}
	if ch.Runner != model.RunnerCursor {
		return false, false, nil
	}
	holds, err := quota.CursorDispatchHolds(ctx, db, now)
	if err != nil {
		return true, false, err
	}
	_, held = holds.For(ch, rt.Model, now)
	return true, held, nil
}

// quotaReservationOccupies ignores only an exact unstarted Cursor scope.
// It changes accounting, not the attempt, PID, pin, or start ownership.
func quotaReservationOccupies(ctx context.Context, db *store.Store, a model.Attempt, channels []model.Channel, view route.Quotas, now time.Time) (bool, error) {
	if !attemptOccupies(a) || a.PID != 0 {
		return attemptOccupies(a), nil
	}
	ch, _ := channelByID(channels, a.Route.Channel)
	if ch.Runner != model.RunnerCursor && !quota.AttemptWasCursor(a) {
		return true, nil
	}
	changed := quota.CursorReservationChanged(a, ch)
	if changed && ch.ID != "" && quota.ExpectedCursorAccount(a) != "" {
		// A proven stale reservation cannot use the current account anyway.
		// Do not free ambiguous or previously admitted work.
		return quota.CursorLaunchReceiptExists(ctx, db, a.ID)
	}
	if !changed && route.ModelQuotaHeld(view, ch, a.Route.Model, now) {
		return false, nil
	}
	if a.StartedAt.IsZero() {
		deferred, err := quota.CursorQuotaDeferred(ctx, db, a.ID)
		return !deferred, err
	}
	return true, nil
}
