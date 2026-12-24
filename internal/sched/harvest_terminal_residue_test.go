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
		gitFileContent *string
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
			name:           "done card with dangling git pointer file",
			cardStatus:     model.CardDone,
			objStatus:      model.ObjectiveActive,
			gitFileContent: strPtr("gitdir: does-not-exist\n"),
			wantOutcome:    model.OutcomeNoOutput,
			wantExcerpt:    "worktree is not a git repository on terminal card",
		},
		{
			name:           "merged card with empty gitfile",
			cardStatus:     model.CardMerged,
			objStatus:      model.ObjectiveActive,
			gitFileContent: strPtr(""),
			wantOutcome:    model.OutcomeNoOutput,
			wantExcerpt:    "worktree is not a git repository on terminal card",
		},
		{
			name:           "failed card with malformed gitfile",
			cardStatus:     model.CardFailed,
			objStatus:      model.ObjectiveActive,
			gitFileContent: strPtr("not-a-gitdir\n"),
			wantOutcome:    model.OutcomeNoOutput,
			wantExcerpt:    "worktree is not a git repository on terminal card",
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
				if tc.gitFileContent != nil {
					if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(*tc.gitFileContent), 0o644); err != nil {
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

func TestHarvestThenAdvanceNeverRevivesTerminalCards(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name           string
		kind           model.CardKind
		status         model.CardStatus
		gitFileContent *string
	}{
		{name: "dev done residue", kind: model.KindDev, status: model.CardDone},
		{name: "dev merged residue", kind: model.KindDev, status: model.CardMerged},
		{name: "dev failed residue", kind: model.KindDev, status: model.CardFailed},
		{name: "dev canceled residue", kind: model.KindDev, status: model.CardCanceled},
		{name: "dev merged empty gitfile", kind: model.KindDev, status: model.CardMerged, gitFileContent: strPtr("")},
		{name: "review done residue", kind: model.KindReview, status: model.CardDone},
		{name: "review failed residue", kind: model.KindReview, status: model.CardFailed},
		{name: "design done residue", kind: model.KindDesign, status: model.CardDone},
		{name: "research done residue", kind: model.KindResearch, status: model.CardDone},
		{name: "repair merged residue", kind: model.KindRepair, status: model.CardMerged},
		{name: "rebase failed residue", kind: model.KindRebase, status: model.CardFailed},
		{name: "ranking done residue", kind: model.KindRanking, status: model.CardDone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			_, objID := seedRepo(t, db, repo, "true")
			seedRoutes(t, db)
			// Freeze a design node so loop.Step does not enqueue an unrelated
			// initial inventory research card during advance().
			node := model.DesignNode{
				ID:        "n-frozen",
				Objective: objID,
				Layer:     model.LayerDirection,
				Title:     "frozen",
				DocPath:   "docs/design/direction.md",
				Status:    model.NodeFrozen,
			}
			if err := db.CreateNode(ctx, &node); err != nil {
				t.Fatal(err)
			}

			card := model.Card{
				ID:        "c-term",
				Objective: objID,
				Node:      node.ID,
				Kind:      tc.kind,
				Title:     "terminal " + string(tc.kind),
				Tier:      model.TierT2,
				Channel:   "cha",
				Status:    tc.status,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}

			wt := filepath.Join(t.TempDir(), "residue-wt")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nstale residue\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.gitFileContent != nil {
				if err := os.WriteFile(filepath.Join(wt, ".git"), []byte(*tc.gitFileContent), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			exitCode := 1
			attempt := model.Attempt{
				ID:        "a-term",
				Card:      card.ID,
				Index:     0,
				Route:     model.Route{Channel: "cha", Model: "model-a"},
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

			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("harvest failed: %v", err)
			}
			if err := r.advance(ctx, db); err != nil {
				t.Fatalf("advance failed: %v", err)
			}
			// Run a second harvest + advance cycle to prove idempotency.
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("second harvest failed: %v", err)
			}
			if err := r.advance(ctx, db); err != nil {
				t.Fatalf("second advance failed: %v", err)
			}

			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != tc.status {
				t.Fatalf("terminal card revived after advance(): got status=%s (channel=%s), want %s", gotCard.Status, gotCard.Channel, tc.status)
			}
			if gotCard.Channel != "cha" {
				t.Fatalf("terminal card channel mutated: got %q, want %q", gotCard.Channel, "cha")
			}

			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotAtt.Outcome != model.OutcomeNoOutput {
				t.Fatalf("attempt outcome = %q, want %q", gotAtt.Outcome, model.OutcomeNoOutput)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			seenTypes := map[string]bool{}
			for _, ev := range events {
				seenTypes[ev.Type] = true
			}
			if !seenTypes["dev_disposed"] || !seenTypes["loop.absorbed"] {
				t.Fatalf("missing disposition markers on settled attempt: events=%+v", events)
			}

			attempts, err := db.ListAttempts(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 1 {
				t.Fatalf("expected 1 attempt, got %+v", attempts)
			}

			questions, err := db.ListQuestions(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range questions {
				if q.Scope == card.ID {
					t.Fatalf("unexpected question opened for terminal card: %+v", q)
				}
			}

			cards, err := db.ListCards(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cards {
				if c.ID != card.ID && c.Status == model.CardReady && c.Kind == model.KindReview {
					t.Fatalf("unexpected follow-up review card created: %+v", c)
				}
			}

			tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
			if err != nil {
				t.Fatal(err)
			}
			if len(tickErrs) != 0 {
				t.Fatalf("expected 0 tick_error events, got %+v", tickErrs)
			}

			pending, err := db.ListHarvestableAttempts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) != 0 {
				t.Fatalf("expected 0 pending harvestable attempts, got %+v", pending)
			}
		})
	}
}

func TestHarvestPermissionDeniedDoesNotSettleAttempt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses 0000 directory permissions")
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	for _, status := range []model.CardStatus{model.CardMerged, model.CardRunning} {
		t.Run(string(status), func(t *testing.T) {
			ctx := context.Background()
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
				Title:      "perm denied",
				Mode:       model.ModeManual,
				FreezeMode: model.FreezeSafe,
				Status:     model.ObjectiveActive,
			}); err != nil {
				t.Fatal(err)
			}
			card := model.Card{
				ID:        "c-perm",
				Objective: "o1",
				Kind:      model.KindDev,
				Title:     "perm denied card",
				Tier:      model.TierT2,
				Status:    status,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}

			parent := filepath.Join(t.TempDir(), "locked-parent")
			wt := filepath.Join(parent, "valid-wt")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /somewhere\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
			if err := os.Chmod(parent, 0o000); err != nil {
				t.Fatal(err)
			}

			exitCode := 0
			attempt := model.Attempt{
				ID:        "a-perm",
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
			if err := r.harvest(ctx, db); err == nil {
				t.Fatalf("expected permission error from harvest, got nil")
			}

			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotAtt.Outcome != "" {
				t.Fatalf("permission-denied worktree must not settle attempt: got outcome=%q excerpt=%q", gotAtt.Outcome, gotAtt.ErrorExcerpt)
			}

			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != status {
				t.Fatalf("card status mutated on permission error: got %s want %s", gotCard.Status, status)
			}

			if err := os.Chmod(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			state, err := inspectGitCheckout(wt)
			if err != nil || state != checkoutPresent {
				t.Fatalf("after restoring permissions inspectGitCheckout=%v err=%v", state, err)
			}
		})
	}
}
