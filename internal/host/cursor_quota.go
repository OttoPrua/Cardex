package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

var (
	errCursorAccountChanged = errors.New("Cursor dispatch account changed before start; choose the route again")
	errCursorAdmissionLost  = errors.New("Cursor dispatch no longer owns executor admission")
)

// ErrCursorQuotaDeferred is a typed wait, not an executor failure. The
// owned claim was released without contacting the provider.
var ErrCursorQuotaDeferred = errors.New("Cursor executor deferred for active quota pause")

func IsCursorStartDeferred(err error) bool {
	return errors.Is(err, ErrCursorQuotaDeferred) || errors.Is(err, quota.ErrCursorCapacityDeferred)
}

// recordCursorLaunch pins the configured account read by this host. A later
// reconfiguration does not re-attribute its result. The SQLite check and
// eventual process start are deliberately not a single atomic operation.
func recordCursorLaunch(ctx context.Context, db *store.Store, a model.Attempt, selected model.Channel, now time.Time) error {
	var deferred error
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			return errCursorAccountChanged
		}
		if err != nil {
			return err
		}
		if quota.CursorAccountKey(ch) != quota.CursorAccountKey(selected) {
			return errCursorAccountChanged
		}
		current, err := db.GetAttempt(tx, a.ID)
		if err != nil {
			return err
		}
		if current.Route != a.Route || current.PID != a.PID || current.PID <= 0 || current.Outcome != "" || current.Exit != nil || !current.EndedAt.IsZero() {
			return errCursorAdmissionLost
		}
		e, ok := quota.CursorLaunchEvent(current, ch, now)
		if !ok {
			return errCursorAccountChanged
		}
		if _, err := db.GetEvent(tx, e.ID); !errors.Is(err, sql.ErrNoRows) {
			if err == nil {
				return errCursorAdmissionLost
			}
			return err
		}
		holds, err := quota.CursorDispatchHolds(tx, db, now)
		if err != nil {
			return err
		}
		if hold, held := holds.For(ch, current.Route.Model, now); held {
			deferred = ErrCursorQuotaDeferred
			return deferCursorAdmission(tx, db, current, hold.WaitText(), now)
		}
		full, err := db.CursorAdmissionFull(tx, ch.ID, current.ID, ch.Concurrency)
		if err != nil {
			return err
		}
		if full {
			deferred = quota.ErrCursorCapacityDeferred
			return deferCursorAdmission(tx, db, current, "Cursor channel waiting for capacity: "+ch.ID, now)
		}
		inserted, err := db.AppendEventOnce(tx, e)
		if !inserted && err == nil {
			return errCursorAdmissionLost
		}
		return err
	})
	if err == nil && deferred != nil {
		return deferred
	}
	return err
}

func deferCursorAdmission(ctx context.Context, db *store.Store, a model.Attempt, reason string, now time.Time) error {
	card, err := db.GetCard(ctx, a.Card)
	if err != nil {
		return err
	}
	events, err := db.ListEvents(ctx, "attempt:"+a.ID)
	if err != nil {
		return err
	}
	classifier := false
	for _, event := range events {
		classifier = classifier || event.Type == model.EventClassifierAttempt
	}
	a.PID, a.StartedAt = 0, time.Time{}
	if classifier {
		// The side invocation has no resumable scheduler owner. Record a
		// closed no-wire deferral, without an executor outcome or usage.
		a.EndedAt = now
	}
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		return err
	}
	if !classifier && card.Status == model.CardRunning {
		attempts, err := db.ListAttempts(ctx, card.ID)
		if err != nil {
			return err
		}
		current := true
		for _, other := range attempts {
			if other.ID != a.ID && (other.Index >= a.Index || LiveHost(other)) {
				current = false
				break
			}
		}
		if current {
			card.Status, card.WaitReason = model.CardReady, reason
			if err := db.UpdateCard(ctx, &card); err != nil {
				return err
			}
		}
	}
	raw, err := json.Marshal(map[string]string{"card": card.ID, "reason": reason})
	if err != nil {
		return err
	}
	_, err = db.AppendEventOnce(ctx, model.Event{ID: quota.CursorQuotaDeferralID(a.ID), TS: now,
		Entity: "attempt:" + a.ID, Type: quota.CursorQuotaDeferredEvent, Data: raw})
	return err
}

// An unstarted mismatch is a card-attempt error, not provider quota. Never
// rewrite a result or a PID claimed by a different concurrent host.
func stopCursorStart(ctx context.Context, db *store.Store, a model.Attempt, cause error) error {
	if errors.Is(cause, errCursorAdmissionLost) {
		return nil
	}
	pctx, cancel := persistContext(ctx)
	defer cancel()
	changed := false
	err := db.WithWriteTx(pctx, func(tx context.Context) error {
		fresh, err := db.GetAttempt(tx, a.ID)
		if err != nil {
			return err
		}
		if fresh.Route != a.Route || fresh.PID != a.PID || (fresh.PID != 0 && fresh.PID != os.Getpid()) ||
			fresh.Outcome != "" || fresh.Exit != nil || !fresh.EndedAt.IsZero() {
			return nil
		}
		code := 127
		fresh.Exit, fresh.EndedAt, fresh.ErrorExcerpt = &code, time.Now().UTC(), trimExcerpt(cause.Error())
		if err := db.UpdateAttempt(tx, &fresh); err != nil {
			return err
		}
		changed = true
		appendEvent(tx, db, a.ID, "host_finish", map[string]any{"exit": code, "error": fresh.ErrorExcerpt, "started": false})
		return nil
	})
	if err == nil && changed {
		return cause
	}
	return err
}

// persistCursorQuotaFinish is called only by finish after a reaped
// Cursor executor. The completion and typed recovery work item commit
// together, leaving no crash window between them. This does not deliver.
func persistCursorQuotaFinish(ctx context.Context, db *store.Store, a *model.Attempt, diagnostic string) error {
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		if err := db.UpdateAttempt(tx, a); err != nil || diagnostic == "" {
			return err
		}
		account, err := quota.CursorLaunchAccount(tx, db, *a)
		if err != nil {
			return err
		}
		if e, ok := quota.CursorQuotaCompletionEvent(*a, account, diagnostic); ok {
			_, err = db.AppendEventOnce(tx, e)
			return err
		}
		return nil
	})
}
