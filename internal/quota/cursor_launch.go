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

const CursorQuotaDeferredEvent = "host_cursor_quota_deferred"

// ErrCursorCapacityDeferred is a typed, retryable wait for a committed
// executor slot on a configured Cursor channel, not a launch failure.
var ErrCursorCapacityDeferred = errors.New("waiting for Cursor channel capacity")

func CursorQuotaDeferralID(attemptID string) string { return "cursor-quota-deferred-" + attemptID }

// CursorAccountKey is a configured nonsecret group or channel, not a token,
// actual provider identity, or permission to activate a different account.
func CursorAccountKey(ch model.Channel) string {
	if ch.Runner != model.RunnerCursor || ch.ID == "" {
		return ""
	}
	return cursorAccount(ch)
}

func ExpectedCursorAccount(a model.Attempt) string {
	if d := a.RouteReason.Dispatch; d != nil {
		return d.CursorQuotaAccount
	}
	return ""
}

func AttemptWasCursor(a model.Attempt) bool {
	d := a.RouteReason.Dispatch
	return d != nil && (d.Runner == model.RunnerCursor || d.CursorQuotaAccount != "")
}

func CursorReservationChanged(a model.Attempt, ch model.Channel) bool {
	if expected := ExpectedCursorAccount(a); expected != "" && expected != CursorAccountKey(ch) {
		return true
	}
	d := a.RouteReason.Dispatch
	return d != nil && d.Runner != "" && d.Runner != ch.Runner &&
		(d.Runner == model.RunnerCursor || ch.Runner == model.RunnerCursor)
}

type cursorLaunch struct {
	Account string      `json:"account"`
	Route   model.Route `json:"route"`
}

func cursorLaunchID(attemptID string) string { return "cursor-quota-launch-" + attemptID }

// CursorLaunchEvent is an immutable receipt for the actual host-selected
// channel at admission, not the scheduler's earlier reservation.
func CursorLaunchEvent(a model.Attempt, ch model.Channel, now time.Time) (model.Event, bool) {
	account := CursorAccountKey(ch)
	if a.ID == "" || ch.ID != a.Route.Channel || a.Route.Model == "" || account == "" || now.IsZero() {
		return model.Event{}, false
	}
	if CursorReservationChanged(a, ch) {
		return model.Event{}, false
	}
	raw, err := json.Marshal(cursorLaunch{Account: account, Route: a.Route})
	if err != nil {
		return model.Event{}, false
	}
	return model.Event{ID: cursorLaunchID(a.ID), TS: now, Entity: "attempt:" + a.ID, Type: model.EventCursorQuotaLaunch, Data: raw}, true
}

type cursorLaunchReader interface {
	GetEvent(context.Context, string) (model.Event, error)
}

// CursorLaunchReceiptExists is deliberately conservative for capacity: a
// malformed or contradictory admission record is not proof of no host.
func CursorLaunchReceiptExists(ctx context.Context, db cursorLaunchReader, attemptID string) (bool, error) {
	_, err := db.GetEvent(ctx, cursorLaunchID(attemptID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func CursorQuotaDeferred(ctx context.Context, db cursorLaunchReader, attemptID string) (bool, error) {
	event, err := db.GetEvent(ctx, CursorQuotaDeferralID(attemptID))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && event.Type == CursorQuotaDeferredEvent && event.Entity == "attempt:"+attemptID, err
}

// CursorLaunchAccount never infers ownership from a mutable channel row.
func CursorLaunchAccount(ctx context.Context, db cursorLaunchReader, a model.Attempt) (string, error) {
	e, err := db.GetEvent(ctx, cursorLaunchID(a.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var l cursorLaunch
	if e.Type != model.EventCursorQuotaLaunch || e.Entity != "attempt:"+a.ID || e.TS.IsZero() ||
		json.Unmarshal(e.Data, &l) != nil || l.Route != a.Route {
		return "", nil
	}
	if l.Account != "channel:"+a.Route.Channel && (!strings.HasPrefix(l.Account, "group:") || l.Account == "group:") {
		return "", nil
	}
	if expected := ExpectedCursorAccount(a); expected != "" && expected != l.Account {
		return "", nil
	}
	return l.Account, nil
}

func ObserveCursorAttemptResets(a model.Attempt, account, diagnostic string) []ResetHold {
	if account == "" || a.Route.Channel == "" || a.Route.Model == "" {
		return nil
	}
	return observeCursorResets(a.Route.Channel, account, a.Route.Model, diagnostic)
}
