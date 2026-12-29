package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestComputeBalanceUnknownStaysNilAndOffIsBaseline(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c-off", Objective: "o1", Kind: model.KindDev, Title: "off", Status: model.CardDone, Tier: model.TierT2})
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mustAttempt(t, db, model.Attempt{
		ID: "a-off", Card: "c-off", Route: model.Route{Channel: "ch", Model: "workhorse"},
		StartedAt: started, EndedAt: started.Add(time.Minute), Outcome: model.OutcomePassed,
	})

	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Attempts != 1 || report.BalanceRecords != 0 || report.ByMode[modeOff] != 1 {
		t.Fatalf("off baseline %+v", report)
	}
	if report.AdmissionRecheckConflicts != nil || report.AdmissionRecheckStatus != "unlogged" {
		t.Fatalf("unlogged recheck coerced: %+v", report.AdmissionRecheckConflicts)
	}
	if report.Shadow.ObservedDays != nil || report.Shadow.ObservedFrom != nil {
		t.Fatalf("empty shadow span fabricated: %+v", report.Shadow)
	}
	if report.RolloutReady != nil {
		t.Fatalf("rollout ready fabricated: %v", *report.RolloutReady)
	}
	if BalanceObserved(report) {
		t.Fatal("off baseline reported balance observations")
	}
	if report.QualityGate.Source != "metrics.Compute" {
		t.Fatalf("quality gate source %q", report.QualityGate.Source)
	}
}

func TestComputeBalanceSkipsUnavailableShadowObservations(t *testing.T) {
	db := openMetricsDB(t)
	ctx := t.Context()
	seedObjective(t, db, "o1")
	mustNode(t, db, model.DesignNode{ID: "n-frozen", Objective: "o1", Layer: model.LayerDirection, Status: model.NodeFrozen})
	mustCard(t, db, model.Card{ID: "c-shadow", Objective: "o1", Node: "n-frozen", Kind: model.KindDev, Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"a-first", "a-last"} {
		at := start.Add(time.Duration(i) * 8 * 24 * time.Hour)
		mustAttempt(t, db, model.Attempt{
			ID: id, Card: "c-shadow", Route: model.Route{Channel: "alpha", Model: "workhorse"},
			StartedAt: at, EndedAt: at.Add(time.Minute), Outcome: model.OutcomePassed,
			Usage: model.Usage{Tokens: 12, Source: "event", Confidence: 1},
			RouteReason: model.RouteReason{
				RequestedTier: model.TierT2, ActualTier: model.TierT2,
				Balance: &model.BalanceRecord{
					Mode: modeShadow, Baseline: "alpha/workhorse", FallbackReason: "occupancy_unavailable", Confidence: "unknown",
				},
			},
		})
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "node:n-frozen", Type: "loop.design_round", TS: start,
		Data: []byte(`{"card":"c-shadow","progress":true}`),
	}); err != nil {
		t.Fatal(err)
	}
	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.QualityGate.Objectives) != 1 {
		t.Fatalf("missing objective quality metrics: %+v", report.QualityGate)
	}
	quality := report.QualityGate.Objectives[0]
	if quality.TokensPerFrozenNode == nil || quality.NoProgressAttempts.Value == nil || quality.TierBorrow.Value == nil {
		t.Fatalf("incomplete quality metrics: %+v", quality)
	}
	if report.RolloutReady != nil || report.Shadow.ObservedDays != nil || report.Shadow.ObservedFrom != nil || report.Shadow.ObservedTo != nil ||
		len(report.Shadow.BaselineDistribution) != 0 || len(report.Shadow.BalancedDistribution) != 0 {
		t.Fatalf("unavailable trials contributed rollout evidence: ready=%v shadow=%+v", report.RolloutReady, report.Shadow)
	}
	if report.ByMode[modeShadow] != 2 || report.UnknownOrFallback != 2 {
		t.Fatalf("unavailable trials missing from attempt diagnostics: modes=%v unknown or fallback=%d", report.ByMode, report.UnknownOrFallback)
	}

	mid := start.Add(4 * 24 * time.Hour)
	mustAttempt(t, db, model.Attempt{
		ID: "a-no-choice", Card: "c-shadow", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: mid, EndedAt: mid.Add(time.Minute), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeShadow, Baseline: "alpha/workhorse",
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "excluded", TopCandidate: "alpha/workhorse"}},
		}},
	})
	report, err = ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.RolloutReady != nil || report.Shadow.ObservedDays == nil || *report.Shadow.ObservedDays != 0 ||
		report.Shadow.BaselineDistribution["alpha"] != 1 || len(report.Shadow.BalancedDistribution) != 0 {
		t.Fatalf("valid trial without a choice: ready=%v shadow=%+v", report.RolloutReady, report.Shadow)
	}
}

