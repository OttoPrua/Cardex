package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func flushLifecycle(ctx context.Context, db *store.Store, now time.Time) error {
	return flushLifecycleClock(ctx, db, func() time.Time { return now })
}

func TestLifecycleIdempotentAndDefaultOff(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "")
	calls := installExec(t)
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatalf("default off delivered %d", *calls)
	}
	setEvents(t, db, "on", "")
	if due, err := db.DueLifecycle(ctx, time.Now()); err != nil || len(due) != 0 {
		t.Fatalf("default off queued events: %v, %v", due, err)
	}

	card.Status = model.CardReady
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("project on delivered %d, want 1", *calls)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != 1 {
		t.Fatalf("merged outbox %+v %v", states, err)
	}
	if err := FlushLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("flush repeated a successful event: %d", *calls)
	}
	card.Status = model.CardReady
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("same merged event delivered again: %d", *calls)
	}

	setEvents(t, db, "on", "off")
	card.Status = model.CardFailed
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("objective off overrode project on: %d", *calls)
	}

	card.Status = model.CardReady
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	setEvents(t, db, "", "on")
	card.Status = model.CardFailed
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("objective on delivered %d, want 2", *calls)
	}
}

func TestProgressNoticeDeliversWithoutBackfill(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "on", "off")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "file:box"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "a1", Card: "c1",
		BaseCommit: strings.Repeat("a", 40),
		HeadCommit: strings.Repeat("c", 40),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	card := mustLifeCard(t, db)
	blocked := store.ProgressNotice{
		Kind: "blocked", Category: "schema", Blocker: "cannot continue",
		RequestedAction: "choose a schema", Candidate: attempt.HeadCommit, Dedupe: "blocked-1",
	}
	if err := db.NoteProgressNotice(ctx, card, attempt, blocked); err != nil {
		t.Fatal(err)
	}
	if states, err := db.ListLifecycle(ctx); err != nil || len(states) != 0 {
		t.Fatalf("objective off queued %+v %v", states, err)
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil || len(events) != 0 {
		t.Fatalf("notice wrote an attempt event %+v %v", events, err)
	}
	setEvents(t, db, "on", "on")
	if states, err := db.ListLifecycle(ctx); err != nil || len(states) != 0 {
		t.Fatalf("opening events backfilled %+v %v", states, err)
	}
	progress := blocked
	progress.Kind = "progress"
	progress.Dedupe = "progress-1"
	if err := db.NoteProgressNotice(ctx, card, attempt, progress); err != nil {
		t.Fatal(err)
	}
	if err := db.NoteProgressNotice(ctx, card, attempt, blocked); err != nil {
		t.Fatal(err)
	}
	if err := db.NoteProgressNotice(ctx, card, attempt, blocked); err != nil {
		t.Fatal(err)
	}
	decision := blocked
	decision.Kind = "decision_required"
	decision.Dedupe = "decision-1"
	decision.Blocker = "needs a call"
	if err := db.NoteProgressNotice(ctx, card, attempt, decision); err != nil {
		t.Fatal(err)
	}
	states := waitNotices(t, db, 2)
	inbox := readInboxes(t, home)
	for _, state := range states {
		payload := mustLifecyclePayload(t, state.Payload)
		header := lifecycleHermesHeader(state.Payload)
		if payload.CardID != card.ID || payload.AttemptID != attempt.ID || payload.Candidate != attempt.HeadCommit || payload.SHA != attempt.HeadCommit || payload.Model != "" {
			t.Fatalf("payload %+v", payload)
		}
		if payload.QuestionID != "" || payload.NextCommand != "cardex --json card show --brief -- c1" {
			t.Fatalf("next step %+v", payload)
		}
		if !strings.Contains(inbox, state.Payload) {
			t.Fatalf("inbox missing %s\n%s", state.Payload, inbox)
		}
		if !strings.Contains(header, "card_id=c1") || !strings.Contains(header, "attempt_id=a1") || !strings.Contains(header, "candidate="+url.QueryEscape(attempt.HeadCommit)) {
			t.Fatalf("header %s", header)
		}
	}
	blockedPayload := mustLifecyclePayload(t, states[0].Payload)
	decisionPayload := mustLifecyclePayload(t, states[1].Payload)
	if blockedPayload.Status != "blocked" || blockedPayload.Category != "schema" || blockedPayload.Blocker != "cannot continue" || blockedPayload.RequestedAction != "choose a schema" || blockedPayload.Reason != "cannot continue" {
		t.Fatalf("blocked payload %+v", blockedPayload)
	}
	if decisionPayload.Status != "decision_required" || decisionPayload.Blocker != "needs a call" || decisionPayload.RequestedAction != "choose a schema" || decisionPayload.Reason != "choose a schema" {
		t.Fatalf("decision payload %+v", decisionPayload)
	}
	if strings.Contains(inbox, strings.Repeat("b", 40)) || strings.Contains(inbox, "forged") {
		t.Fatalf("forged claim delivered %s", inbox)
	}
	if err := db.NoteProgressNotice(ctx, card, attempt, blocked); err != nil {
		t.Fatal(err)
	}
	if again, err := db.ListLifecycle(ctx); err != nil || len(again) != 2 {
		t.Fatalf("duplicate delivered again %+v %v", again, err)
	}
	if matches, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt")); err != nil || len(matches) != 2 {
		t.Fatalf("inbox files %v %v", matches, err)
	}
	fresh := mustLifeCard(t, db)
	if fresh.Status != model.CardReady {
		t.Fatalf("card status %s", fresh.Status)
	}
	cards, err := db.ListCards(ctx, card.Objective)
	if err != nil || len(cards) != 1 || cards[0].Kind != model.KindDev {
		t.Fatalf("cards %+v %v", cards, err)
	}
}

