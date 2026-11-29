package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

const cursorQuotaNotice = "quota_reset_hold"
const cursorQuotaNoticeEvent = "quota_reset_notice"
const cursorQuotaNoticeRetiredEvent = "quota_reset_notice_retired"
const cursorQuotaNoticeRearmEvent = "quota_reset_notice_rearmed"
const cursorQuotaNoticeRearmPrefix = "quota-notice-rearm-"

type cursorQuotaOutbox struct {
	Hold       quota.ResetHold `json:"hold"`
	ObservedAt time.Time       `json:"observed_at"`
	Origin     string          `json:"origin"`
	Objective  string          `json:"objective"`
}

func expiredCursorQuotaReceipt(receipt model.Event) bool {
	if receipt.Type != cursorQuotaNoticeRetiredEvent {
		return false
	}
	var data struct {
		Reason quota.ResetNoticeAction `json:"reason"`
	}
	return json.Unmarshal(receipt.Data, &data) == nil && data.Reason == quota.ResetNoticeExpired
}

func quotaObservationTime(attempt model.Attempt, now time.Time) time.Time {
	if attempt.EndedAt.IsZero() {
		return now
	}
	return attempt.EndedAt
}

func quotaHoldAtObservation(hold quota.ResetHold, observed time.Time) quota.ResetHold {
	if !hold.Reset.After(observed) {
		hold.Reset, hold.ResetDay = time.Time{}, ""
	}
	return hold
}

func recordCursorQuota(ctx context.Context, db *store.Store, attempt model.Attempt, hold quota.ResetHold, now time.Time, target Notice) (Notice, error) {
	observed := quotaObservationTime(attempt, now)
	events, err := db.ListEventsByType(ctx, quota.ResetHoldEvent, quota.ResetRenewalEvent)
	if err != nil {
		return Notice{}, err
	}
	prior := quota.CursorResetHolds(events, now)
	display := quotaHoldAtObservation(hold, observed)
	hold.EpisodeSeed = attempt.ID
	for _, previous := range prior {
		if display.SameEpisode(previous, observed) {
			if previous.EpisodeSeed != "" {
				hold.EpisodeSeed = previous.EpisodeSeed
			}
			break
		}
	}
	raw, err := json.Marshal(hold)
	if err != nil {
		return Notice{}, err
	}
	event := model.Event{
		ID: hold.ObservationID(attempt.ID), TS: observed, Entity: "channel:" + hold.Channel,
		Type: quota.ResetHoldEvent, Data: raw,
	}
	created, err := db.AppendEventOnce(ctx, event)
	if err != nil || !created {
		return Notice{}, err
	}
	hold.Observed = observed
	evidence := append(events, event)
	evaluatedAt := now
	claim, action := quota.CursorResetNoticeView(evidence, now).Assess(hold, now)
	deferred := action == quota.ResetNoticeUnproven && observed.After(now)
	if deferred {
		// A backward clock must not drop the first claim forever. Save it
		// provisionally, then let the real-clock outbox view decide delivery.
		claim, action = quota.CursorResetNoticeView(evidence, observed).Assess(hold, observed)
		evaluatedAt = observed
	}
	if action != quota.ResetNoticeDeliver {
		return Notice{}, nil
	}
	// A past exact time can skip a claim on first harvest. If a subsequent
	// observation leaves that same episode actively held, the same key can
	// create its first claim without duplicating any existing claim.
	id := claim.NoticeID()
	raw, err = json.Marshal(cursorQuotaOutbox{Hold: claim, ObservedAt: observed, Origin: target.Origin, Objective: target.Objective})
	if err != nil {
		return Notice{}, err
	}
	inserted, err := db.AppendEventOnce(ctx, model.Event{
		ID: id, TS: now, Entity: "channel:" + claim.Channel,
		Type: cursorQuotaNoticeEvent, Data: raw,
	})
	if err != nil {
		return Notice{}, err
	}
	if !inserted {
		receipt, err := db.GetEvent(ctx, cursorQuotaReceiptPrefix+id)
		if errors.Is(err, sql.ErrNoRows) {
			return Notice{}, nil // original is still pending
		}
		if err != nil {
			return Notice{}, err
		}
		if !expiredCursorQuotaReceipt(receipt) {
			return Notice{}, nil // no retry for delivered, renewed, or superseded receipts
		}
		rearmAt := evaluatedAt
		if receipt.TS.After(rearmAt) {
			rearmAt = receipt.TS
			// A rollback alone cannot revive the expired claim. Require
			// newly active evidence even at the already recorded retirement.
			candidate, outcome := quota.CursorResetNoticeView(evidence, rearmAt).Assess(hold, rearmAt)
			if outcome != quota.ResetNoticeDeliver || candidate.NoticeID() != id {
				return Notice{}, nil
			}
		}
		// A newly observed active hold may make an expired, unsent claim
		// relevant once more. Keep its delivery ID and the original receipt.
		rearmed, err := db.AppendEventOnce(ctx, model.Event{
			ID: cursorQuotaNoticeRearmPrefix + id, TS: rearmAt, Entity: "notice:" + id,
			Type: cursorQuotaNoticeRearmEvent, Data: []byte(`{}`),
		})
		if err != nil || !rearmed {
			return Notice{}, err
		}
		deferred = deferred || rearmAt.After(now)
	}
	if deferred {
		return Notice{}, nil
	}
	target.QuestionID, target.Kind, target.Text = id, cursorQuotaNotice, claim.NoticeText()
	return target, nil
}

