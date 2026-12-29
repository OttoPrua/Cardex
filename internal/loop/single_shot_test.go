package loop

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

func TestSingleShotDispositionWillNotPromoteGenericSuccessOrRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hostClass model.ErrorClass
		stop      string
		result    model.Outcome
		code      int
		canceled  bool
		catchUp   bool
		wantState model.CardStatus
		want      model.Outcome
	}{
		{"forged pass callback after real exit 0", "", "", model.OutcomePassed, 0, false, false, model.CardFailed, model.OutcomeNoOutput},
		{"forged pass in stored catch-up", "", "", model.OutcomePassed, 0, false, true, model.CardFailed, model.OutcomeNoOutput},
		{"transport failure does not retry", model.ErrorTransport, "", model.OutcomeTransport, 23, false, false, model.CardFailed, model.OutcomeTransport},
		{"transport catch-up does not retry", model.ErrorTransport, "", model.OutcomeTransport, 23, false, true, model.CardFailed, model.OutcomeTransport},
		{"real deadline remains timeout", model.ErrorTimeout, "deadline", model.OutcomeTimeout, -1, false, false, model.CardFailed, model.OutcomeTimeout},
		{"owner cancellation wins late result", "", "", model.OutcomePassed, 0, true, false, model.CardCanceled, model.OutcomeNoOutput},
		{"host cancellation stays canceled", "", "canceled", model.OutcomeNoOutput, -1, false, false, model.CardCanceled, model.OutcomeNoOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			card, a := prepareDispositionShot(t, f)
			a.ErrorClass, a.EndedAt = tc.hostClass, time.Now().UTC()
			if err := f.db.FinishSingleShotHost(f.ctx, &a, model.SingleShotExit{
				Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &tc.code, Stop: tc.stop,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.canceled {
				card.Status = model.CardCanceled
				if err := f.db.UpdateCard(f.ctx, &card); err != nil {
					t.Fatal(err)
				}
			}
			ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
			if tc.catchUp {
				a.Outcome = tc.result
				if err := f.db.UpdateAttempt(ctx, &a); tc.result == model.OutcomePassed {
					if err == nil {
						t.Fatal("legacy pass crossed the storage fence")
					}
					var receipt DispositionReceipt
					if err := Dispose(WithDispositionReceipt(ctx, &receipt), &card, harvest.Result{Outcome: tc.result}); err != nil {
						t.Fatal(err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if err := DevStep(ctx, f.obj.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				for i := 0; i < 2; i++ {
					var receipt DispositionReceipt
					if err := Dispose(WithDispositionReceipt(ctx, &receipt), &card, harvest.Result{Outcome: tc.result, ErrorClass: tc.hostClass}); err != nil {
						t.Fatal(err)
					}
					if !receipt.HeldAttempt || !receipt.PersistedCard {
						t.Fatalf("caller handed already persisted state back: %+v", receipt)
					}
				}
			}
			if err := DevStep(WithClock(ctx, time.Now().Add(3*time.Hour)), f.obj.ID); err != nil {
				t.Fatal(err)
			}
			current := f.mustCard(card.ID)
			attempts, err := f.db.ListAttempts(ctx, current.ID)
			if err != nil || current.Status != tc.wantState || current.WaitReason == "" || len(attempts) != 1 ||
				attempts[0].Outcome != tc.want || attempts[0].ErrorClass != tc.hostClass ||
				attempts[0].Exit == nil || *attempts[0].Exit != tc.code {
				t.Fatalf("card=%+v attempts=%+v err=%v", current, attempts, err)
			}
			if len(f.cards()) != 1 {
				t.Fatal("protected disposition derived a card")
			}
			events, err := f.db.ListEvents(ctx, "attempt:"+a.ID)
			if err != nil {
				t.Fatal(err)
			}
			var audits int
			for _, event := range events {
				if event.Type == "single_shot_disposed" {
					audits++
				}
			}
			if audits != 1 {
				t.Fatalf("expected one audit, got %d", audits)
			}
		})
	}
}

func TestSingleShotRejectsExplicitQuestionRetry(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card, _ := prepareDispositionShot(t, f)
	q := model.Question{
		ID: "retry", Objective: f.obj.ID, ScopeKind: "card", Scope: card.ID, Kind: model.QuestionCustom,
		Text: "would retry", Options: []string{"approve"},
	}
	if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}
	if _, err := question.AnswerAndRetry(f.ctx, f.db, q.ID, "approve"); err == nil || !strings.Contains(err.Error(), "single-shot") {
		t.Fatalf("protected question retry not blocked explicitly: %v", err)
	}
	if _, err := question.RetryApprovedAutoRoute(f.ctx, f.db, card.ID); err == nil || !strings.Contains(err.Error(), "single-shot") {
		t.Fatalf("protected approved retry not blocked explicitly: %v", err)
	}
	fresh, err := f.db.GetQuestion(f.ctx, q.ID)
	if err != nil || fresh.Answer != "" {
		t.Fatalf("question modified: %+v %v", fresh, err)
	}
}

func prepareDispositionShot(t *testing.T, f *fx) (model.Card, model.Attempt) {
	t.Helper()
	return prepareDispositionShotAt(t, f, "", "")
}

func prepareDispositionShotAt(t *testing.T, f *fx, worktree, base string) (model.Card, model.Attempt) {
	t.Helper()
	ctx := context.Background()
	route := model.Route{Channel: "cursor", Model: "spike-fixture-model"}
	ch := model.Channel{
		ID: route.Channel, Runner: model.RunnerCursor, Family: "grok", Tier: model.TierT2,
		Health: model.HealthOK, Models: []string{route.Model}, Concurrency: 1,
	}
	if err := f.db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "shot", Objective: f.obj.ID, Kind: model.KindSpike, Title: "standalone",
		Tier: model.TierT2, Status: model.CardReady, Channel: route.Channel, Model: route.Model,
		Acceptance: []string{"true"},
	}
	if err := f.db.CreateSingleShotCard(ctx, &card, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	expected := f.mustCard(card.ID)
	a := model.Attempt{ID: "shot-a", Card: card.ID, Route: route, Worktree: worktree, BaseCommit: base}
	if ok, err := f.db.ReserveSingleShot(ctx, expected, a.ID, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("reserve %t %v", ok, err)
	}
	if err := f.db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	card = expected
	card.Status = model.CardRunning
	if err := f.db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.db.IssueSingleShotLaunch(ctx, a, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("issue %t %v", ok, err)
	}
	if ok, err := f.db.ClaimSingleShotHost(ctx, &a, 1000, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("claim %t %v", ok, err)
	}
	a, err := f.db.GetAttempt(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.db.AdmitSingleShotSupervisor(ctx, a, 1001, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("admit supervisor %t %v", ok, err)
	}
	if ok, err := f.db.ClaimSingleShotSupervisor(ctx, a.ID, 1000, 1001, 15*time.Minute, time.Now().UTC()); !ok || err != nil {
		t.Fatalf("claim supervisor %t %v", ok, err)
	}
	return card, a
}
