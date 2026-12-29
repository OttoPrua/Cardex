package host

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestAllowHostHealthOnlyClassifierBypassesDegraded(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	ch := model.Channel{ID: "shared", Runner: model.RunnerFake, Tier: model.TierT2, Health: model.HealthDegraded}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:side", Type: "classify_attempt"}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithWriteTx(ctx, func(tx context.Context) error {
		for _, tc := range []struct {
			id, name string
			want     bool
		}{
			{"side", "", true}, {"work", "", false}, {"dev", "m", false},
		} {
			a := model.Attempt{ID: tc.id, Route: model.Route{Channel: ch.ID, Model: tc.name}}
			ok, err := allowHostHealthTx(tx, db, a)
			if err != nil {
				return err
			}
			if ok != tc.want {
				t.Errorf("attempt %s allowed=%v, want %v", tc.id, ok, tc.want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
