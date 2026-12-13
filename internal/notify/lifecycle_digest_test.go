package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestLifecycleDigestMergedWindowAndRollback(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	calls := collectLifecycleDigest(t)
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		lifeDigestCard(t, db, fmt.Sprintf("m%d", i), model.CardMerged, "", model.ErrorNone)
	}
	sources, err := db.LifecycleDigestSources(ctx, "o1")
	if err != nil || len(sources) != 10 {
		t.Fatalf("sources=%d, want 10: %v", len(sources), err)
	}
	start := sources[0].Payload.Digest.At
	flushAt := func(at time.Time) {
		t.Helper()
		if err := flushLifecycle(ctx, db, at); err != nil {
			t.Fatal(err)
		}
	}
	flushAt(start.Add(30*time.Minute - time.Millisecond))
	if len(*calls) != 0 {
		t.Fatalf("merged before the deadline: %v", *calls)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openLifeDB(t, home)
	flushAt(start.Add(30 * time.Minute))
	flushAt(start.Add(30 * time.Minute))
	flushAt(start.Add(60 * time.Minute))
	if len(*calls) != 1 {
		t.Fatalf("deadline/duplicate/empty window: %v", *calls)
	}
	first := digestBody(t, (*calls)[0])
	if first.Status != "merged" || first.Count != 10 {
		t.Fatalf("merged digest: %+v", first)
	}
	for i, p := range first.Events {
		if p.CardID != fmt.Sprintf("m%d", i) || p.SHA != "test-sha" {
			t.Fatalf("missing reconciliation data: %+v", p)
		}
	}
	t.Logf("merge wake-ups: before 30m=0, at 30m=%d (cards=%d), after restart/repeated tick/empty window still=%d", 1, first.Count, len(*calls))
	lifeDigestCard(t, db, "pending-rollback", model.CardMerged, "", model.ErrorNone)
	if err := db.SetLifecycleDigest(ctx, "o1", "off"); err != nil {
		t.Fatal(err)
	}
	flushAt(start.Add(60 * time.Minute))
	if len(*calls) != 2 || !strings.Contains((*calls)[1], `"card_id":"pending-rollback"`) {
		t.Fatalf("rollback lost previously queued merge: %v", *calls)
	}
	for i := range 10 {
		lifeDigestCard(t, db, fmt.Sprintf("off%d", i), model.CardMerged, "", model.ErrorNone)
	}
	if len(*calls) != 12 {
		t.Fatalf("disabled digest: new calls=%d, want 10", len(*calls)-2)
	}
	t.Logf("rollback: queued merge delivered once, then digest off delivered %d of 10 new merges immediately", len(*calls)-2)
}

