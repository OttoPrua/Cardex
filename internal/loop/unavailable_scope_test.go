package loop

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func (f *fx) attemptModel(card model.Card, index int, channel, modelName, excerpt string) model.Attempt {
	f.t.Helper()
	attempt := &model.Attempt{
		ID: card.ID + "-" + itoa(index), Card: card.ID, Index: index,
		Route:        model.Route{Channel: channel, Model: modelName},
		Outcome:      model.OutcomeUnavailable,
		ErrorClass:   model.ErrorClass(string(model.OutcomeUnavailable)),
		ErrorExcerpt: excerpt,
		EndedAt:      time.Now().UTC(),
		Branch:       "cardex/obj/c/" + card.ID,
	}
	if err := f.db.CreateAttempt(f.ctx, attempt); err != nil {
		f.t.Fatal(err)
	}
	return *attempt
}

func TestUnavailableStrikeKeepsEarlierFailedModel(t *testing.T) {
	f := newFx(t, model.ModeManual)
	a := f.channel("ch-a", "a", "fake", "other")
	f.position("fake", "a", model.TierT2)
	f.position("fake", "other", model.TierT2)

	card := f.card(model.Card{ID: "dev", Channel: a.ID})
	f.attemptModel(card, 0, a.ID, "fake", "unknown model")
	f.step()
	card2 := f.card(model.Card{ID: "dev2", Channel: a.ID})
	f.attemptModel(card2, 0, a.ID, "fake", "unknown model")
	f.step()
	ch, err := f.db.GetChannel(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Health != model.HealthDegraded || model.UnavailableModel(ch.LastError) != "fake" {
		t.Fatalf("after degrading strike %+v", ch)
	}

	card3 := f.card(model.Card{ID: "dev3", Channel: a.ID, Model: "other"})
	f.attemptModel(card3, 0, a.ID, "other", "unknown model")
	f.step()
	ch, err = f.db.GetChannel(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !ch.HealthBlocksModel("fake") {
		t.Fatalf("first strike of another model dropped the earlier failed model: %+v", ch)
	}
	if ch.HealthBlocksModel("other") {
		t.Fatalf("one strike of another model should not exclude it yet: %+v", ch)
	}

	card4 := f.card(model.Card{ID: "dev4", Channel: a.ID, Model: "other"})
	f.attemptModel(card4, 0, a.ID, "other", "unknown model")
	f.step()
	ch, err = f.db.GetChannel(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !ch.HealthBlocksModel("fake") || !ch.HealthBlocksModel("other") {
		t.Fatalf("both models that reached the strike limit should stay excluded: %+v", ch)
	}
}

func TestUnavailableStrikeDoesNotNarrowManualDegradation(t *testing.T) {
	f := newFx(t, model.ModeManual)
	a := f.channel("ch-a", "a", "fake", "other")
	a.Health = model.HealthDegraded
	a.LastError = ""
	if err := f.db.UpdateChannel(f.ctx, &a); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "dev", Channel: a.ID, Model: "fake"})
	f.attemptModel(card, 0, a.ID, "fake", "unknown model")
	f.step()
	ch, err := f.db.GetChannel(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Health != model.HealthDegraded || !ch.HealthBlocksModel("other") || !ch.HealthBlocksModel("fake") {
		t.Fatalf("manual degradation should stay channel-wide: %+v", ch)
	}
}

func TestQuotaBlockKeepsModelQuarantine(t *testing.T) {
	f := newFx(t, model.ModeManual)
	a := f.channel("ch-a", "a", "fake", "other")
	f.position("fake", "a", model.TierT2)
	card := f.card(model.Card{ID: "dev", Channel: a.ID})
	f.attemptModel(card, 0, a.ID, "fake", "unknown model")
	f.step()
	card2 := f.card(model.Card{ID: "dev2", Channel: a.ID})
	f.attemptModel(card2, 0, a.ID, "fake", "unknown model")
	f.step()

	card3 := f.card(model.Card{ID: "dev3", Channel: a.ID, Model: "other"})
	reset := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano)
	f.attempt(card3, 0, model.OutcomeQuotaHit, a.ID, reset)
	f.step()
	ch, err := f.db.GetChannel(f.ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.Health != model.HealthDegraded || !ch.HealthBlocksModel("fake") {
		t.Fatalf("quota block dropped the quarantined model: %+v", ch)
	}
	if ch.HealthBlocksModel("other") {
		t.Fatalf("quota block turned model quarantine into a channel-wide block: %+v", ch)
	}
}
