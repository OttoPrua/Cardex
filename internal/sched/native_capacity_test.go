package sched

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestPendingNativeLauncherReservesChannelWithoutDispatchSuccess(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retained bool
	}{{"retained resume", true}, {"fresh preparation", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home, db, repo := newHome(t)
			writeEmptySchedules(t, home)
			projectID, obj := seedRepo(t, db, repo, "true")
			seedRoutes(t, db)
			ch, err := db.GetChannel(ctx, "cha")
			if err != nil {
				t.Fatal(err)
			}
			ch.Concurrency = 1
			if err := db.UpdateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			alternate, err := db.GetChannel(ctx, "chb")
			if err != nil {
				t.Fatal(err)
			}
			alternate.Health = model.HealthDegraded
			if err := db.UpdateChannel(ctx, &alternate); err != nil {
				t.Fatal(err)
			}
			// The competing card takes ordinary admission through the single
			// eligible channel, not the intentional manual-pin override.
			cards := []model.Card{
				{ID: "a", Objective: obj, Kind: model.KindDev, Title: "first", Tier: model.TierT2, Status: model.CardReady, Channel: "cha", Model: "model-a"},
				{ID: "b", Objective: obj, Kind: model.KindDev, Title: "next", Tier: model.TierT2, Status: model.CardReady},
			}
			for i := range cards {
				if err := db.CreateCard(ctx, &cards[i]); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			if tc.retained {
				project, err := db.GetProject(ctx, projectID)
				if err != nil {
					t.Fatal(err)
				}
				g := workspace.Git{}
				wt, err := g.Create(ctx, workspace.CreateRequest{RepoPath: repo, WorktreeRoot: project.WorktreeRoot,
					IntegrationBranch: "main", ObjectiveID: obj, CardID: cards[0].ID, AttemptID: "prepared"})
				if err != nil {
					t.Fatal(err)
				}
				a := model.Attempt{ID: "prepared", Card: cards[0].ID, Index: 1, StartedAt: now,
					Route: model.Route{Channel: "cha", Model: "model-a"}, Worktree: wt.Path, Branch: wt.Branch, BaseCommit: wt.BaseCommit}
				if err := db.CreateAttempt(ctx, &a); err != nil {
					t.Fatal(err)
				}
				if err := db.RecordAttemptPreparationWithCheckout(ctx, a, &model.RetainedCheckoutReceipt{Repository: g.RetainedRepositoryID(ctx, repo), Branch: wt.Branch, Tip: wt.BaseCommit, Retry: true}); err != nil {
					t.Fatal(err)
				}
			}

			exitFirst := make(chan struct{})
			defer close(exitFirst)
			r := New(home)
			r.Now = func() time.Time { return now.Add(time.Minute) }
			r.Prompt = func(context.Context, prompt.Input) (string, error) { return "fixture", nil }
			var firstID string
			spawns := 0
			r.spawnNative = func(ctx context.Context, _, id, _ string) (int, <-chan struct{}, error) {
				spawns++
				a, err := db.GetAttempt(ctx, id)
				if err != nil {
					return 0, nil, err
				}
				if a.Card == cards[0].ID {
					firstID = id
					return 638, exitFirst, nil // Local child is pending; no host claim.
				}
				t.Errorf("attempt %s was prepared despite the held channel", a.Card)
				exited := make(chan struct{})
				close(exited)
				return 639, exited, nil
			}
			for pass := 1; pass <= 2; pass++ {
				used, err := r.dispatch(ctx, db)
				if err != nil || used["cha"] || spawns != 1 || firstID == "" || !r.nativeLaunchPending(firstID) {
					t.Fatalf("pass %d treated pending capacity as a start or lost reservation: used=%v spawns=%d id=%q err=%v", pass, used, spawns, firstID, err)
				}
				first, err := db.GetAttempt(ctx, firstID)
				if err != nil || first.PID != 0 || first.Outcome != "" || !first.EndedAt.IsZero() {
					t.Fatalf("pending launcher modified durable execution state: %+v err=%v", first, err)
				}
				rows, err := db.ListAttempts(ctx, cards[1].ID)
				if err != nil || len(rows) != 0 {
					t.Fatalf("pass %d used the channel while pending: %+v err=%v", pass, rows, err)
				}
			}
		})
	}
}
