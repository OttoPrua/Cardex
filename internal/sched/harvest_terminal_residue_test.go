package sched

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestHarvestTerminalCardNonGitResidueSettlesOnce(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name           string
		cardStatus     model.CardStatus
		objStatus      model.ObjectiveStatus
		danglingGit    bool
		missingDir     bool
		errClass       model.ErrorClass
		initialExcerpt string
		wantOutcome    model.Outcome
		wantExcerpt    string
	}{
		{
			name:        "merged card with residue result file and canceled objective",
			cardStatus:  model.CardMerged,
			objStatus:   model.ObjectiveCanceled,
			wantOutcome: model.OutcomeNoOutput,
			wantExcerpt: "worktree unavailable on terminal card",
		},
		{
			name:        "done card with residue result file",
			cardStatus:  model.CardDone,
			objStatus:   model.ObjectiveActive,
			wantOutcome: model.OutcomeNoOutput,
			wantExcerpt: "worktree unavailable on terminal card",
		},
		{
			name:           "canceled card with residue result file preserves launch_failed and excerpt",
			cardStatus:     model.CardCanceled,
			objStatus:      model.ObjectiveCanceled,
			errClass:       model.ErrorLaunchFailed,
			initialExcerpt: "pre-existing launch failure excerpt",
			wantOutcome:    model.OutcomeLaunchFailed,
			wantExcerpt:    "pre-existing launch failure excerpt",
		},
		{
			name:        "merged card preserves subscription_exhausted class",
			cardStatus:  model.CardMerged,
			objStatus:   model.ObjectiveActive,
			errClass:    model.ErrorSubscriptionExhausted,
			wantOutcome: model.OutcomeSubscriptionExhausted,
			wantExcerpt: "worktree unavailable on terminal card",
		},
		{
			name:        "merged card with missing worktree directory",
			cardStatus:  model.CardMerged,
			objStatus:   model.ObjectiveActive,
			missingDir:  true,
			wantOutcome: model.OutcomeNoOutput,
			wantExcerpt: "worktree unavailable on terminal card",
		},
		{
			name:        "done card with dangling git pointer file",
			cardStatus:  model.CardDone,
			objStatus:   model.ObjectiveActive,
			danglingGit: true,
			wantOutcome: model.OutcomeNoOutput,
			wantExcerpt: "worktree is not a git repository on terminal card",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home := t.TempDir()
			db, err := store.Open(filepath.Join(home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			repo := t.TempDir()
			if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: repo}); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateObjective(ctx, &model.Objective{
				ID:         "o1",
				Project:    "p1",
				Title:      "terminal residue",
				Mode:       model.ModeAuto,
				FreezeMode: model.FreezeSafe,
				Status:     tc.objStatus,
			}); err != nil {
				t.Fatal(err)
			}
			card := model.Card{
				ID:        "c-term",
				Objective: "o1",
				Kind:      model.KindDev,
				Title:     "terminal card",
				Tier:      model.TierT2,
				Status:    tc.cardStatus,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}

			wt := filepath.Join(t.TempDir(), "residue-wt")
			if !tc.missingDir {
				if err := os.MkdirAll(wt, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if tc.danglingGit {
					if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+filepath.Join(wt, "does-not-exist")+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}

			exitCode := 1
			attempt := model.Attempt{
				ID:           "a-term",
				Card:         card.ID,
				Index:        0,
				Worktree:     wt,
				Exit:         &exitCode,
				StartedAt:    now.Add(-time.Minute),
				EndedAt:      now,
				ErrorClass:   tc.errClass,
				ErrorExcerpt: tc.initialExcerpt,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}

			r := New(home)
			r.Now = func() time.Time { return now }
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("first harvest returned error: %v", err)
			}

			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != tc.cardStatus {
				t.Fatalf("card status changed: got %s want %s", gotCard.Status, tc.cardStatus)
			}

			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotAtt.Outcome != tc.wantOutcome {
				t.Fatalf("attempt outcome = %q, want %q", gotAtt.Outcome, tc.wantOutcome)
			}
			if gotAtt.ErrorExcerpt != tc.wantExcerpt {
				t.Fatalf("attempt excerpt = %q, want %q", gotAtt.ErrorExcerpt, tc.wantExcerpt)
			}

			tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
			if err != nil {
				t.Fatal(err)
			}
			if len(tickErrs) != 0 {
				t.Fatalf("expected no tick_error events, got %+v", tickErrs)
			}

			pending, err := db.ListHarvestableAttempts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) != 0 {
				t.Fatalf("expected 0 pending harvestable attempts, got %+v", pending)
			}

			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("second harvest returned error: %v", err)
			}
			tickErrs, err = db.ListEventsByTypes(ctx, model.EventTickError)
			if err != nil {
				t.Fatal(err)
			}
			if len(tickErrs) != 0 {
				t.Fatalf("expected no tick_error events on second sweep, got %+v", tickErrs)
			}
		})
	}
}

func TestHarvestNonTerminalNonGitResidueStillReportsTickError(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID:         "o1",
		Project:    "p1",
		Title:      "active card",
		Mode:       model.ModeManual,
		FreezeMode: model.FreezeSafe,
		Status:     model.ObjectiveActive,
	}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID:        "c-running",
		Objective: "o1",
		Kind:      model.KindDev,
		Title:     "running card",
		Tier:      model.TierT2,
		Status:    model.CardRunning,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}

	wt := filepath.Join(t.TempDir(), "non-git-wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\npartial\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	exitCode := 1
	attempt := model.Attempt{
		ID:        "a-running",
		Card:      card.ID,
		Index:     0,
		Worktree:  wt,
		Exit:      &exitCode,
		StartedAt: now.Add(-time.Minute),
		EndedAt:   now,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	r.Now = func() time.Time { return now }
	err = r.harvest(ctx, db)
	if err == nil || !strings.Contains(err.Error(), "kind=not_repository") {
		t.Fatalf("expected not_repository harvest error for non-terminal card, got %v", err)
	}

	gotCard, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotCard.Status != model.CardRunning {
		t.Fatalf("running card status changed unexpectedly: %s", gotCard.Status)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome != "" {
		t.Fatalf("non-terminal attempt should remain unconsumed, got outcome=%q", gotAtt.Outcome)
	}
	tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickErrs) != 1 {
		t.Fatalf("expected 1 tick_error event, got %+v", tickErrs)
	}
}

func TestHarvestCanceledCardWithValidWorktreeUsesDispose(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")

	card := model.Card{
		ID:        "c-cancel-valid",
		Objective: obj,
		Kind:      model.KindDev,
		Title:     "canceled with valid repo",
		Tier:      model.TierT2,
		Status:    model.CardCanceled,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	attempt := model.Attempt{
		ID:         "a-cancel-valid",
		Card:       card.ID,
		Index:      0,
		Worktree:   repo,
		BaseCommit: rev(t, repo, "HEAD"),
		Exit:       &exitCode,
		StartedAt:  time.Now().UTC().Add(-time.Minute),
		EndedAt:    time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("harvest valid canceled card failed: %v", err)
	}

	gotCard, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotCard.Status != model.CardCanceled {
		t.Fatalf("canceled card revived: %+v", gotCard)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome == "" {
		t.Fatalf("attempt was not settled: %+v", gotAtt)
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	disposed := false
	for _, ev := range events {
		if ev.Type == "dev_disposed" {
			disposed = true
			break
		}
	}
	if !disposed {
		t.Fatalf("expected valid-worktree canceled card to flow through Dispose (dev_disposed), events=%+v", events)
	}
	pending, err := db.ListHarvestableAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected 0 pending attempts, got %+v", pending)
	}
}
