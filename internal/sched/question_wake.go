package sched

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	questionWakeEntity   = "manager:question-wakes"
	questionWakeQueued   = "question_wake_queued"
	questionWakeBatched  = "question_wake_batched"
	questionWakeSettled  = "question_wake_settled"
	questionWakeReplaced = "question_wake_replaced"
)

type questionWakeItem struct {
	ID, Objective, Scope, ScopeKind, Text string
	Kind                                  model.QuestionKind
	At                                    time.Time
	Pins                                  map[string]string
}

func (i questionWakeItem) matches(q model.Question) bool {
	return i.ID == q.ID && i.Objective == q.Objective && i.Scope == q.Scope && i.ScopeKind == q.ScopeKind &&
		i.Kind == q.Kind && i.Text == q.Text
}

type questionWakeKey struct{ Objective, Destination string }

type questionWakeBatch struct {
	Key questionWakeKey
	IDs []string
}

func (b questionWakeBatch) id() string {
	data, _ := json.Marshal(b)
	return fmt.Sprintf("question-wake-%x", sha256.Sum256(data))
}

func batchableQuestion(q model.Question) bool {
	if q.Kind == model.QuestionRefusal {
		return true
	}
	return q.Kind == model.QuestionCustom && q.ScopeKind == "card" &&
		(strings.HasPrefix(q.Text, "rework_count would exceed ") ||
			strings.HasPrefix(q.Text, "no output after switching channel") ||
			strings.HasPrefix(q.Text, "no other channel is available"))
}

func noteQuestionWake(ctx context.Context, db *store.Store, kind string, body any, now time.Time) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{Entity: questionWakeEntity, Type: kind, Data: data, TS: now})
}

type questionWakeLedger struct {
	items    map[string]questionWakeItem
	batches  map[string]questionWakeBatch
	settled  map[string]bool
	replaced map[string]bool
}

func loadQuestionWakes(ctx context.Context, db *store.Store) (questionWakeLedger, error) {
	l := questionWakeLedger{map[string]questionWakeItem{}, map[string]questionWakeBatch{}, map[string]bool{}, map[string]bool{}}
	events, err := db.ListEvents(ctx, questionWakeEntity)
	if err != nil {
		return l, err
	}
	for _, e := range events {
		bad := fmt.Errorf("invalid question wake event %s", e.ID)
		switch e.Type {
		case questionWakeQueued:
			var item questionWakeItem
			if json.Unmarshal(e.Data, &item) != nil || item.ID == "" || item.Objective == "" || item.At.IsZero() || len(item.Pins) == 0 {
				return l, bad
			}
			if prior, ok := l.items[item.ID]; ok {
				if prior.Objective != item.Objective || prior.Scope != item.Scope || prior.ScopeKind != item.ScopeKind ||
					prior.Kind != item.Kind || prior.Text != item.Text || !maps.Equal(prior.Pins, item.Pins) {
					return l, bad
				}
				if !item.At.Before(prior.At) {
					continue
				}
			}
			l.items[item.ID] = item
		case questionWakeBatched:
			var b questionWakeBatch
			if json.Unmarshal(e.Data, &b) != nil || b.Key.Objective == "" || b.Key.Destination == "" || len(b.IDs) == 0 || len(b.IDs) > stallWakeCap {
				return l, bad
			}
			l.batches[b.id()] = b
		case questionWakeSettled, questionWakeReplaced:
			var id string
			if json.Unmarshal(e.Data, &id) != nil || id == "" {
				return l, bad
			}
			if e.Type == questionWakeReplaced {
				l.replaced[id] = true
			} else {
				l.settled[id] = true
			}
		default:
			return l, bad
		}
	}
	return l, nil
}

