package loop

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
)

func TestStallQuestionAnswerDoesNotReopenSameEpisode(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	card := f.card(model.Card{ID: "old-spike", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(card, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now)
	assertBreaker(t, f, model.StallBreakerReason)
	q := questionsKind(f, model.QuestionBreaker)[0]
	q.Answer = "reject"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}

	// DevStep reconstructs its snapshot from SQLite, with no in-memory latch.
	f.stepAt(now.Add(time.Minute))
	got := questionsKind(f, model.QuestionBreaker)
	if len(got) != 1 || got[0].ID != q.ID || got[0].Answer != "reject" ||
		len(cardsKind(f, model.KindReplan)) != 1 || f.mustCard("sib").Status != model.CardPaused {
		t.Fatalf("same episode re-opened or lost protection: %+v", got)
	}

	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "card:" + card.ID, Type: "merge_success", TS: now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	f.stepAt(now.Add(3 * time.Minute))
	if len(questionsKind(f, model.QuestionBreaker)) != 1 {
		t.Fatal("fresh merge should reset the clock")
	}
	f.stepAt(now.Add(7 * time.Hour))
	got = questionsKind(f, model.QuestionBreaker)
	if len(got) != 2 || got[0].ID == got[1].ID || len(cardsKind(f, model.KindReplan)) != 1 {
		t.Fatalf("new anchor did not open once with outstanding replan retained: %+v", got)
	}
}

func TestStallQuestionPinsRouteBeforeSchedulerObservation(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10},"notify":{"receivers":[{"id":"test-rec","adapter":"codex","target":"original","enabled":true,"scope":{"all":true}}]}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	card := f.card(model.Card{ID: "old-spike", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(card, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10},"notify":{"receivers":[{"id":"test-rec","adapter":"codex","target":"replacement","enabled":true,"scope":{"all":true}}]}}`)
	events, err := f.db.ListEvents(f.ctx, model.StallNoticeEntity)
	if err != nil || len(events) != 1 {
		t.Fatalf("creation must persist one route: %+v %v", events, err)
	}
	var created model.StallNotice
	if err := json.Unmarshal(events[0].Data, &created); err != nil {
		t.Fatal(err)
	}
	msg := notify.Message{Home: f.home, Origin: f.obj.Origin, Objective: f.obj.ID, QuestionID: created.Question, Kind: string(model.QuestionBreaker)}
	configured := notify.ConfiguredDestinationFingerprints(msg)
	msg.Receivers = []notify.Receiver{{ID: "test-rec", Adapter: "codex", Target: "original", Enabled: true, Scope: notify.Scope{All: true}}}
	q, err := f.db.GetQuestion(f.ctx, created.Question)
	if err != nil || q.StallWakeEpisode() == "" || q.StallWakeEpisode() != created.Episode {
		t.Fatalf("question provenance is not persisted in the opening transaction: %+v %v", q, err)
	}
	if len(created.Destinations) != 2 || !slices.Equal(created.Destinations, notify.DestinationFingerprints(msg)) ||
		slices.Equal(created.Destinations, configured) {
		t.Fatalf("creation did not freeze original receiver: created=%v current=%v", created.Destinations, configured)
	}
}

func TestStallQuestionOpensWhenUnrelatedHistoryIsCorrupt(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: model.StallNoticeEntity, Type: model.EventStallNotice,
		TS: now.Add(-time.Hour), Data: []byte("null"),
	}); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "blocking-spike", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(card, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now)
	assertBreaker(t, f, model.StallBreakerReason)
	q := questionsKind(f, model.QuestionBreaker)[0]
	if q.StallWakeEpisode() == "" {
		t.Fatal("operator question was not marked")
	}
	f.stepAt(now.Add(time.Minute))
	if got := questionsKind(f, model.QuestionBreaker); len(got) != 1 || got[0].ID != q.ID {
		t.Fatalf("corrupt history shouldn't duplicate a local marked question: %+v", got)
	}
}

func TestUrgentBreakerCoexistsWithEditedMarkedStall(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	stepped := f.card(model.Card{ID: "stalled", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(stepped, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now)
	assertBreaker(t, f, model.StallBreakerReason)
	stall := questionsKind(f, model.QuestionBreaker)[0]
	stall.Text = "operator edited the stall description"
	if err := f.db.UpdateQuestion(f.ctx, &stall); err != nil {
		t.Fatal(err)
	}

	other := f.mustCard("sib")
	f.backdate(f.attempt(other, 0, model.OutcomeTestsFailed, ch.ID, "failed same check"), now.Add(time.Second), 0)
	f.backdate(f.attempt(other, 1, model.OutcomeTestsFailed, ch.ID, "failed same check"), now.Add(2*time.Second), 0)
	f.stepAt(now.Add(time.Minute))
	for _, q := range questionsKind(f, model.QuestionBreaker) {
		if q.Scope == stall.Scope && !q.IsStallWake() && strings.Contains(q.Text, "repeated error") {
			f.stepAt(now.Add(2 * time.Minute))
			if got := questionsKind(f, model.QuestionBreaker); len(got) != 2 {
				t.Fatalf("ordinary urgent dedup must still work alongside marked stall: %+v", got)
			}
			return
		}
	}
	t.Fatalf("edited marked stall hid the urgent breaker: %+v", questionsKind(f, model.QuestionBreaker))
}

func TestStallQuestionRecoversOrphanedNoticeLocally(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	card := f.card(model.Card{ID: "orphan-spike", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(card, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now)
	orphan := questionsKind(f, model.QuestionBreaker)[0]
	if err := f.db.DeleteQuestion(f.ctx, orphan.ID); err != nil {
		t.Fatal(err)
	}
	f.stepAt(now.Add(time.Minute))
	got := questionsKind(f, model.QuestionBreaker)
	if len(got) != 1 || got[0].ID == orphan.ID || got[0].Answer != "" ||
		got[0].StallWakeEpisode() != orphan.StallWakeEpisode() || !got[0].HasStallBreakerShape() {
		t.Fatalf("missing local operator row did not recover safely: %+v", got)
	}
	events, err := f.db.ListEvents(f.ctx, model.StallNoticeEntity)
	if err != nil || len(events) != 2 || events[1].Type != model.EventStallWakeRouteHeld ||
		string(events[1].Data) != `"`+model.StallQuestionHoldKey(got[0].ID)+`"` {
		t.Fatalf("local recovery must record a hold, not a fresh route grant: %+v %v", events, err)
	}
	q := got[0]
	q.Answer = "approve"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}
	f.stepAt(now.Add(2 * time.Minute))
	got = questionsKind(f, model.QuestionBreaker)
	if len(got) != 1 || got[0].ID != q.ID || got[0].Answer != "approve" {
		t.Fatalf("valid answered recovery should still dedup: %+v", got)
	}
}

func TestUrgentBreakerProvenanceDoesNotDependOnHistoricalStallWording(t *testing.T) {
	f, ch := breakerWorld(t)
	f.writeConfig(`{"loop":{"breaker_spend_tokens":10}}`)
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	legacy := model.Question{ID: "legacy-stall", Objective: f.obj.ID, Scope: f.node.ID, ScopeKind: "node",
		Kind: model.QuestionBreaker, Text: stallQuestionText}
	if err := f.db.CreateQuestion(f.ctx, &legacy); err != nil {
		t.Fatal(err)
	}
	spike := f.card(model.Card{ID: "stalled-legacy", Kind: model.KindSpike, Status: model.CardDone, Channel: ch.ID})
	f.backdate(f.attempt(spike, 0, model.OutcomePassed, ch.ID, ""), now.Add(-7*time.Hour), 11)
	f.stepAt(now) // adopts the real pre-upgrade question
	legacy.Text = "operator adjusted an old description"
	if err := f.db.UpdateQuestion(f.ctx, &legacy); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: model.StallNoticeEntity, Type: model.EventStallNotice, TS: now.Add(time.Second), Data: []byte("null"),
	}); err != nil {
		t.Fatal(err)
	}
	other := f.mustCard("sib")
	for i := range 2 {
		f.backdate(f.attempt(other, i, model.OutcomeTestsFailed, ch.ID, "failed same check"), now.Add(time.Duration(i+2)*time.Second), 0)
	}
	f.stepAt(now.Add(time.Minute))
	f.stepAt(now.Add(2 * time.Minute))
	got := questionsKind(f, model.QuestionBreaker)
	var typed int
	for _, q := range got {
		if q.ID != legacy.ID && q.HasUrgentBreakerProvenance() && strings.Contains(q.Text, "repeated error") {
			typed++
		}
	}
	if len(got) != 2 || typed != 1 {
		t.Fatalf("edited historical stall or unrelated bad ledger masked or duplicated typed urgency: %+v", got)
	}
}
