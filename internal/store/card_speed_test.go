package store

import (
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCardSpeedRoundTripAndSchema(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	if latestSchema != 20 {
		t.Fatalf("latestSchema = %d, want 20", latestSchema)
	}
	db := openDB(t)
	ctx := t.Context()
	card := model.Card{ID: "c-speed", Kind: model.KindDev, Title: "speed", Status: model.CardReady, Tier: model.TierT2}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, card.ID, " Fast "); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Speed != model.SpeedFast {
		t.Fatalf("get speed %q %v", got.Speed, err)
	}
	listed, err := db.ListCards(ctx, "")
	if err != nil || len(listed) != 1 || listed[0].Speed != model.SpeedFast {
		t.Fatalf("list %+v %v", listed, err)
	}
	if err := db.SetCardSpeed(ctx, card.ID, ""); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetCard(ctx, card.ID)
	if err != nil || got.Speed != "" {
		t.Fatalf("cleared %q %v", got.Speed, err)
	}
	listed, err = db.ListCards(ctx, "")
	if err != nil || listed[0].Speed != "" {
		t.Fatalf("list cleared %+v %v", listed, err)
	}
	if err := db.SetCardSpeed(ctx, card.ID, "clear"); err == nil {
		t.Fatal("stored clear")
	}
	version, err := db.SchemaVersion(ctx)
	if err != nil || version != 20 {
		t.Fatalf("schema %d %v", version, err)
	}
}

func TestAttemptSpeedBackfill(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	path := filepath.Join(t.TempDir(), "cardex.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	card := model.Card{ID: "c-attempt", Kind: model.KindDev, Title: "attempt", Status: model.CardReady, Tier: model.TierT2}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "a-speed", Card: card.ID, Index: 1,
		Route:       model.Route{Channel: "codex", Model: "m"},
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Speed: model.SpeedFast, SpeedSource: model.SpeedSourceCard}},
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Route.Speed != model.SpeedFast || got.RouteReason.Dispatch == nil || got.RouteReason.Dispatch.Speed != model.SpeedFast {
		t.Fatalf("backfill %+v dispatch %+v", got.Route, got.RouteReason.Dispatch)
	}
}
