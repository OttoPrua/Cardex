package merge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestBlockedReviewMergeStaysWhenSwitchOff(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, card, _, _ := blockedCandidate(t, "c-off")
	appendVerdictEvent(t, db, card.ID, `{"review_card_id":"rv-off","verdict":"blocked"}`)
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Approved: true, TemporaryRebaseClean: true, PartialTestsPassed: true}); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("switch off changed merge %+v %v", got, err)
	}
	if reviews := cardsOfKind(t, db, obj, model.KindReview); len(reviews) != 0 {
		t.Fatalf("switch off opened a review: %+v", reviews)
	}
	_ = repo
}

func TestBlockedReviewApproveDoesNotPass(t *testing.T) {
	ctx := context.Background()
	db, _, obj, card, _, _ := blockedCandidate(t, "c-approve")
	setRecoverySwitch(t, db, true)
	appendVerdictEvent(t, db, card.ID, `{"review_card_id":"rv-approve","verdict":"blocked"}`)
	question := openBlockedQuestion(t, db, obj, card.ID)
	question.Answer = "approve"
	if err := db.UpdateQuestion(ctx, &question); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	result, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{
		Approved: true, TemporaryRebaseClean: true, PartialTestsPassed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ReviewID != "" || result.Missing != loop.FrozenDiffCandidateHeadEmpty {
		t.Fatalf("signals promoted or misread the gap: %+v", result)
	}
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status == model.CardMerged || got.Status == model.CardMergeQueued {
		t.Fatalf("blocked became a merge %+v %v", got, err)
	}
	if got.Status != model.CardNeedsInput {
		t.Fatalf("blocked card left needs_input %+v", got)
	}
	if verdicts := verdictList(t, db, card.ID); len(verdicts) != 1 || verdicts[0] != "blocked" {
		t.Fatalf("verdicts %v", verdicts)
	}
	saved, err := db.GetQuestion(ctx, question.ID)
	if err != nil || saved.Answer != "approve" {
		t.Fatalf("approve answer changed: %+v %v", saved, err)
	}
	if reviews := cardsOfKind(t, db, obj, model.KindReview); len(reviews) != 0 {
		t.Fatalf("signals opened a review: %+v", reviews)
	}
}

func TestCX49RecoveryRejectsUnboundLegacyQuestion(t *testing.T) {
	ctx := t.Context()
	db, _, obj, card, base, head := blockedCandidate(t, "legacy-question")
	setRecoverySwitch(t, db, true)
	a, err := db.GetAttempt(ctx, "a-"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.BaseCommit, a.HeadCommit, a.Outcome = base, head, model.OutcomePassed
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, card.ID, `{"review_card_id":"rv-old","verdict":"blocked"}`)
	q := openBlockedQuestion(t, db, obj, card.ID)
	card.Status, card.WaitQuestionID = model.CardNeedsInput, q.ID
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	if result, err := New(db).RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Base: base, Head: head}); err == nil || result.ReviewID != "" {
		t.Fatalf("unbound recovery %+v %v", result, err)
	}
	if saved, err := db.GetQuestion(ctx, q.ID); err != nil || saved.Answer != "" || len(cardsOfKind(t, db, obj, model.KindReview)) != 0 {
		t.Fatalf("unbound question changed %+v %v", saved, err)
	}
}

