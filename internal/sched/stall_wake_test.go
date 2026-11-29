package sched

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStallWakeGroupsSevenAcrossTwoObjectives(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	at := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	now := at
	for n := range 7 {
		obj := "a"
		if n >= 3 {
			obj = "b"
		}
		q := plantWakeQuestion(t, db, obj, fmt.Sprintf("stall-%d", n), model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
		item := model.StallNotice{Objective: q.Objective, Node: q.Scope, Question: q.ID,
			Episode: "fixture", Anchor: at.Add(-6 * time.Hour).Format(time.RFC3339Nano), AnchorKind: "first attempt", Spend: 110000}
		plantStallEvent(t, db, home, q, item, at.Add(time.Duration(n)*time.Second))
	}
	urgent := plantWakeQuestion(t, db, "a", "urgent", model.QuestionBreaker, "breaker: consecutive failures 3")
	manual := plantWakeQuestion(t, db, "b", "approve", model.QuestionFreeze, "approve the design?")
	var calls [][]string
	adapter := func(_ context.Context, argv []string) error {
		calls = append(calls, slices.Clone(argv))
		return nil
	}
	newRunner := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(adapter, r.Now)
		return r
	}
	r := newRunner()
	if err := r.notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !strings.Contains(fmt.Sprint(calls), urgent.Text) || !strings.Contains(fmt.Sprint(calls), manual.Text) {
		t.Fatalf("urgent and approval paths must remain immediate: %v", calls)
	}
	now = at.Add(stallWakeWindow - time.Second)
	// Ordinary questions may remind later; answer the fixture's two urgent
	// ones so that subsequent traffic tests only the new path.
	for _, q := range []model.Question{urgent, manual} {
		q.Answer = "approve"
		if err := db.UpdateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	// Restart before the deadline: queue state is in the DB, not the Runner.
	r = newRunner()
	if err := r.notify(ctx, db); err != nil || len(calls) != 2 {
		t.Fatalf("premature or lost urgent delivery: %v %v", calls, err)
	}
	now = at.Add(stallWakeWindow + 3*time.Second)
	if err := r.notify(ctx, db); err != nil || len(calls) != 4 {
		t.Fatalf("seven questions should emit two additional envelopes: %v %v", calls, err)
	}
	for i, count := range []string{"3 CardeX nodes", "4 CardeX nodes"} {
		args := calls[2+i]
		if !slices.Contains(args, []string{"owner-a", "owner-b"}[i]) ||
			!strings.Contains(args[len(args)-1], count) {
			t.Fatalf("cross-objective or incorrect grouping: %v", args)
		}
	}
	for n := range 7 {
		id := fmt.Sprintf("stall-%d", n)
		msg := calls[2][len(calls[2])-1]
		if n >= 3 {
			msg = calls[3][len(calls[3])-1]
		}
		if !strings.Contains(msg, "question "+id) {
			t.Fatalf("missing individual question %s in %s", id, msg)
		}
		q, err := db.GetQuestion(ctx, id)
		if err != nil || q.Answer != "" {
			t.Fatalf("batching hid or answered a question: %+v %v", q, err)
		}
	}
	now = now.Add(24 * time.Hour)
	if err := newRunner().notify(ctx, db); err != nil || len(calls) != 4 {
		t.Fatalf("delivered batches must not remind after restart: %v %v", calls, err)
	}
}

func TestStallWakeRestartsWithImmutableBatchAndRetry(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	at := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	now := at
	for n := range stallWakeCap + 1 {
		q := plantWakeQuestion(t, db, "a", fmt.Sprintf("stall-%02d", n), model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
		plantStallEvent(t, db, home, q, model.StallNotice{
			Objective: q.Objective, Node: q.Scope, Question: q.ID, Episode: "fixture",
		}, at)
	}
	var attempts []string
	adapter := func(_ context.Context, argv []string) error {
		attempts = append(attempts, argv[len(argv)-1])
		if len(attempts) == 1 {
			return errors.New("synthetic down")
		}
		return nil
	}
	newRunner := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(adapter, r.Now)
		return r
	}
	if err := newRunner().notify(ctx, db); err != nil || len(attempts) != 1 || !strings.Contains(attempts[0], "10 CardeX nodes") {
		t.Fatalf("the cap must dispatch one batch immediately: %v %v", attempts, err)
	}
	now = at.Add(time.Minute + time.Second)
	if err := newRunner().notify(ctx, db); err != nil || len(attempts) != 2 || attempts[0] != attempts[1] {
		t.Fatalf("retry changed the envelope or dropped it: %v %v", attempts, err)
	}
	now = at.Add(stallWakeWindow)
	if err := newRunner().notify(ctx, db); err != nil || len(attempts) != 3 || !strings.Contains(attempts[2], "question stall-10") {
		t.Fatalf("bounded tail was lost or duplicated: %v %v", attempts, err)
	}
}

func stallWakeTestDB(t *testing.T) (*store.Store, string) {
	t.Helper()
	home, db, _ := newHome(t)
	for _, id := range []string{"a", "b"} {
		obj := model.Objective{ID: id, Title: id, Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive, Origin: "codex:owner-" + id}
		if err := db.CreateObjective(t.Context(), &obj); err != nil {
			t.Fatal(err)
		}
	}
	return db, home
}

func plantWakeQuestion(t *testing.T, db *store.Store, objective, id string, kind model.QuestionKind, body string) model.Question {
	t.Helper()
	q := model.Question{ID: id, Objective: objective, Scope: "node-" + id, ScopeKind: "node", Kind: kind, Text: body}
	if err := db.CreateQuestion(t.Context(), &q); err != nil {
		t.Fatal(err)
	}
	return q
}

func TestStallWakeDoesNotMixDestinationSets(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	var calls [][]string
	start := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			calls = append(calls, slices.Clone(argv))
			return nil
		}, r.Now)
		return r
	}
	setStallReceiver(t, home, "receiver-before")
	old := plantRoutedStall(t, db, home, "stall-old", now)
	if err := start().notify(ctx, db); err != nil || len(calls) != 0 {
		t.Fatalf("enqueue %v %v", calls, err)
	}
	now = now.Add(time.Second)
	setStallReceiver(t, home, "receiver-after")
	newQ := plantRoutedStall(t, db, home, "stall-new", now)
	if err := start().notify(ctx, db); err != nil || len(calls) != 0 {
		t.Fatalf("enqueue after replacement %v %v", calls, err)
	}
	now = now.Add(stallWakeWindow)
	if err := start().notify(ctx, db); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("two separate owner envelopes, one verified receiver, got %v", calls)
	}
	var ownerN int
	for _, args := range calls {
		body := args[len(args)-1]
		if strings.Contains(body, old.ID) && strings.Contains(body, newQ.ID) {
			t.Fatalf("mixed scopes in one envelope: %s", body)
		}
		switch args[3] {
		case "owner-a":
			ownerN++
		case "receiver-after":
			if !strings.Contains(body, newQ.ID) {
				t.Fatalf("replacement received historical question: %s", body)
			}
		default:
			t.Fatalf("unexpected destination: %v", args)
		}
	}
	if ownerN != 2 {
		t.Fatalf("separate batches did not reach an unchanged destination: %v", calls)
	}
	outbox, err := loadStallWakeOutbox(ctx, db)
	if err != nil || len(outbox.Batches) != 2 || len(outbox.Settled) != 1 || len(outbox.Held) != 1 {
		t.Fatalf("wrong durable routing state: %+v %v", outbox, err)
	}
	events, err := db.ListEvents(ctx, model.StallNoticeEntity)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if strings.Contains(string(ev.Data), "receiver-before") || strings.Contains(string(ev.Data), "receiver-after") ||
			strings.Contains(string(ev.Data), "owner-a") || strings.Contains(string(ev.Data), home) {
			t.Fatalf("plaintext destination leaked to durable event %s: %s", ev.Type, ev.Data)
		}
	}
}

