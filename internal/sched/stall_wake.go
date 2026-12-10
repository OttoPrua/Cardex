package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/stallwake"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	stallWakeWindow    = 5 * time.Minute
	stallWakeCap       = stallwake.Cap
	stallWakeBatched   = stallwake.EventBatched
	stallWakeDelivered = stallwake.EventDelivered
	stallWakeObsolete  = stallwake.EventObsolete
)

type stallWakeItem = stallwake.Item
type stallWakeBatch = stallwake.Batch
type stallWakeOutbox = stallwake.Index

func loadStallWakeOutbox(ctx context.Context, db *store.Store) (stallWakeOutbox, error) {
	events, err := db.ListEvents(ctx, model.StallNoticeEntity)
	out, parseErr := stallwake.Parse(events)
	if err != nil {
		out.Readable = false
	}
	return out, errors.Join(err, parseErr)
}

// A node stall never owns a card's wait link. Require that independent
// workflow identity instead of trusting an editable approval kind or text.
func independentlyBoundApproval(ctx context.Context, db *store.Store, q model.Question) bool {
	if q.ScopeKind != "card" || q.Scope == "" || q.Objective == "" || q.ID == "" {
		return false
	}
	switch q.Kind {
	case model.QuestionCustom, model.QuestionRefusal, model.QuestionBudget:
	default:
		return false
	}
	card, err := db.GetCard(ctx, q.Scope)
	return err == nil && card.Objective == q.Objective && card.Status == model.CardNeedsInput &&
		card.WaitQuestionID == q.ID
}

func noteStallWake(ctx context.Context, db *store.Store, typ string, body any, now time.Time) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{Entity: model.StallNoticeEntity, Type: typ, Data: raw, TS: now})
}

