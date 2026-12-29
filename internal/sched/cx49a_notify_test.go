package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCX49QuestionRestartAndCandidates(t *testing.T) {
	for _, mode := range []string{"on", "blockers"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db, home := stallWakeTestDB(t)
			db.SetLifecycleWake(func() {})
			obj, err := db.GetObjective(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			obj.Events = mode
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "dev", Objective: obj.ID, Kind: model.KindDev, Title: "dev", Status: model.CardReady}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			var calls []string
			start := func() *Runner {
				r := New(home)
				r.Now = func() time.Time { return now }
				r.mail = notify.New(func(_ context.Context, argv []string) error {
					calls = append(calls, argv[5])
					return nil
				}, r.Now)
				return r
			}
			r := start()
			for i, body := range []string{"first decision", "new evidence", "new evidence"} {
				sha := []string{"abc1234", "abc1234", "def5678"}[i]
				attempt := model.Attempt{ID: fmt.Sprintf("attempt-%d", i), Card: card.ID, Index: i + 1, HeadCommit: sha}
				if err := db.CreateAttempt(ctx, &attempt); err != nil {
					t.Fatal(err)
				}
				q := model.Question{ID: fmt.Sprintf("q%d", i+1), Objective: obj.ID, ScopeKind: "card", Scope: card.ID, Kind: model.QuestionCustom, Text: body}
				if err := db.CreateQuestion(ctx, &q); err != nil {
					t.Fatal(err)
				}
				card.Status, card.WaitQuestionID = model.CardNeedsInput, q.ID
				if err := db.UpdateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				if err := db.NoteReworkLimit(ctx, card, "limit", q.ID); err != nil {
					t.Fatal(err)
				}
				rows, err := db.ListLifecycle(ctx)
				if err != nil || len(rows) != 2*(i+1) {
					t.Fatalf("queued rows=%v err=%v", rows, err)
				}
				for _, row := range rows[len(rows)-2:] {
					var p store.LifecyclePayload
					if err := json.Unmarshal([]byte(row.Payload), &p); err != nil || row.Done != 0 || p.QuestionID != q.ID || p.SHA != sha {
						t.Fatalf("wrong candidate: %+v %v", row, err)
					}
				}
				before := len(calls)
				if err := r.notify(ctx, db); err != nil || len(calls) != before+1 || calls[before] != body {
					t.Fatalf("%s initial: calls=%q err=%v", q.ID, calls, err)
				}
				if i == 1 {
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					db, err = store.Open(filepath.Join(home, "cardex.db"))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = db.Close() })
					db.SetLifecycleWake(func() {})
					r = start()
					first := now
					for _, delta := range []time.Duration{time.Minute, 10 * time.Minute, 15 * time.Minute} {
						now = first.Add(delta)
						if err := r.notify(ctx, db); err != nil || len(calls) != before+1 {
							t.Fatalf("early replay at %v: %v %v", delta, calls, err)
						}
					}
					now = now.Add(time.Nanosecond)
					if err := r.notify(ctx, db); err != nil || len(calls) != before+2 || !strings.HasPrefix(calls[before+1], "[reminder #2] question q2 ") {
						t.Fatalf("restart cadence: %v %v", calls, err)
					}
				}
				stale, err := r.deliveryMessage(ctx, db, q)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := question.New(db, nil).Answer(ctx, q.ID, "approve"); err != nil {
					t.Fatal(err)
				}
				// Verify retirement before the outbox sweep can repair anything.
				rows, err = db.ListLifecycle(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows[len(rows)-2:] {
					if row.Done != store.LifecycleRetired || row.Attempts != 0 {
						t.Fatalf("not atomically retired: %+v", row)
					}
					checkCX49Event(t, db, fmt.Sprintf("lifecycle:%d", row.ID), "lifecycle_retired", map[string]any{"question_id": q.ID, "reason": "answered"})
				}
				checkCX49Event(t, db, "question:"+q.ID, "question_answered", map[string]any{"answer": "approve", "retired_lifecycle_rows": float64(2)})
				checkCX49Event(t, db, "question:"+q.ID, "question_delivery", map[string]any{"round": float64(1), "hop": "origin", "mode": "initial", "address": obj.Origin, "ok": true})
				if i == 1 {
					checkCX49Event(t, db, "question:"+q.ID, "question_delivery", map[string]any{"round": float64(2), "mode": "escalation", "at_ms": float64(now.UnixMilli())})
				}
				before = len(calls)
				now = now.Add(24 * time.Hour)
				if err := r.mail.Deliver(ctx, stale); err != nil || len(calls) != before {
					t.Fatalf("answered after message construction: %v %v", calls, err)
				}
				if err := notify.FlushLifecycle(ctx, db); err != nil {
					t.Fatal(err)
				}
				if err := r.notify(ctx, db); err != nil || len(calls) != before {
					t.Fatalf("answered replay: %v %v", calls, err)
				}
			}
			if version, err := db.SchemaVersion(ctx); err != nil || version != 20 {
				t.Fatalf("schema=%d %v", version, err)
			}
		})
	}
}

