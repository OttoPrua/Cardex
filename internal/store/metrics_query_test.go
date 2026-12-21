package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestListDesignRoundNotesOmitsUnrelatedPayloads(t *testing.T) {
	ctx := t.Context()
	db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	payload := strings.Repeat("P", 32*1024)
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 20; i++ {
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:noise", Type: "card_status", TS: now, Data: []byte(`{"blob":"` + payload + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "node:n1", Type: "loop.design_round", TS: now,
		Data: []byte(`{"card":"c1","progress":false,"summary":"kept in sqlite only"}`),
	}); err != nil {
		t.Fatal(err)
	}
	notes, err := db.ListDesignRoundNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Card != "c1" || notes[0].Progress || notes[0].Node != "n1" {
		t.Fatalf("notes %+v", notes)
	}
}

func TestListCardIndexOmitsBodies(t *testing.T) {
	ctx := t.Context()
	db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "live", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c1", Objective: "o", Node: "n1", Title: "one", Body: "secret body", Kind: model.KindDesign, Status: model.CardReady, Tier: model.TierT2}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListCardIndex(ctx, "o")
	if err != nil || len(rows) != 1 || rows[0].ID != "c1" || rows[0].Node != "n1" || rows[0].Kind != model.KindDesign || rows[0].Tier != model.TierT2 {
		t.Fatalf("index %+v %v", rows, err)
	}
}
