package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
)

func TestQuestionWakeGroupsPerObjectiveAndCodexRecipient(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"notify":{"fallback":"codex:owner-a"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	create := func(id, obj, scope, text string, kind model.QuestionKind) model.Question {
		t.Helper()
		q := model.Question{ID: id, Objective: obj, Scope: scope, ScopeKind: "card", Text: text, Kind: kind}
		q.Deliveries = []model.Delivery{{Adapter: "file", Destination: "codex:owner-" + obj}}
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
		return q
	}
	q1 := create("q-a1", "a", "c1", "rework_count would exceed 2\n(tests failed)", model.QuestionCustom)
	q2 := create("q-a2", "a", "c2", "no output after switching channel\n- attempt a1 on ch/model: eof", model.QuestionCustom)
	q3 := create("q-a3", "a", "c2", "no other channel is available (quota)", model.QuestionCustom)
	qb := create("q-b1", "b", "b1", "model refused", model.QuestionRefusal)
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:c2", Type: "origin", Data: []byte(`{"origin":"codex:other"}`)}); err != nil {
		t.Fatal(err)
	}
	var urgent []model.Question
	for _, kind := range []model.QuestionKind{model.QuestionFreeze, model.QuestionReopen, model.QuestionBudget, model.QuestionDone} {
		urgent = append(urgent, plantWakeQuestion(t, db, "a", "urgent-"+string(kind), kind, "immediate "+string(kind)))
	}
	q := plantWakeQuestion(t, db, "a", "urgent-breaker", model.QuestionBreaker, "immediate breaker")
	q.Deliveries = []model.Delivery{{UrgentBreaker: true}}
	if err := db.UpdateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	urgent = append(urgent, q)
	now := time.Unix(4000, 0).UTC()
	calls := map[string][]string{}
	newRunner := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			calls[argv[3]] = append(calls[argv[3]], argv[5])
			return nil
		}, r.Now)
		return r
	}
	run := func(r *Runner) {
		t.Helper()
		if err := r.notify(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	run(newRunner())
	if len(calls) != 1 || len(calls["owner-a"]) != len(urgent) {
		t.Fatalf("only urgent questions should be sent before the window: %v", calls)
	}
	for _, q := range urgent {
		q.Answer = "approve"
		if err := db.UpdateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	clear(calls)
	now = now.Add(stallWakeWindow - time.Second)
	run(newRunner())
	if len(calls) != 0 {
		t.Fatalf("questions woke up before the deadline: %v", calls)
	}
	now = now.Add(time.Second)
	run(newRunner())
	if len(calls["owner-a"]) != 2 || len(calls["owner-b"]) != 1 || len(calls["other"]) != 1 {
		t.Fatalf("wrong objective/recipient partition: %v", calls)
	}
	for target, bodies := range calls {
		for _, body := range bodies {
			isB := strings.Contains(body, "(b).")
			for _, q := range []model.Question{q1, q2, q3, qb} {
				want := (q.Objective == "b" && isB) || (q.Objective == "a" && !isB && (q.ID != q1.ID || target != "other"))
				if strings.Contains(body, "cardex --json question show -- '"+q.ID+"'") != want {
					t.Fatalf("target %s: question %s want %t in %q", target, q.ID, want, body)
				}
			}
		}
	}
	for _, q := range []model.Question{q1, q2, q3, qb} {
		stored, err := db.GetQuestion(ctx, q.ID)
		if err != nil || stored.Answer != "" {
			t.Fatalf("question %+v no longer independently answerable: %v", stored, err)
		}
	}
	clear(calls)
	for elapsed := time.Minute; elapsed <= 24*time.Hour; elapsed += time.Hour {
		now = now.Add(time.Hour)
		run(newRunner())
	}
	if len(calls) != 0 {
		t.Fatalf("settled batch re-woke within 24 hours: %v", calls)
	}
}

func TestQuestionWakeCapAndRestartRetry(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Unix(4000, 0).UTC()
	for i := stallWakeCap; i >= 0; i-- {
		plantWakeQuestion(t, db, "a", fmt.Sprintf("q-%02d", i), model.QuestionRefusal, "model refused")
	}
	var bodies []string
	run := func() {
		t.Helper()
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			bodies = append(bodies, argv[5])
			if len(bodies) == 1 {
				return errors.New("temporary fake transport failure")
			}
			return nil
		}, r.Now)
		if err := r.notify(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if len(bodies) != 1 || strings.Count(bodies[0], "cardex --json question show") != stallWakeCap || strings.Contains(bodies[0], "'q-10'") {
		t.Fatalf("first batch should hold exactly the first ten stable IDs: %v", bodies)
	}
	ledger, err := loadQuestionWakes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	for _, batch := range ledger.batches {
		if err := noteQuestionWake(ctx, db, questionWakeBatched, batch, now.Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	answer, err := db.GetQuestion(ctx, "q-00")
	if err != nil {
		t.Fatal(err)
	}
	answer.Answer = "approve"
	if err := db.UpdateQuestion(ctx, &answer); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	run()
	// Keep the outstanding members in their original order, excluding the
	// question answered while transport was offline.
	original := strings.Split(bodies[0], "\n")
	want := fmt.Sprintf("%d CardeX questions (a). Answer each separately.\n%s", stallWakeCap-1, strings.Join(original[2:], "\n"))
	if len(bodies) != 2 || bodies[1] != want {
		t.Fatalf("restart/reordered duplicate changed the pending manifest: %v", bodies)
	}
	now = now.Add(stallWakeWindow)
	run()
	if len(bodies) != 3 || !strings.Contains(bodies[2], "'q-10'") {
		t.Fatalf("eleventh question was lost: %v", bodies)
	}
}

func TestQuestionWakeRouteLossDoesNotBlockAuthorizedMembers(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	q1 := plantWakeQuestion(t, db, "a", "q-a", model.QuestionRefusal, "model refused")
	q2 := plantWakeQuestion(t, db, "a", "q-b", model.QuestionRefusal, "model refused")
	q2.ScopeKind, q2.Scope = "card", "c-other"
	if err := db.UpdateQuestion(ctx, &q2); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0).UTC()
	var delivered []string
	fail := true
	run := func() {
		t.Helper()
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			if fail {
				return errors.New("fake transport failure")
			}
			if argv[3] != "owner-a" {
				t.Fatalf("sent to a replacement route: %v", argv)
			}
			delivered = append(delivered, argv[5])
			return nil
		}, r.Now)
		if err := r.notify(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	setOrigin := func(origin string) {
		t.Helper()
		data, err := json.Marshal(map[string]string{"origin": origin})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + q2.Scope, Type: "origin", Data: data, TS: now}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	now = now.Add(stallWakeWindow)
	run()
	ledger, err := loadQuestionWakes(ctx, db)
	if err != nil || len(ledger.batches) != 1 {
		t.Fatalf("expected a persisted failed batch: %+v, %v", ledger, err)
	}
	now = now.Add(2 * time.Minute)
	setOrigin("codex:other")
	fail = false
	run()
	if len(delivered) != 1 || !strings.Contains(delivered[0], q1.ID) || strings.Contains(delivered[0], q2.ID) {
		t.Fatalf("only the still-authorized question should land: %v", delivered)
	}
	now = now.Add(time.Minute)
	setOrigin("codex:owner-a")
	run()
	run()
	if len(delivered) != 2 || !strings.Contains(delivered[1], q2.ID) || strings.Contains(delivered[1], q1.ID) {
		t.Fatalf("restored question should land without repeating its sibling: %v", delivered)
	}
}

func TestQuestionWakeMalformedRemindersPreservesAuthorizedBatch(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	q := plantWakeQuestion(t, db, "a", "q-refusal", model.QuestionRefusal, "model refused")
	now := time.Unix(4000, 0).UTC()
	calls := 0
	newRunner := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(context.Context, []string) error { calls++; return nil }, r.Now)
		return r
	}
	r := newRunner()
	if err := r.notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	message, err := r.deliveryMessage(ctx, db, q)
	if err != nil {
		t.Fatal(err)
	}
	current := map[string]notify.Message{q.ID: message}
	all := map[string]model.Question{q.ID: q}
	now = now.Add(stallWakeWindow)
	ledger, err := loadQuestionWakes(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.batch(ctx, db, current, now); err != nil {
		t.Fatal(err)
	}
	if len(ledger.batches) != 1 {
		t.Fatalf("expected a persisted batch: %+v", ledger.batches)
	}
	if err := os.WriteFile(filepath.Join(home, "notify", "reminders.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for id := range ledger.batches {
		for range 2 {
			if err := newRunner().deliverQuestionWake(ctx, db, ledger, id, current, all, now); err != nil {
				t.Fatal(err)
			}
		}
		loaded, err := loadQuestionWakes(ctx, db)
		if err != nil || !loaded.settled[id] || calls != 1 {
			t.Fatalf("authorized batch should land once and settle across restart: calls=%d, settled=%v, err=%v", calls, loaded.settled, err)
		}
	}
}

func TestQuestionWakeMalformedRemindersPreservesInbox(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	dir := filepath.Join(home, "notify")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "reminders.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	q := plantWakeQuestion(t, db, "a", "q-refusal", model.QuestionRefusal, "model refused")
	r := New(home)
	r.mail = notify.New(func(context.Context, []string) error { return nil }, r.Now)
	if err := r.notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt"))
	if err != nil || len(files) != 1 {
		t.Fatalf("immediate inbox delivery %v: %v", files, err)
	}
	body, err := os.ReadFile(files[0])
	if err != nil || !strings.Contains(string(body), q.ID) {
		t.Fatalf("inbox %q: %v", body, err)
	}
	events, err := db.ListEvents(ctx, questionWakeEntity)
	if err != nil || len(events) != 0 {
		t.Fatalf("uncertain reminder history must not grant new batches: %v, %v", events, err)
	}
}

func TestQuestionWakeDefaultWithoutCodexPreservesInbox(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	obj, err := db.GetObjective(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "file:local"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	q := plantWakeQuestion(t, db, "a", "q-refusal", model.QuestionRefusal, "model refused")
	if err := New(home).notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(filepath.Join(home, "inbox"))
	if err != nil || len(files) != 1 {
		t.Fatalf("immediate inbox delivery %v: %v", files, err)
	}
	body, err := os.ReadFile(filepath.Join(home, "inbox", files[0].Name()))
	if want := "question_id: " + q.ID + "\nobjective: a\norigin: file:local\n\nmodel refused\n"; err != nil || string(body) != want {
		t.Fatalf("default inbox %q, want %q: %v", body, want, err)
	}
	events, err := db.ListEvents(ctx, questionWakeEntity)
	if err != nil || len(events) != 0 {
		raw, _ := json.Marshal(events)
		t.Fatalf("unconfigured batch outbox %s: %v", raw, err)
	}
}
