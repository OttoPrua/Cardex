package store

import (
	"math"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSummarizeCardUsageCountsPersistedAttemptsOnly(t *testing.T) {
	ctx, db := t.Context(), openDB(t)
	card := model.Card{ID: "c-audit", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exact := func(n int64) model.Usage {
		return model.Usage{Source: "synthetic", Tokens: n, Confidence: 1}
	}
	a := model.Attempt{ID: "a-z", Card: card.ID, Index: 0, Usage: exact(30)}
	b := model.Attempt{ID: "a-y", Card: card.ID, Index: 1, Usage: exact(0)}
	c := model.Attempt{ID: "a-x", Card: card.ID, Index: 2}
	for _, attempt := range []*model.Attempt{&a, &b, &c} {
		if err := db.CreateAttempt(ctx, attempt); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	report, err := db.SummarizeCardUsage(ctx, card.ID)
	if err != nil || report.KnownTotal == nil || *report.KnownTotal != 30 || report.Total != nil ||
		report.UnknownAttempts != 1 || len(report.Attempts) != 3 || report.Attempts[0].ID != a.ID ||
		report.Attempts[1].Total == nil || *report.Attempts[1].Total != 0 || report.Attempts[2].Total != nil {
		t.Fatalf("err=%v report=%+v", err, report)
	}
	c.Usage = exact(40)
	if err := db.UpdateAttempt(ctx, &c); err != nil {
		t.Fatal(err)
	}
	report, err = db.SummarizeCardUsage(ctx, card.ID)
	if err != nil || report.Total == nil || *report.Total != 70 || report.UnknownAttempts != 0 {
		t.Fatalf("err=%v report=%+v", err, report)
	}
	c.Usage = exact(math.MaxInt64)
	if err := db.UpdateAttempt(ctx, &c); err != nil {
		t.Fatal(err)
	}
	report, err = db.SummarizeCardUsage(ctx, card.ID)
	if err != nil || report.Total != nil || report.KnownTotal != nil || !report.Overflow {
		t.Fatalf("err=%v report=%+v", err, report)
	}
	if _, err = db.SummarizeCardUsage(ctx, "no-such-card"); err == nil {
		t.Fatal("missing card reported zero actual usage")
	}
}

func TestBudgetUsageRoundTripLeavesLegacyAccountingUnchanged(t *testing.T) {
	ctx, db := t.Context(), openDB(t)
	card := model.Card{ID: "c-usage-budget", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	zero, input := int64(0), int64(162)
	old := model.Attempt{ID: "a-legacy", Card: card.ID, Index: 0,
		Usage: model.Usage{Source: "old_receipt", Tokens: 40, Confidence: 1}}
	new := model.Attempt{ID: "a-new", Card: card.ID, Index: 1}
	for _, a := range []*model.Attempt{&old, &new} {
		if err := db.CreateAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	new.Usage = model.Usage{Source: "cursor_result", Tokens: 400, Confidence: 1,
		BudgetUsage: &model.BudgetUsage{Version: 1, Source: "cursor_print_stream_json_result",
			Status: model.BudgetUsageUnknown, Terminal: true, Input: &input, Output: &zero}}
	if err := db.UpdateAttempt(ctx, &new); err != nil {
		t.Fatal(err)
	}
	summary, err := db.SummarizeCardUsage(ctx, card.ID)
	if err != nil || summary.Total == nil || *summary.Total != 440 || summary.UnknownAttempts != 0 || len(summary.Attempts) != 2 {
		t.Fatalf("legacy aggregate changed: %+v (%v)", summary, err)
	}
	if summary.BudgetUnknown != 2 || summary.BudgetTotal != nil || summary.BudgetKnownTotal != nil {
		t.Fatalf("unknown strict usage reported as a total: %+v", summary)
	}
	if summary.Attempts[0].BudgetUsage != nil {
		t.Fatal("legacy attempt was populated with invented budget evidence")
	}
	u := summary.Attempts[1].BudgetUsage
	if u == nil || u.Version != 1 || u.Status != model.BudgetUsageUnknown || u.NonCache != nil ||
		u.Input == nil || *u.Input != input || u.Output == nil || *u.Output != zero {
		t.Fatalf("lost exact/unknown field distinction in persisted evidence: %+v", u)
	}
}
