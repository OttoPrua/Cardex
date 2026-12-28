package loop

import (
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCX33NeedsInputWithoutRework(t *testing.T) {
	for _, marker := range []string{model.BaselineEnvBlockedMarker, model.AcceptanceAllSkippedMarker} {
		for _, path := range []string{"Dispose", "disposeAll"} {
			t.Run(path+"/"+marker, func(t *testing.T) {
				f := newFx(t, model.ModeManual)
				ch := f.channel("ch-a", "a")
				card := f.card(model.Card{ID: "dev", Status: model.CardRunning, Channel: ch.ID})
				detail := marker + " go test ./... TestHost"
				a := f.attempt(card, 0, "", ch.ID, "")
				a.HeadCommit = strings.Repeat("a", 40)
				if path == "disposeAll" {
					a.Outcome, a.ErrorExcerpt = model.OutcomeTestsFailed, detail
				}
				if err := f.db.UpdateAttempt(f.ctx, &a); err != nil {
					t.Fatal(err)
				}
				if path == "Dispose" {
					ctx := WithStore(WithAttempt(WithHome(f.ctx, f.home), a.ID), f.db)
					if err := Dispose(WithAtomicAttempt(ctx, &a), &card, harvest.Result{
						Outcome: model.OutcomeTestsFailed, Excerpt: detail,
					}); err != nil {
						t.Fatal(err)
					}
				} else {
					f.step()
				}
				got, qs := f.mustCard(card.ID), f.questions()
				if got.Status != model.CardNeedsInput || got.ReworkCount != 0 || len(f.events("rework")) != 0 ||
					len(qs) != 1 || qs[0].ID != got.WaitQuestionID || !strings.Contains(qs[0].Text, detail) {
					t.Fatalf("card %+v questions %+v", got, qs)
				}
				saved, err := f.db.GetAttempt(f.ctx, a.ID)
				if err != nil || saved.HeadCommit != a.HeadCommit || saved.ErrorExcerpt != detail || saved.Outcome != model.OutcomeTestsFailed {
					t.Fatalf("attempt %+v err=%v", saved, err)
				}
			})
		}
	}
}