func TestBlockedFrozenReviewRereviewAfterEvidence(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, card, base, head := blockedCandidate(t, "c-restore")
	setRecoverySwitch(t, db, true)
	question := blockReviewRound(t, db, card.Card, base, head, "")
	q := New(db)
	rejected, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{
		Base: "0123456789abcdef0123456789abcdef01234567", Head: head,
		Approved: true, TemporaryRebaseClean: true, PartialTestsPassed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rejected.ScopeRejected || rejected.ReviewID != "" || rejected.Missing != loop.FrozenDiffRecordedBaseNotAncestor {
		t.Fatalf("inconsistent evidence was reused: %+v", rejected)
	}
	opened, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{
		Base: base, Head: head, Approved: true, TemporaryRebaseClean: true, PartialTestsPassed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if opened.ReviewID == "" || opened.ScopeRejected {
		t.Fatalf("restored evidence did not open a new review: %+v", opened)
	}
	again, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Base: base, Head: head})
	if err != nil || again.ReviewID != opened.ReviewID {
		t.Fatalf("second recovery %+v %v", again, err)
	}
	parent, err := db.GetCard(ctx, card.ID)
	if err != nil || parent.Status != model.CardReviewing || parent.Status == model.CardMerged {
		t.Fatalf("parent %+v %v", parent, err)
	}
	review, err := db.GetCard(ctx, opened.ReviewID)
	if err != nil || review.Kind != model.KindReview || review.Status != model.CardReady {
		t.Fatalf("review %+v %v", review, err)
	}
	if strings.Contains(review.Body, "OLD-BLOCKED-OPINION") || strings.Contains(review.Body, `"verdict":"pass"`) {
		t.Fatalf("new review reused the old conclusion: %s", review.Body)
	}
	if verdicts := verdictList(t, db, card.ID); len(verdicts) != 1 || verdicts[0] != "blocked" {
		t.Fatalf("blocked verdict changed: %v", verdicts)
	}
	saved, err := db.GetQuestion(ctx, question.ID)
	if err != nil || saved.Answer != "rereview" {
		t.Fatalf("blocked decision not answered: %+v %v", saved, err)
	}
	reviews := cardsOfKind(t, db, obj, model.KindReview)
	if len(reviews) != 2 || review.Review != "check" || review.AuthorFamily != "author" {
		t.Fatalf("reviews %+v", reviews)
	}
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || before != after {
		t.Fatalf("blocked review merged %s -> %s (%v)", before, after, err)
	}
	held, err := db.GetCard(ctx, card.ID)
	if err != nil || held.Status == model.CardMerged || held.Status == model.CardMergeQueued {
		t.Fatalf("queued blocked card merged %+v %v", held, err)
	}
	if verdicts := verdictList(t, db, card.ID); len(verdicts) != 1 || verdicts[0] != "blocked" {
		t.Fatalf("merge rewrote the verdict: %v", verdicts)
	}
}

