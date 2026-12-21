package quota

import (
	"math"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestEffectiveHardReserveRamp(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	spec := WindowReserveSpec{
		Reserve: 0.20, TailRampStart: 48 * time.Hour, TailWithin: 8 * time.Hour, TailReserve: ptr(0.40),
	}
	cases := []struct {
		name     string
		ttl      time.Duration
		reset    time.Time
		redline  float64
		want     float64
		zeroRamp bool
	}{
		{name: "beyond 48h", ttl: 49 * time.Hour, want: 0.20},
		{name: "exactly 48h", ttl: 48 * time.Hour, want: 0.20},
		{name: "36h", ttl: 36 * time.Hour, want: 0.20 + 0.20*(12.0/40.0)},
		{name: "24h", ttl: 24 * time.Hour, want: 0.20 + 0.20*(24.0/40.0)},
		{name: "8h", ttl: 8 * time.Hour, want: 0.40},
		{name: "0h", ttl: 0, want: 0.40},
		{name: "redline above ramp", ttl: 49 * time.Hour, redline: 0.25, want: 0.25},
		{name: "missing reset", reset: time.Time{}, want: 0.20},
		{name: "zero ramp start", ttl: 4 * time.Hour, zeroRamp: true, want: 0.20},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := spec
			if tc.zeroRamp {
				s.TailRampStart = 0
			}
			reset := tc.reset
			if reset.IsZero() && tc.name != "missing reset" {
				reset = now.Add(tc.ttl)
			}
			got := EffectiveHardReserve(s, tc.redline, reset, now)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("EffectiveHardReserve=%v want %v", got, tc.want)
			}
		})
	}
}

func TestEffectiveHardReserveOmittedTailReserveHoldsFloor(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	spec := WindowReserveSpec{Reserve: 0.15, TailRampStart: 48 * time.Hour}
	for _, ttl := range []time.Duration{49 * time.Hour, 30 * time.Hour, 12 * time.Hour, 0} {
		got := EffectiveHardReserve(spec, 0, now.Add(ttl), now)
		if math.Abs(got-0.15) > 1e-9 {
			t.Fatalf("omitted tail_reserve at %s = %v, want 0.15", ttl, got)
		}
	}
}

func TestEffectiveHardReserveExplicitTailReserveRamp(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	spec := WindowReserveSpec{
		Reserve: 0.15, TailRampStart: 48 * time.Hour, TailWithin: 24 * time.Hour, TailReserve: ptr(0.05),
	}
	cases := []struct {
		ttl  time.Duration
		want float64
	}{
		{48 * time.Hour, 0.15},
		{49 * time.Hour, 0.15},
		{36 * time.Hour, 0.10},
		{24 * time.Hour, 0.05},
		{12 * time.Hour, 0.05},
		{0, 0.05},
	}
	for _, tc := range cases {
		got := EffectiveHardReserve(spec, 0, now.Add(tc.ttl), now)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("explicit tail_reserve at %s = %v, want %v", tc.ttl, got, tc.want)
		}
	}
	zero := spec
	zero.TailReserve = ptr(0)
	if got := EffectiveHardReserve(zero, 0, now.Add(12*time.Hour), now); math.Abs(got) > 1e-9 {
		t.Fatalf("explicit tail_reserve 0 = %v", got)
	}
}

func TestEvaluatePoolBalanceUnknownSignal(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	specs := []WindowReserveSpec{{ID: "week", Period: "weekly", Reserve: 0.1, EstimatedCost: 0.05, MinHorizon: 6 * time.Hour}}
	for _, why := range []string{ReasonMissing, ReasonStale, ReasonUnconfirmed, ReasonMappingChanged, ReasonProviderMismatch} {
		sig := SubscriptionSignal{State: SignalUnknown, UnknownWhy: why}
		got := EvaluatePoolBalance("pool-a", sig, 0.1, specs, nil, model.TierT2, now)
		if got.State != SignalUnknown || got.Eligible || got.Remaining != nil || got.Available != nil || got.Reason != why {
			t.Fatalf("%s: %+v", why, got)
		}
	}
}

