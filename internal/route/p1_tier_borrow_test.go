package route

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSelectRecordsBorrowReasonAndActualTier(t *testing.T) {
	now := time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)
	req := Request{
		Card: model.Card{ID: "c-borrow", Kind: model.KindDev, Tier: model.TierT3},
		Channels: []model.Channel{
			{ID: "ch-t2", Runner: model.RunnerFake, Family: "f2", Tier: model.TierT2, Models: []string{"m-t2"}, Health: model.HealthOK},
		},
		Positioning: []model.Positioning{
			{ID: "p-t2", Model: "m-t2", Family: "f2", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		},
		Now: now,
	}
	rt, reason, err := Select(context.Background(), req)
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if rt.Channel != "ch-t2" || rt.Model != "m-t2" {
		t.Fatalf("unexpected route: %+v", rt)
	}
	if reason.RequestedTier != model.TierT3 || reason.ActualTier != model.TierT2 || reason.BorrowReason != "tier_unavailable" {
		t.Fatalf("unexpected borrow metadata: req=%q actual=%q reason=%q", reason.RequestedTier, reason.ActualTier, reason.BorrowReason)
	}
	if got := reason.SelectedTier(rt); got != model.TierT2 {
		t.Fatalf("SelectedTier = %q, want T2", got)
	}
}
