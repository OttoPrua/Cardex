package harvest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestStrictReviewResumeBlockTrustsUnchangedCheckout(t *testing.T) {
	dir, head := newRepo(t)
	card := model.Card{ID: "c", Kind: model.KindReview, StrictDeps: true, Acceptance: []string{"true"}}
	in := harvestInput(dir, head, card, 0, nil, "")
	in.Attempt.HeadCommit = ""
	in.Home = t.TempDir()
	if !in.Card.UsesStrictReviewObjects(in.Attempt) {
		t.Fatal("fixture is not a strict review")
	}
	pending := model.AcceptancePending{
		Version: model.AcceptancePendingVersion, AttemptID: in.Attempt.ID, CardID: card.ID,
		Phase: model.AcceptancePendingPhase, State: model.AcceptancePendingState,
		BaseCommit: head, CandidateHead: head,
		AcceptanceDigest: model.AcceptanceContractDigest(card.Acceptance), Reason: model.AcceptancePendingReasonDeadline,
	}
	if !pending.Valid() {
		t.Fatalf("pending invalid: %+v", pending)
	}
	reason := AcceptanceResumeBlock(context.Background(), in, pending, model.ObjectiveActive)
	t.Logf("scheduler-context strict review resume block reason = %q", reason)
	if reason != "" {
		t.Errorf("unchanged strict review checkout rejected: %q", reason)
	}
}

func TestReviewResumeRecordsCleanCheckoutProof(t *testing.T) {
	dir, head := newRepo(t)
	home := t.TempDir()
	review := "verdict: pass\n"
	if err := os.WriteFile(filepath.Join(dir, ".cardex-result.md"), []byte(review), 0o644); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c", Kind: model.KindReview, Acceptance: []string{"true"}}
	in := harvestInput(dir, head, card, 0, nil, "")
	in.Attempt.HeadCommit = ""
	in.Home = home
	pending := model.AcceptancePending{
		Version: model.AcceptancePendingVersion, AttemptID: in.Attempt.ID, CardID: card.ID,
		Phase: model.AcceptancePendingPhase, State: model.AcceptancePendingState,
		BaseCommit: head, CandidateHead: head,
		AcceptanceDigest: model.AcceptanceContractDigest(card.Acceptance), Reason: model.AcceptancePendingReasonDeadline,
	}
	res, err := ExecuteAcceptanceResume(context.Background(), in, pending)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := LoadSummary(SummaryPath(home, in.Attempt))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("outcome=%s clean=%v head=%s base=%s", res.Outcome, sum.CleanReviewCheckout, sum.HeadCommit, sum.BaseCommit)
	if sum.CleanReviewCheckout == nil || !*sum.CleanReviewCheckout {
		t.Errorf("resume summary dropped the clean review checkout proof")
	}
}
