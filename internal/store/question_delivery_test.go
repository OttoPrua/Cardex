package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRecordFirstQuestionDeliveryPreservesCurrentState(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"answer", "receipt", "revised", "deleted"} {
		t.Run(name, func(t *testing.T) {
			db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			q := model.Question{ID: "q-delivery", Objective: "o", Scope: "o", ScopeKind: "objective",
				Kind: model.QuestionCustom, Text: "Choose", Options: []string{"confirm", "reject"}}
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			current, err := db.GetQuestion(ctx, q.ID)
			if err != nil {
				t.Fatal(err)
			}
			marker := model.Delivery{At: time.Unix(1000, 0).UTC(), Adapter: "sched", Destination: q.ID}
			switch name {
			case "answer":
				current.Answer = "confirm"
			case "receipt":
				current.Deliveries = []model.Delivery{{At: time.Unix(999, 0).UTC(), Adapter: "notify", Destination: "prior"}}
			case "revised":
				current.Text = "Choose again"
			case "deleted":
				if err := db.DeleteQuestion(ctx, q.ID); err != nil {
					t.Fatal(err)
				}
			}
			if name != "deleted" {
				if err := db.UpdateQuestion(ctx, &current); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.RecordFirstQuestionDelivery(ctx, q, marker); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetQuestion(ctx, q.ID)
			if name == "deleted" {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatalf("deleted question recreated: %+v, err=%v", got, err)
				}
				return
			}
			if name == "answer" {
				current.Deliveries = []model.Delivery{marker}
			}
			if err != nil || !reflect.DeepEqual(got, current) {
				t.Fatalf("got %+v, want %+v; err=%v", got, current, err)
			}
		})
	}
}
