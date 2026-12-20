package loop

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestStrictBudgetStopCannotUseLegacyContinuation(t *testing.T) {
	for _, strict := range []bool{true, false} {
		name := "legacy"
		if strict {
			name = "strict"
		}
		t.Run(name, func(t *testing.T) {
			f := newFx(t, model.ModeAuto)
			ch := f.channel("synthetic", "fixture")
			c := f.card(model.Card{ID: "budget-author", Status: model.CardNeedsInput, Channel: ch.ID, WaitReason: "budget reached"})
			a := f.attempt(c, 0, model.OutcomeBudgetLimited, ch.ID, "budget reached")
			if strict {
				if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventStrictBudgetStopped}); err != nil {
					t.Fatal(err)
				}
			}
			f.step()
			f.step()
			got := f.mustCard(c.ID)
			if strict {
				if got.Status != model.CardNeedsInput || got.WaitReason != "budget reached" || len(f.cards()) != 1 {
					t.Fatalf("strict stopped candidate changed: %+v, cards %+v", got, f.cards())
				}
			} else if got.Status == model.CardNeedsInput {
				t.Fatalf("legacy eligible continuation stopped: %+v", got)
			}
		})
	}
}
