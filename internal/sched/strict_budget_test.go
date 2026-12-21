package sched

import (
	"context"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStrictBudgetCursorPrintBlocksFirstDispatch(t *testing.T) {
	for _, mode := range []model.ObjectiveMode{model.ModeManual, model.ModeAuto} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			home, db, repo := newHome(t)
			_, objID := seedRepo(t, db, repo, "true")
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			obj.Mode = mode
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			ch := model.Channel{ID: "cursor-fixture", Runner: model.RunnerCursor, Health: model.HealthOK, Concurrency: 1, Models: []string{"fixture-model"}, Tier: model.TierT2}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if err := db.ConfigureStrictAttemptBudget(ctx, obj.ID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 8}); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "strict-first", Objective: objID, Title: "Fixture", Kind: model.KindDev, Status: model.CardReady, Channel: ch.ID, Model: "fixture-model"}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			r := New(home)
			r.Launch = func(context.Context, string, string) (int, error) {
				t.Fatal("unsupported cursor host started")
				return 0, nil
			}
			r.Classify = func(context.Context, string, string) (string, error) {
				t.Fatal("side classifier made a request")
				return "", nil
			}
			if _, err := r.dispatch(ctx, db); err != nil {
				t.Fatal(err)
			}
			got := mustCard(t, db, card.ID)
			if got.Status != model.CardNeedsInput || !strings.Contains(got.WaitReason, store.BudgetUnsupportedRoute) {
				t.Fatalf("refusal %+v", got)
			}
			attempts, err := db.ListAttempts(ctx, card.ID)
			if err != nil || len(attempts) != 0 {
				t.Fatalf("attempts %v %v", attempts, err)
			}
			report, err := db.StrictBudgetStatus(ctx, obj.ID)
			if err != nil || report.Remaining != 8 || report.InFlight != 0 {
				t.Fatalf("budget %+v %v", report, err)
			}
		})
	}
}
