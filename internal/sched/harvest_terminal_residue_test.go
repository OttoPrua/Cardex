package sched

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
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
			wantExcerpt:    "worktree unavailable on terminal card",
		},
		{
			name:           "merged card with empty gitfile",
			cardStatus:     model.CardMerged,
			objStatus:      model.ObjectiveActive,
			gitFileContent: strPtr(""),
			wantOutcome:    model.OutcomeNoOutput,
			wantExcerpt:    "worktree unavailable on terminal card",
		},
		{
			name:           "failed card with malformed gitfile",
			cardStatus:     model.CardFailed,
			objStatus:      model.ObjectiveActive,
			gitFileContent: strPtr("not-a-gitdir\n"),
			wantOutcome:    model.OutcomeNoOutput,
			wantExcerpt:    "worktree unavailable on terminal card",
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
	kinds := []model.CardKind{
		model.KindDev, model.KindReview, model.KindDesign, model.KindResearch,
		model.KindRepair, model.KindRebase, model.KindRanking, model.KindPlan,
		model.KindReplan, model.KindSpike, model.KindNormalize,
	}
	statuses := []model.CardStatus{
		model.CardDone, model.CardMerged, model.CardFailed, model.CardCanceled,
	}
	type caseSpec struct {
		name           string
		kind           model.CardKind
		status         model.CardStatus
		gitFileContent *string
	}
	var cases []caseSpec
	for _, kind := range kinds {
		for _, status := range statuses {
			cases = append(cases, caseSpec{
				name:   string(kind) + "/" + string(status) + "/residue",
				kind:   kind,
				status: status,
			})
		}
	}
	cases = append(cases,
		caseSpec{name: "dev/merged/empty_gitfile", kind: model.KindDev, status: model.CardMerged, gitFileContent: strPtr("")},
		caseSpec{name: "dev/failed/garbage_gitfile", kind: model.KindDev, status: model.CardFailed, gitFileContent: strPtr("not-a-gitdir\n")},
		caseSpec{name: "dev/done/dangling_gitdir", kind: model.KindDev, status: model.CardDone, gitFileContent: strPtr("gitdir: does-not-exist\n")},
	)

	explicitBudget := model.Budget{SoftTokens: 1000, HardTokens: 2000}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			_, objID := seedRepo(t, db, repo, "true")
			seedRoutes(t, db)

			// Explicitly enable ModeAuto so advance() actually runs productionEngine
			// (loop.New(...).Step + loop.DevStep -> disposeAll).
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			obj.Mode = model.ModeAuto
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			objCheck, err := db.GetObjective(ctx, objID)
			if err != nil || objCheck.Mode != model.ModeAuto {
				t.Fatalf("objective mode = %s, want %s (err=%v)", objCheck.Mode, model.ModeAuto, err)
			}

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

			// Target card has an unharvested non-Git residue attempt; control card
			// has identical metadata and no unharvested attempt so pre-existing
			// loop.Step normalizations (e.g. merged research/spike -> done) can be
			// verified directly against control.
			target := model.Card{
				ID:        "c-target",
				Objective: objID,
				Node:      node.ID,
				Kind:      tc.kind,
				Title:     "target " + string(tc.kind),
				Tier:      model.TierT2,
				Channel:   "cha",
				Status:    tc.status,
				Budget:    explicitBudget,
			}
			control := model.Card{
				ID:        "c-control",
				Objective: objID,
				Node:      node.ID,
				Kind:      tc.kind,
				Title:     "control " + string(tc.kind),
				Tier:      model.TierT2,
				Channel:   "cha",
				Status:    tc.status,
				Budget:    explicitBudget,
			}
			// Probe card has empty budget so we can assert DevStep.fillCardBudgets
			// actually executed during advance().
			probe := model.Card{
				ID:        "c-advance-probe",
				Objective: objID,
				Node:      node.ID,
				Kind:      model.KindDev,
				Title:     "advance probe",
				Tier:      model.TierT2,
				Status:    model.CardDone,
			}
			for _, c := range []*model.Card{&target, &control, &probe} {
				if err := db.CreateCard(ctx, c); err != nil {
					t.Fatal(err)
				}
			}
			// Mark control (which has no attempts) as already absorbed so it models
			// a genuinely completed terminal card for design/plan/replan kinds while
			// still exercising attempt-independent loop.Step normalizations (e.g.
			// design.go:95 normalizing merged research/spike to done).
			if err := db.AppendEvent(ctx, &model.Event{
				TS:     now,
				Entity: "card:" + control.ID,
				Type:   "loop.absorbed",
				Data:   []byte(`{}`),
			}); err != nil {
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
				ID:        "a-target",
				Card:      target.ID,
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
			// Ensure harvest itself did not prematurely write loop.unanswered.
			harvestEvents, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range harvestEvents {
				if ev.Type == "loop.unanswered" {
					t.Fatalf("harvest wrote premature loop.unanswered on %s", tc.name)
				}
			}

			if err := r.advance(ctx, db); err != nil {
				t.Fatalf("advance failed: %v", err)
			}
			// Second sweep confirms full idempotency.
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("second harvest failed: %v", err)
			}
			if err := r.advance(ctx, db); err != nil {
				t.Fatalf("second advance failed: %v", err)
			}

			gotProbe, err := db.GetCard(ctx, probe.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotProbe.Budget.SoftTokens == 0 && gotProbe.Budget.HardTokens == 0 {
				t.Fatal("advance() did not execute DevStep (probe card budget remained zero)")
			}

			gotTarget, err := db.GetCard(ctx, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			gotControl, err := db.GetCard(ctx, control.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !isTerminalCardStatus(gotTarget.Status) {
				t.Fatalf("terminal card revived to non-terminal status=%s (channel=%s wait=%q)", gotTarget.Status, gotTarget.Channel, gotTarget.WaitReason)
			}
			if gotTarget.Status != gotControl.Status {
				t.Fatalf("target status=%s diverged from control status=%s (initial=%s)", gotTarget.Status, gotControl.Status, tc.status)
			}
			if gotTarget.Channel != "cha" || gotTarget.ReworkCount != 0 || gotTarget.WaitReason != "" {
				t.Fatalf("target card mutated: %+v", gotTarget)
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

			attempts, err := db.ListAttempts(ctx, target.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 1 {
				t.Fatalf("expected 1 attempt on target card, got %+v", attempts)
			}

			questions, err := db.ListQuestions(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range questions {
				if q.Scope == target.ID {
					t.Fatalf("unexpected question opened for terminal card: %+v", q)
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

func TestHarvestFailedResearchTransitionsLinkedQuestionOnAdvance(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	runFixture := func(t *testing.T, status model.CardStatus, initialQ model.OpenQuestionStatus, withResidueAttempt bool) model.OpenQuestionStatus {
		t.Helper()
		ctx := context.Background()
		home, db, repo := newHome(t)
		_, objID := seedRepo(t, db, repo, "true")
		seedRoutes(t, db)

		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		obj.Mode = model.ModeAuto
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}

		node := model.DesignNode{
			ID:        "n-draft",
			Objective: objID,
			Layer:     model.LayerDirection,
			Title:     "drafting node",
			DocPath:   "docs/design/direction.md",
			Status:    model.NodeDrafting,
			OpenQuestions: model.OpenQuestionList{{
				ID:     "Q1",
				Type:   model.OQFact,
				Status: initialQ,
				Text:   "check constraint",
			}},
		}
		if err := db.CreateNode(ctx, &node); err != nil {
			t.Fatal(err)
		}

		card := model.Card{
			ID:        "c-res",
			Objective: objID,
			Node:      node.ID,
			Kind:      model.KindResearch,
			Title:     "research Q1",
			Body:      "- Q1: check constraint\n",
			Tier:      model.TierT3,
			Channel:   "cha",
			Status:    status,
			Budget:    model.Budget{SoftTokens: 1000, HardTokens: 2000},
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS:     now,
			Entity: "card:" + card.ID,
			Type:   "loop.research",
			Data:   []byte(`["Q1"]`),
		}); err != nil {
			t.Fatal(err)
		}

		if withResidueAttempt {
			wt := filepath.Join(t.TempDir(), "res-residue")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\npartial\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			exitCode := 1
			att := model.Attempt{
				ID:        "a-res",
				Card:      card.ID,
				Index:     0,
				Route:     model.Route{Channel: "cha", Model: "model-a"},
				Worktree:  wt,
				Exit:      &exitCode,
				StartedAt: now.Add(-time.Minute),
				EndedAt:   now,
			}
			if err := db.CreateAttempt(ctx, &att); err != nil {
				t.Fatal(err)
			}
		}

		r := New(home)
		r.Now = func() time.Time { return now }
		if err := r.harvest(ctx, db); err != nil {
			t.Fatalf("harvest failed: %v", err)
		}
		if err := r.advance(ctx, db); err != nil {
			t.Fatalf("advance failed: %v", err)
		}

		gotCard, err := db.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotCard.Status != status {
			t.Fatalf("research card status changed: got %s want %s", gotCard.Status, status)
		}
		gotNode, err := db.GetNode(ctx, node.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotNode.OpenQuestions) != 1 {
			t.Fatalf("open questions = %+v", gotNode.OpenQuestions)
		}
		return gotNode.OpenQuestions[0].Status
	}

	t.Run("failed research with residue attempt transitions linked researching question to unanswered", func(t *testing.T) {
		gotTarget := runFixture(t, model.CardFailed, model.OQResearching, true)
		gotControl := runFixture(t, model.CardFailed, model.OQResearching, false)
		if gotTarget != model.OQUnanswered || gotControl != model.OQUnanswered {
			t.Fatalf("Q1 status target=%s control=%s, want both %s", gotTarget, gotControl, model.OQUnanswered)
		}
	})

	t.Run("done research with answered question stays answered", func(t *testing.T) {
		gotTarget := runFixture(t, model.CardDone, model.OQAnswered, true)
		if gotTarget != model.OQAnswered {
			t.Fatalf("Q1 status = %s, want %s", gotTarget, model.OQAnswered)
		}
	})
}

func TestCaptureFailureTerminalLostHostInvalidCheckoutSettles(t *testing.T) {
	for _, status := range []model.CardStatus{model.CardCanceled, model.CardMerged} {
		for _, corrupt := range []bool{false, true} {
			name := string(status) + "/missing-git"
			if corrupt {
				name = string(status) + "/corrupt-gitfile"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				home, db, repo := newHome(t)
				t.Setenv("CARDEX_HOME", home)
				t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
				_, obj := seedRepo(t, db, repo, "true")
				card := model.Card{
					ID: "c-terminal-lost", Objective: obj, Kind: model.KindDev,
					Title: "terminal lost host", Tier: model.TierT2, Status: status,
				}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				wt := filepath.Join(repo, "nested-checkout")
				if err := os.MkdirAll(wt, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if corrupt {
					if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: missing-metadata\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				exit := 0
				attempt := model.Attempt{
					ID: "a-terminal-lost", Card: card.ID, Worktree: wt,
					BaseCommit: rev(t, repo, "HEAD"), Exit: &exit,
					StartedAt: time.Now().Add(-time.Minute).UTC(), EndedAt: time.Now().UTC(),
				}
				if err := db.CreateAttempt(ctx, &attempt); err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "host_lost", Data: []byte(`{}`)}); err != nil {
					t.Fatal(err)
				}

				r := New(home)
				for i := 0; i < 2; i++ {
					if err := r.harvest(ctx, db); err != nil {
						t.Fatalf("harvest %d returned error for invalid terminal checkout: %v", i+1, err)
					}
				}
				gotAttempt := mustAttempt(t, db, attempt.ID)
				if gotAttempt.Outcome != model.OutcomeNoOutput || !strings.Contains(gotAttempt.ErrorExcerpt, "worktree unavailable on terminal card") {
					t.Fatalf("attempt = %+v, want terminal unavailable settlement", gotAttempt)
				}
				if gotCard := mustCard(t, db, card.ID); gotCard.Status != status {
					t.Fatalf("card status = %s, want %s", gotCard.Status, status)
				}
				pending, err := db.ListHarvestableAttempts(ctx)
				if err != nil || len(pending) != 0 {
					t.Fatalf("pending attempts = %+v, err=%v", pending, err)
				}
				tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
				if err != nil || len(tickErrs) != 0 {
					t.Fatalf("tick errors = %+v, err=%v", tickErrs, err)
				}
			})
		}
	}
}

func TestHarvestPermissionAndNestedGitfileErrorsDoNotSettle(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	seedAttempt := func(t *testing.T, status model.CardStatus, repoPath, worktree, base string) (string, *store.Store, model.Card, model.Attempt) {
		t.Helper()
		ctx := context.Background()
		home := t.TempDir()
		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: repoPath}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateObjective(ctx, &model.Objective{
			ID:         "o1",
			Project:    "p1",
			Title:      "probe",
			Mode:       model.ModeManual,
			FreezeMode: model.FreezeSafe,
			Status:     model.ObjectiveActive,
		}); err != nil {
			t.Fatal(err)
		}
		card := model.Card{
			ID:        "c-probe",
			Objective: "o1",
			Kind:      model.KindDev,
			Title:     "probe card",
			Tier:      model.TierT2,
			Status:    status,
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		exitCode := 0
		attempt := model.Attempt{
			ID:         "a-probe",
			Card:       card.ID,
			Index:      0,
			Worktree:   worktree,
			BaseCommit: base,
			Exit:       &exitCode,
			StartedAt:  now.Add(-time.Minute),
			EndedAt:    now,
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		return home, db, card, attempt
	}

	assertNotSettled := func(t *testing.T, home string, db *store.Store, card model.Card, attempt model.Attempt) {
		t.Helper()
		ctx := context.Background()
		r := New(home)
		r.Now = func() time.Time { return now }
		if err := r.harvest(ctx, db); err == nil {
			t.Fatalf("expected harvest to return an error and keep attempt pending, got nil")
		}
		gotAtt, err := db.GetAttempt(ctx, attempt.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotAtt.Outcome != "" {
			t.Fatalf("attempt must remain unsettled, got outcome=%q excerpt=%q", gotAtt.Outcome, gotAtt.ErrorExcerpt)
		}
		gotCard, err := db.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotCard.Status != card.Status {
			t.Fatalf("card status changed: got %s want %s", gotCard.Status, card.Status)
		}
		summaryPath := harvest.SummaryPath(home, attempt)
		if _, err := os.Stat(summaryPath); !os.IsNotExist(err) {
			t.Fatalf("unexpected summary.json written at %s (stat err=%v)", summaryPath, err)
		}
	}

	initRepo := func(t *testing.T, dir string) string {
		t.Helper()
		runGit := func(args ...string) string {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGit("init", "-q")
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit("add", "README.md")
		runGit("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "init")
		return runGit("rev-parse", "HEAD")
	}

	t.Run("valid parent repo with malformed nested submodule gitfile does not settle", func(t *testing.T) {
		subDir := filepath.Join(t.TempDir(), "sub")
		initRepo(t, subDir)
		repoDir := filepath.Join(t.TempDir(), "parent")
		initRepo(t, repoDir)
		runParent := func(args ...string) string {
			cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v failed: %v\n%s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		runParent("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always", "submodule", "add", "-q", subDir, "nested")
		runParent("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "add submodule")
		base := runParent("rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(repoDir, "nested", ".git"), []byte("bad-nested-gitfile\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		home, db, card, attempt := seedAttempt(t, model.CardMerged, repoDir, repoDir, base)
		assertNotSettled(t, home, db, card, attempt)
	})

	t.Run("permission denied on worktree and git internals does not settle", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows chmod 000 does not deny directory access")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0000 directory permissions")
		}

		for _, status := range []model.CardStatus{model.CardMerged, model.CardRunning} {
			t.Run("locked parent dir/"+string(status), func(t *testing.T) {
				parent := filepath.Join(t.TempDir(), "locked-parent")
				wt := filepath.Join(parent, "repo")
				base := initRepo(t, wt)
				t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
				if err := os.Chmod(parent, 0o000); err != nil {
					t.Fatal(err)
				}
				home, db, card, attempt := seedAttempt(t, status, wt, wt, base)
				assertNotSettled(t, home, db, card, attempt)
			})
		}

		for _, rel := range []string{".git", filepath.Join(".git", "objects"), filepath.Join(".git", "refs")} {
			t.Run("chmod 000 on "+rel, func(t *testing.T) {
				repoDir := filepath.Join(t.TempDir(), "repo")
				base := initRepo(t, repoDir)
				locked := filepath.Join(repoDir, rel)
				t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
				if err := os.Chmod(locked, 0o000); err != nil {
					t.Fatal(err)
				}
				home, db, card, attempt := seedAttempt(t, model.CardMerged, repoDir, repoDir, base)
				assertNotSettled(t, home, db, card, attempt)
			})
		}

		t.Run("chmod 000 on linked worktree metadata dir", func(t *testing.T) {
			repoDir := filepath.Join(t.TempDir(), "main-repo")
			base := initRepo(t, repoDir)
			wtDir := filepath.Join(t.TempDir(), "linked-wt")
			cmd := exec.Command("git", "-C", repoDir, "worktree", "add", "--detach", wtDir, "HEAD")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git worktree add failed: %v\n%s", err, out)
			}
			rawGitfile, err := os.ReadFile(filepath.Join(wtDir, ".git"))
			if err != nil {
				t.Fatal(err)
			}
			metaDir, ok := parseGitDirPointer(rawGitfile)
			if !ok {
				t.Fatalf("unexpected linked worktree .git: %q", string(rawGitfile))
			}
			if !filepath.IsAbs(metaDir) {
				metaDir = filepath.Join(wtDir, metaDir)
			}
			t.Cleanup(func() { _ = os.Chmod(metaDir, 0o755) })
			if err := os.Chmod(metaDir, 0o000); err != nil {
				t.Fatal(err)
			}
			home, db, card, attempt := seedAttempt(t, model.CardMerged, repoDir, wtDir, base)
			assertNotSettled(t, home, db, card, attempt)
		})
	})

	t.Run("parseGitDirPointer matches git whitespace rules", func(t *testing.T) {
		t.Run("missing space after gitdir colon settles cleanly on terminal card", func(t *testing.T) {
			ctx := context.Background()
			realRepo := filepath.Join(t.TempDir(), "real-repo")
			initRepo(t, realRepo)
			wt := filepath.Join(t.TempDir(), "no-space-gitfile")
			if err := os.MkdirAll(wt, 0o755); err != nil {
				t.Fatal(err)
			}
			// Real target exists, but missing the mandatory space after "gitdir:".
			if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir:"+filepath.Join(realRepo, ".git")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("git", "-C", wt, "rev-parse", "--is-inside-work-tree").CombinedOutput(); err == nil {
				t.Fatalf("expected git to reject missing space after gitdir:, got %q", string(out))
			}
			state, err := inspectGitCheckout(wt)
			if err != nil || state != checkoutMissing {
				t.Fatalf("inspectGitCheckout = (%v, %v), want (checkoutMissing, nil)", state, err)
			}

			home, db, card, attempt := seedAttempt(t, model.CardMerged, realRepo, wt, "")
			r := New(home)
			r.Now = func() time.Time { return now }
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("harvest failed: %v", err)
			}
			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotAtt.Outcome != model.OutcomeNoOutput {
				t.Fatalf("attempt outcome = %q, want %q", gotAtt.Outcome, model.OutcomeNoOutput)
			}
			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != model.CardMerged {
				t.Fatalf("card status = %s, want %s", gotCard.Status, model.CardMerged)
			}
			tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
			if err != nil || len(tickErrs) != 0 {
				t.Fatalf("expected 0 tick_error events, got %+v err=%v", tickErrs, err)
			}
			pending, err := db.ListHarvestableAttempts(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatalf("expected 0 pending attempts, got %+v err=%v", pending, err)
			}
		})

		t.Run("separate-git-dir with trailing space is valid checkoutPresent and not settled as unavailable", func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows paths do not preserve a trailing space in a directory name")
			}
			ctx := context.Background()
			parent := t.TempDir()
			metaDir := filepath.Join(parent, "meta ")
			wt := filepath.Join(parent, "wt-trail")
			cmd := exec.Command("git", "init", "-q", "--separate-git-dir="+metaDir, wt)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git init --separate-git-dir failed: %v\n%s", err, out)
			}
			if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"add", "README.md"},
				{"-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "init"},
			} {
				if out, err := exec.Command("git", append([]string{"-C", wt}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v failed: %v\n%s", args, err, out)
				}
			}
			out, err := exec.Command("git", "-C", wt, "rev-parse", "--is-inside-work-tree").CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "true" {
				t.Fatalf("git rev-parse --is-inside-work-tree = %q, err=%v", string(out), err)
			}
			baseOut, err := exec.Command("git", "-C", wt, "rev-parse", "HEAD").CombinedOutput()
			if err != nil {
				t.Fatalf("git rev-parse HEAD failed: %v\n%s", err, baseOut)
			}
			base := strings.TrimSpace(string(baseOut))

			state, err := inspectGitCheckout(wt)
			if err != nil || state != checkoutPresent {
				t.Fatalf("inspectGitCheckout = (%v, %v), want (checkoutPresent, nil)", state, err)
			}

			// Harvest on a canceled card with this valid checkout flows through
			// normal harvest/Dispose rather than the unavailable-worktree shortcut.
			home, db, card, attempt := seedAttempt(t, model.CardCanceled, wt, wt, base)
			r := New(home)
			r.Now = func() time.Time { return now }
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("harvest valid trailing-space gitdir failed: %v", err)
			}
			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(gotAtt.ErrorExcerpt, "worktree unavailable") {
				t.Fatalf("valid trailing-space gitdir was mistakenly treated as unavailable: %+v", gotAtt)
			}
			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != model.CardCanceled {
				t.Fatalf("card status = %s, want %s", gotCard.Status, model.CardCanceled)
			}
		})
	})
}
