package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestOpenMergeIntentsUseV20IndexAndAppendOrder(t *testing.T) {
	ctx := context.Background()
	db, _ := openPR9TestStore(t)
	for _, id := range []string{"c2", "c1"} {
		if err := db.CreateCard(ctx, &model.Card{ID: id, Kind: model.KindDev, Status: model.CardMergeQueued}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	events := []model.Event{
		{ID: "noise-c1", Entity: "card:c1", Type: "card_status", TS: base, Data: []byte(`{}`)},
		{ID: "intent-c2", Entity: "card:c2", Type: "merge_intent", TS: base.Add(time.Hour), Data: []byte(`{"operation_id":"op-c2"}`)},
		{ID: "intent-c1", Entity: "card:c1", Type: "merge_intent", TS: base.Add(2 * time.Hour), Data: []byte(`{"operation_id":"op-c1"}`)},
		{ID: "success-c1", Entity: "card:c1", Type: "merge_success", TS: base.Add(-time.Hour), Data: []byte(`{"operation_id":"op-c1"}`)},
		{ID: "reopened-c1", Entity: "card:c1", Type: "merge_intent", TS: base.Add(3 * time.Hour), Data: []byte(`{"operation_id":"op-c1"}`)},
		{ID: "cleanup-c2", Entity: "card:c2", Type: "merge_reconciled", TS: base.Add(-time.Hour), Data: []byte(`{"operation_id":"op-c2","status":"cleanup_pending"}`)},
		{ID: "noise-c2", Entity: "card:c2", Type: "review_verdict", TS: base, Data: []byte(`{}`)},
		{ID: "orphan", Entity: "card:missing", Type: "merge_intent", TS: base, Data: []byte(`{"operation_id":"orphan"}`)},
	}
	for i := range events {
		if err := db.AppendEvent(ctx, &events[i]); err != nil {
			t.Fatal(err)
		}
	}

	all, err := db.ListOpenMergeIntents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := mergeIntentEventIDs(all), []string{"reopened-c1", "intent-c2"}; !slices.Equal(got, want) {
		t.Fatalf("global events = %v, want %v", got, want)
	}
	one, err := db.ListOpenMergeIntents(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := mergeIntentEventIDs(one), []string{"reopened-c1"}; !slices.Equal(got, want) {
		t.Fatalf("card events = %v, want %v", got, want)
	}

	for _, tc := range []struct {
		name   string
		query  string
		cardID string
	}{
		{name: "all cards", query: listOpenMergeIntentsSQL + listOpenMergeIntentsOrderSQL},
		{name: "one card", query: listOpenMergeIntentsSQL + ` AND c.id=?` + listOpenMergeIntentsOrderSQL, cardID: "c1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var args []any
			if tc.cardID != "" {
				args = append(args, tc.cardID)
			}
			plan := explainPlan(t, db, tc.query, args...)
			if !strings.Contains(plan, "events_merge_intent_v20") || !strings.Contains(plan, "events_merge_closed_v20") || strings.Contains(plan, "SCAN ") {
				t.Fatalf("expected indexed intents and closing receipts:\n%s", plan)
			}
		})
	}
}

func mergeIntentEventIDs(events []model.Event) []string {
	ids := make([]string, len(events))
	for i, event := range events {
		ids[i] = event.ID
	}
	return ids
}

func TestOpenMergeIntentsRechecksExternalWritesAndOrphans(t *testing.T) {
	db, path := openPR9TestStore(t)
	writer := openAt(t, path)
	ctx := t.Context()
	appendEvent := func(id, typ string) {
		t.Helper()
		if err := writer.AppendEvent(ctx, &model.Event{
			ID: id, Type: typ, Entity: "card:late", Data: []byte(`{"operation_id":"op"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want ...string) {
		t.Helper()
		got, err := db.ListOpenMergeIntents(ctx, "")
		if err != nil || !slices.Equal(mergeIntentEventIDs(got), want) {
			t.Fatalf("open = %v, want %v, err %v", got, want, err)
		}
	}
	appendEvent("first", "merge_intent")
	appendEvent("closed", "merge_success")
	check()
	if last := db.mergeClosedThrough.Load(); last == nil || *last != "closed" {
		t.Fatal("closed history was not identified")
	}
	check()
	appendEvent("reopened", "merge_intent")
	check() // orphan, no corresponding card yet
	if err := writer.CreateCard(ctx, &model.Card{ID: "late", Kind: model.KindDev, Status: model.CardMergeQueued}); err != nil {
		t.Fatal(err)
	}
	check("reopened")
	appendEvent("closed-again", "merge_success")
	check()
	appendEvent("external", "merge_intent")
	check("external")
}
