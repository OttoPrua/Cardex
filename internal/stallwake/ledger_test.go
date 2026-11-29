package stallwake

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestMalformedBatchScopesOnlyVerifiedMembership(t *testing.T) {
	at := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	batch := Batch{
		Objective:    "fixture",
		Destinations: []string{"invalid-fingerprint"},
		Items:        []Item{{StallNotice: model.StallNotice{Question: "known-member"}}},
	}
	batch.ID = BatchID(batch)
	for _, tc := range []struct {
		name    string
		mutate  func(*Batch)
		unknown bool
	}{
		{"intact-membership", func(*Batch) {}, false},
		{"incomplete-membership", func(b *Batch) {
			b.Items = append(b.Items, Item{})
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := batch
			tc.mutate(&input)
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := json.Marshal(batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			index, err := Parse([]model.Event{
				{ID: "manifest", TS: at, Entity: model.StallNoticeEntity, Type: EventBatched, Data: raw},
				{ID: "receipt", TS: at, Entity: model.StallNoticeEntity, Type: EventDelivered, Data: receipt},
			})
			if err == nil || !index.Protects("known-member") || len(index.Batches) != 0 ||
				index.NeedsIndependentAuthority() != tc.unknown {
				t.Fatalf("incorrect lineage for malformed batch: %+v, %v", index, err)
			}
		})
	}
}
