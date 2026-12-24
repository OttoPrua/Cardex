package sched

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR9IdleTickEarlyExit(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "Done", Status: model.CardDone}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	r.Now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	if err := r.tickWithStore(ctx, db, false); err != nil {
		t.Fatalf("idle tickWithStore: %v", err)
	}
}

func BenchmarkPR9IdleTick(b *testing.B) {
	ctx := context.Background()
	home := b.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveDone}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c_hist", Objective: "o1", Kind: model.KindDev, Title: "Hist", Status: model.CardDone}); err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC().Add(-48 * time.Hour)
	exit0 := 0
	for i := 0; i < 10000; i++ {
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID:        fmt.Sprintf("a_hist_%05d", i),
			Card:      "c_hist",
			Index:     i + 1,
			Route:     model.Route{Channel: "ch1", Model: "m1"},
			StartedAt: now,
			EndedAt:   now.Add(time.Minute),
			Exit:      &exit0,
			Outcome:   model.OutcomePassed,
		}); err != nil {
			b.Fatal(err)
		}
	}

	r := New(home)
	r.Now = func() time.Time { return time.Now().UTC() }
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := r.tickWithStore(ctx, db, false); err != nil {
			b.Fatalf("tickWithStore: %v", err)
		}
	}
}
