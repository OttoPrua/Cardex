package quota

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestP0_2_ValidMappingConfirmation(t *testing.T) {
	ch := model.Channel{
		ID:            "sub-1",
		Runner:        model.RunnerCodex,
		EngineProfile: "default",
		SourceGroup:   "grp-a",
	}
	key := SubscriptionKey(ch.SourceGroup, ch.ID)
	valid := &MappingConfirmation{
		Key:         key,
		Provider:    "codex",
		Fingerprint: MappingFingerprint(ch, "codex"),
	}

	if !ValidMappingConfirmation(valid, ch, "codex") {
		t.Fatal("expected valid confirmation matching provider to pass")
	}
	if !ValidMappingConfirmation(valid, ch, "") {
		t.Fatal("expected valid confirmation with empty signal provider to pass")
	}
	if ValidMappingConfirmation(nil, ch, "codex") {
		t.Fatal("nil confirmation must fail")
	}
	if ValidMappingConfirmation(valid, ch, "grok") {
		t.Fatal("mismatched signal provider must fail")
	}
	wrongKey := *valid
	wrongKey.Key = "channel:other"
	if ValidMappingConfirmation(&wrongKey, ch, "codex") {
		t.Fatal("mismatched key must fail")
	}
	wrongFP := *valid
	wrongFP.Fingerprint = "deadbeef"
	if ValidMappingConfirmation(&wrongFP, ch, "codex") {
		t.Fatal("mismatched fingerprint must fail")
	}
}

func TestP0_2_LegacyOverlapSetsUncertain(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	obs := now.Add(-30 * time.Minute)
	reset := now.Add(3 * time.Hour)

	chLegacy := model.Channel{
		ID: "legacy",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: reset,
			LimitTokens: 100, UsedTokens: 40,
		}},
	}
	chObserved := model.Channel{
		ID: "observed",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: reset,
			LimitTokens: 100, UsedTokens: 40, ObservedAt: &obs, Confidence: 1,
		}},
	}
	led, err := BuildLedger(ctx, BuildInput{
		Channels: []model.Channel{chLegacy, chObserved},
		Attempts: []model.Attempt{
			{ID: "a1", Route: model.Route{Channel: "legacy"}, Outcome: model.OutcomePassed, StartedAt: obs, EndedAt: obs.Add(time.Minute), Usage: model.Usage{Tokens: 15, Source: "real"}},
			{ID: "a2", Route: model.Route{Channel: "observed"}, Outcome: model.OutcomePassed, StartedAt: obs, EndedAt: obs.Add(time.Minute), Usage: model.Usage{Tokens: 15, Source: "real"}},
		},
		Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	legEst, err := led.Remaining(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if !legEst.Uncertain || legEst.UsedTokens != 40 || legEst.Confidence != estimatedConfidence {
		t.Fatalf("legacy estimate got %+v, want Uncertain=true UsedTokens=40 Confidence=0.5", legEst)
	}
	obsEst, err := led.Remaining(ctx, "observed")
	if err != nil {
		t.Fatal(err)
	}
	if obsEst.Uncertain || obsEst.UsedTokens != 55 {
		t.Fatalf("observed estimate got %+v, want Uncertain=false UsedTokens=55", obsEst)
	}
}

func TestP1_8_BuildLedgerLaunchFailedUnsentProof(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	obs := now.Add(-10 * time.Minute)
	ch := model.Channel{
		ID: "ch",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: now.Add(time.Hour),
			LimitTokens: 1000, UsedTokens: 100, ObservedAt: &obs, Confidence: 1,
		}},
	}
	attempts := []model.Attempt{
		{ID: "started-lf", Route: model.Route{Channel: "ch"}, Outcome: model.OutcomeLaunchFailed, ErrorClass: model.ErrorLaunchFailed, StartedAt: obs.Add(time.Minute), EndedAt: obs.Add(2 * time.Minute), Usage: model.Usage{Tokens: 50, Source: "real"}},
		{ID: "unsent-lf", Route: model.Route{Channel: "ch"}, Outcome: model.OutcomeLaunchFailed, ErrorClass: model.ErrorLaunchFailed, StartedAt: obs.Add(time.Minute), EndedAt: obs.Add(2 * time.Minute), Usage: model.Usage{Tokens: 70, Source: "real"}},
		{ID: "no-send", Route: model.Route{Channel: "ch"}, Outcome: model.OutcomeLaunchFailed, ErrorClass: model.ErrorLaunchFailed, StartedAt: obs.Add(time.Minute), EndedAt: obs.Add(2 * time.Minute), Usage: model.Usage{Tokens: 80, Source: "strict_budget_no_send"}},
	}
	led, err := BuildLedger(ctx, BuildInput{
		Channels: []model.Channel{ch},
		Attempts: attempts,
		Unsent:   map[string]bool{"unsent-lf": true},
		Now:      now,
	})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	if est.UsedTokens != 150 {
		t.Fatalf("got UsedTokens=%d, want 150 (100 snap + 50 started-lf)", est.UsedTokens)
	}
}

func TestP0_2_LegacyOverlapPropagatesUncertainFromNonTightestWindow(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	obs := now.Add(-30 * time.Minute)
	reset := now.Add(3 * time.Hour)

	ch := model.Channel{
		ID: "multi",
		QuotaWindows: []model.QuotaWindow{
			// Tighter window WITH ObservedAt (not uncertain itself).
			{
				Name: "5h", ResetRule: "rolling", ResetAt: reset,
				LimitTokens: 100, UsedTokens: 80, ObservedAt: &obs, Confidence: 1,
			},
			// Looser window WITHOUT ObservedAt (legacy overlap uncertainty).
			{
				Name: "weekly", ResetRule: "rolling", ResetAt: reset.Add(24 * time.Hour),
				LimitTokens: 1000, UsedTokens: 100,
			},
		},
	}
	led, err := BuildLedger(ctx, BuildInput{
		Channels: []model.Channel{ch},
		Attempts: []model.Attempt{
			{ID: "a1", Route: model.Route{Channel: "multi"}, Outcome: model.OutcomePassed, StartedAt: obs, EndedAt: obs.Add(time.Minute), Usage: model.Usage{Tokens: 5, Source: "real"}},
		},
		Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "multi")
	if err != nil {
		t.Fatal(err)
	}
	if !est.Uncertain {
		t.Fatalf("expected Uncertain=true when non-tightest window has legacy overlap, got %+v", est)
	}
	if est.LimitTokens != 100 {
		t.Fatalf("expected tightest window (limit=100), got %+v", est)
	}
}