func TestStallWakeReplacedReceiverWaitsForOriginalAfterFailure(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	var calls [][]string
	start := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			calls = append(calls, slices.Clone(argv))
			if len(calls) == 2 && argv[3] == "receiver-before" {
				return errors.New("synthetic original receiver failure")
			}
			return nil
		}, r.Now)
		return r
	}
	setStallReceiver(t, home, "receiver-before")
	plantRoutedStall(t, db, home, "stall-only", now)
	now = now.Add(stallWakeWindow)
	if err := start().notify(ctx, db); err != nil || len(calls) != 2 || calls[1][3] != "receiver-before" {
		t.Fatalf("expected original receiver failure: %v %v", calls, err)
	}
	setStallReceiver(t, home, "replacement-unrelated")
	now = now.Add(2 * time.Minute)
	if err := start().notify(ctx, db); err != nil || len(calls) != 2 {
		t.Fatalf("historical wake migrated or successful owner retried: %v %v", calls, err)
	}
	outbox, err := loadStallWakeOutbox(ctx, db)
	if err != nil || len(outbox.Held) != 1 || len(outbox.Settled) != 0 {
		t.Fatalf("outbox must keep original pending: %+v %v", outbox, err)
	}
	setStallReceiver(t, home, "receiver-before")
	now = now.Add(time.Minute)
	if err := start().notify(ctx, db); err != nil || len(calls) != 3 || !slices.Equal(calls[1], calls[2]) {
		t.Fatalf("original destination did not get the original retry: %v %v", calls, err)
	}
	outbox, err = loadStallWakeOutbox(ctx, db)
	if err != nil || len(outbox.Settled) != 1 {
		t.Fatalf("restored receiver must settle the batch: %+v %v", outbox, err)
	}
}