func (r *Runner) deliverQuestionWakes(ctx context.Context, db *store.Store, questions, all []model.Question) error {
	if len(questions) == 0 {
		return nil
	}
	l, err := loadQuestionWakes(ctx, db)
	if err != nil {
		return err
	}
	now := r.now().UTC()
	current := map[string]notify.Message{}
	suppress := map[string]bool{}
	var started map[string]bool
	var reminderErr error
	for _, q := range questions {
		if cardFinished(ctx, db, q) {
			continue
		}
		q = loop.PresentManualQuestion(ctx, db, q)
		if q.Answer != "" || !batchableQuestion(q) {
			continue
		}
		msg, err := r.deliveryMessage(ctx, db, q)
		if err != nil {
			return err
		}
		if item, ok := l.items[q.ID]; ok {
			suppress[q.ID] = true
			if item.matches(q) {
				current[q.ID] = msg
			}
			continue
		}
		pins := notify.CodexDestinationFingerprints(msg)
		if q.Objective == "" || len(pins) == 0 || hasSchedulerDelivery(q) {
			continue
		}
		if started == nil && reminderErr == nil {
			started, reminderErr = notify.StartedQuestionDeliveries(r.Home)
		}
		if reminderErr != nil || started[q.ID] {
			continue
		}
		item := questionWakeItem{q.ID, q.Objective, q.Scope, q.ScopeKind, q.Text, q.Kind, now, pins}
		if err := noteQuestionWake(ctx, db, questionWakeQueued, item, now); err != nil {
			return err
		}
		l.items[q.ID], current[q.ID], suppress[q.ID] = item, msg, true
	}
	if err := r.notifyQuestions(ctx, db, questions, suppress); err != nil {
		return err
	}
	if err := l.batch(ctx, db, current, now); err != nil {
		return err
	}
	byID := make(map[string]model.Question, len(all))
	for _, q := range all {
		byID[q.ID] = q
	}
	ids := make([]string, 0, len(l.batches))
	for id := range l.batches {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if !l.settled[id] && !l.replaced[id] {
			if err := r.deliverQuestionWake(ctx, db, l, id, current, byID, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasSchedulerDelivery(q model.Question) bool {
	for _, delivery := range q.Deliveries {
		if delivery.Adapter == "sched" || delivery.Adapter == "codex" {
			return true
		}
	}
	return false
}

func (l questionWakeLedger) batch(ctx context.Context, db *store.Store, current map[string]notify.Message, now time.Time) error {
	assigned := map[questionWakeKey]map[string]bool{}
	for manifest, b := range l.batches {
		if l.replaced[manifest] {
			continue
		}
		if assigned[b.Key] == nil {
			assigned[b.Key] = map[string]bool{}
		}
		for _, id := range b.IDs {
			if assigned[b.Key][id] {
				return fmt.Errorf("question %s is assigned twice for a destination", id)
			}
			assigned[b.Key][id] = true
		}
	}
	groups := map[questionWakeKey][]questionWakeItem{}
	for id := range current {
		item := l.items[id]
		for destination := range item.Pins {
			key := questionWakeKey{item.Objective, destination}
			if !assigned[key][id] {
				groups[key] = append(groups[key], item)
			}
		}
	}
	for key, items := range groups {
		sort.Slice(items, func(i, j int) bool {
			if items[i].At.Equal(items[j].At) {
				return items[i].ID < items[j].ID
			}
			return items[i].At.Before(items[j].At)
		})
		for len(items) > 0 {
			deadline := items[0].At.Add(stallWakeWindow)
			n := 1
			for n < len(items) && n < stallWakeCap && !items[n].At.After(deadline) {
				n++
			}
			if now.Before(deadline) && n < stallWakeCap {
				break
			}
			b := questionWakeBatch{Key: key, IDs: make([]string, 0, n)}
			for _, item := range items[:n] {
				b.IDs = append(b.IDs, item.ID)
			}
			if err := noteQuestionWake(ctx, db, questionWakeBatched, b, now); err != nil {
				return err
			}
			l.batches[b.id()] = b
			items = items[n:]
		}
	}
	return nil
}

func (r *Runner) deliverQuestionWake(ctx context.Context, db *store.Store, l questionWakeLedger, id string, current map[string]notify.Message, all map[string]model.Question, now time.Time) error {
	b := l.batches[id]
	var anchor notify.Message
	var anchorPin string
	hasOpen := false
	for _, qid := range b.IDs {
		q, ok := all[qid]
		if ok && q.Answer == "" && !cardFinished(ctx, db, q) {
			hasOpen = true
			break
		}
	}
	if !hasOpen {
		return noteQuestionWake(ctx, db, questionWakeSettled, id, now)
	}
	var lines strings.Builder
	ready := questionWakeBatch{Key: b.Key}
	held := questionWakeBatch{Key: b.Key}
	for _, qid := range b.IDs {
		item, exists := l.items[qid]
		pin := item.Pins[b.Key.Destination]
		if !exists || item.Objective != b.Key.Objective || pin == "" {
			return fmt.Errorf("question wake %s has no pinned member %s", id, qid)
		}
		msg, live := current[qid]
		if !live {
			q, known := all[qid]
			if !known || !item.matches(q) || (q.Answer == "" && !cardFinished(ctx, db, q)) {
				held.IDs = append(held.IDs, qid)
				continue
			}
			var err error
			msg, err = r.deliveryMessage(ctx, db, q)
			if err != nil {
				return err
			}
		}
		if len(notify.MatchingPinnedDestinations(msg, []string{pin})) == 0 {
			held.IDs = append(held.IDs, qid)
			continue
		}
		ready.IDs = append(ready.IDs, qid)
		if live {
			anchor, anchorPin = msg, pin
		}
		summary, _, _ := strings.Cut(item.Text, "\n")
		fmt.Fprintf(&lines, "- %s: %s; cardex --json question show -- %s\n", qid,
			strings.Join(strings.Fields(summary), " "), quoteQuestionArg(qid))
	}
	if anchor.QuestionID == "" {
		return nil
	}
	r.ensureMail()
	mail, checksReceipts := r.mail.(*notify.Service)
	if checksReceipts {
		completed, err := mail.OneShotCompleted(anchor.Home, id)
		if err != nil && (completed || len(held.IDs) != 0) {
			return r.handoffDelivery(ctx, db, notify.Message{QuestionID: id}, err)
		}
		if completed {
			return noteQuestionWake(ctx, db, questionWakeSettled, id, now)
		}
	}
	if len(held.IDs) != 0 {
		if !checksReceipts {
			return nil
		}
		if err := db.WithWriteTx(ctx, func(tx context.Context) error {
			for _, child := range []questionWakeBatch{ready, held} {
				if err := noteQuestionWake(tx, db, questionWakeBatched, child, now); err != nil {
					return err
				}
			}
			return noteQuestionWake(tx, db, questionWakeReplaced, id, now)
		}); err != nil {
			return err
		}
		id = ready.id()
	}
	pins := []string{anchorPin}
	body := fmt.Sprintf("%d CardeX questions (%s). Answer each separately.\n%s", len(ready.IDs), b.Key.Objective, lines.String())
	msg := notify.Message{Home: anchor.Home, Objective: anchor.Objective, Origin: anchor.Origin,
		Fallback: anchor.Fallback, Receivers: anchor.Receivers, Kind: anchor.Kind, Project: anchor.Project, Dir: anchor.Dir,
		QuestionID: id, Text: strings.TrimSpace(body), Once: true, OnceDestinations: pins, OnceAllowed: pins}
	if err := r.mail.Deliver(ctx, msg); err != nil {
		_, failure := splitStallWakeError(err)
		return r.handoffDelivery(ctx, db, msg, failure)
	}
	return noteQuestionWake(ctx, db, questionWakeSettled, id, now)
}

func quoteQuestionArg(arg string) string {
	return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
}
