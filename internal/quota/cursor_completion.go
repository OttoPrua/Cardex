package quota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	cursorCompletionEntity             = "quota:cursor-completion"
	cursorCompletionPendingType        = "cursor_quota_completion_pending"
	cursorCompletionPendingPrefix      = "cursor-quota-completion-"
	CursorQuotaCompletionReceiptPrefix = "applied-"
)

type cursorCompletionStore interface {
	cursorLaunchReader
	GetAttempt(context.Context, string) (model.Attempt, error)
	ListScopedEventsWithoutReceipt(context.Context, string, string, string) ([]model.Event, error)
}

func CursorQuotaCompletionQueue(ctx context.Context, db cursorCompletionStore) ([]model.Event, error) {
	return db.ListScopedEventsWithoutReceipt(ctx, cursorCompletionEntity, cursorCompletionPendingType, CursorQuotaCompletionReceiptPrefix)
}

// CursorQuotaCompletionEvent contains only immutable, admission-attributed
// quota facts. It is written with the completed attempt, never from a
// scheduler reservation or arbitrary transcript read on recovery.
func CursorQuotaCompletionEvent(a model.Attempt, account, diagnostic string) (model.Event, bool) {
	if a.ID == "" || a.Exit == nil || a.EndedAt.IsZero() || a.ErrorClass != model.ErrorQuotaHit || a.PID <= 0 || account == "" {
		return model.Event{}, false
	}
	holds := ObserveCursorAttemptResets(a, account, diagnostic)
	if len(holds) == 0 {
		return model.Event{}, false
	}
	raw, err := json.Marshal(holds)
	if err != nil {
		return model.Event{}, false
	}
	return model.Event{ID: cursorCompletionPendingPrefix + a.ID, TS: a.EndedAt, Entity: cursorCompletionEntity,
		Type: cursorCompletionPendingType, Data: raw}, true
}

// CursorQuotaCompletionFacts rechecks the completed outcome and immutable
// account before either routing or consuming a recovered pending record.
func CursorQuotaCompletionFacts(ctx context.Context, db cursorCompletionStore, e model.Event) (model.Attempt, []ResetHold, error) {
	id, ok := strings.CutPrefix(e.ID, cursorCompletionPendingPrefix)
	if !ok || id == "" || e.Type != cursorCompletionPendingType || e.Entity != cursorCompletionEntity || len(e.Data) > 4096 {
		return model.Attempt{}, nil, nil
	}
	a, err := db.GetAttempt(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Attempt{}, nil, nil
	}
	if err != nil || a.Exit == nil || !a.EndedAt.Equal(e.TS) || a.PID <= 0 || a.ErrorClass != model.ErrorQuotaHit {
		return model.Attempt{}, nil, err
	}
	account, err := CursorLaunchAccount(ctx, db, a)
	if err != nil || account == "" {
		return model.Attempt{}, nil, err
	}
	var holds []ResetHold
	if json.Unmarshal(e.Data, &holds) != nil || len(holds) < 1 || len(holds) > 3 {
		return model.Attempt{}, nil, nil
	}
	for _, h := range holds {
		if !h.eventValid() || h.Account != account || h.Channel != a.Route.Channel || (h.Model != "" && h.Model != a.Route.Model) {
			return model.Attempt{}, nil, nil
		}
	}
	return a, holds, nil
}

// CompletedCursorQuotaScopes lets late card disposition reuse the exact
// scopes proved by the host, even after the pending queue item is consumed.
func CompletedCursorQuotaScopes(ctx context.Context, db cursorCompletionStore, attemptID string) ([]ResetHold, error) {
	e, err := db.GetEvent(ctx, cursorCompletionPendingPrefix+attemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, holds, err := CursorQuotaCompletionFacts(ctx, db, e)
	return holds, err
}

type cursorDispatchStore interface {
	cursorCompletionStore
	WithTx(context.Context, func(context.Context) error) error
	ListEventsByType(context.Context, ...string) ([]model.Event, error)
}

// CursorDispatchHolds observes both durable holds and an unfinished recovery
// queue in the same snapshot. A writer cannot make evidence disappear between
// those reads when replacing a pending item with the real observations.
func CursorDispatchHolds(ctx context.Context, db cursorDispatchStore, now time.Time) (ResetHolds, error) {
	var view ResetHolds
	err := db.WithTx(ctx, func(tx context.Context) error {
		events, err := cursorResetEvidence(tx, db)
		if err != nil {
			return err
		}
		view = CursorResetHolds(events, now)
		return nil
	})
	return view, err
}

// CursorImportedRenewals uses the same proof as dispatch. Call inside the
// import writer and persist the returned events there; no queue is drained
// and no saved snapshot is replayed asynchronously.
func CursorImportedRenewals(ctx context.Context, db cursorDispatchStore, ch model.Channel, snapshot Subscription, now time.Time) ([]model.Event, error) {
	var renewals []model.Event
	err := db.WithTx(ctx, func(tx context.Context) error {
		events, err := cursorResetEvidence(tx, db)
		if err != nil {
			return err
		}
		renewals = CursorResetRenewals(ch, snapshot, events, now)
		return nil
	})
	return renewals, err
}

func cursorResetEvidence(ctx context.Context, db cursorDispatchStore) ([]model.Event, error) {
	events, err := db.ListEventsByType(ctx, ResetHoldEvent, ResetRenewalEvent)
	if err != nil {
		return nil, err
	}
	pending, err := CursorQuotaCompletionQueue(ctx, db)
	if err != nil {
		return nil, err
	}
	for _, item := range pending {
		a, holds, err := CursorQuotaCompletionFacts(ctx, db, item)
		if err != nil {
			return nil, err
		}
		for _, h := range holds {
			raw, err := json.Marshal(h)
			if err != nil {
				return nil, err
			}
			events = append(events, model.Event{ID: h.ObservationID(a.ID), TS: item.TS, Type: ResetHoldEvent, Data: raw})
		}
	}
	return events, nil
}
