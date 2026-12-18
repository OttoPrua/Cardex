package board

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestAttemptTierLabel(t *testing.T) {
	borrowed := model.RouteReason{
		RequestedTier: model.TierT3,
		ActualTier:    model.TierT2,
		BorrowReason:  "tier_unavailable",
	}
	req, act, reason, label := attemptTierLabel(borrowed, model.Route{Channel: "c1", Model: "m1"})
	if req != "T3" || act != "T2" || reason != "tier_unavailable" || label != "T3→T2 (tier_unavailable)" {
		t.Fatalf("got req=%q act=%q reason=%q label=%q", req, act, reason, label)
	}

	normal := model.RouteReason{
		Candidates: []model.RouteCandidate{{Channel: "c1", Model: "m1", Tier: model.TierT2}},
	}
	_, act, _, label = attemptTierLabel(normal, model.Route{Channel: "c1", Model: "m1"})
	if act != "T2" || label != "T2" {
		t.Fatalf("normal got act=%q label=%q", act, label)
	}
}