func TestComputeBalanceCountsShadowManagedBoostAndGuards(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustNode(t, db, model.DesignNode{ID: "n-frozen", Objective: "o1", Layer: model.LayerDirection, Status: model.NodeFrozen})
	mustCard(t, db, model.Card{ID: "c-shadow", Objective: "o1", Node: "n-frozen", Kind: model.KindDev, Title: "shadow", Status: model.CardDone, Tier: model.TierT2})
	mustCard(t, db, model.Card{ID: "c-boost", Objective: "o1", Kind: model.KindDev, Title: "boost", Status: model.CardDone, Tier: model.TierT2})
	mustCard(t, db, model.Card{ID: "c-unknown", Objective: "o1", Kind: model.KindDev, Title: "unknown", Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	remain, reserve, cost := 0.40, 0.20, 0.05
	unknownRemain := (*float64)(nil)
	mustAttempt(t, db, model.Attempt{
		ID: "a-shadow", Card: "c-shadow", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, EndedAt: start.Add(8 * 24 * time.Hour), Outcome: model.OutcomePassed,
		Usage: model.Usage{Tokens: 12, Source: "event", Confidence: 1},
		RouteReason: model.RouteReason{
			RequestedTier: model.TierT2, ActualTier: model.TierT2,
			Filtered: []model.FilteredCandidate{
				{Channel: "beta", Model: "sidekick", Reason: reasonBalanceReserve},
				{Channel: "scarce", Model: "scarce-high", Reason: reasonManualOnly},
			},
			Balance: &model.BalanceRecord{
				Version: "v1", Mode: modeShadow, Applied: false, Baseline: "beta/sidekick", Chosen: "alpha/workhorse",
				ChosenPool: "alpha", Remaining: &remain, HardReserve: &reserve, EstimatedCost: &cost, Confidence: "confirmed",
				Pools: []model.BalancePoolCandidate{
					{PoolID: "alpha", State: "known", Remaining: &remain, HardReserve: &reserve, TopCandidate: "alpha/workhorse"},
					{PoolID: "beta", State: "excluded", ExcludeReason: reasonBalanceReserve, TopCandidate: "beta/sidekick"},
					{PoolID: "gamma", State: "unknown", Remaining: unknownRemain, TopCandidate: "gamma/other"},
				},
			},
		},
	})
	later := start.Add(8 * 24 * time.Hour)
	mustAttempt(t, db, model.Attempt{
		ID: "a-boost", Card: "c-boost", Route: model.Route{Channel: "beta", Model: "sidekick"},
		StartedAt: later, EndedAt: later.Add(time.Minute), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{
			ResetBoost: &model.ResetBoostRecord{Applied: true, Baseline: "alpha/workhorse", Chosen: "beta/sidekick", Boosted: []string{"beta/sidekick"}},
			Balance: &model.BalanceRecord{
				Version: "v1", Mode: modeBalanced, Applied: true, Baseline: "alpha/workhorse", Chosen: "beta/sidekick",
				ChosenPool: "beta", Confidence: "confirmed",
			},
		},
	})
	mustAttempt(t, db, model.Attempt{
		ID: "a-unknown", Card: "c-unknown", Route: model.Route{Channel: "other", Model: "guest"},
		StartedAt: later.Add(time.Hour), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{
			Balance: &model.BalanceRecord{
				Version: "v1", Mode: modeBalanced, Applied: false, Baseline: "other/guest", Chosen: "other/guest",
				ChosenPool: poolUnmanaged, FallbackReason: "known_pools_unavailable", Confidence: "unknown",
			},
		},
	})
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:c-shadow", Type: balanceShadowEvent, TS: start,
		Data: []byte(`{"attempt":"a-shadow","baseline":"beta/sidekick","chosen":"alpha/workhorse","mode":"shadow"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "node:n-frozen", Type: "loop.design_round", TS: start,
		Data: []byte(`{"card":"c-shadow","progress":true}`),
	}); err != nil {
		t.Fatal(err)
	}

	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.BalanceRecords != 3 || report.ByMode[modeShadow] != 1 || report.ByMode[modeBalanced] != 2 {
		t.Fatalf("mode counts %+v", report.ByMode)
	}
	if report.Managed != 2 || report.Unmanaged != 1 {
		t.Fatalf("managed/unmanaged %d/%d", report.Managed, report.Unmanaged)
	}
	if report.BoostPriorityWins != 1 {
		t.Fatalf("boost wins %d", report.BoostPriorityWins)
	}
	if report.UnknownOrFallback != 1 {
		t.Fatalf("unknown/fallback %d", report.UnknownOrFallback)
	}
	if report.FamilyReserveBlocks != 1 || report.ManualOnlyExclusions != 1 {
		t.Fatalf("guards blocks=%d manual=%d", report.FamilyReserveBlocks, report.ManualOnlyExclusions)
	}
	if report.FamilyReserveBreaches != 0 || report.ManualOnlyMisSelections != 0 {
		t.Fatalf("unexpected breach/mis-select %+v", report)
	}
	if report.Shadow.DivergenceCount != 1 || report.Shadow.DivergenceEvents != 1 {
		t.Fatalf("divergence %+v", report.Shadow)
	}
	if report.Shadow.ObservedDays == nil || *report.Shadow.ObservedDays != 0 {
		t.Fatalf("single shadow timestamp span %+v", report.Shadow.ObservedDays)
	}
	if report.Shadow.BaselineDistribution["beta"] != 1 || report.Shadow.BalancedDistribution["alpha"] != 1 {
		t.Fatalf("distribution baseline=%v balanced=%v", report.Shadow.BaselineDistribution, report.Shadow.BalancedDistribution)
	}
	if report.PoolUnknownQuotaRatio["gamma"] == nil || *report.PoolUnknownQuotaRatio["gamma"] != 1 {
		t.Fatalf("unknown ratio %+v", report.PoolUnknownQuotaRatio)
	}
	if report.PoolUnknownQuotaRatio["alpha"] == nil || *report.PoolUnknownQuotaRatio["alpha"] != 0 {
		t.Fatalf("known pool ratio %+v", report.PoolUnknownQuotaRatio["alpha"])
	}
	if _, ok := report.PoolUnknownQuotaRatio["missing"]; ok {
		t.Fatal("missing pool ratio fabricated")
	}
	if len(report.QualityGate.Objectives) != 1 || report.QualityGate.Objectives[0].TokensPerFrozenNode == nil {
		t.Fatalf("quality gate %+v", report.QualityGate)
	}
	if report.QualityGate.Objectives[0].TierBorrow.Value == nil {
		t.Fatalf("tier borrow not linked: %+v", report.QualityGate.Objectives[0].TierBorrow)
	}
}

func TestComputeBalanceDetectsReserveBreachAndManualOnlyMisSelection(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c-breach", Objective: "o1", Kind: model.KindDev, Title: "breach", Status: model.CardDone, Tier: model.TierT2})
	mustCard(t, db, model.Card{ID: "c-manual", Objective: "o1", Kind: model.KindDev, Title: "manual", Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	remain, reserve, cost := 0.22, 0.20, 0.05
	mustAttempt(t, db, model.Attempt{
		ID: "a-breach", Card: "c-breach", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeBalanced, Applied: true, Chosen: "alpha/workhorse", ChosenPool: "alpha",
			Remaining: &remain, HardReserve: &reserve, EstimatedCost: &cost,
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "known", Remaining: &remain, HardReserve: &reserve}},
		}},
	})
	mustAttempt(t, db, model.Attempt{
		ID: "a-manual", Card: "c-manual", Route: model.Route{Channel: "scarce", Model: "scarce-high"},
		StartedAt: start.Add(time.Hour), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{
			Filtered: []model.FilteredCandidate{{Channel: "scarce", Model: "scarce-high", Reason: reasonManualOnly}},
			Balance:  &model.BalanceRecord{Mode: modeShadow, Baseline: "alpha/workhorse", Chosen: "scarce/scarce-high", ChosenPool: "scarce"},
		},
	})
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:c-breach", Type: "tick_error", TS: start,
		Data: []byte(`{"error":"balance pool concurrency or reserve changed"}`),
	}); err != nil {
		t.Fatal(err)
	}

	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.FamilyReserveBreaches != 1 {
		t.Fatalf("breaches %d", report.FamilyReserveBreaches)
	}
	if report.ManualOnlyMisSelections != 1 || report.Shadow.ManualOnlyMisSelections != 1 {
		t.Fatalf("manual mis-select %+v", report)
	}
	if report.AdmissionRecheckConflicts == nil || *report.AdmissionRecheckConflicts != 1 {
		t.Fatalf("logged recheck %+v", report.AdmissionRecheckConflicts)
	}
	if report.RolloutReady == nil || *report.RolloutReady {
		t.Fatalf("hard guard should fail rollout: %+v", report.RolloutReady)
	}
}

func TestComputeBalanceDoesNotTreatUnknownQuotaAsZero(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "unknown", Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	mustAttempt(t, db, model.Attempt{
		ID: "a1", Card: "c1", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeBalanced, Chosen: "alpha/workhorse", ChosenPool: "alpha", Confidence: "unknown",
			Remaining: nil, Available: nil, EstimatedCost: nil, HardReserve: nil,
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "unknown"}},
		}},
	})
	report, err := ComputeBalance(ctx, db, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if report.FamilyReserveBreaches != 0 {
		t.Fatalf("unknown quota treated as breach: %+v", report)
	}
	if report.PoolUnknownQuotaRatio["alpha"] == nil || *report.PoolUnknownQuotaRatio["alpha"] != 1 {
		t.Fatalf("unknown ratio %+v", report.PoolUnknownQuotaRatio)
	}
}

func TestUnmeasuredPoolCountsAsUnknownWithoutReserveBreach(t *testing.T) {
	db := openMetricsDB(t)
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "unmeasured", Status: model.CardDone, Tier: model.TierT2})
	mustAttempt(t, db, model.Attempt{
		ID: "a1", Card: "c1", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: time.Now(), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeBalanced, Applied: true, Chosen: "alpha/workhorse", ChosenPool: "alpha", Confidence: "unknown",
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "unmeasured", Weight: 1, Share: 1}},
		}},
	})
	report, err := ComputeBalance(t.Context(), db, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if ratio := report.PoolUnknownQuotaRatio["alpha"]; ratio == nil || *ratio != 1 || report.FamilyReserveBreaches != 0 {
		t.Fatalf("unknown ratio %v breaches %d", ratio, report.FamilyReserveBreaches)
	}
}

func TestComputeBalanceLinksUnavailableQualityGateWithoutZero(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "plain", Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	mustAttempt(t, db, model.Attempt{
		ID: "a1", Card: "c1", Route: model.Route{Channel: "alpha", Model: "workhorse"}, StartedAt: start,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{Mode: modeShadow, Baseline: "alpha/workhorse", Chosen: "beta/sidekick", ChosenPool: "beta"}},
	})
	plain, err := Compute(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Objectives) != 1 || len(report.QualityGate.Objectives) != 1 {
		t.Fatalf("quality rows plain=%d balance=%d", len(plain.Objectives), len(report.QualityGate.Objectives))
	}
	if plain.Objectives[0].TokensPerFrozenNode != nil || report.QualityGate.Objectives[0].TokensPerFrozenNode != nil {
		t.Fatal("unavailable tokens_per_frozen_node coerced")
	}
	if plain.Objectives[0].NoProgressAttempts.Value != nil || report.QualityGate.Objectives[0].NoProgressAttempts.Value != nil {
		t.Fatal("unavailable no_progress_attempt_rate coerced")
	}
}

func TestComputeBalanceCountsDistinctEligibleCardsByPool(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	start := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, card := range []model.Card{
		{ID: "c-repeat", Objective: "o1", Kind: model.KindDev, Title: "repeat", Status: model.CardDone, Tier: model.TierT2},
		{ID: "c-other", Objective: "o1", Kind: model.KindDev, Title: "other", Status: model.CardDone, Tier: model.TierT2},
		{ID: "c-ineligible", Objective: "o1", Kind: model.KindResearch, Title: "ineligible", Status: model.CardDone, Tier: model.TierT2},
	} {
		mustCard(t, db, card)
	}
	for _, attempt := range []model.Attempt{
		{ID: "a-repeat-1", Card: "c-repeat", StartedAt: start, RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode:  modeShadow,
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "known"}, {PoolID: "beta", State: "excluded"}},
		}}},
		{ID: "a-repeat-2", Card: "c-repeat", StartedAt: start.Add(time.Minute), RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode:  modeShadow,
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "known"}, {PoolID: "beta", State: "excluded"}},
		}}},
		{ID: "a-other", Card: "c-other", StartedAt: start.Add(2 * time.Minute), RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode:  modeBalanced,
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "known"}, {PoolID: "beta", State: "known"}},
		}}},
		{ID: "a-ineligible", Card: "c-ineligible", StartedAt: start.Add(3 * time.Minute), RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeShadow, FallbackReason: "ineligible",
			Pools: []model.BalancePoolCandidate{{PoolID: "alpha", State: "known"}, {PoolID: "beta", State: "known"}},
		}}},
	} {
		mustAttempt(t, db, attempt)
	}

	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.EligibleCardsByPool["alpha"] != 2 || report.EligibleCardsByPool["beta"] != 1 {
		t.Fatalf("balanced eligible cards %+v", report.EligibleCardsByPool)
	}
	if report.Shadow.EligibleCardsByPool["alpha"] != 1 || report.Shadow.EligibleCardsByPool["beta"] != 0 {
		t.Fatalf("shadow eligible cards %+v", report.Shadow.EligibleCardsByPool)
	}
}

func TestComputeBalanceCountsShadowReservePools(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c-shadow", Objective: "o1", Kind: model.KindDev, Title: "shadow", Status: model.CardDone, Tier: model.TierT2})
	start := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	mustAttempt(t, db, model.Attempt{
		ID: "a-shadow", Card: "c-shadow", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{
			Balance: &model.BalanceRecord{
				Version: "v1", Mode: modeShadow, Applied: false, Baseline: "alpha/workhorse", Chosen: "beta/sidekick",
				ChosenPool: "beta", Confidence: "confirmed",
				Pools: []model.BalancePoolCandidate{
					{PoolID: "alpha", State: "excluded", ExcludeReason: reasonBalanceReserve, TopCandidate: "alpha/workhorse"},
					{PoolID: "beta", State: "known", TopCandidate: "beta/sidekick"},
				},
			},
		},
	})
	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.FamilyReserveBlocks != 1 {
		t.Fatalf("shadow reserve blocks %d", report.FamilyReserveBlocks)
	}
}

func TestComputeBalanceSkipsShadowReserveForIneligibleCard(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustCard(t, db, model.Card{ID: "c-ineligible", Objective: "o1", Kind: model.KindResearch, Title: "ineligible", Status: model.CardDone, Tier: model.TierT2})
	remaining, reserve, cost := 0.15, 0.20, 0.05
	mustAttempt(t, db, model.Attempt{
		ID: "a-ineligible", Card: "c-ineligible", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: modeShadow, FallbackReason: "ineligible",
			Baseline: "alpha/workhorse", Chosen: "alpha/workhorse", ChosenPool: "alpha",
			Remaining: &remaining, HardReserve: &reserve, EstimatedCost: &cost,
			Pools: []model.BalancePoolCandidate{{
				PoolID: "alpha", State: "excluded", ExcludeReason: reasonBalanceReserve,
				TopCandidate: "alpha/workhorse", Remaining: &remaining, HardReserve: &reserve,
			}},
		}},
	})

	report, err := ComputeBalance(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if report.FamilyReserveBreaches != 0 || report.Shadow.FamilyReserveBreaches != 0 || report.FamilyReserveBlocks != 0 {
		t.Errorf("ineligible shadow attempt counted as reserve breach (overall=%d shadow=%d) or block (%d)",
			report.FamilyReserveBreaches, report.Shadow.FamilyReserveBreaches, report.FamilyReserveBlocks)
	}
	if report.RolloutReady != nil {
		t.Errorf("rollout readiness should be undetermined with one observation, got %t (%v)", *report.RolloutReady, report.RolloutNotes)
	}
}
