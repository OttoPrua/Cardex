package sched

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR3HostStartFailureMissingWorktree(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "t", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateNode(ctx, &model.DesignNode{ID: "n", Objective: "o", Layer: model.LayerDetail, Status: model.NodeFrozen}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o", Node: "n", Kind: model.KindDev, Status: model.CardRunning}); err != nil {
		t.Fatal(err)
	}
	exitCode := 127
	att := model.Attempt{
		ID:           "a1",
		Card:         "c1",
		Index:        0,
		Worktree:     filepath.Join(home, "missing-wt"),
		Exit:         &exitCode,
		ErrorClass:   model.ErrorLaunchFailed,
		ErrorExcerpt: "exec not found",
		EndedAt:      time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &att); err != nil {
		t.Fatal(err)
	}

	var got harvest.Result
	r := New(home)
	r.Dispose = func(ctx context.Context, card *model.Card, res harvest.Result) error {
		got = res
		return nil
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	if got.Outcome != model.OutcomeLaunchFailed || got.ErrorClass != model.ErrorLaunchFailed {
		t.Fatalf("got harvest result %+v, want launch_failed", got)
	}
}
