package loop

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestLoadSnapReadsObjectiveEventsNotUnrelatedPayloads(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := f.card(model.Card{ID: "c-keep"})
	other := &model.Objective{ID: "other-obj", Project: f.obj.Project, Title: "other", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}
	if err := f.db.CreateObjective(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CreateCard(f.ctx, &model.Card{
		ID: "c-other", Objective: other.ID, Title: "other", Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT1,
	}); err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("P", 32*1024)
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		if err := f.db.AppendEvent(f.ctx, &model.Event{
			Entity: "card:c-other", Type: "card_status", TS: base.Add(time.Duration(i) * time.Millisecond),
			Data: []byte(`{"blob":"` + payload + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "card:" + card.ID, Type: "auto_route", TS: base, Data: []byte(`{"channel":"ch"}`),
	}); err != nil {
		t.Fatal(err)
	}

	all, err := f.db.ListEvents(f.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	snap, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	want, err := f.db.ListObjectiveEvents(f.ctx, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snap.events, want) {
		t.Fatalf("snap events %d, objective lookup %d", len(snap.events), len(want))
	}
	for _, event := range snap.events {
		if event.Entity == "card:c-other" {
			t.Fatal("loadSnap read unrelated objective payload")
		}
	}
	if len(snap.events) >= len(all) {
		t.Fatalf("snap loaded %d events, full scan %d", len(snap.events), len(all))
	}
}

func TestRouteRequestFromMatchesFullEventScan(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	card := f.card(model.Card{ID: "c-route", Status: model.CardReady})
	now := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "card:" + card.ID, Type: "auto_route", TS: now,
		Data: []byte(`{"channel":"ch-b","pin":"ch-a","exclude":"ch-a"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "channel:ch-a", Type: "quota_block", TS: now,
		Data: []byte(`{"channel":"ch-a","reset":"2026-05-02T01:00:00Z"}`),
	}); err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("Q", 16*1024)
	if err := f.db.CreateObjective(f.ctx, &model.Objective{
		ID: "route-other", Project: f.obj.Project, Title: "other", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CreateCard(f.ctx, &model.Card{
		ID: "c-route-other", Objective: "route-other", Title: "other", Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "card:c-route-other", Type: "card_status", TS: now, Data: []byte(`{"blob":"` + payload + `"}`),
	}); err != nil {
		t.Fatal(err)
	}

	got, err := routeRequestFrom(f.ctx, f.db, card, f.obj, now, "", true)
	if err != nil {
		t.Fatal(err)
	}
	all, err := f.db.ListEvents(f.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	routed, err := f.db.ListRouteEvents(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	var wantSubset []model.Event
	for _, event := range all {
		if event.Entity == "card:"+card.ID || event.Type == "quota_block" {
			wantSubset = append(wantSubset, event)
		}
	}
	if !reflect.DeepEqual(routed, wantSubset) {
		t.Fatalf("route events %d want %d", len(routed), len(wantSubset))
	}
	if got.Card.ID != card.ID {
		t.Fatalf("route request %+v", got.Card)
	}
}
