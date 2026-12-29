package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCX49QuestionCoversLifecycleAddresses(t *testing.T) {
	for _, mode := range []string{"on", "blockers"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db := openLifeDB(t, home)
			seedLife(t, db, "", mode)
			for _, rec := range []Receiver{
				{ID: "alias", Adapter: "codex", Target: "thread-1", Enabled: true, Scope: Scope{All: true}},
				{ID: "other", Adapter: "codex", Target: "thread-2", Enabled: true, Scope: Scope{All: true}},
				{ID: "manager", Adapter: "hermes", Target: "profile/session", Enabled: true, Scope: Scope{All: true}},
			} {
				if err := AddReceiver(home, rec); err != nil {
					t.Fatal(err)
				}
			}
			receivers, _, err := LoadReceivers(home)
			if err != nil {
				t.Fatal(err)
			}
			previous := lifecycleExec
			t.Cleanup(func() { lifecycleExec = previous })
			calls := map[string][]string{}
			lifecycleExec = func(_ context.Context, argv []string) error {
				calls[argv[3]] = append(calls[argv[3]], argv[5])
				return nil
			}
			c := mustLifeCard(t, db)
			q := model.Question{ID: "q", Objective: c.Objective, Scope: c.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "review evidence and choose"}
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			c.Status, c.WaitQuestionID = model.CardNeedsInput, q.ID
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			if err := db.NoteReworkLimit(ctx, c, "limit", q.ID); err != nil {
				t.Fatal(err)
			}
			if err := FlushLifecycle(ctx, db); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ListLifecycle(ctx)
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
			for _, row := range rows {
				events, err := db.ListEvents(ctx, fmt.Sprintf("lifecycle:%d", row.ID))
				if err != nil || row.Done != store.LifecycleRetired || len(events) != 2 || events[0].Type != "lifecycle_question_covered" ||
					!eventDataHas(events, "lifecycle_retired", `"reason":"question_covered"`) {
					t.Fatalf("row=%+v events=%v err=%v", row, events, err)
				}
				var covered map[string]bool
				if err := json.Unmarshal(events[0].Data, &covered); err != nil || len(covered) != 4 {
					t.Fatalf("covered=%v err=%v", covered, err)
				}
			}
			svc := New(lifecycleExec, nil)
			receiver := &consumingReceiver{profile: "profile", session: "session", consumed: map[string]bool{}, ackNew: true}
			svc.receiveHermes = receiver.receive
			msg := Message{QuestionID: q.ID, Home: home, Objective: q.Objective, Origin: "codex:thread-1", Receivers: receivers, Kind: string(q.Kind), Text: q.Text}
			if err := svc.Deliver(ctx, msg); err != nil {
				t.Fatal(err)
			}
			for _, thread := range []string{"thread-1", "thread-2"} {
				if got := calls[thread]; len(got) != 1 || got[0] != q.Text {
					t.Fatalf("calls=%v", calls)
				}
			}
			if len(receiver.consumed) != 1 || !strings.Contains(mustReadLifecycleInbox(t, home), q.Text) {
				t.Fatal("missing initial question")
			}
		})
	}
}