func TestRebaseReviewRejectsMismatchedScope(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, dev, base, head := blockedCandidate(t, "c-rebase")
	setRecoverySwitch(t, db, true)
	rebase := model.Card{
		ID: "rb-mismatch", Objective: obj, Kind: model.KindRebase, Title: "rebase",
		Tier: model.TierT2, Status: model.CardMergeQueued, Deps: []string{dev.ID},
	}
	if err := db.CreateCard(ctx, &rebase); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-rb-mismatch", Card: rebase.ID, BaseCommit: base, HeadCommit: head,
	}); err != nil {
		t.Fatal(err)
	}
	question := openBlockedQuestion(t, db, obj, rebase.ID)
	appendVerdictEvent(t, db, rebase.ID, `{"review_card_id":"rv-rb","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+head+`","head":"`+head+`"}}`)
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(db).Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || before != after {
		t.Fatalf("mismatched rebase scope merged %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, rebase.ID)
	if err != nil || got.Status != model.CardNeedsInput || got.Status == model.CardMerged {
		t.Fatalf("rebase %+v %v", got, err)
	}
	if verdicts := verdictList(t, db, rebase.ID); len(verdicts) != 1 || verdicts[0] != "pass" {
		t.Fatalf("scope rejection rewrote the verdict: %v", verdicts)
	}
	saved, err := db.GetQuestion(ctx, question.ID)
	if err != nil || saved.Answer != "" {
		t.Fatalf("question answered while rejecting scope: %+v %v", saved, err)
	}
	events, err := db.ListEvents(ctx, "card:"+rebase.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Type == blockedReviewScopeRejected && strings.Contains(string(event.Data), loop.FrozenDiffRecordedBaseMismatch) {
			found = true
		}
	}
	if !found {
		t.Fatal("mismatched rebase scope was not rejected")
	}
}

func TestRebaseReviewMatchingScopeStillMerges(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, dev, base, head := blockedCandidate(t, "c-match")
	setRecoverySwitch(t, db, true)
	rebase := model.Card{
		ID: "rb-match", Objective: obj, Kind: model.KindRebase, Title: "rebase",
		Tier: model.TierT2, Status: model.CardMergeQueued, Deps: []string{dev.ID},
	}
	if err := db.CreateCard(ctx, &rebase); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-rb-match", Card: rebase.ID, BaseCommit: base, HeadCommit: head,
	}); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, rebase.ID, `{"review_card_id":"rv-match","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+base+`","head":"`+head+`"}}`)
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(db).Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after == before {
		t.Fatalf("matching rebase evidence did not merge %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, rebase.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("matching rebase %+v %v", got, err)
	}
}

func TestBlockedReviewSecondRoundOpensReadyReview(t *testing.T) {
	ctx := context.Background()
	db, _, obj, card, base, head := blockedCandidate(t, "c-round")
	setRecoverySwitch(t, db, true)
	question := blockReviewRound(t, db, card.Card, base, head, "")
	q := New(db)
	first, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Base: base, Head: head})
	if err != nil || first.ReviewID == "" {
		t.Fatalf("first recovery %+v %v", first, err)
	}
	nextQuestion := blockReviewRound(t, db, card.Card, base, head, first.ReviewID)
	if nextQuestion.ID == question.ID {
		t.Fatal("second round reused the first decision")
	}
	second, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Base: base, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	if second.ReviewID == "" || second.ReviewID == first.ReviewID {
		t.Fatalf("second round did not open a new review: %+v", second)
	}
	again, err := q.RecoverBlockedReview(ctx, card.ID, BlockedRecoveryRequest{Base: base, Head: head})
	if err != nil || again.ReviewID != second.ReviewID {
		t.Fatalf("open review was not reused: %+v %v", again, err)
	}
	parent, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := db.GetCard(ctx, second.ReviewID)
	if err != nil {
		t.Fatal(err)
	}
	if next.Kind != model.KindReview || next.Status != model.CardReady {
		t.Fatalf("second review %+v", next)
	}
	if parent.Status != model.CardReviewing {
		t.Fatalf("parent was not handed to the new review: %+v", parent)
	}
	ready := 0
	for _, review := range cardsOfKind(t, db, obj, model.KindReview) {
		if review.Status == model.CardReady {
			ready++
			if review.ID != second.ReviewID {
				t.Fatalf("ready review %s is not the new round", review.ID)
			}
		}
	}
	if ready != 1 {
		t.Fatalf("ready reviews %d", ready)
	}
	if verdicts := verdictList(t, db, card.ID); len(verdicts) != 2 || verdicts[0] != "blocked" || verdicts[1] != "blocked" {
		t.Fatalf("verdicts %v", verdicts)
	}
	saved, err := db.GetQuestion(ctx, question.ID)
	if err != nil || saved.Answer != "rereview" {
		t.Fatalf("blocked decision not answered: %+v %v", saved, err)
	}
}

func TestRebaseReviewUnknownCoordinateStillMerges(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, dev, base, head := blockedCandidate(t, "c-unknown")
	setRecoverySwitch(t, db, true)
	rebase := model.Card{
		ID: "rb-unknown", Objective: obj, Kind: model.KindRebase, Title: "rebase",
		Tier: model.TierT2, Status: model.CardMergeQueued, Deps: []string{dev.ID},
	}
	if err := db.CreateCard(ctx, &rebase); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-rb-unknown", Card: rebase.ID, BaseCommit: base, HeadCommit: head,
	}); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, rebase.ID, `{"review_card_id":"rv-unknown","verdict":"pass","verdict_coordinate":{"status":"unknown"}}`)
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(db).Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after == before {
		t.Fatalf("unknown coordinate held the merge %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, rebase.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("unknown coordinate rebase %+v %v", got, err)
	}
}

func TestRebaseReviewSwitchOffKeepsExistingMerge(t *testing.T) {
	ctx := context.Background()
	db, repo, obj, dev, base, head := blockedCandidate(t, "c-legacy")
	rebase := model.Card{
		ID: "rb-legacy", Objective: obj, Kind: model.KindRebase, Title: "rebase",
		Tier: model.TierT2, Status: model.CardMergeQueued, Deps: []string{dev.ID},
	}
	if err := db.CreateCard(ctx, &rebase); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "a-rb-legacy", Card: rebase.ID, BaseCommit: base, HeadCommit: head,
	}); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, rebase.ID, `{"review_card_id":"rv-legacy","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+head+`","head":"`+head+`"}}`)
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := New(db).Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after == before {
		t.Fatalf("switch off stopped an existing rebase merge %s -> %s (%v)", before, after, err)
	}
}

