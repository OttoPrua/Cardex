package scorecard

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestComputeIgnoresUnrelatedEventPayloads(t *testing.T) {
	home := t.TempDir()
	db := openDB(t, home)
	ctx := context.Background()
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "obj", Title: "score", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{
		ID: "author", Objective: "obj", Kind: model.KindDev, Tier: model.TierT1, Title: "author", Status: model.CardMerged,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "att", Card: "author", Index: 0, Route: model.Route{Channel: "ch", Model: "model-a"},
		Outcome: model.OutcomePassed, Usage: model.Usage{Tokens: 9},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:author", Type: reviewPass, TS: now}); err != nil {
		t.Fatal(err)
	}
	before, err := aggregate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("P", 32*1024)
	for i := 0; i < 40; i++ {
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:noise", Type: "card_status", TS: now.Add(time.Duration(i) * time.Millisecond),
			Data: []byte(`{"blob":"` + payload + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	after, err := aggregate(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("scorecard changed after unrelated payloads: %+v vs %+v", before, after)
	}
	all, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	typed, err := db.ListEventsByTypes(ctx, reviewPass, reviewBind)
	if err != nil {
		t.Fatal(err)
	}
	var want []model.Event
	for _, event := range all {
		if event.Type == reviewPass || event.Type == reviewBind {
			want = append(want, event)
		}
	}
	if !reflect.DeepEqual(typed, want) {
		t.Fatalf("typed review events %d want %d", len(typed), len(want))
	}
}
