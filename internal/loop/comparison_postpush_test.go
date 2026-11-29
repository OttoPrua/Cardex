package loop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestAPI2ExactNoChangeNeedsSeparateConfirmation(t *testing.T) {
	f, repo, _ := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	// Both refs already point to the accepted commit before any approval.
	// Neither preparation, confirmation, nor completion may write the log.
	target := gitSHA(t, repo, "integration")
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", target)
	gitRun(t, repo, "switch", "--detach", "main")
	log := filepath.Join(repo, ".git", "logs", "refs", "heads", "main")
	before, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	f.step()
	approveComparisonFixture(t, f, pendingComparisonApproval(t, f, target, ""))
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualPrepare)) != 1 ||
		len(questionsKind(f, model.QuestionManualIntegration)) != 0 {
		t.Fatal("no-change must persist preparation before exposing a confirmation")
	}
	manual := api2FixtureArm(t, f)
	if !strings.Contains(manual.Text, "No Git integration required") || !strings.Contains(manual.Text, target) {
		t.Fatalf("incorrect no-change instructions: %q", manual.Text)
	}
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualNoChange)) != 0 {
		t.Fatal("equality finished without explicit confirmation")
	}
	if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err != nil {
		t.Fatal(err)
	}
	f.step()
	f.step()
	decisions := f.events(model.EventManualIntegrationDecision)
	if len(decisions) != 1 {
		t.Fatalf("expected one no-change decision, got %d", len(decisions))
	}
	decision, ok := model.ParseHistoricalManualDecision(decisions[0].Data)
	if !ok || decision.LandingProof != model.ManualNoChangeProofV1 || decision.Question != manual.ID {
		t.Fatalf("no-change did not have its own proof: %+v", decision)
	}
	after, err := os.ReadFile(log)
	if err != nil || string(after) != string(before) || gitSHA(t, repo, "main") != target ||
		f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualNoChange)) != 1 ||
		len(f.events(model.EventOptionalManualIntegration)) != 0 || len(f.events("merged_local")) != 0 {
		t.Fatal("no-change mutated Git, duplicated completion, or claimed a new landing")
	}
}

func TestAPI2PrimaryAdvanceNeedsFreshApprovalAndHandoff(t *testing.T) {
	f, repo, _ := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	middle := gitSHA(t, repo, "integration")
	target := changeComparisonIntegration(t, repo, "additional", "synthetic\n")
	f.step()
	parent := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, parent)
	old := api2FixtureArm(t, f)
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", middle)
	f.step()
	if q, err := f.db.GetQuestion(f.ctx, old.ID); err != nil || q.Answer != model.OptionalManualRetired {
		t.Fatalf("stale handoff still pending: %q %v", q.Answer, err)
	}
	f.step()
	newParent := pendingComparisonApproval(t, f, target, parent.ID)
	if newParent.ID == parent.ID || gitSHA(t, repo, "main") != middle || f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatal("replacement reused approval, moved primary, or skipped confirmation")
	}
	approveComparisonFixture(t, f, newParent)
	newManual := api2FixtureArm(t, f)
	if newManual.ID == old.ID || !strings.Contains(newManual.Text, "old commit "+middle) {
		t.Fatalf("replacement did not confirm the new exact ancestry edge: %q", newManual.Text)
	}
	gitRun(t, repo, "merge", "--ff-only", target)
	if _, err := api2Management(f).Answer(f.ctx, newManual.ID, "confirm"); err != nil {
		t.Fatal(err)
	}
	f.step()
	events := f.events(model.EventOptionalManualIntegration)
	if len(events) != 1 || f.objective().Status != model.ObjectiveDone {
		t.Fatal("fresh handoff failed to finish")
	}
	var got manualComparisonRecord
	if err := json.Unmarshal(events[0].Data, &got); err != nil || got.Approval != newParent.ID || got.Question != newManual.ID || got.Before != middle {
		t.Fatalf("completion did not preserve fresh authorization: %+v %v", got, err)
	}
}

func TestAPI2ManualPreparationAdvanceHoldsOnUncertainSecondObservation(t *testing.T) {
	f, repo, _ := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	middle := gitSHA(t, repo, "integration")
	target := changeComparisonIntegration(t, repo, "additional", "synthetic\n")
	f.step()
	parent := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, parent)
	f.step()
	if len(f.events(model.EventOptionalManualPrepare)) != 1 || len(questionsKind(f, model.QuestionManualIntegration)) != 0 {
		t.Fatal("expected a prepared, unarmed handoff")
	}
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", middle)
	// Supply the typed outcome of a shorter failed second observation,
	// rather than racing the independent workspace proof with a real lock.
	for _, cause := range []error{workspace.ErrOptionalRepositoryBusy, workspace.ErrOptionalRefProofAmbiguous, workspace.ErrOptionalCandidateChanged} {
		err := f.db.WithWriteTx(f.ctx, func(ctx context.Context) error {
			s, err := loadSnap(ctx, f.db, f.obj.ID)
			if err != nil {
				return err
			}
			state, err := s.manualComparisonState(ctx, f.db, parent.ID)
			if err != nil {
				return err
			}
			st := step{ctx: ctx, db: f.db, snap: s, home: f.home, now: clockFrom(ctx)}
			return st.reconcileManualPreparationAdvance(parent.ID, state.prepare, errors.Join(workspace.ErrOptionalCandidateHeld, cause))
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(f.events(comparisonGitHeld)) != 1 || len(f.events(model.EventOptionalManualArmBlocked)) != 0 ||
		len(f.events(comparisonApprovalInvalidated)) != 0 || len(questionsKind(f, model.QuestionManualIntegration)) != 0 {
		t.Fatal("uncertain second observations did not hold the unarmed preparation")
	}
	f.step()
	f.step()
	fresh := pendingComparisonApproval(t, f, target, parent.ID)
	if fresh.ID == parent.ID || len(f.events(comparisonApprovalInvalidated)) != 1 || gitSHA(t, repo, "main") != middle {
		t.Fatal("a later ordinary tick could not recover safely through fresh approval")
	}
}