func blockedCandidate(t *testing.T, id string) (*store.Store, string, string, seededCard, string, string) {
	t.Helper()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p-"+id, "true")
	obj := seedObjective(t, db, repo, proj, "o-"+id, "main")
	base, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	card := commitCard(t, db, repo, obj, "main", id, id+".txt", "candidate\n")
	head, err := gitRev(repo, CardBranch(obj, card.ID))
	if err != nil {
		t.Fatal(err)
	}
	return db, repo, obj, card, base, head
}

func setRecoverySwitch(t *testing.T, db *store.Store, on bool) {
	t.Helper()
	body := `{"blocked_review_recovery":"off"}`
	if on {
		body = `{"blocked_review_recovery":"on"}`
	}
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func openBlockedQuestion(t *testing.T, db *store.Store, obj, cardID string) model.Question {
	t.Helper()
	question := model.Question{
		ID: "q-" + cardID, Objective: obj, Scope: cardID, ScopeKind: "card",
		Kind: model.QuestionCustom, Text: "review blocked: frozen diff unavailable",
		Options: []string{"approve", "reject"},
	}
	if err := db.CreateQuestion(context.Background(), &question); err != nil {
		t.Fatal(err)
	}
	return question
}

func blockReviewRound(t *testing.T, db *store.Store, parent model.Card, base, head, priorID string) model.Question {
	t.Helper()
	ctx := t.Context()
	var prior model.Card
	if priorID == "" {
		source, err := db.GetAttempt(ctx, "a-"+parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		source.BaseCommit, source.HeadCommit, source.Outcome = base, head, model.OutcomePassed
		if err := db.UpdateAttempt(ctx, &source); err != nil {
			t.Fatal(err)
		}
		parent.AuthorFamily, parent.Status = "author", model.CardReviewing
		if err := db.UpdateCard(ctx, &parent); err != nil {
			t.Fatal(err)
		}
		prior = model.Card{ID: "rv-old", Objective: parent.Objective, Kind: model.KindReview, Status: model.CardRunning,
			Review: "check", Deps: []string{parent.ID}, Tier: model.TierT2}
		if err := db.CreateCard(ctx, &prior); err != nil {
			t.Fatal(err)
		}
	} else {
		var err error
		prior, err = db.GetCard(ctx, priorID)
		if err != nil {
			t.Fatal(err)
		}
	}
	text := "## 复核结论\nblocked OLD-BLOCKED-OPINION\n"
	a := model.Attempt{Card: prior.ID, Worktree: t.TempDir(), BaseCommit: head, Outcome: model.OutcomePassed, EndedAt: time.Now()}
	if err := os.WriteFile(filepath.Join(a.Worktree, ".cardex-result.md"), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	ctx = loop.WithStore(loop.WithAttempt(loop.WithHome(ctx, db.Home()), a.ID), db)
	if err := loop.Dispose(ctx, &prior, harvest.Result{Outcome: model.OutcomePassed, ResultText: text}); err != nil {
		t.Fatal(err)
	}
	parent, err := db.GetCard(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	q, err := db.GetQuestion(ctx, parent.WaitQuestionID)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func verdictList(t *testing.T, db *store.Store, cardID string) []string {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, event := range events {
		if event.Type != "review_verdict" {
			continue
		}
		receipt, ok := latestReviewVerdict([]model.Event{event})
		if ok {
			out = append(out, receipt.Verdict)
		}
	}
	return out
}

func cardsOfKind(t *testing.T, db *store.Store, obj string, kind model.CardKind) []model.Card {
	t.Helper()
	cards, err := db.ListCards(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Card
	for _, card := range cards {
		if card.Kind == kind {
			out = append(out, card)
		}
	}
	return out
}
