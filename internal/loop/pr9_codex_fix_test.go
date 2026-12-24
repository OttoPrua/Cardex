package loop

import (
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR3DesignFailureOutcomeIncludesLaunchFailed(t *testing.T) {
	if !designFailureOutcome(model.OutcomeLaunchFailed) {
		t.Fatal("designFailureOutcome(OutcomeLaunchFailed) must be true")
	}
	f := newFx(t, model.ModeManual)
	ch := f.channel("ch-a", "a")
	card := f.card(model.Card{ID: "d", Kind: model.KindDesign, Channel: ch.ID, Status: model.CardHarvesting})
	attempt := f.attempt(card, 0, model.OutcomeLaunchFailed, ch.ID, "spawn failed")
	if _, err := disposeDesign(f.ctx, f.db, f.home, &card, attempt, harvest.Result{Outcome: model.OutcomeLaunchFailed}); err != nil {
		t.Fatalf("disposeDesign failed: %v", err)
	}
	got := f.mustCard(card.ID)
	if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, "backoff:") {
		t.Fatalf("disposeDesign 1st launch failure: status=%s wait=%q (want waiting backoff:*)", got.Status, got.WaitReason)
	}
}

func TestPR3DesignAndNormalizeLaunchFailedBackoff(t *testing.T) {
	for _, kind := range []model.CardKind{model.KindDesign, model.KindResearch, model.KindPlan, model.KindNormalize} {
		t.Run(string(kind), func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			ch := f.channel("ch-a", "a")
			var deps []string
			if kind == model.KindNormalize {
				parent := f.card(model.Card{ID: "parent", Kind: model.KindDesign, Channel: ch.ID, Status: model.CardWaiting})
				deps = []string{parent.ID}
			}
			card := f.card(model.Card{ID: "c", Kind: kind, Channel: ch.ID, Status: model.CardHarvesting, Deps: deps})

			// 1st launch failure -> backoff (waiting).
			f.attempt(card, 0, model.OutcomeLaunchFailed, ch.ID, "spawn failed 1")
			f.step()
			got := f.mustCard(card.ID)
			if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, "backoff:") {
				t.Fatalf("1st launch failure: status=%s wait=%q (want waiting backoff:*)", got.Status, got.WaitReason)
			}

			// 2nd launch failure -> backoff (waiting).
			got.Status = model.CardHarvesting
			got.WaitReason = ""
			if err := f.db.UpdateCard(f.ctx, &got); err != nil {
				t.Fatal(err)
			}
			f.attempt(got, 1, model.OutcomeLaunchFailed, ch.ID, "spawn failed 2")
			f.step()
			got = f.mustCard(card.ID)
			if got.Status != model.CardWaiting || !strings.HasPrefix(got.WaitReason, "backoff:") {
				t.Fatalf("2nd launch failure: status=%s wait=%q (want waiting backoff:*)", got.Status, got.WaitReason)
			}

			// 3rd consecutive launch failure -> NeedsInput + question.
			got.Status = model.CardHarvesting
			got.WaitReason = ""
			if err := f.db.UpdateCard(f.ctx, &got); err != nil {
				t.Fatal(err)
			}
			f.attempt(got, 2, model.OutcomeLaunchFailed, ch.ID, "spawn failed 3")
			f.step()
			got = f.mustCard(card.ID)
			if got.Status != model.CardNeedsInput {
				t.Fatalf("3rd launch failure: status=%s (want needs_input)", got.Status)
			}
			qs := questionsKind(f, model.QuestionCustom)
			if len(qs) != 1 || !strings.Contains(qs[0].Text, "launch failed 3 consecutive times") {
				t.Fatalf("expected launch failed question, got %+v", qs)
			}
		})
	}
}