func TestLifecycleDigestErrorsAndImmediateDecisions(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "", "on")
	calls := collectLifecycleDigest(t)
	now := time.Now().Truncate(time.Second)
	publishNow := lifecycleNow
	lifecycleNow = func() time.Time { return now }
	t.Cleanup(func() { lifecycleNow = publishNow })
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	fail := func(id, cause string) model.Card {
		return lifeDigestCard(t, db, id, model.CardFailed, cause, model.ErrorTestsFailed)
	}
	c1 := fail("failure1", "unit tests failed")
	c2 := fail("failure2", "unit  tests failed")
	c3 := fail("failure3", "unit tests failed")
	if len(*calls) != 1 || digestBody(t, (*calls)[0]).Count != 1 {
		t.Fatalf("first and repeat submissions: %v", *calls)
	}
	advance := func(gap time.Duration) {
		t.Helper()
		now = now.Add(gap)
		if err := flushLifecycle(ctx, db, now); err != nil {
			t.Fatal(err)
		}
	}
	advance(15*time.Minute - time.Millisecond)
	if len(*calls) != 1 {
		t.Fatalf("unexpected early error reminder: %v", *calls)
	}
	advance(time.Millisecond)
	if len(*calls) != 2 || digestBody(t, (*calls)[1]).Count != 3 {
		t.Fatalf("first error reminder: %v", *calls)
	}
	c1.Status = model.CardReady
	if err := db.UpdateCard(ctx, &c1); err != nil {
		t.Fatal(err)
	}
	advance(15 * time.Minute)
	if len(*calls) != 3 {
		t.Fatalf("second error reminder: %v", *calls)
	}
	second := digestBody(t, (*calls)[2])
	if second.Count != 2 || second.Events[0].CardID != c2.ID || second.Events[1].CardID != c3.ID {
		t.Fatalf("second reminder must only contain unresolved cards: %+v", second)
	}
	for _, c := range []*model.Card{&c2, &c3} {
		c.Status = model.CardCanceled
		if err := db.UpdateCard(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	advance(15 * time.Minute)
	if len(*calls) != 3 {
		t.Fatalf("resolved group notified again: %v", *calls)
	}
	fail("new-failure", "unit tests failed")
	fail("other-reason", "integration tests failed")
	fail("unknown1", "")
	fail("unknown2", "")
	if len(*calls) != 7 {
		t.Fatalf("new episode, different reason, and unknown errors must be immediate: %v", *calls)
	}
	card := mustLifeCard(t, db)
	q := model.Question{ID: "approval", Scope: card.ID, ScopeKind: "card", Objective: "o1", Kind: model.QuestionFreeze}
	if err := db.CreateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	card.Status, card.WaitQuestionID = model.CardNeedsInput, q.ID
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 8 || !strings.Contains((*calls)[7], `"question_id":"approval"`) {
		t.Fatalf("bound approval was delayed: %v", *calls)
	}
	if err := New(lifecycleExec, nil).Deliver(ctx, Message{QuestionID: q.ID, Objective: q.Objective, Origin: "codex:thread-1",
		Home: db.Home(), Kind: string(q.Kind), Text: "approve now"}); err != nil || len(*calls) != 9 {
		t.Fatalf("freeze decision did not reach its normal route immediately: %v calls=%d", err, len(*calls))
	}
	t.Logf("same error: immediate=1, before 15m=0, at +15m/+30m=1/1 (members=%d/%d), resolved=0; new episode/different cause/unknown causes/approval all immediate", 3, second.Count)
}

func TestLifecycleDigestRetriesOnlyAuthorizedDestination(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	rec := Receiver{ID: "old", Adapter: "codex", Target: "old-thread", Enabled: true, Scope: Scope{Objectives: []string{"o1"}}}
	if err := AddReceiver(home, rec); err != nil {
		t.Fatal(err)
	}
	prev := lifecycleExec
	var mu sync.Mutex
	attempted := map[string]int{}
	lifecycleExec = func(_ context.Context, argv []string) error {
		mu.Lock()
		defer mu.Unlock()
		attempted[argv[3]]++
		if argv[3] == "old-thread" {
			return errors.New("temporary failure")
		}
		return nil
	}
	t.Cleanup(func() { lifecycleExec = prev })
	lifeDigestCard(t, db, "partial", model.CardMerged, "", model.ErrorNone)
	sources, err := db.LifecycleDigestSources(ctx, "o1")
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
	due := sources[0].Payload.Digest.At.Add(30 * time.Minute)
	if err := flushLifecycle(ctx, db, due); err == nil || !strings.Contains(err.Error(), "temporary failure") {
		t.Fatalf("expected failed receiver with independent origin success: %v", err)
	}
	if attempted["thread-1"] != 1 || attempted["old-thread"] != 1 {
		t.Fatalf("first delivery: %v", attempted)
	}
	if err := RemoveReceiver(home, rec.ID); err != nil {
		t.Fatal(err)
	}
	rec.ID, rec.Target = "new", "new-thread"
	if err := AddReceiver(home, rec); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openLifeDB(t, home)
	due = due.Add(31 * time.Minute)
	for range 2 {
		if err := flushLifecycle(ctx, db, due); err != nil {
			t.Fatal(err)
		}
	}
	if attempted["thread-1"] != 1 || attempted["old-thread"] != 1 || attempted["new-thread"] != 1 {
		t.Fatalf("retry authorizations/success receipt: %v", attempted)
	}
	inbox, err := filepath.Glob(filepath.Join(home, "inbox", "lifecycle-digest-*.txt"))
	if err != nil || len(inbox) != 1 {
		t.Fatalf("shared inbox was repeated: %v %v", inbox, err)
	}
	t.Logf("partial/restart/recipient change: attempts=%v, inbox=%d", attempted, len(inbox))
}

func TestLifecycleDigestChannelsAndOldAnswerDoNotHideNewFailure(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "", "on")
	calls := collectLifecycleDigest(t)
	now := time.Now().Truncate(time.Second)
	prev := lifecycleNow
	lifecycleNow = func() time.Time { return now }
	t.Cleanup(func() { lifecycleNow = prev })
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	card := mustLifeCard(t, db)
	var channels []model.Channel
	for _, id := range []string{"a", "b"} {
		ch := model.Channel{ID: "channel-" + id, Health: model.HealthDegraded, Runner: model.RunnerFake, Tier: model.TierT1, LastError: "provider unavailable"}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{Card: card.ID, ID: "attempt-" + id, ErrorClass: model.ErrorUnavailable, Route: model.Route{Channel: ch.ID}}
		if err := db.NoteChannelDegraded(ctx, card, a, ch.LastError); err != nil {
			t.Fatal(err)
		}
		channels = append(channels, ch)
	}
	if len(*calls) != 2 {
		t.Fatalf("different channels must each notify immediately: %v", *calls)
	}
	channels[0].Health = model.HealthOK
	channels[1].LastError = "different provider fault"
	for _, ch := range channels {
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.NoteChannelDegraded(ctx, card, model.Attempt{ID: "new-b", ErrorClass: model.ErrorUnavailable, Route: model.Route{Channel: channels[1].ID}}, channels[1].LastError); err != nil {
		t.Fatal(err)
	}
	q := model.Question{ID: "old-answer", Objective: "o1", Scope: card.ID, ScopeKind: "card", Kind: model.QuestionCustom, Answer: "retry"}
	if err := db.CreateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "new-failed-attempt", Card: card.ID, Index: 2, Outcome: model.OutcomeTestsFailed}); err != nil {
		t.Fatal(err)
	}
	card.Status, card.WaitQuestionID, card.WaitReason = model.CardFailed, q.ID, "test suite failed"
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 4 {
		t.Fatalf("new channel incident and failure with old answer were not immediate: %v", *calls)
	}
	card.Status = model.CardPaused
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Minute)
	if err := flushLifecycle(ctx, db, now); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 6 || !strings.Contains((*calls)[4], "new-b") || !strings.Contains((*calls)[5], "new-failed-attempt") {
		t.Fatalf("only still-live channel and attempt should remind: %v", *calls)
	}
}