// deliverStallWakes is called after urgent notifications. The bounded
// window is measured from the oldest queued question, not a sliding debounce.
// Keep batch membership immutable after dispatch so retries (including Hermes
// acknowledgements) retain the same identity and body.
func (r *Runner) deliverStallWakes(ctx context.Context, db *store.Store, questions []model.Question, outbox stallWakeOutbox) error {
	now := r.now().UTC()
	all := map[string]model.Question{}
	type groupKey struct {
		objective    string
		destinations string
	}
	groups := map[groupKey][]stallWakeItem{}
	var keys []groupKey
	current := map[string]notify.Message{}
	resolve := func(q model.Question) (notify.Message, error) {
		if msg, ok := current[q.ID]; ok {
			return msg, nil
		}
		msg, err := r.deliveryMessage(ctx, db, q)
		if err == nil {
			current[q.ID] = msg
		}
		return msg, err
	}
	for _, q := range questions {
		all[q.ID] = q
		if !outbox.Coalesced(q) {
			continue
		}
		if q.Answer != "" || outbox.Assigned[q.ID] {
			continue
		}
		pinned := outbox.Items[q.ID].Destinations
		if len(pinned) == 0 {
			// A provisional, pre-pin event has no provable destination.
			if err := holdStallWake(ctx, db, outbox, model.StallQuestionHoldKey(q.ID), now); err != nil {
				return err
			}
			continue
		}
		key := groupKey{objective: q.Objective, destinations: strings.Join(pinned, ",")}
		if len(groups[key]) == 0 {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], outbox.Items[q.ID])
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].objective != keys[j].objective {
			return keys[i].objective < keys[j].objective
		}
		return keys[i].destinations < keys[j].destinations
	})
	for _, key := range keys {
		items := groups[key]
		sort.Slice(items, func(i, j int) bool {
			if items[i].At.Equal(items[j].At) {
				return items[i].Question < items[j].Question
			}
			return items[i].At.Before(items[j].At)
		})
		for len(items) != 0 {
			deadline := items[0].At.Add(stallWakeWindow)
			n := 1
			for n < len(items) && n < stallWakeCap && !items[n].At.After(deadline) {
				n++
			}
			if now.Before(deadline) && n != stallWakeCap {
				break
			}
			batch := stallWakeBatch{
				Objective:    key.objective,
				Destinations: items[0].Destinations,
				Items:        items[:n],
			}
			batch.ID = stallwake.BatchID(batch)
			if err := noteStallWake(ctx, db, stallWakeBatched, batch, now); err != nil {
				return err
			}
			outbox.Batches = append(outbox.Batches, batch)
			items = items[n:]
		}
	}
	for _, batch := range outbox.Batches {
		if outbox.Settled[batch.ID] {
			continue
		}
		hasOpen := false
		for _, item := range batch.Items {
			if q, ok := all[item.Question]; ok && q.Answer == "" {
				hasOpen = true
				break
			}
		}
		if !hasOpen {
			if err := noteStallWake(ctx, db, stallWakeObsolete, batch.ID, now); err != nil {
				return err
			}
			continue
		}
		// Retry only where every original question still authorizes delivery.
		// Answered questions stay in the signed batch body, so their scopes
		// must also match; a missing/replaced question grants no forwarding.
		allowed := slices.Clone(batch.Destinations)
		msg := notify.Message{}
		for _, item := range batch.Items {
			q, ok := all[item.Question]
			if !ok || q.Objective != batch.Objective || !outbox.Coalesced(q) {
				allowed = nil
				break
			}
			resolved, err := resolve(q)
			if err != nil {
				return err
			}
			if msg.QuestionID == "" {
				msg = resolved
			}
			valid := notify.MatchingPinnedDestinations(resolved, allowed)
			allowed = slices.DeleteFunc(allowed, func(id string) bool { return !slices.Contains(valid, id) })
		}
		// Temporary field edits do not retire a raw unanswered member,
		// but the unresolved batch cannot send to any destination yet.
		if len(batch.Destinations) == 0 || msg.QuestionID == "" || len(allowed) == 0 {
			if err := holdStallWake(ctx, db, outbox, batch.ID, now); err != nil {
				return err
			}
			continue
		}
		msg.QuestionID, msg.OnceDestinations, msg.OnceAllowed = batch.ID, batch.Destinations, allowed
		msg.Text, msg.Once = stallWakeText(batch), true
		msg.OwnerOnly = false
		var err error
		if r.Notify != nil {
			// An injected notifier may not implement the pin contract. Only
			// call it when its entire visible route is precisely the pin.
			if !slices.Equal(batch.Destinations, allowed) ||
				!slices.Equal(batch.Destinations, notify.DestinationFingerprints(msg)) {
				err = notify.ErrPinnedDestinationUnavailable
			} else {
				err = r.Notify(ctx, msg)
			}
		} else {
			r.ensureMail()
			err = r.mail.Deliver(ctx, msg)
		}
		if err == nil {
			if err := noteStallWake(ctx, db, stallWakeDelivered, batch.ID, now); err != nil {
				return err
			}
			continue
		}
		held, failure := splitStallWakeError(err)
		if held {
			if err := holdStallWake(ctx, db, outbox, batch.ID, now); err != nil {
				return err
			}
		}
		if failure != nil {
			if err := r.handoffDelivery(ctx, db, msg, failure); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// The same delivery can encounter an unavailable original route plus a
// failed authorized transport. Record both facts; neither masks the other.
func splitStallWakeError(err error) (held bool, failure error) {
	switch err {
	case nil, notify.ErrDeliveryPending, notify.ErrNotImplemented:
		return false, nil
	case notify.ErrPinnedDestinationUnavailable:
		return true, nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var failures []error
		for _, item := range joined.Unwrap() {
			h, f := splitStallWakeError(item)
			held = held || h
			failures = append(failures, f)
		}
		return held, errors.Join(failures...)
	}
	return false, err
}

func holdStallWake(ctx context.Context, db *store.Store, outbox stallWakeOutbox, id string, now time.Time) error {
	if outbox.Held[id] {
		return nil
	}
	return noteStallWake(ctx, db, model.EventStallWakeRouteHeld, id, now)
}

func stallWakeText(b stallWakeBatch) string {
	var body strings.Builder
	fmt.Fprintf(&body, "%d CardeX nodes: %s (%s). Node questions remain individually answerable.\n",
		len(b.Items), model.StallBreakerReason, b.Objective)
	for _, item := range b.Items {
		fmt.Fprintf(&body, "- Node %s / question %s: %s %s", item.Node, item.Question, item.AnchorKind, item.Anchor)
		if anchor, err := time.Parse(time.RFC3339Nano, item.Anchor); err == nil {
			fmt.Fprintf(&body, "; %s elapsed", item.At.Sub(anchor).Truncate(time.Second))
		}
		fmt.Fprintf(&body, "; %d recorded tokens; cardex --json question show -- %s\n", item.Spend, quoteQuestionArg(item.Question))
	}
	return strings.TrimSpace(body.String())
}