// recordCursorQuotas runs inside the caller's writer transaction. All affirmed
// scopes from the same attempt are durable together before any delivery.
func recordCursorQuotas(ctx context.Context, db *store.Store, attempt model.Attempt, holds []quota.ResetHold, now time.Time, target Notice) ([]Notice, error) {
	var notices []Notice
	for _, hold := range holds {
		n, err := recordCursorQuota(ctx, db, attempt, hold, now, target)
		if err != nil {
			return nil, err
		}
		if n.QuestionID != "" {
			notices = append(notices, n)
		}
	}
	return notices, nil
}

func (st *step) holdKnownCursorQuota(card model.Card, attempt model.Attempt, dec Decision, holds ...quota.ResetHold) error {
	if len(holds) == 0 {
		return nil
	}
	obj := st.snap.obj
	notices, err := recordCursorQuotas(st.ctx, st.db, attempt, holds, st.now, Notice{
		Origin: st.noticeOrigin(obj.Origin, obj.ID), Objective: obj.ID,
	})
	if err != nil {
		return err
	}
	st.notices = append(st.notices, notices...)
	current, _ := st.snap.channel(attempt.Route.Channel)
	account := quota.CursorAccountKey(current)
	var attempted *quota.ResetHold
	for i := range holds {
		if holds[i].Account == account && holds[i].CoversModel(attempt.Route.Model) {
			attempted = &holds[i]
			break
		}
	}
	if attempted == nil {
		// The diagnostic affirms another scope, not this failed route's
		// quota. Use the guarded card-only failover/quarantine; don't block
		// channel health and don't launch the same failed route again.
		return st.reschedule(card, attempt, dec)
	}
	if attempt.Branch != "" {
		card.Base = attempt.Branch
	}
	// Re-enter regular scheduling with the same configuration. An unpinned
	// card may take another eligible route; a pinned card waits and never
	// turns a provider quota fault into an implicit partner/pin change.
	card.Status = model.CardReady
	card.WaitReason = attempted.WaitText()
	return st.saveCard(card)
}

func (s *snap) hasQuotaDisposition() bool {
	for _, attempts := range s.attempts {
		for _, attempt := range attempts {
			if attempt.Outcome == model.OutcomeQuotaHit && !s.disposed(attempt.ID) {
				ch, ok := s.channel(attempt.Route.Channel)
				if (ok && ch.Runner == model.RunnerCursor) || quota.AttemptWasCursor(attempt) {
					return true
				}
			}
		}
	}
	return false
}