func TestLifecycleDigestKeepsCardOriginsSeparateAndHonorsEventsOff(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "", "on")
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	old := lifecycleExec
	calls := map[string][]string{}
	lifecycleExec = func(_ context.Context, argv []string) error {
		calls[argv[3]] = append(calls[argv[3]], argv[len(argv)-1])
		return nil
	}
	t.Cleanup(func() { lifecycleExec = old })
	for _, id := range []string{"one", "two"} {
		c := lifeDigestCard(t, db, id, model.CardReady, "", model.ErrorNone)
		if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + id, Type: "origin",
			Data: json.RawMessage(fmt.Sprintf(`{"origin":"codex:thread-%s"}`, id))}); err != nil {
			t.Fatal(err)
		}
		c.Status = model.CardMerged
		if err := db.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	sources, err := db.LifecycleDigestSources(ctx, "o1")
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
	due := sources[0].Payload.Digest.At.Add(30 * time.Minute)
	if !sources[1].Payload.Digest.At.After(sources[0].Payload.Digest.At) {
		t.Fatal("expected different arrival times for the two origins")
	}
	setEvents(t, db, "", "off")
	lifeDigestCard(t, db, "not-enqueued", model.CardMerged, "", model.ErrorNone)
	if err := flushLifecycle(ctx, db, due); err != nil || len(calls) != 0 {
		t.Fatalf("events off delivered queued events: %v calls=%v", err, calls)
	}
	setEvents(t, db, "", "on")
	if err := flushLifecycle(ctx, db, due); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected only each card's origin: %v", calls)
	}
	for _, id := range []string{"one", "two"} {
		delivered := calls["thread-"+id]
		if len(delivered) != 1 {
			t.Fatalf("thread-%s got %d calls", id, len(delivered))
		}
		body := digestBody(t, delivered[0])
		if body.Count != 1 || len(body.Events) != 1 || body.Events[0].CardID != id {
			t.Fatalf("thread-%s got unauthorized cards: %+v", id, body)
		}
	}
	t.Log("events off sent 0; re-enable reached 2 card-specific origins, 1 authorized card each")
}

