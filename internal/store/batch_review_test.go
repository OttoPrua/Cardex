package store

import (
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestBatchReviewOnlyOnObjectives(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	db := openAt(t, filepath.Join(home, "cardex.db"))
	ctx := t.Context()
	p := model.Project{ID: "project", RepoPath: t.TempDir(), Review: "batch"}
	if db.CreateProject(ctx, &p) == nil {
		t.Fatal("project accepted batch")
	}
	p.Review = "auto"
	if err := db.CreateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	p.Review = "batch"
	if db.UpdateProject(ctx, &p) == nil {
		t.Fatal("project update accepted batch")
	}
	o := model.Objective{Project: p.ID, Review: "batch", Status: model.ObjectiveActive, Mode: model.ModeAuto, FreezeMode: model.FreezeFast}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	if stored, err := db.GetObjective(ctx, o.ID); err != nil || stored.Review != "batch" {
		t.Fatalf("objective: %+v %v", stored, err)
	}
	c := model.Card{Objective: o.ID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Review: "batch"}
	if db.CreateCard(ctx, &c) == nil {
		t.Fatal("card accepted batch")
	}
	c.Review = "check"
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	c.Review = "batch"
	if db.UpdateCard(ctx, &c) == nil {
		t.Fatal("card update accepted batch")
	}
}
