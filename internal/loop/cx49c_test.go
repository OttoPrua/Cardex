package loop

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

func TestCX49RereviewRejectsNonAncestor(t *testing.T) {
	f := newFx(t, model.ModeManual)
	repo, base, head := holdRepo(t)
	f.pointRepo(repo)
	dev := f.card(model.Card{ID: "dev", Status: model.CardReviewing})
	source := f.attempt(dev, 0, model.OutcomePassed, "", "")
	source.BaseCommit, source.HeadCommit = head, base // two real commits in reverse order
	if err := f.db.UpdateAttempt(f.ctx, &source); err != nil {
		t.Fatal(err)
	}
	rv := f.card(model.Card{ID: "rv", Kind: model.KindReview, Status: model.CardRunning, Deps: []string{dev.ID}})
	disposeReviewText(t, f, rv.ID, "## 复核结论\nblocked missing evidence\n")
	qid := f.mustCard(dev.ID).WaitQuestionID
	if _, err := question.New(f.db, nil).Answer(f.ctx, qid, "rereview"); err == nil || !strings.Contains(err.Error(), "ancestor") {
		t.Fatalf("invalid range: %v", err)
	}
	if q, err := f.db.GetQuestion(f.ctx, qid); err != nil || q.Answer != "" || f.mustCard(dev.ID).Status != model.CardNeedsInput {
		t.Fatalf("failed answer changed the wait: %+v %v", q, err)
	}
}

func TestCX49ReviewBlockedFreshDecision(t *testing.T) {
	f := newFx(t, model.ModeManual)
	dev := f.card(model.Card{ID: "dev", Status: model.CardReviewing})
	source := f.attempt(dev, 0, model.OutcomePassed, "", "")
	source.BaseCommit, source.HeadCommit = "base", "head"
	if err := f.db.UpdateAttempt(f.ctx, &source); err != nil {
		t.Fatal(err)
	}
	old := model.Question{Objective: dev.Objective, Scope: dev.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "unrelated", Options: []string{"approve"}}
	if err := f.db.CreateQuestion(f.ctx, &old); err != nil {
		t.Fatal(err)
	}
	rv := f.card(model.Card{ID: "rv", Kind: model.KindReview, Status: model.CardRunning, Deps: []string{dev.ID}})
	disposeReviewText(t, f, rv.ID, "## 复核结论\nblocked missing evidence\n")
	parent := f.mustCard(dev.ID)
	q, err := f.db.GetQuestion(f.ctx, parent.WaitQuestionID)
	if err != nil || parent.Status != model.CardNeedsInput || q.ID == old.ID || q.Scope != dev.ID ||
		!slices.Equal(q.Options, []string{"rereview", "redev", "reject"}) {
		t.Fatalf("blocked wait %+v question %+v: %v", parent, q, err)
	}
	if got, err := f.db.GetQuestion(f.ctx, old.ID); err != nil || got.Answer != "" || got.Text != old.Text || !slices.Equal(got.Options, old.Options) {
		t.Fatalf("unrelated question changed: %+v %v", got, err)
	}
	events, err := f.db.ListEntityEvents(f.ctx, "question:"+q.ID, model.EventReviewBlockedDecision)
	var binding model.ReviewBlockedDecision
	want := model.ReviewBlockedDecision{ParentCardID: dev.ID, SourceAttemptID: source.ID, CandidateBase: source.BaseCommit,
		CandidateHead: source.HeadCommit, ReviewCardID: rv.ID, ReviewAttemptID: "a-" + rv.ID}
	if err != nil || len(events) != 1 || json.Unmarshal(events[0].Data, &binding) != nil || binding != want {
		t.Fatalf("binding %+v want %+v: %v", binding, want, err)
	}
	events, err = f.db.ListEntityEvents(f.ctx, "card:"+dev.ID, "review_verdict")
	var verdict map[string]any
	if err != nil || len(events) != 1 || json.Unmarshal(events[0].Data, &verdict) != nil ||
		verdict["verdict"] != "blocked" || verdict["question_id"] != q.ID || verdict["question_opened"] != true {
		t.Fatalf("verdict %+v: %v", verdict, err)
	}
}