func TestUrgentNoticeRunsBeforeBrokenStallHistory(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	urgent := plantWakeQuestion(t, db, "a", "urgent-on-bad-history", model.QuestionFreeze, "approve now?")
	raw, err := sql.Open("sqlite", filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(ctx, "INSERT INTO events(id,ts,entity,event_type,data) VALUES (?,?,?,?,?)",
		"e-bad-stall-history", "not-an-event-time", model.StallNoticeEntity, model.EventStallNotice, `{"question":"unrelated-stall"}`); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	var sent []notify.Message
	r.Notify = func(_ context.Context, msg notify.Message) error {
		sent = append(sent, msg)
		return nil
	}
	if err := r.notify(ctx, db); err == nil || len(sent) != 1 || sent[0].QuestionID != urgent.ID {
		t.Fatalf("expected immediate approval and a separate stall read error: %+v %v", sent, err)
	}
}

func plantRoutedStall(t *testing.T, db *store.Store, home, id string, now time.Time) model.Question {
	t.Helper()
	q := plantWakeQuestion(t, db, "a", id, model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	item := model.StallNotice{Objective: q.Objective, Node: q.Scope, Question: q.ID, Episode: "fixture"}
	plantStallEvent(t, db, home, q, item, now)
	return q
}

func plantStallEvent(t *testing.T, db *store.Store, home string, q model.Question, item model.StallNotice, now time.Time) {
	t.Helper()
	msg, err := New(home).deliveryMessage(t.Context(), db, q)
	if err != nil {
		t.Fatal(err)
	}
	item.Destinations = notify.DestinationFingerprints(msg)
	if err := noteStallWake(t.Context(), db, model.EventStallNotice, item, now); err != nil {
		t.Fatal(err)
	}
}

func setStallReceiver(t *testing.T, home, target string) {
	t.Helper()
	cfg := receiverConfig(t, "", notify.Receiver{ID: "stable-id", Adapter: "codex", Target: target, Enabled: true,
		Scope: notify.Scope{All: true}})
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStallWakeCorruptHistoryCannotFallBackToCurrentRoute(t *testing.T) {
	for _, tc := range []struct {
		name, typ, data string
		attributable    bool
	}{
		{"bad-json", model.EventStallNotice, "{", false},
		{"null", model.EventStallNotice, "null", false},
		{"missing-id", model.EventStallNotice, `{"objective":"a","node":"node-unknown","episode":"fixture"}`, false},
		{"missing-pins", model.EventStallNotice, `{"objective":"a","node":"node-unknown","question":"unknown","episode":"fixture"}`, true},
		{"bad-pin", model.EventStallNotice, `{"objective":"a","node":"node-unknown","question":"unknown","episode":"fixture","destinations":["not-a-digest"]}`, true},
		{"malformed-batch", stallWakeBatched, `{"objective":"a","items":[]}`, false},
		{"malformed-receipt", stallWakeDelivered, `"not-a-batch-id"`, false},
		{"orphaned-receipt", stallWakeDelivered, `"stall-wake-` + strings.Repeat("a", 64) + `"`, false},
		{"orphaned-batch-hold", model.EventStallWakeRouteHeld, `"stall-wake-` + strings.Repeat("a", 64) + `"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, home := stallWakeTestDB(t)
			now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
			urgent := plantWakeQuestion(t, db, "a", "urgent", model.QuestionBreaker, "breaker: consecutive failures 3")
			urgent.Deliveries = []model.Delivery{{At: now, Adapter: "file", UrgentBreaker: true}}
			if err := db.UpdateQuestion(ctx, &urgent); err != nil {
				t.Fatal(err)
			}
			bound := plantWakeQuestion(t, db, "a", "bound-approval", model.QuestionCustom, "approve the card?")
			bound.ScopeKind, bound.Scope = "card", "active-card"
			if err := db.UpdateQuestion(ctx, &bound); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: bound.Scope, Objective: bound.Objective, Title: "active card", Kind: model.KindDev,
				Tier: model.TierT2, Status: model.CardNeedsInput, WaitQuestionID: bound.ID}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			ordinary := plantWakeQuestion(t, db, "a", "ordinary", model.QuestionFreeze, "node approval?")
			unknown := plantWakeQuestion(t, db, "a", "unknown", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
			proven := plantWakeQuestion(t, db, "a", "proven-legacy", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
			if err := noteStallWake(ctx, db, model.EventStallNotice, model.StallNotice{
				Objective: proven.Objective, Node: proven.Scope, Question: proven.ID, Episode: "fixture", Legacy: true,
			}, now); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{
				Entity: model.StallNoticeEntity, Type: tc.typ, Data: []byte(tc.data), TS: now,
			}); err != nil {
				t.Fatal(err)
			}
			r := New(home)
			var sent []string
			r.Notify = func(_ context.Context, msg notify.Message) error {
				sent = append(sent, msg.QuestionID)
				return nil
			}
			err := r.notify(ctx, db)
			want := []string{urgent.ID, bound.ID}
			if tc.attributable {
				want = append(want, ordinary.ID, proven.ID)
			}
			slices.Sort(sent)
			slices.Sort(want)
			if err == nil || !slices.Equal(sent, want) {
				t.Fatalf("wrong notification scope for %s: sent %v, want %v, err %v", unknown.ID, sent, want, err)
			}
		})
	}
}

func TestStallWakeMissingMetadataDoesNotRerouteMarkedQuestion(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	legacy := plantWakeQuestion(t, db, "a", "genuine-upgrade-legacy", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	newQ := plantWakeQuestion(t, db, "a", "lost-metadata", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	newQ.Deliveries = []model.Delivery{{At: now, Adapter: "file", StallEpisode: "fixture"}}
	if err := db.UpdateQuestion(ctx, &newQ); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	var sent []string
	r.Notify = func(_ context.Context, msg notify.Message) error {
		sent = append(sent, msg.QuestionID)
		return nil
	}
	if err := r.notify(ctx, db); err != nil || !slices.Equal(sent, []string{legacy.ID}) {
		t.Fatalf("marked question fell back or genuine legacy was lost: %v %v", sent, err)
	}
	outbox, err := loadStallWakeOutbox(ctx, db)
	if err != nil || !outbox.Held["question:"+newQ.ID] {
		t.Fatalf("missing evidence was not durably held: %+v %v", outbox, err)
	}
}

func TestStallWakeMarkerOutranksModifiedQuestionFields(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*model.Question)
	}{
		{"text", func(q *model.Question) { q.Text = "updated operator wording" }},
		{"kind", func(q *model.Question) { q.Kind = model.QuestionFreeze }},
		{"scope-kind", func(q *model.Question) { q.ScopeKind = "card" }},
		{"scope", func(q *model.Question) { q.Scope = "another-scope" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, home := stallWakeTestDB(t)
			now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
			q := plantRoutedStall(t, db, home, "marked", now)
			q.Deliveries = []model.Delivery{{At: now, Adapter: "file", StallEpisode: "fixture"}}
			tc.change(&q)
			if err := db.UpdateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			urgent := plantWakeQuestion(t, db, "a", "ordinary-urgent", model.QuestionFreeze, "approve now?")
			r := New(home)
			r.Now = func() time.Time { return now.Add(stallWakeWindow) }
			var sent []string
			r.Notify = func(_ context.Context, msg notify.Message) error {
				sent = append(sent, msg.QuestionID)
				return nil
			}
			if err := r.notify(ctx, db); err != nil || !slices.Equal(sent, []string{urgent.ID}) {
				t.Fatalf("only genuine urgent should be delivered: %v %v", sent, err)
			}
			outbox, err := loadStallWakeOutbox(ctx, db)
			if err != nil || !outbox.Held["question:"+q.ID] {
				t.Fatalf("modified marked question must stay held: %+v %v", outbox, err)
			}
		})
	}
}

func TestStallWakeConflictingLegacyClaimsStayQuarantined(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	q := plantWakeQuestion(t, db, "a", "conflicted-legacy", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	authentic := plantWakeQuestion(t, db, "a", "proven-legacy", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	legacy := model.StallNotice{Objective: q.Objective, Node: q.Scope, Question: q.ID, Episode: "fixture", Legacy: true}
	other := legacy
	other.Episode = "not-the-same-existing-episode"
	auth := model.StallNotice{Objective: authentic.Objective, Node: authentic.Scope, Question: authentic.ID, Episode: "fixture", Legacy: true}
	for n, record := range []model.StallNotice{legacy, other, legacy, auth} {
		if err := noteStallWake(ctx, db, model.EventStallNotice, record, now.Add(time.Duration(n)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	r := New(home)
	var sent []string
	r.Notify = func(_ context.Context, msg notify.Message) error {
		sent = append(sent, msg.QuestionID)
		return nil
	}
	if err := r.notify(ctx, db); err == nil || !slices.Equal(sent, []string{authentic.ID}) {
		t.Fatalf("conflicting claims must not reestablish legacy routing: %v %v", sent, err)
	}
}

func TestStallWakeQuestionHoldPrecedesLegacyFallback(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	held := plantWakeQuestion(t, db, "a", "durably-held", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	legacy := plantWakeQuestion(t, db, "a", "ordinary-legacy", model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
	if err := noteStallWake(ctx, db, model.EventStallWakeRouteHeld, model.StallQuestionHoldKey(held.ID), now); err != nil {
		t.Fatal(err)
	}
	if err := noteStallWake(ctx, db, model.EventStallNotice, model.StallNotice{
		Objective: held.Objective, Node: held.Scope, Question: held.ID, Episode: "fixture", Legacy: true,
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	var sent []string
	r.Notify = func(_ context.Context, msg notify.Message) error {
		sent = append(sent, msg.QuestionID)
		return nil
	}
	if err := r.notify(ctx, db); err != nil || !slices.Equal(sent, []string{legacy.ID}) {
		t.Fatalf("durable held question must not take the legacy route: %v %v", sent, err)
	}
}

func TestStallWakeEditedPendingMemberCanRestoreOriginalBatch(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	q := plantRoutedStall(t, db, home, "temporarily-edited", now)
	canonical := q.Text
	q.Deliveries = []model.Delivery{{At: now, Adapter: "file", StallEpisode: "fixture"}}
	if err := db.UpdateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	start := func() *Runner {
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			calls = append(calls, slices.Clone(argv))
			if len(calls) == 1 {
				return errors.New("synthetic first delivery unavailable")
			}
			return nil
		}, r.Now)
		return r
	}
	now = now.Add(stallWakeWindow)
	if err := start().notify(ctx, db); err != nil || len(calls) != 1 {
		t.Fatalf("fixture must leave a pending batch: %v %v", calls, err)
	}
	q.Text = "edited operator wording"
	if err := db.UpdateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if err := start().notify(ctx, db); err != nil || len(calls) != 1 {
		t.Fatalf("temporarily edited row must hold delivery: %v %v", calls, err)
	}
	out, err := loadStallWakeOutbox(ctx, db)
	if err != nil || len(out.Batches) != 1 || len(out.Settled) != 0 || !out.Held[out.Batches[0].ID] {
		t.Fatalf("edited unanswered question cannot retire a batch: %+v %v", out, err)
	}
	q.Text = canonical
	if err := db.UpdateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	setStallReceiver(t, home, "new-destination")
	now = now.Add(time.Minute)
	if err := start().notify(ctx, db); err != nil || len(calls) != 2 || !slices.Equal(calls[0], calls[1]) {
		t.Fatalf("restored row should retry the exact original destination/body: %v %v", calls, err)
	}
	out, err = loadStallWakeOutbox(ctx, db)
	if err != nil || len(out.Settled) != 1 {
		t.Fatalf("original delivery receipt missing: %+v %v", out, err)
	}
}

func TestStallWakeDurableAuthorityOutranksHistoricalEdits(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprint("broken-history=", broken), func(t *testing.T) {
			ctx := t.Context()
			db, home := stallWakeTestDB(t)
			now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
			for i, authority := range []string{"adoption", "hold", "pinned"} {
				q := plantWakeQuestion(t, db, "a", "protected-"+authority, model.QuestionBreaker, "breaker: "+model.StallBreakerReason)
				switch authority {
				case "adoption":
					if err := noteStallWake(ctx, db, model.EventStallNotice, model.StallNotice{
						Objective: q.Objective, Node: q.Scope, Question: q.ID, Episode: "fixture", Legacy: true,
					}, now); err != nil {
						t.Fatal(err)
					}
				case "hold":
					if err := noteStallWake(ctx, db, model.EventStallWakeRouteHeld, model.StallQuestionHoldKey(q.ID), now); err != nil {
						t.Fatal(err)
					}
				case "pinned":
					plantStallEvent(t, db, home, q, model.StallNotice{Objective: q.Objective, Node: q.Scope,
						Question: q.ID, Episode: "fixture"}, now)
				}
				q.Text = "edited historical description"
				if i == 1 {
					q.Kind = model.QuestionFreeze
				}
				if err := db.UpdateQuestion(ctx, &q); err != nil {
					t.Fatal(err)
				}
			}
			typed := plantWakeQuestion(t, db, "a", "typed-urgent", model.QuestionBreaker, "breaker: consecutive failures 3")
			typed.Deliveries = []model.Delivery{{At: now, Adapter: "file", UrgentBreaker: true}}
			if err := db.UpdateQuestion(ctx, &typed); err != nil {
				t.Fatal(err)
			}
			approval := plantWakeQuestion(t, db, "a", "ordinary-approval", model.QuestionFreeze, "approve?")
			historical := plantWakeQuestion(t, db, "a", "verified-legacy-breaker", model.QuestionBreaker, "breaker: repeated error")
			if broken {
				if err := db.AppendEvent(ctx, &model.Event{Entity: model.StallNoticeEntity,
					Type: model.EventStallNotice, Data: []byte(`{"question":"unrelated-stall"}`), TS: now}); err != nil {
					t.Fatal(err)
				}
			}
			r := New(home)
			r.Now = func() time.Time { return now }
			var sent []string
			r.Notify = func(_ context.Context, msg notify.Message) error {
				sent = append(sent, msg.QuestionID)
				return nil
			}
			err := r.notify(ctx, db)
			if (err != nil) != broken || !slices.Contains(sent, approval.ID) || !slices.Contains(sent, typed.ID) ||
				slices.Contains(sent, historical.ID) == broken {
				t.Fatalf("incorrect compatibility behavior: %v %v", sent, err)
			}
			for _, id := range sent {
				if strings.HasPrefix(id, "protected-") {
					t.Fatalf("historical review state used ordinary delivery: %v", sent)
				}
			}
		})
	}
}

func TestStallWakeRecordsMissingHopAndAvailableTransportFailure(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	setStallReceiver(t, home, "original")
	plantRoutedStall(t, db, home, "partial-route", now)
	setStallReceiver(t, home, "replacement")
	now = now.Add(stallWakeWindow)
	r := New(home)
	r.Now = func() time.Time { return now }
	var calls []string
	const transport = "synthetic eligible transport unavailable"
	r.mail = notify.New(func(_ context.Context, argv []string) error {
		calls = append(calls, argv[3])
		return errors.New(transport)
	}, r.Now)
	if err := r.notify(ctx, db); err != nil || !slices.Equal(calls, []string{"owner-a"}) {
		t.Fatalf("wrong physical transport: %v %v", calls, err)
	}
	out, err := loadStallWakeOutbox(ctx, db)
	if err != nil || len(out.Batches) != 1 || len(out.Settled) != 0 || !out.Held[out.Batches[0].ID] {
		t.Fatalf("missing destination not held: %+v %v", out, err)
	}
	events, err := db.ListEvents(ctx, "question:"+out.Batches[0].ID)
	if err != nil || len(events) != 1 || events[0].Type != "delivery_error" ||
		!strings.Contains(string(events[0].Data), transport) {
		t.Fatalf("available-transport error must also be visible: %+v %v", events, err)
	}
}

func TestUnreadableStallHistoryPreservesOnlyIndependentNotifications(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	typed := plantWakeQuestion(t, db, "a", "typed-urgent", model.QuestionBreaker, "breaker: consecutive failures 3")
	typed.Deliveries = []model.Delivery{{At: now, Adapter: "file", UrgentBreaker: true}}
	if err := db.UpdateQuestion(ctx, &typed); err != nil {
		t.Fatal(err)
	}
	bound := plantWakeQuestion(t, db, "a", "card-approval", model.QuestionCustom, "approve the card?")
	bound.ScopeKind, bound.Scope = "card", "active-card"
	if err := db.UpdateQuestion(ctx, &bound); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: bound.Scope, Objective: bound.Objective, Title: "active card", Kind: model.KindDev,
		Tier: model.TierT2, Status: model.CardNeedsInput, WaitQuestionID: bound.ID}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	unlinked := plantWakeQuestion(t, db, "a", "unlinked", model.QuestionCustom, "other card question?")
	unlinked.ScopeKind, unlinked.Scope = bound.ScopeKind, bound.Scope
	if err := db.UpdateQuestion(ctx, &unlinked); err != nil {
		t.Fatal(err)
	}
	node := plantWakeQuestion(t, db, "a", "untyped", model.QuestionFreeze, "node approval?")
	node.Deliveries = []model.Delivery{{At: now, Adapter: "notify"}}
	if err := db.UpdateQuestion(ctx, &node); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	var sent []string
	r.Notify = func(_ context.Context, msg notify.Message) error {
		sent = append(sent, msg.QuestionID)
		return nil
	}
	historyErr := errors.New("synthetic stall index unavailable")
	if err := r.notifyWithStallHistory(ctx, db, []model.Question{typed, bound, unlinked, node}, stallWakeOutbox{}, historyErr); !errors.Is(err, historyErr) || !slices.Equal(sent, []string{typed.ID, bound.ID}) {
		t.Fatalf("unreadable history did not preserve exactly the independently verified questions: %v %v", sent, err)
	}
	sent = nil
	if err := r.notify(ctx, db); err != nil || len(sent) != 4 || !slices.Contains(sent, unlinked.ID) || !slices.Contains(sent, node.ID) {
		t.Fatalf("legacy ordinary notifications should resume after a successful history read: %v %v", sent, err)
	}
}

func TestStallWakeRetriesOriginalFallbackDespiteSameAddressAlias(t *testing.T) {
	ctx := t.Context()
	db, home := stallWakeTestDB(t)
	now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
	const fallback = "codex:pinned-owner"
	const originalTarget = "pinned-owner"
	alias := notify.Receiver{ID: "same-address-alias", Adapter: "codex", Target: originalTarget, Enabled: true, Scope: notify.Scope{All: true}}
	updateConfig := func(fallback string, recs ...notify.Receiver) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(receiverConfig(t, fallback, recs...)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var calls [][]string
	tick := func() {
		t.Helper()
		r := New(home)
		r.Now = func() time.Time { return now }
		r.mail = notify.New(func(_ context.Context, argv []string) error {
			calls = append(calls, slices.Clone(argv))
			if len(calls) == 2 {
				return errors.New("synthetic first delivery failure")
			}
			return nil
		}, r.Now)
		if err := r.notify(ctx, db); err != nil {
			t.Fatal(err)
		}
	}
	updateConfig(fallback)
	plantRoutedStall(t, db, home, "stall-with-fallback", now)
	now = now.Add(stallWakeWindow)
	tick()
	if len(calls) != 2 || calls[0][3] != "owner-a" || calls[1][3] != originalTarget {
		t.Fatalf("expected initial origin then fallback delivery: %v", calls)
	}
	updateConfig("", alias)
	now = now.Add(2 * time.Minute)
	tick()
	if len(calls) != 2 {
		t.Fatalf("a replacement receiver must not inherit a fallback pin: %v", calls)
	}
	updateConfig(fallback, alias)
	now = now.Add(2 * time.Minute)
	tick()
	now = now.Add(time.Hour)
	tick()
	if len(calls) != 3 || !slices.Equal(calls[1], calls[2]) {
		t.Fatalf("restore of the exact fallback must retry once, without origin or alias duplicate: %v", calls)
	}
	outbox, err := loadStallWakeOutbox(ctx, db)
	if err != nil || len(outbox.Settled) != 1 {
		t.Fatalf("resolved original fallback should settle the batch: %+v %v", outbox, err)
	}
}