func checkCX49Event(t *testing.T, db *store.Store, entity, kind string, fields map[string]any) {
	t.Helper()
	events, err := db.ListEvents(t.Context(), entity)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != kind {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(kind, "question_") && data["at_ms"] != float64(event.TS.UnixMilli()) {
			t.Fatal(data)
		}
		match := true
		for k, v := range fields {
			match = match && data[k] == v
		}
		if match {
			return
		}
	}
	t.Fatalf("%s missing %s %v", entity, kind, fields)
}

func TestCX49QuestionAnsweredBetweenHops(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	q := plantWakeQuestion(t, db, "a", "answer-in-flight", model.QuestionCustom, "choose")
	r := New(home)
	msg, err := r.deliveryMessage(ctx, db, q)
	if err != nil {
		t.Fatal(err)
	}
	msg.Fallback = "lark:other"
	calls := 0
	svc := notify.New(func(ctx context.Context, argv []string) error {
		calls++
		_, err := question.New(db, nil).Answer(ctx, q.ID, "ok")
		return err
	}, nil)
	if err := svc.Deliver(ctx, msg); err != nil || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	events, err := db.ListEvents(ctx, "question:"+q.ID)
	if err != nil || len(events) != 2 {
		t.Fatalf("unexpected post-answer delivery or error: %+v %v", events, err)
	}
	filled, err := r.deliveryMessage(ctx, db, q)
	if err != nil || filled.QuestionID != q.ID || filled.ShouldDeliver == nil || filled.ShouldDeliver(ctx) {
		t.Fatalf("stale fill: %+v %v", filled, err)
	}
}

func TestCX49StallWakeRetryWithAnsweredMember(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Unix(4000, 0).UTC()
	for _, id := range []string{"first", "second"} {
		q := plantWakeQuestion(t, db, "a", id, model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
		plantStallEvent(t, db, home, q, model.StallNotice{
			Objective: q.Objective, Node: q.Scope, Question: q.ID, Episode: "fixture",
		}, now.Add(-stallWakeWindow))
	}
	var bodies []string
	run := func() {
		t.Helper()
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			if argv[3] != "owner-a" {
				t.Fatalf("changed route: %q", argv)
			}
			bodies = append(bodies, argv[5])
			if len(bodies) == 1 {
				return errors.New("offline")
			}
			return nil
		}, r.Now)
		if err := r.notify(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	run()
	q, err := db.GetQuestion(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	q.Answer = "approve"
	if err := db.UpdateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute + time.Second)
	run()
	now = now.Add(time.Hour)
	run()
	if len(bodies) != 2 || bodies[0] != bodies[1] || !strings.Contains(bodies[1], "question second") {
		t.Fatalf("lost or changed pinned retry: %q", bodies)
	}
}

func TestCX49QuestionCheckFailure(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	q := plantWakeQuestion(t, db, "a", "lookup", model.QuestionCustom, "choose")
	msg, err := New(home).deliveryMessage(ctx, db, q)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	svc := notify.New(func(context.Context, []string) error {
		t.Fatal("sent without verifying question")
		return nil
	}, nil)
	if err := svc.Deliver(ctx, msg); err == nil {
		t.Fatal("failed question lookup reported as a successful handoff")
	}
}

type cancelBeforeQuestionHop struct{}

func (cancelBeforeQuestionHop) Deliver(ctx context.Context, msg notify.Message) error {
	// Cancel only the hop's context after Deliver starts. The caller still
	// has a usable transaction for any receipt it incorrectly tries to write.
	hop, cancel := context.WithCancel(ctx)
	defer cancel()
	return notify.New(nil, func() time.Time {
		cancel()
		return time.Now()
	}).Deliver(hop, msg)
}

func TestCX49CanceledQuestionCheckHasNoReceipt(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	q, err := question.New(db, cancelBeforeQuestionHop{}).Create(ctx, model.Question{
		ID: "cancel", Objective: "a", Scope: "node", ScopeKind: "node", Kind: model.QuestionCustom, Text: "choose",
	})
	if !errors.Is(err, context.Canceled) || len(q.Deliveries) != 0 {
		t.Fatalf("creation handoff: %+v %v", q, err)
	}
	r := New(home)
	r.mail = cancelBeforeQuestionHop{}
	if err := r.notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetQuestion(ctx, q.ID)
	if err != nil || len(stored.Deliveries) != 0 {
		t.Fatalf("scheduler handoff: %+v %v", stored, err)
	}
}
