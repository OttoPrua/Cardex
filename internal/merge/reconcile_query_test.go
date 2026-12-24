package merge

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestReconcilePendingQuerySetFlatAcrossClosedHistory(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	head, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "open", Kind: model.KindDev, Status: model.CardMergeQueued}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	for i, operationID := range []string{"op-first", "op-second"} {
		data, err := json.Marshal(mergeIntentPayload{
			OperationID: operationID, CardID: card.ID, Repo: repo, Branch: "main",
			Ref: "refs/heads/main", ExpectedOldSHA: head,
			CandidateSHA: fmt.Sprintf("%040d", i+1), ProposedSHA: fmt.Sprintf("%040d", i+1),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			ID: operationID, Entity: "card:" + card.ID, Type: eventMergeIntent,
			TS: time.Now().UTC().Add(time.Duration(-i) * time.Hour), Data: data,
		}); err != nil {
			t.Fatal(err)
		}
	}

	addClosedHistory := func(first, count int) {
		t.Helper()
		for i := first; i < first+count; i++ {
			id := fmt.Sprintf("closed-%03d", i)
			if err := db.CreateCard(ctx, &model.Card{ID: id, Kind: model.KindDev, Status: model.CardMerged}); err != nil {
				t.Fatal(err)
			}
			for _, event := range []model.Event{
				{ID: id + "-intent", Entity: "card:" + id, Type: eventMergeIntent, TS: time.Now().UTC(), Data: []byte(`{"operation_id":"` + id + `"}`)},
				{ID: id + "-success", Entity: "card:" + id, Type: eventMergeSuccess, TS: time.Now().UTC(), Data: []byte(`{"operation_id":"` + id + `"}`)},
			} {
				if err := db.AppendEvent(ctx, &event); err != nil {
					t.Fatal(err)
				}
			}
			for j := 0; j < 20; j++ {
				if err := db.AppendEvent(ctx, &model.Event{
					ID: fmt.Sprintf("%s-event-%02d", id, j), Entity: "card:" + id,
					Type: "card_status", TS: time.Now().UTC(), Data: []byte(`{"history":"unrelated"}`),
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	addClosedHistory(0, 50)
	before, err := db.ListOpenMergeIntents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	addClosedHistory(50, 50)
	after, err := db.ListOpenMergeIntents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 2 || len(after) != len(before) {
		t.Fatalf("reconciliation rows grew with closed history: before=%d after=%d", len(before), len(after))
	}

	q := New(db)
	if err := q.ReconcilePending(ctx); err != nil {
		t.Fatal(err)
	}
	open, err := q.openMergeIntents(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("open intents = %+v, want both operations reconciled", open)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("card = %+v, %v; aborted intents must leave it queued", got, err)
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	closed := map[string]bool{}
	for _, event := range events {
		if event.Type != eventMergeReconciled {
			continue
		}
		var payload mergeReconciledPayload
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Status == "aborted" {
			closed[payload.OperationID] = true
		}
	}
	if !closed["op-first"] || !closed["op-second"] || len(closed) != 2 {
		t.Fatalf("aborted operations = %v, want op-first and op-second", closed)
	}
}