func TestCX49LifecycleAnswerGates(t *testing.T) {
	for _, gate := range []string{"due", "claim", "between hops"} {
		t.Run(gate, func(t *testing.T) {
			ctx := t.Context()
			db := openLifeDB(t, t.TempDir())
			db.SetLifecycleWake(func() {})
			seedLife(t, db, "", "on")
			target, err := db.GetObjective(ctx, "o1")
			if err != nil {
				t.Fatal(err)
			}
			target.ID, target.Origin, target.IntegrationBranch = "review", "codex:review", "cardex/review/main"
			if err := db.CreateObjective(ctx, &target); err != nil {
				t.Fatal(err)
			}
			if err := AddReceiver(db.Home(), Receiver{ID: "dev", Adapter: "codex", Target: "dev", Scope: Scope{Objectives: []string{"o1"}}, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			c := mustLifeCard(t, db)
			q := model.Question{ID: "q", Objective: target.ID, Scope: c.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "decision"}
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			c.Status, c.WaitQuestionID = model.CardNeedsInput, q.ID
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			setEvents(t, db, "", "blockers")
			now := time.Now()
			ids, err := db.DueLifecycle(ctx, now)
			if err != nil || len(ids) != 1 {
				t.Fatalf("due=%v err=%v", ids, err)
			}
			// Simulate an older writer that does not retire outbox rows.
			answer := func() error { q.Answer = "approve"; return db.UpdateQuestion(ctx, &q) }
			previous := lifecycleExec
			t.Cleanup(func() { lifecycleExec = previous })
			calls := 0
			lifecycleExec = func(_ context.Context, argv []string) error {
				calls++
				if argv[3] != "thread-1" {
					t.Errorf("unexpected recipient: %q", argv)
				}
				return answer()
			}
			if gate != "between hops" {
				if err := answer(); err != nil {
					t.Fatal(err)
				}
			}
			if gate == "claim" {
				if _, err := db.ClaimLifecycle(ctx, ids[0], now, now.Add(time.Minute)); !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("claim: %v", err)
				}
			} else if err := FlushLifecycle(ctx, db); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ListLifecycle(ctx)
			if err != nil || len(rows) != 1 || rows[0].Done != store.LifecycleRetired {
				t.Fatalf("row=%v err=%v", rows, err)
			}
			events, err := db.ListEvents(ctx, fmt.Sprintf("lifecycle:%d", ids[0]))
			if err != nil || !eventDataHas(events, "lifecycle_retired", `"reason":"answered"`) {
				t.Fatalf("events=%v err=%v", events, err)
			}
			if gate == "between hops" {
				if calls != 1 || !eventDataHas(events, "lifecycle_hop_delivered", `"address":"codex:thread-1"`) ||
					!eventDataHas(events, "lifecycle_hop_delivered", `"question_id":"q"`) {
					t.Fatalf("calls=%d events=%v", calls, events)
				}
			} else if calls != 0 || rows[0].Attempts != 0 {
				t.Fatalf("stale delivery: calls=%d row=%+v", calls, rows[0])
			}
		})
	}
}

func TestCX49AnsweredHermesRewrite(t *testing.T) {
	msg := rootMessage(t.TempDir(), t.TempDir())
	svc := New(nil, nil)
	if err := svc.Deliver(t.Context(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("initial wake: %v", err)
	}
	wake := svc.sent[msg.QuestionID].wakes[0]
	path := hermesInboundPath(wake.Root, wake.Sub, wake.WakeID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	msg.ShouldDeliver = func(context.Context) bool { return false }
	if err := New(nil, nil).Deliver(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("answered wake rewritten: %v", err)
	}
}

func TestCX49RetryKeepsFullTextAndRecordsTransport(t *testing.T) {
	db := openLifeDB(t, t.TempDir())
	msg := Message{Home: db.Home(), QuestionID: "retry", Origin: "codex:offline", Text: "question with details", RecordEvent: db.AppendEvent}
	now := time.Unix(1000, 0)
	var calls int
	svc := New(func(_ context.Context, argv []string) error {
		calls++
		if argv[5] != msg.Text {
			t.Fatalf("lost first delivery: %q", argv)
		}
		if calls == 1 {
			return errors.New("offline")
		}
		return nil
	}, func() time.Time { return now })
	if err := svc.Deliver(t.Context(), msg); err == nil {
		t.Fatal("missing failure")
	}
	now = now.Add(time.Minute + time.Nanosecond)
	if err := svc.Deliver(t.Context(), msg); err != nil || calls != 2 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	events, err := db.ListEvents(t.Context(), "question:retry")
	if err != nil || len(events) != 3 {
		t.Fatalf("events=%v err=%v", events, err)
	}
	for i, mode := range []string{"initial", "initial", "retry"} {
		var got struct {
			Mode  string
			Round int
			OK    bool
		}
		if err := json.Unmarshal(events[i].Data, &got); err != nil || events[i].Type != "question_delivery" || got.Mode != mode || got.Round != 1 || got.OK != (i != 0) {
			t.Fatalf("event %d: %s %v", i, events[i].Data, err)
		}
	}
}
