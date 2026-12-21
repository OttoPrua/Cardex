package loop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestAutomaticFailoverWritesSelectedModel(t *testing.T) {
	f := newFx(t, model.ModeManual)
	a := f.channel("ch-a", "fam-a", "scarce-high", "workhorse")
	b := f.channel("ch-b", "fam-b", "scarce-high", "workhorse")
	f.position("scarce-high", "fam-a", model.TierT1)
	f.position("workhorse", "fam-a", model.TierT2)
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(`{"subscription_routing":{"manual_only_models":["scarce-high"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	card := f.card(model.Card{ID: "c", Tier: model.TierT2, Status: model.CardHarvesting})
	failed := model.Attempt{
		ID: "c-0", Card: card.ID, Route: model.Route{Channel: a.ID, Model: "workhorse"},
		Outcome: model.OutcomeNoOutput, ErrorClass: model.ErrorClass(string(model.OutcomeNoOutput)),
		EndedAt: time.Now().UTC(), Branch: "cardex/obj/c/" + card.ID,
	}
	if err := f.db.CreateAttempt(f.ctx, &failed); err != nil {
		t.Fatal(err)
	}
	f.step()
	got := f.mustCard("c")
	if got.Status != model.CardReady || got.Channel != b.ID || got.Model != "workhorse" {
		t.Fatalf("failover card %+v", got)
	}
	if got.Model == "scarce-high" {
		t.Fatal("failover selected a manual_only model")
	}
	events := f.events("auto_route")
	if len(events) != 1 {
		t.Fatalf("auto_route events %d", len(events))
	}
	listed, err := f.db.ListEvents(f.ctx, "card:"+got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if route.CardUserChannel(got, listed) != "" {
		t.Fatalf("auto-written route became a user pin")
	}
	if route.CardAutomaticModel(got, listed) != "workhorse" {
		t.Fatalf("automatic model %q", route.CardAutomaticModel(got, listed))
	}
	req, err := routeRequestFrom(f.ctx, f.db, got, f.objective(), time.Now().UTC(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if req.Card.Channel != "" || req.Card.Model != "" {
		t.Fatalf("automatic model leaked into the next request: %+v", req.Card)
	}
}