func TestEvaluatePoolBalanceWindowMatching(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	remain := 0.70
	reset := now.Add(24 * time.Hour)
	usable := func(windows ...SubscriptionWindow) SubscriptionSignal {
		return SubscriptionSignal{State: SignalUsable, Windows: windows}
	}
	spec := WindowReserveSpec{ID: "alpha-week", Period: "weekly", Reserve: 0.10, EstimatedCost: 0.05, MinHorizon: 6 * time.Hour}

	t.Run("missing window", func(t *testing.T) {
		got := EvaluatePoolBalance("p", usable(SubscriptionWindow{ID: "other", Period: "weekly", Remaining: &remain, ResetAt: reset}), 0, []WindowReserveSpec{spec}, nil, model.TierT2, now)
		if got.Eligible || got.Remaining != nil || got.Available != nil || len(got.Windows) != 1 ||
			got.Windows[0].State != WindowUnknown || got.Windows[0].Reason != ReasonWindowMissing {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("ambiguous window", func(t *testing.T) {
		got := EvaluatePoolBalance("p", usable(
			SubscriptionWindow{ID: "a", Period: "weekly", Remaining: &remain, ResetAt: reset},
			SubscriptionWindow{ID: "b", Period: "weekly", Remaining: &remain, ResetAt: reset},
		), 0, []WindowReserveSpec{{Period: "weekly", Reserve: 0.1, EstimatedCost: 0.05, MinHorizon: time.Hour}}, nil, model.TierT2, now)
		if got.Windows[0].Reason != ReasonAmbiguousWindow || got.Remaining != nil {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("reset unknown", func(t *testing.T) {
		got := EvaluatePoolBalance("p", usable(SubscriptionWindow{ID: "alpha-week", Period: "weekly", Remaining: &remain}), 0, []WindowReserveSpec{spec}, nil, model.TierT2, now)
		if got.Windows[0].State != WindowResetUnknown || got.Windows[0].Reason != ReasonWindowResetUnknown || got.Remaining != nil {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("reset elapsed", func(t *testing.T) {
		got := EvaluatePoolBalance("p", usable(SubscriptionWindow{ID: "alpha-week", Period: "weekly", Remaining: &remain, ResetAt: now}), 0, []WindowReserveSpec{spec}, nil, model.TierT2, now)
		if got.Windows[0].Reason != ReasonResetElapsedAwaitingSnapshot || got.Remaining != nil || got.Available != nil {
			t.Fatalf("%+v", got)
		}
	})
	t.Run("nil remaining stays nil", func(t *testing.T) {
		got := EvaluatePoolBalance("p", usable(SubscriptionWindow{ID: "alpha-week", Period: "weekly", ResetAt: reset}), 0, []WindowReserveSpec{spec}, nil, model.TierT2, now)
		if got.Windows[0].Reason != ReasonRemainingUnknown || got.Windows[0].Remaining != nil || got.Remaining != nil {
			t.Fatalf("%+v", got)
		}
	})
}

func TestEvaluatePoolBalanceKnownThroughput(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	remainWeek := 0.80
	remainDay := 0.50
	weekReset := now.Add(48 * time.Hour)
	dayReset := now.Add(10 * time.Hour)
	sig := SubscriptionSignal{State: SignalUsable, Windows: []SubscriptionWindow{
		{ID: "week", Period: "weekly", Remaining: &remainWeek, ResetAt: weekReset},
		{ID: "day", Period: "daily", Remaining: &remainDay, ResetAt: dayReset},
	}}
	specs := []WindowReserveSpec{
		{ID: "week", Period: "weekly", Reserve: 0.20, EstimatedCost: 0.10, MinHorizon: 6 * time.Hour},
		{ID: "day", Period: "daily", Reserve: 0.10, EstimatedCost: 0.05, MinHorizon: 2 * time.Hour, CostByTier: map[string]float64{"T1": 0.08}},
	}
	got := EvaluatePoolBalance("family", sig, 0.05, specs, map[string]float64{"week": 0.05}, model.TierT2, now)
	if !got.Eligible || got.State != SignalUsable || len(got.Windows) != 2 {
		t.Fatalf("%+v", got)
	}
	week := got.Windows[0]
	wantAvail := 0.80 - 0.20 - 0.05
	if week.State != WindowKnown || week.Remaining == nil || week.Available == nil ||
		math.Abs(*week.Available-wantAvail) > 1e-9 || math.Abs(week.HardReserve-0.20) > 1e-9 {
		t.Fatalf("week %+v", week)
	}
	day := got.Windows[1]
	if math.Abs(day.EstimatedCost-0.05) > 1e-9 {
		t.Fatalf("T2 should keep estimated_cost, got %v", day.EstimatedCost)
	}
	t1 := EvaluatePoolBalance("family", sig, 0.05, specs, nil, model.TierT1, now)
	if math.Abs(t1.Windows[1].EstimatedCost-0.08) > 1e-9 {
		t.Fatalf("T1 cost %+v", t1.Windows[1])
	}
	if got.Bottleneck == "" || got.Remaining == nil || got.Available == nil {
		t.Fatalf("known pool lost remaining: %+v", got)
	}
}

func TestEvaluatePoolBalanceInsufficientAndIndependentPools(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	remainA := 0.22
	remainB := 0.90
	reset := now.Add(12 * time.Hour)
	sig := SubscriptionSignal{State: SignalUsable, Provider: "prov", Windows: []SubscriptionWindow{
		{ID: "pool-a-week", Period: "weekly", Remaining: &remainA, ResetAt: reset},
		{ID: "pool-b-week", Period: "weekly", Remaining: &remainB, ResetAt: reset},
	}}
	poolA := EvaluatePoolBalance("a", sig, 0, []WindowReserveSpec{
		{ID: "pool-a-week", Period: "weekly", Reserve: 0.20, EstimatedCost: 0.05, MinHorizon: time.Hour},
	}, nil, model.TierT2, now)
	poolB := EvaluatePoolBalance("b", sig, 0, []WindowReserveSpec{
		{ID: "pool-b-week", Period: "weekly", Reserve: 0.20, EstimatedCost: 0.05, MinHorizon: time.Hour},
	}, nil, model.TierT2, now)
	if poolA.Eligible || poolA.Windows[0].Sufficient {
		t.Fatalf("pool A should be insufficient: %+v", poolA)
	}
	if !poolB.Eligible || !poolB.Windows[0].Sufficient {
		t.Fatalf("pool B should stay independent: %+v", poolB)
	}
	if !MatchBalancePool(BalancePoolMatch{Channels: []string{"ch"}, Models: []string{"alpha-*"}}, "ch", "prov", "alpha-one") {
		t.Fatal("alpha pool should match")
	}
	if MatchBalancePool(BalancePoolMatch{Channels: []string{"ch"}, Models: []string{"beta-*"}}, "ch", "prov", "alpha-one") {
		t.Fatal("beta pool must not match alpha model")
	}
}

func TestMatchBalancePoolEmptyAllowlist(t *testing.T) {
	if MatchBalancePool(BalancePoolMatch{Channels: []string{"only"}, Models: []string{"keep"}}, "other", "", "keep") {
		t.Fatal("channel outside pool must not participate")
	}
}

func TestMatchBalancePoolEmptyMatchNeverMatches(t *testing.T) {
	if MatchBalancePool(BalancePoolMatch{}, "ch", "prov", "workhorse") {
		t.Fatal("empty match must not participate")
	}
}