// RecoverCursorQuotaCompletions handles only the typed queue of admitted,
// completed quota failures. Holds, deduplicated outbox claims, and the queue
// receipt commit together; a restart can always repeat an incomplete write.
func RecoverCursorQuotaCompletions(ctx context.Context, db *store.Store, home string, now time.Time) error {
	items, err := quota.CursorQuotaCompletionQueue(ctx, db)
	if err != nil {
		return err
	}
	for _, item := range items {
		if err := db.WithWriteTx(ctx, func(tx context.Context) error {
			receiptID := quota.CursorQuotaCompletionReceiptPrefix + item.ID
			if _, err := db.GetEvent(tx, receiptID); !errors.Is(err, sql.ErrNoRows) {
				return err // a concurrent worker already processed it, or the DB read failed
			}
			a, holds, err := quota.CursorQuotaCompletionFacts(tx, db, item)
			if err != nil {
				return err
			}
			if len(holds) != 0 {
				var target Notice
				card, err := db.GetCard(tx, a.Card)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if card.Objective != "" {
					obj, err := db.GetObjective(tx, card.Objective)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					if err == nil {
						st := &step{ctx: tx, db: db, home: home, cfg: LoadConfig(home), snap: &snap{obj: obj}, now: now}
						target = Notice{Origin: st.noticeOrigin(obj.Origin, obj.ID), Objective: obj.ID}
					}
				}
				if _, err := recordCursorQuotas(tx, db, a, holds, now, target); err != nil {
					return err
				}
			}
			_, err = db.AppendEventOnce(tx, model.Event{ID: receiptID, TS: now, Entity: item.Entity,
				Type: "cursor_quota_completion_processed", Data: []byte(`{}`)})
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// currentCursorQuotaNotices chooses one active claim per scope, including
// already-receipted claims in the choice. A newer claim that has delivered
// cannot leave an older, loosely correlated pending claim eligible.
type cursorQuotaNoticeSnapshot struct {
	active  map[string]Notice
	retired map[string]quota.ResetNoticeAction
	expires map[string]time.Time
}

func currentCursorQuotaNotices(ctx context.Context, db *store.Store, now time.Time) (cursorQuotaNoticeSnapshot, error) {
	events, err := db.ListEventsByType(ctx, quota.ResetHoldEvent, quota.ResetRenewalEvent, cursorQuotaNoticeEvent)
	if err != nil {
		return cursorQuotaNoticeSnapshot{}, err
	}
	view := quota.CursorResetNoticeView(events, now)
	out := cursorQuotaNoticeSnapshot{active: map[string]Notice{}, retired: map[string]quota.ResetNoticeAction{}, expires: map[string]time.Time{}}
	type scope struct{ account, model, pool string }
	type claim struct {
		id          string
		observation time.Time
		expires     time.Time
		notice      Notice
	}
	selected := map[scope]claim{}
	for _, event := range events {
		if event.Type != cursorQuotaNoticeEvent {
			continue
		}
		var item cursorQuotaOutbox
		if json.Unmarshal(event.Data, &item) != nil {
			continue
		}
		if item.ObservedAt.IsZero() {
			item.ObservedAt = event.TS
		}
		item.Hold.Observed = item.ObservedAt
		hold, action := view.Assess(item.Hold, now)
		if action == quota.ResetNoticeUnproven {
			continue
		}
		if action != quota.ResetNoticeDeliver {
			out.retired[event.ID] = action
			continue
		}
		key := scope{hold.Account, hold.Model, hold.Pool}
		previous, found := selected[key]
		if found && (item.ObservedAt.Before(previous.observation) ||
			(item.ObservedAt.Equal(previous.observation) && event.ID >= previous.id)) {
			continue
		}
		selected[key] = claim{id: event.ID, observation: item.ObservedAt, expires: hold.Reset,
			notice: Notice{QuestionID: event.ID, Kind: cursorQuotaNotice,
				Text: hold.NoticeText(), Origin: item.Origin, Objective: item.Objective}}
	}
	for _, item := range selected {
		out.active[item.id] = item.notice
		if !item.expires.IsZero() {
			out.expires[item.id] = item.expires
		}
	}
	return out, nil
}

// FlushCursorQuotaNotices retries delivery independently of objective state.
// Manual and completed objectives cannot rely on the auto-only DevStep.
func FlushCursorQuotaNotices(ctx context.Context, db *store.Store, home string, now time.Time) error {
	return FlushCursorQuotaNoticesWithClock(ctx, db, home, func() time.Time { return now })
}

type quotaNoticeClockKey struct{}

func quotaNoticeNow(ctx context.Context) time.Time {
	if clock, ok := ctx.Value(quotaNoticeClockKey{}).(func() time.Time); ok && clock != nil {
		return clock()
	}
	return clockFrom(ctx)
}

// FlushCursorQuotaNoticesWithClock samples the clock again in the final
// serialized writer instead of giving every delivery the flush-start time.
func FlushCursorQuotaNoticesWithClock(ctx context.Context, db *store.Store, home string, clock func() time.Time) error {
	if clock == nil {
		clock = time.Now
	}
	now := clock()
	pending, err := db.ListEventsWithoutReceipt(ctx, cursorQuotaNoticeEvent, cursorQuotaReceiptPrefix, cursorQuotaNoticeRearmEvent)
	if err != nil || len(pending) == 0 {
		return err
	}
	current, err := currentCursorQuotaNotices(ctx, db, now)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, quotaNoticeClockKey{}, clock)
	n := notifierFrom(ctx, home)
	var first error
	for _, event := range pending {
		id := event.ID
		rearmed := event.Type == cursorQuotaNoticeRearmEvent
		if rearmed {
			if event.TS.After(now) {
				continue // a queued logical activation never advances wall time
			}
			id = strings.TrimPrefix(id, cursorQuotaNoticeRearmPrefix)
		}
		notice, ok := current.active[id]
		if !ok {
			if action, terminal := current.retired[id]; !terminal || (rearmed && action == quota.ResetNoticeExpired) {
				continue
			}
			// Deliver rechecks the terminal disposition under the writer;
			// it never invokes the adapter for a retired notice.
			notice = Notice{QuestionID: id, Kind: cursorQuotaNotice}
		}
		err := n.Deliver(ctx, notice)
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}