func TestLifecycleDigestUnsupportedOriginKeepsValidRoutes(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "", "on")
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o2", Project: "p1", Title: "other", Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
		Origin: "codex:other-thread", Status: model.ObjectiveActive, IntegrationBranch: "cardex/o2/main", Events: "on",
	}); err != nil {
		t.Fatal(err)
	}
	for _, objective := range []string{"o1", "o2"} {
		if err := db.SetLifecycleDigest(ctx, objective, "30m"); err != nil {
			t.Fatal(err)
		}
	}
	if err := AddReceiver(db.Home(), Receiver{ID: "valid", Adapter: "codex", Target: "valid-thread",
		Enabled: true, Scope: Scope{Objectives: []string{"o1"}}}); err != nil {
		t.Fatal(err)
	}
	calls := collectLifecycleDigest(t)
	bad := lifeDigestCard(t, db, "bad-origin", model.CardReady, "", model.ErrorNone)
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + bad.ID, Type: "origin",
		Data: json.RawMessage(`{"origin":"unsupported:thread"}`)}); err != nil {
		t.Fatal(err)
	}
	other := model.Card{ID: "other", Objective: "o2", Kind: model.KindDev, Title: "other", Status: model.CardReady}
	if err := db.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Card{bad, other} {
		c.Status = model.CardMerged
		if err := db.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	sources, err := db.LifecycleDigestSources(ctx, "")
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
	if err := flushLifecycle(ctx, db, sources[1].Payload.Digest.At.Add(lifecycleMergeWindow)); err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, call := range *calls {
		body := digestBody(t, call)
		if body.Count != 1 || len(body.Events) != 1 {
			t.Fatalf("mixed objective digest: %+v", body)
		}
		got[body.Events[0].CardID]++
	}
	if len(*calls) != 2 || got[bad.ID] != 1 || got[other.ID] != 1 {
		t.Fatalf("valid routes should receive both independent digests: %v", got)
	}
}

func TestLifecycleDigestFileRoutesDoNotDuplicateInboxMembers(t *testing.T) {
	for _, route := range []string{"origin", "fallback"} {
		t.Run(route, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db := openLifeDB(t, home)
			seedLife(t, db, "", "on")
			collectLifecycleDigest(t)
			if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
				t.Fatal(err)
			}
			c := lifeDigestCard(t, db, "file-route", model.CardReady, "", model.ErrorNone)
			switch route {
			case "origin":
				if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + c.ID, Type: "origin",
					Data: json.RawMessage(`{"origin":"file:local"}`)}); err != nil {
					t.Fatal(err)
				}
			case "fallback":
				if err := writeConfigDoc(home, map[string]json.RawMessage{
					"notify": json.RawMessage(`{"fallback":"file:local"}`),
				}); err != nil {
					t.Fatal(err)
				}
			}
			c.Status = model.CardMerged
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			lifeDigestCard(t, db, "second-merge", model.CardMerged, "", model.ErrorNone)
			sources, err := db.LifecycleDigestSources(ctx, "o1")
			if err != nil || len(sources) != 2 {
				t.Fatalf("sources=%+v err=%v", sources, err)
			}
			if err := flushLifecycle(ctx, db, sources[0].Payload.Digest.At.Add(lifecycleMergeWindow)); err != nil {
				t.Fatal(err)
			}
			_, payload, _ := strings.Cut(mustReadLifecycleInbox(t, home), "\n\n")
			body := digestBody(t, payload)
			if body.Count != 2 || len(body.Events) != 2 || body.Events[0].CardID != c.ID || body.Events[1].CardID != "second-merge" {
				t.Fatalf("inbox should contain both cards exactly once: %+v", body)
			}
		})
	}
}

type lifecycleDigestBody struct {
	Status string
	Count  int
	Events []store.LifecyclePayload
}

func digestBody(t *testing.T, text string) lifecycleDigestBody {
	t.Helper()
	var body lifecycleDigestBody
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func lifeDigestCard(t *testing.T, db *store.Store, id string, status model.CardStatus, reason string, class model.ErrorClass) model.Card {
	t.Helper()
	ctx := t.Context()
	card := model.Card{ID: id, Objective: "o1", Kind: model.KindDev, Title: id, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: id + "-a", Card: id, Index: 1, ErrorClass: class, HeadCommit: "test-sha"}); err != nil {
		t.Fatal(err)
	}
	card.Status, card.WaitReason = status, reason
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func collectLifecycleDigest(t *testing.T) *[]string {
	t.Helper()
	old := lifecycleExec
	var calls []string
	lifecycleExec = func(_ context.Context, argv []string) error {
		calls = append(calls, argv[len(argv)-1])
		return nil
	}
	t.Cleanup(func() { lifecycleExec = old })
	return &calls
}
