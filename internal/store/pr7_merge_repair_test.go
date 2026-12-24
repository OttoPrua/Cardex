package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR7EnsureMergeRepairFollowGuardsParentStatus(t *testing.T) {
	for _, status := range []model.CardStatus{
		model.CardCanceled,
		model.CardFailed,
		model.CardPaused,
		model.CardMerged,
		model.CardNeedsInput,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "g", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
				t.Fatal(err)
			}
			parent := model.Card{
				ID: "parent", Objective: "o", Kind: model.KindDev, Title: "parent",
				Tier: model.TierT2, Status: status,
			}
			if err := db.CreateCard(ctx, &parent); err != nil {
				t.Fatal(err)
			}
			follow := model.Card{
				ID: "rp-parent", Objective: "o", Kind: model.KindRepair, Title: "rp",
				Tier: model.TierT2, Status: model.CardReady, Deps: []string{"parent"},
			}
			if err := db.EnsureMergeRepairFollow(ctx, follow); err != nil {
				t.Fatal(err)
			}
			gotParent, err := db.GetCard(ctx, "parent")
			if err != nil {
				t.Fatal(err)
			}
			if gotParent.Status != status {
				t.Fatalf("parent status overwritten: got %s, want %s", gotParent.Status, status)
			}
			if _, err := db.GetCard(ctx, "rp-parent"); err == nil {
				t.Fatalf("child card should not be spawned when parent status is %s", status)
			}
		})
	}
}

func TestPR7KeepMergeRepairStoppedGuardsParentStatus(t *testing.T) {
	for _, status := range []model.CardStatus{
		model.CardCanceled,
		model.CardFailed,
		model.CardPaused,
		model.CardMerged,
	} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
			db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "g", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
				t.Fatal(err)
			}
			parent := model.Card{
				ID: "parent", Objective: "o", Kind: model.KindRepair, Title: "parent",
				Tier: model.TierT2, Status: status,
			}
			if err := db.CreateCard(ctx, &parent); err != nil {
				t.Fatal(err)
			}
			follow := model.Card{
				ID: "rp-parent", Objective: "o", Kind: model.KindRepair, Title: "rp",
				Tier: model.TierT2, Status: model.CardReady, Deps: []string{"parent"},
			}
			if err := db.StopUnchangedMergeRepair(ctx, follow, 2); err != nil {
				t.Fatal(err)
			}
			gotParent, err := db.GetCard(ctx, "parent")
			if err != nil {
				t.Fatal(err)
			}
			if gotParent.Status != status {
				t.Fatalf("parent status overwritten by StopUnchangedMergeRepair: got %s, want %s", gotParent.Status, status)
			}
			q := model.Question{ID: "q-test", Objective: "o", Scope: "parent"}
			if err := db.keepMergeRepairStopped(ctx, parent, q); err != nil {
				t.Fatal(err)
			}
			gotParent, err = db.GetCard(ctx, "parent")
			if err != nil {
				t.Fatal(err)
			}
			if gotParent.Status != status {
				t.Fatalf("parent status overwritten by keepMergeRepairStopped: got %s, want %s", gotParent.Status, status)
			}
		})
	}
}