func TestLifecycleRetriesThenStops(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	calls := installExec(t)
	prev := lifecycleExec
	lifecycleExec = func(context.Context, []string) error {
		(*calls)++
		return errors.New("down")
	}
	t.Cleanup(func() { lifecycleExec = prev })
	card := mustLifeCard(t, db)
	card.Status = model.CardNeedsInput
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := flushLifecycle(ctx, db, time.Now().Add(time.Duration(i+1)*2*lifecycleRetry)); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != store.LifecycleMaxAttempts {
		t.Fatalf("attempts %d, want %d", *calls, store.LifecycleMaxAttempts)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleFailed || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("exhausted outbox %+v %v", states, err)
	}
	due, err := db.DueLifecycle(ctx, time.Now().Add(time.Hour))
	if err != nil || len(due) != 0 {
		t.Fatalf("exhausted row still due: %v %v", due, err)
	}
	stuck, err := db.StuckLifecycle(ctx)
	if err != nil || len(stuck) != 0 {
		t.Fatalf("exhausted row still silent: %+v %v", stuck, err)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || !hasEvent(events, "lifecycle_failed") {
		t.Fatalf("events %+v %v", events, err)
	}
}

func TestLifecycleReworkAndChannelOnce(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "file:box"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "a1", Card: "c1", Route: model.Route{Channel: "ch", Model: "real-model"},
		HeadCommit: "sha-1", ErrorExcerpt: "boom",
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	card := mustLifeCard(t, db)
	card.Status = model.CardNeedsInput
	const reworkReason = "rework_count would exceed 2 (tests failed)"
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.UpdateCard(ctx, &card); err != nil {
			return err
		}
		return db.CreateQuestion(ctx, &model.Question{
			ID: "q-rework", Objective: "o1", Scope: "c1", ScopeKind: "card",
			Kind: model.QuestionCustom, Text: reworkReason,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateQuestion(ctx, &model.Question{
		ID: "q-other", Objective: obj.ID, Scope: card.ID, ScopeKind: "card",
		Kind: model.QuestionCustom, Text: "A newer question for the same card",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.NoteReworkLimit(ctx, card, reworkReason, "q-rework"); err != nil {
			t.Fatal(err)
		}
		if err := db.NoteChannelDegraded(ctx, card, attempt, "unavailable: model real-model"); err != nil {
			t.Fatal(err)
		}
	}
	matches, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || !strings.Contains(mustReadLifecycleInbox(t, home), `"status":"channel_degraded"`) {
		t.Fatalf("only the unrelated channel event should reach the inbox: %v", matches)
	}
	rows, err := db.ListLifecycle(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("outbox: %+v %v", rows, err)
	}
	for i, status := range []string{"needs_input", "rework_limit", "channel_degraded"} {
		payload := mustLifecyclePayload(t, rows[i].Payload)
		if payload.Status != status || payload.Model != "real-model" || payload.SHA != "sha-1" {
			t.Fatalf("pulse fields %+v", payload)
		}
		if i < 2 && (rows[i].Done != store.LifecycleRetired || payload.QuestionID != "q-rework") {
			t.Fatalf("expected covered rework question: %+v", rows[i])
		}
	}
}

func TestLifecyclePersistsAndClaimsAcrossStores(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	card := mustLifeCard(t, db)
	card.Status = model.CardFailed
	rollback := errors.New("rollback")
	published := installExec(t)
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.UpdateCard(ctx, &card); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("rollback result: %v", err)
	}
	if err := FlushLifecycle(ctx, db); err != nil || *published != 0 {
		t.Fatalf("rolled-back event was delivered: calls %d, error %v", *published, err)
	}

	// A writer can exit before delivery begins. A later tick still has the event.
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	err := db.UpdateCard(ctx, &card)
	store.PublishCardNote = hook
	if err != nil {
		t.Fatal(err)
	}

	second := openLifeDB(t, home)
	entered := make(chan []string, 1)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	exec := lifecycleExec
	t.Cleanup(func() { lifecycleExec = exec })
	lifecycleExec = func(ctx context.Context, argv []string) error {
		if calls.Add(1) == 1 {
			entered <- argv
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- FlushLifecycle(ctx, db) }()
	var argv []string
	select {
	case argv = <-entered:
	case <-ctx.Done():
		t.Fatal("no persisted event delivered")
	}
	if err := FlushLifecycle(ctx, second); err != nil {
		t.Fatal(err)
	}
	var payload store.Pulse
	if err := json.Unmarshal([]byte(argv[len(argv)-1]), &payload); err != nil || payload.ID != "c1" || payload.Status != "failed" {
		t.Fatalf("adapter payload: %+v, %v", payload, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent delivery count = %d", calls.Load())
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := FlushLifecycle(ctx, second); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("recorded event delivered again: %d", calls.Load())
	}
}

func TestLifecycleUsesCardOriginAndFakeHermesAck(t *testing.T) {
	testLifecycleHermesPayload(t, false)
}

func TestLifecyclePayloadWithPendingQuestion(t *testing.T) {
	testLifecycleHermesPayload(t, true)
}

func testLifecycleHermesPayload(t *testing.T, pending bool) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	if err := AddReceiver(home, Receiver{
		ID: "example-manager", Adapter: "hermes", Target: "profile-a/example-manager", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:c1", Type: "origin",
		Data: []byte(`{"origin":"hermes:profile-a/example-manager"}`),
	}); err != nil {
		t.Fatal(err)
	}
	startFakeHermes(t, home, "example-manager")
	calls := installExec(t)
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	attemptID, questionID := "", ""
	command := "cardex --json card show --brief -- c1"
	if pending {
		attemptID, questionID = "a1", "q1"
		if err := db.CreateAttempt(ctx, &model.Attempt{ID: attemptID, Card: card.ID}); err != nil {
			t.Fatal(err)
		}
		q := model.Question{ID: questionID, Objective: card.Objective, Scope: card.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "check this"}
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
		card.Status = model.CardNeedsInput
		card.WaitQuestionID = q.ID
		command = "cardex --json question show -- q1"
	}
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatalf("objective codex origin was delivered: %d", *calls)
	}
	states, err := db.ListLifecycle(ctx)
	want := store.LifecycleDelivered
	if pending {
		want = store.LifecycleRetired
	}
	if err != nil || len(states) != 1 || states[0].Done != want || states[0].Origin != "codex:thread-1" {
		t.Fatalf("outbox %+v %v", states, err)
	}
	inbox := states[0].Payload
	if !pending {
		inbox = mustReadLifecycleInbox(t, home)
	}
	if !strings.Contains(inbox, `"status":"`+string(card.Status)+`"`) || !strings.Contains(inbox, `"id":"c1"`) ||
		!strings.Contains(inbox, `"card_id":"c1"`) || !strings.Contains(inbox, `"attempt_id":"`+attemptID+`"`) ||
		!strings.Contains(inbox, `"question_id":"`+questionID+`"`) || !strings.Contains(inbox, `"next_command":"`+command+`"`) || strings.Contains(inbox, `"cursor"`) {
		t.Fatalf("inbox %s", inbox)
	}
	if pending {
		if files, err := os.ReadDir(hermesInboxDir(home, "example-manager")); len(files) != 0 || (err != nil && !os.IsNotExist(err)) {
			t.Fatalf("unexpected lifecycle wakes for a covered question: %v %v", files, err)
		}
		return
	}
	entries, err := os.ReadDir(hermesInboxDir(home, "example-manager"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("hermes inbox %v %v", entries, err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".ack.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(hermesInboxDir(home, "example-manager"), entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var wake hermesInboundFile
		if err := json.Unmarshal(data, &wake); err != nil {
			t.Fatal(err)
		}
		want := "card_id=c1 attempt_id=" + attemptID + " question_id=" + questionID + " next_command=" + url.QueryEscape(command)
		if !strings.Contains(wake.Message, want) || wake.InboundDigest != inboundDigest(wake.Message) {
			t.Fatalf("Hermes lifecycle wake: %+v", wake)
		}
		return
	}
	t.Fatal("Hermes lifecycle wake is missing")
}

func TestLifecycleHermesWriteSurvivesInboxFailure(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "hermes:profile-a/example-manager"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if err := AddReceiver(home, Receiver{
		ID: "example-manager", Adapter: "hermes", Target: "profile-a/example-manager", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	startFakeHermes(t, home, "example-manager")
	prev := inboxWrite
	inboxWrite = func(string, []byte, os.FileMode) error { return errors.New("inbox down") }
	t.Cleanup(func() { inboxWrite = prev })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(hermesInboxDir(home, "example-manager"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("hermes inbox missing after inbox failure: %v %v", entries, err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != 1 {
		t.Fatalf("inbox failure should retry: %+v %v", states, err)
	}
}

func TestLifecycleUnknownAdapterNoRetryAndPerHopIdempotency(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "antigravity:session-1"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if err := AddReceiver(home, Receiver{
		ID: "valid", Adapter: "codex", Target: "thread-valid", Enabled: true, Scope: Scope{All: true},
	}); err != nil {
		t.Fatal(err)
	}
	calls := installExec(t)
	inboxCalls := 0
	previousWrite := inboxWrite
	inboxWrite = func(name string, data []byte, perm os.FileMode) error {
		inboxCalls++
		return previousWrite(name, data, perm)
	}
	t.Cleanup(func() { inboxWrite = previousWrite })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != 1 {
		t.Fatalf("unknown origin outbox %+v %v", states, err)
	}
	if *calls != 1 || inboxCalls != 1 {
		t.Fatalf("receiver calls=%d inbox calls=%d, want one each", *calls, inboxCalls)
	}
	receipts := lifecycleHopReceipts(t, db, states[0].ID)
	if len(receipts) != 2 || receipts["receiver:valid"] != 1 || receipts["inbox"] != 1 {
		t.Fatalf("hop receipts %+v", receipts)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || !eventDataHas(events, "lifecycle_skip", "unknown_adapter:antigravity") {
		t.Fatalf("warning events %+v %v", events, err)
	}
	if err := FlushLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || inboxCalls != 1 {
		t.Fatalf("completed row retried: receiver calls=%d inbox calls=%d", *calls, inboxCalls)
	}
}

func TestLifecycleRetrySkipsDeliveredNonHermesHops(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "hermes:profile-a/example-manager"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	fileTarget := filepath.Join(home, "receiver.txt")
	for _, receiver := range []Receiver{
		{ID: "example-manager", Adapter: "hermes", Target: "profile-a/example-manager", Enabled: true, Scope: Scope{All: true}},
		{ID: "file", Adapter: "file", Target: fileTarget, Enabled: true, Scope: Scope{All: true}},
		{ID: "lark", Adapter: "lark", Target: "chat-1", Enabled: true, Scope: Scope{All: true}},
	} {
		if err := AddReceiver(home, receiver); err != nil {
			t.Fatal(err)
		}
	}
	startFakeHermes(t, home, "example-manager")
	installExec(t)
	larkCalls := 0
	lifecycleExec = func(context.Context, []string) error {
		larkCalls++
		if larkCalls == 1 {
			return errors.New("transient receiver failure")
		}
		return nil
	}
	inboxCalls := 0
	previousWrite := inboxWrite
	inboxWrite = func(name string, data []byte, perm os.FileMode) error {
		inboxCalls++
		return previousWrite(name, data, perm)
	}
	t.Cleanup(func() { inboxWrite = previousWrite })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != 1 {
		t.Fatalf("partial delivery outbox %+v %v", states, err)
	}
	if larkCalls != 1 || inboxCalls != 1 {
		t.Fatalf("first attempt lark calls=%d inbox calls=%d", larkCalls, inboxCalls)
	}
	payload := states[0].Payload
	readWakes := func() map[string]string {
		entries, err := os.ReadDir(hermesInboxDir(home, "example-manager"))
		if err != nil {
			t.Fatal(err)
		}
		wakes := map[string]string{}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".ack.json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(hermesInboxDir(home, "example-manager"), entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			wakes[entry.Name()] = string(raw)
		}
		return wakes
	}
	firstWakes := readWakes()
	if len(firstWakes) != 1 {
		t.Fatalf("first Hermes wakes %+v", firstWakes)
	}
	for _, raw := range firstWakes {
		var wake hermesInboundFile
		if err := json.Unmarshal([]byte(raw), &wake); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(wake.Message, lifecycleHermesHeader(payload)) || wake.InboundDigest != inboundDigest(wake.Message) {
			t.Fatalf("Hermes header or digest changed: %+v", wake)
		}
	}
	const sentinel = "delivered file must not be rewritten"
	if err := os.WriteFile(fileTarget, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	receipts := lifecycleHopReceipts(t, db, states[0].ID)
	if len(receipts) != 2 || receipts["receiver:file"] != 1 || receipts["inbox"] != 1 {
		t.Fatalf("first attempt receipts %+v", receipts)
	}
	if err := flushLifecycle(ctx, db, time.Now().Add(2*lifecycleRetry)); err != nil {
		t.Fatal(err)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != 2 || states[0].Payload != payload {
		t.Fatalf("retry outbox %+v %v", states, err)
	}
	if larkCalls != 2 || inboxCalls != 1 {
		t.Fatalf("retry lark calls=%d inbox calls=%d", larkCalls, inboxCalls)
	}
	if raw, err := os.ReadFile(fileTarget); err != nil || string(raw) != sentinel {
		t.Fatalf("file hop was resent: %q %v", raw, err)
	}
	secondWakes := readWakes()
	if len(secondWakes) != len(firstWakes) {
		t.Fatalf("Hermes hop was resent: first=%+v second=%+v", firstWakes, secondWakes)
	}
	for name, raw := range firstWakes {
		if secondWakes[name] != raw {
			t.Fatalf("Hermes wake %s changed across retry", name)
		}
	}
	receipts = lifecycleHopReceipts(t, db, states[0].ID)
	if len(receipts) != 3 || receipts["receiver:lark"] != 1 {
		t.Fatalf("retry receipts %+v", receipts)
	}
}

func TestLifecycleUnknownAdapterHermesAckMissingRetries(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "antigravity:session-1"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if err := AddReceiver(home, Receiver{
		ID: "example-manager", Adapter: "hermes", Target: "profile-a/example-manager", Enabled: true, Scope: Scope{All: true},
	}); err != nil {
		t.Fatal(err)
	}
	previousWait := lifecycleHermesWait
	lifecycleHermesWait = 100 * time.Millisecond
	t.Cleanup(func() { lifecycleHermesWait = previousWait })
	inboxCalls := 0
	previousWrite := inboxWrite
	inboxWrite = func(name string, data []byte, perm os.FileMode) error {
		inboxCalls++
		return previousWrite(name, data, perm)
	}
	t.Cleanup(func() { inboxWrite = previousWrite })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != 1 {
		t.Fatalf("missing ACK must remain retryable: %+v %v", states, err)
	}
	startFakeHermes(t, home, "example-manager")
	if err := flushLifecycle(ctx, db, time.Now().Add(2*lifecycleRetry)); err != nil {
		t.Fatal(err)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != 2 {
		t.Fatalf("ACK retry outbox %+v %v", states, err)
	}
	if inboxCalls != 1 {
		t.Fatalf("ACK retry repeated inbox %d times", inboxCalls)
	}
}

func TestLifecycleSkipIsNotSilentFailure(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "hermes:nobody/session"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	calls := installExec(t)
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatalf("skipped hermes origin executed an adapter: %d", *calls)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered {
		t.Fatalf("skip left the row pending: %+v %v", states, err)
	}
	if _, err := os.Stat(hermesInboxDir(home, "example-manager")); !os.IsNotExist(err) {
		t.Fatalf("skip wrote a hermes inbox: %v", err)
	}
	inbox := mustReadLifecycleInbox(t, home)
	if !strings.Contains(inbox, `"status":"merged"`) {
		t.Fatalf("inbox %s", inbox)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || !eventDataHas(events, "lifecycle_skip", SkipNoSubscription) {
		t.Fatalf("skip events %+v %v", events, err)
	}
	due, err := db.DueLifecycle(ctx, time.Now().Add(time.Hour))
	if err != nil || len(due) != 0 {
		t.Fatalf("skip still due: %v %v", due, err)
	}
}

func TestCanceledCardDoesNotQueueOrDropMergedNotice(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	calls := installExec(t)
	card := mustLifeCard(t, db)
	card.Status = model.CardCanceled
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 0 || *calls != 0 {
		t.Fatalf("canceled card queued %+v calls %d %v", states, *calls, err)
	}
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	card = mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	card = mustLifeCard(t, db)
	card.Status = model.CardCanceled
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	store.PublishCardNote = hook
	if err := FlushLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("queued merged notice was dropped after cancel: %d", *calls)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered {
		t.Fatalf("canceled-later outbox %+v %v", states, err)
	}
}

func TestStuckLifecycleIsMarkedFailed(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	calls := installExec(t)
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	store.PublishCardNote = hook
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 {
		t.Fatalf("queued %+v %v", states, err)
	}
	// An expired lease is a final attempt whose process exited before it recorded a result.
	for i := 0; i < store.LifecycleMaxAttempts; i++ {
		if _, err := db.ClaimLifecycle(ctx, states[0].ID, time.Now(), time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if err := FlushLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 {
		t.Fatalf("stuck sweep delivered again: %d", *calls)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleFailed || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("stuck outbox %+v %v", states, err)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || !hasEvent(events, "lifecycle_failed") {
		t.Fatalf("events %+v %v", events, err)
	}
}

func TestInFlightFinalAttemptSurvivesConcurrentFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	t.Cleanup(func() { store.PublishCardNote = hook })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != 0 {
		t.Fatalf("queued %+v %v", states, err)
	}
	id := states[0].ID
	for i := 0; i < store.LifecycleMaxAttempts-1; i++ {
		if _, err := db.ClaimLifecycle(ctx, id, time.Now(), time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != store.LifecycleMaxAttempts-1 {
		t.Fatalf("before final claim %+v %v", states, err)
	}

	second := openLifeDB(t, home)
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	exec := lifecycleExec
	t.Cleanup(func() { lifecycleExec = exec })
	lifecycleExec = func(ctx context.Context, _ []string) error {
		if calls.Add(1) == 1 {
			close(entered)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
			}
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- FlushLifecycle(ctx, db) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("third delivery did not start")
	}
	if err := FlushLifecycle(ctx, second); err != nil {
		t.Fatal(err)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("in-flight outbox %+v %v", states, err)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || hasEvent(events, "lifecycle_failed") {
		t.Fatalf("live lease wrote lifecycle_failed: %+v %v", events, err)
	}
	release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("delivered outbox %+v %v", states, err)
	}
	events, err = db.ListEvents(ctx, "card:c1")
	if err != nil || hasEvent(events, "lifecycle_failed") {
		t.Fatalf("success recorded a failure: %+v %v", events, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("delivery count = %d", calls.Load())
	}
}

func TestExpiredStuckSnapshotDoesNotFailDeliveredRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	row := queueExpiredLifecycle(t, db)
	entered, release := holdLifecycleFailure(t)
	errc := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		errc <- observeStuckLifecycle(ctx, db)
	}()
	t.Cleanup(func() {
		release()
		<-done
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("stuck sweep did not observe the expired lease")
	}
	if err := db.FinishLifecycle(ctx, row.ID, row.Attempts, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered {
		t.Fatalf("finish did not deliver %+v %v", states, err)
	}
	release()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("stale sweep changed the delivered row %+v %v", states, err)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || hasEvent(events, "lifecycle_failed") {
		t.Fatalf("delivered row recorded a failure: %+v %v", events, err)
	}
	if err := observeStuckLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	events, err = db.ListEvents(ctx, "card:c1")
	if err != nil || hasEvent(events, "lifecycle_failed") {
		t.Fatalf("later sweep recorded a failure: %+v %v", events, err)
	}
}

func TestConcurrentStuckSweepsRecordOneFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	row := queueExpiredLifecycle(t, db)
	second := openLifeDB(t, home)
	entered, release := holdLifecycleFailure(t)
	errc := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	t.Cleanup(func() {
		release()
		wg.Wait()
	})
	for _, sweep := range []*store.Store{db, second} {
		go func(sweep *store.Store) {
			defer wg.Done()
			errc <- observeStuckLifecycle(ctx, sweep)
		}(sweep)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("both stuck sweeps did not observe the expired row")
		}
	}
	release()
	wg.Wait()
	for i := 0; i < 2; i++ {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleFailed || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("exhausted outbox %+v %v", states, err)
	}
	events, err := db.ListEvents(ctx, "card:c1")
	if err != nil || countEvents(events, "lifecycle_failed") != 1 || !eventDataHas(events, "lifecycle_failed", `"outbox":"`+strconv.FormatInt(row.ID, 10)+`"`) {
		t.Fatalf("events %+v %v", events, err)
	}
	if err := observeStuckLifecycle(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := observeStuckLifecycle(ctx, second); err != nil {
		t.Fatal(err)
	}
	events, err = db.ListEvents(ctx, "card:c1")
	if err != nil || countEvents(events, "lifecycle_failed") != 1 {
		t.Fatalf("later sweep duplicated the failure: %+v %v", events, err)
	}
}

func TestLifecycleMergedReachesProjectAndDirReceivers(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	project, err := db.GetProject(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	repo := strings.TrimSpace(project.RepoPath)
	if repo == "" {
		t.Fatal("seed project has no repo path")
	}
	byProject := filepath.Join(t.TempDir(), "by-project.txt")
	byDir := filepath.Join(t.TempDir(), "by-dir.txt")
	otherProject := filepath.Join(t.TempDir(), "other-project.txt")
	otherDir := filepath.Join(t.TempDir(), "other-dir.txt")
	receivers := []Receiver{
		{ID: "by-project", Adapter: "file", Target: byProject, Enabled: true, Scope: Scope{Projects: []string{"p1"}}},
		{ID: "by-dir", Adapter: "file", Target: byDir, Enabled: true, Scope: Scope{DirPrefixes: []string{repo}}},
		{ID: "other-project", Adapter: "file", Target: otherProject, Enabled: true, Scope: Scope{Projects: []string{"p-other"}}},
		{ID: "other-dir", Adapter: "file", Target: otherDir, Enabled: true, Scope: Scope{DirPrefixes: []string{t.TempDir()}}},
	}
	for _, rec := range receivers {
		if err := AddReceiver(home, rec); err != nil {
			t.Fatal(err)
		}
	}
	calls := installExec(t)
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 {
		t.Fatalf("origin adapter calls %d, want 1", *calls)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != store.LifecycleDelivered || states[0].Attempts != 1 {
		t.Fatalf("outbox %+v %v", states, err)
	}
	for _, path := range []string{byProject, byDir} {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("scoped receiver %s: %v", path, err)
		}
		text := string(body)
		if !strings.Contains(text, `"status":"merged"`) || !strings.Contains(text, `"id":"c1"`) || !strings.Contains(text, "objective: o1") {
			t.Fatalf("scoped receiver %s body %s", path, text)
		}
	}
	for _, path := range []string{otherProject, otherDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("out-of-scope receiver wrote %s: %v", path, err)
		}
	}
	inbox := mustReadLifecycleInbox(t, home)
	if !strings.Contains(inbox, `"status":"merged"`) {
		t.Fatalf("inbox %s", inbox)
	}
}

func TestLifecycleReceiverEventsFilterQuestionsNotCardStatuses(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db := openLifeDB(t, home)
	seedLife(t, db, "", "on")
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"notify":{"fallback":"codex:thread-fallback"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	previousExec := lifecycleExec
	calls := map[string]int{}
	lifecycleExec = func(_ context.Context, argv []string) error {
		calls[argv[3]]++
		return nil
	}
	t.Cleanup(func() { lifecycleExec = previousExec })
	var receivers []Receiver
	for _, item := range []struct {
		id, objective string
		events        []string
	}{
		{"only-freeze", "o1", []string{string(model.QuestionFreeze)}},
		{"unfiltered", "o1", nil},
		{"wrong-scope", "elsewhere", nil},
	} {
		rec := Receiver{ID: item.id, Adapter: "file", Target: filepath.Join(home, item.id+".txt"),
			Enabled: true, Scope: Scope{Objectives: []string{item.objective}}, Events: item.events}
		if err := AddReceiver(home, rec); err != nil {
			t.Fatal(err)
		}
		receivers = append(receivers, rec)
	}
	count := func(rec Receiver, text string) int {
		t.Helper()
		raw, err := os.ReadFile(rec.Target)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.Count(string(raw), text)
	}
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	merged := [3]int{}
	for i, rec := range receivers {
		merged[i] = count(rec, `"status":"merged"`)
	}
	if merged != [3]int{0, 1, 0} || calls["thread-1"] != 1 || calls["thread-fallback"] != 1 {
		t.Fatalf("merged counts=%v, origin/fallback=%v; want [0 1 0], one each", merged, calls)
	}
	q := model.Question{ID: "freeze-1", Kind: model.QuestionFreeze, Text: "freeze approval", Scope: "o1", Objective: "o1"}
	if err := db.CreateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	q, err := db.GetQuestion(ctx, q.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := New(lifecycleExec, nil).Deliver(ctx, Message{QuestionID: q.ID, Kind: string(q.Kind), Text: q.Text,
		Objective: "o1", Home: home, Origin: "codex:thread-1", Fallback: configuredFallback(home), Receivers: receivers}); err != nil {
		t.Fatal(err)
	}
	freeze := [3]int{}
	for i, rec := range receivers {
		freeze[i] = count(rec, q.Text)
	}
	if freeze != [3]int{1, 1, 0} || calls["thread-1"] != 2 || calls["thread-fallback"] != 2 {
		t.Fatalf("freeze counts=%v, total origin/fallback=%v; want [1 1 0], two each", freeze, calls)
	}
	t.Logf("merged=%v freeze=%v; origin and fallback each got both events", merged, freeze)
}

func TestLifecycleQuestionDeliveryStillSucceeds(t *testing.T) {
	home := t.TempDir()
	var calls int
	err := New(func(context.Context, []string) error {
		calls++
		return nil
	}, nil).Deliver(context.Background(), Message{
		QuestionID: "q-still-works",
		Objective:  "obj",
		Origin:     "codex:thread-1",
		Text:       "need a decision",
		Home:       home,
	})
	if err != nil || calls != 1 {
		t.Fatalf("question delivery calls=%d err=%v", calls, err)
	}
	matches, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("question inbox %v %v", matches, err)
	}
}

func startFakeHermes(t *testing.T, root, sub string) {
	t.Helper()
	ctx := t.Context()
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				ackNewHermes(root, sub)
			}
		}
	}()
}

func ackNewHermes(root, sub string) {
	entries, err := os.ReadDir(hermesInboxDir(root, sub))
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".ack.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(hermesInboxDir(root, sub), name))
		if err != nil {
			continue
		}
		var inbound hermesInboundFile
		if json.Unmarshal(raw, &inbound) != nil || len(inbound.WakeEventIDs) == 0 || inbound.InboundDigest == "" {
			continue
		}
		wakeID := inbound.WakeEventIDs[0]
		if hermesAckCovers(root, sub, wakeID, inbound.InboundDigest) {
			continue
		}
		body, err := json.Marshal(hermesAckFile{
			Schema:        hermesAckSchemaV1,
			WakeEventIDs:  []string{wakeID},
			InboundDigest: inbound.InboundDigest,
			ReceivedAt:    time.Now().UTC().Format(time.RFC3339Nano),
		})
		if err != nil {
			continue
		}
		_ = os.WriteFile(hermesAckPath(root, sub, wakeID), append(body, '\n'), 0o644)
	}
}

func waitNotices(t *testing.T, db *store.Store, n int) []store.LifecycleState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var states []store.LifecycleState
	for {
		var err error
		states, err = db.ListLifecycle(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(states) == n {
			ready := true
			for _, state := range states {
				if state.Done != store.LifecycleDelivered {
					ready = false
				}
			}
			if ready {
				return states
			}
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("notices %+v", states)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func mustLifecyclePayload(t *testing.T, raw string) store.LifecyclePayload {
	t.Helper()
	var payload store.LifecyclePayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("payload %s: %v", raw, err)
	}
	return payload
}

func readInboxes(t *testing.T, home string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, match := range matches {
		body, err := os.ReadFile(match)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(body)
		b.WriteByte('\n')
	}
	return b.String()
}

func mustReadLifecycleInbox(t *testing.T, home string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(home, "inbox", "*.txt"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("inbox files %v %v", matches, err)
	}
	body, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func hasEvent(events []model.Event, kind string) bool {
	return countEvents(events, kind) > 0
}

func countEvents(events []model.Event, kind string) int {
	n := 0
	for _, ev := range events {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

func queueExpiredLifecycle(t *testing.T, db *store.Store) store.LifecycleState {
	t.Helper()
	ctx := context.Background()
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	t.Cleanup(func() { store.PublishCardNote = hook })
	card := mustLifeCard(t, db)
	card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	states, err := db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != 0 {
		t.Fatalf("queued %+v %v", states, err)
	}
	for i := 0; i < store.LifecycleMaxAttempts; i++ {
		if _, err := db.ClaimLifecycle(ctx, states[0].ID, time.Now(), time.Now().Add(-time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	states, err = db.ListLifecycle(ctx)
	if err != nil || len(states) != 1 || states[0].Done != 0 || states[0].Attempts != store.LifecycleMaxAttempts {
		t.Fatalf("expired lease %+v %v", states, err)
	}
	stuck, err := db.StuckLifecycle(ctx)
	if err != nil || len(stuck) != 1 || stuck[0].ID != states[0].ID {
		t.Fatalf("stuck snapshot %+v %v", stuck, err)
	}
	return states[0]
}

func holdLifecycleFailure(t *testing.T) (<-chan struct{}, func()) {
	t.Helper()
	entered := make(chan struct{}, 8)
	unblock := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(unblock) }) }
	prev := lifecycleFailGate
	lifecycleFailGate = func() {
		entered <- struct{}{}
		<-unblock
	}
	t.Cleanup(func() {
		release()
		lifecycleFailGate = prev
	})
	return entered, release
}

func lifecycleHopReceipts(t *testing.T, db *store.Store, outboxID int64) map[string]int {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "lifecycle:"+strconv.FormatInt(outboxID, 10))
	if err != nil {
		t.Fatal(err)
	}
	receipts := map[string]int{}
	for _, event := range events {
		if event.Type != "lifecycle_hop_delivered" {
			continue
		}
		var body struct {
			Hop string `json:"hop"`
		}
		if err := json.Unmarshal(event.Data, &body); err != nil {
			t.Fatal(err)
		}
		receipts[body.Hop]++
	}
	return receipts
}

func eventDataHas(events []model.Event, kind, text string) bool {
	for _, ev := range events {
		if ev.Type == kind && strings.Contains(string(ev.Data), text) {
			return true
		}
	}
	return false
}

func openLifeDB(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedLife(t *testing.T, db *store.Store, projectEvents, objectiveEvents string) {
	t.Helper()
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{
		ID: "p1", RepoPath: t.TempDir(), TestCmd: "true", DesignDir: "docs",
		ForbiddenPaths: []string{}, Events: projectEvents,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o1", Project: "p1", Title: "obj", Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
		Origin: "codex:thread-1", Status: model.ObjectiveActive, IntegrationBranch: "cardex/o1/main",
		Events: objectiveEvents,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{
		ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "card", Status: model.CardReady,
	}); err != nil {
		t.Fatal(err)
	}
}

func setEvents(t *testing.T, db *store.Store, projectEvents, objectiveEvents string) {
	t.Helper()
	ctx := context.Background()
	p, err := db.GetProject(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	p.Events = projectEvents
	if err := db.UpdateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	o, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	o.Events = objectiveEvents
	if err := db.UpdateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
}

func mustLifeCard(t *testing.T, db *store.Store) model.Card {
	t.Helper()
	card, err := db.GetCard(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	return card
}

func installExec(t *testing.T) *int {
	t.Helper()
	prev := lifecycleExec
	var calls int
	lifecycleExec = func(context.Context, []string) error {
		calls++
		return nil
	}
	t.Cleanup(func() { lifecycleExec = prev })
	return &calls
}
