package quota

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR4WindowBoundsMonthlyAnchorClamp(t *testing.T) {
	anchor := time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)
	w := model.QuotaWindow{Name: "monthly", ResetRule: "rolling", ResetAt: anchor, LimitTokens: 1000}

	// March 15 should clamp February's start to Feb 28 (2026 is non-leap) and end at Mar 31 (preserving day 31!).
	now := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)
	start, end, ok := WindowBounds(w, now)
	if !ok {
		t.Fatal("expected valid bounds")
	}
	wantStart := time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
	if !start.Equal(wantStart) || !end.Equal(wantEnd) {
		t.Fatalf("got [%v, %v), want [%v, %v)", start, end, wantStart, wantEnd)
	}
}

func TestPR4SnapshotDecision4AndLegacyD10(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 10, 30, 0, 0, time.UTC)
	obs := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	reset := time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC)
	reqSnap := int64(3)

	chWithObs := model.Channel{
		ID: "ch-obs",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: reset,
			LimitTokens: 100, UsedTokens: 40,
			LimitRequests: 10, UsedRequests: &reqSnap,
			ObservedAt: &obs, Confidence: 1,
		}},
	}
	chLegacy := model.Channel{
		ID: "ch-legacy",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: reset,
			LimitTokens: 100, UsedTokens: 40,
		}},
	}
	attempts := []model.Attempt{
		// Before ObservedAt -> excluded from ch-obs snapshot addition.
		{ID: "a-pre", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomePassed, StartedAt: obs.Add(-31 * time.Minute), EndedAt: obs.Add(-30 * time.Minute), Usage: model.Usage{Tokens: 15, Source: "real"}},
		// Equal to ObservedAt -> excluded (already in snapshot).
		{ID: "a-eq", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomePassed, StartedAt: obs.Add(-time.Minute), EndedAt: obs, Usage: model.Usage{Tokens: 5, Source: "real"}},
		// Strictly after ObservedAt -> added.
		{ID: "a-post1", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomePassed, StartedAt: obs, EndedAt: obs.Add(time.Minute), Usage: model.Usage{Tokens: 7, Source: "real"}},
		{ID: "a-post2", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomePassed, StartedAt: obs.Add(2 * time.Minute), EndedAt: obs.Add(20 * time.Minute), Usage: model.Usage{Tokens: 3, Source: "real"}},
		// Duplicate ID -> counted only once.
		{ID: "a-post2", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomePassed, StartedAt: obs.Add(2 * time.Minute), EndedAt: obs.Add(20 * time.Minute), Usage: model.Usage{Tokens: 3, Source: "real"}},
		// LaunchFailed with explicit unsent proof -> excluded.
		{ID: "a-lf", Route: model.Route{Channel: "ch-obs"}, Outcome: model.OutcomeLaunchFailed, ErrorClass: model.ErrorLaunchFailed, StartedAt: obs.Add(time.Minute), EndedAt: obs.Add(2 * time.Minute), Usage: model.Usage{Tokens: 99, Source: "real"}},
		// Legacy local attempt.
		{ID: "a-leg", Route: model.Route{Channel: "ch-legacy"}, Outcome: model.OutcomePassed, StartedAt: obs.Add(-time.Minute), EndedAt: obs.Add(time.Minute), Usage: model.Usage{Tokens: 15, Source: "real"}},
	}

	led, err := BuildLedger(ctx, BuildInput{Channels: []model.Channel{chWithObs, chLegacy}, Attempts: attempts, Unsent: map[string]bool{"a-lf": true}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "ch-obs")
	if err != nil {
		t.Fatal(err)
	}
	if est.UsedTokens != 50 || est.UsedRequests != 5 || est.Confidence != 1 {
		t.Fatalf("ch-obs got %+v, want usedTokens=50 usedRequests=5 conf=1", est)
	}
	leg, err := led.Remaining(ctx, "ch-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if leg.UsedTokens != 40 || leg.Confidence != 0.5 || leg.UsedRequests != 1 {
		t.Fatalf("ch-legacy got %+v, want usedTokens=40 usedRequests=1 conf=0.5", leg)
	}
}

func TestPR4SnapshotDoesNotCountSyntheticRequests(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	obs := now.Add(-10 * time.Minute)
	ch := model.Channel{
		ID: "ch",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: now.Add(time.Hour),
			LimitTokens: 1000, UsedTokens: 500, LimitRequests: 10, ObservedAt: &obs,
		}},
	}
	led, err := BuildLedger(ctx, BuildInput{Channels: []model.Channel{ch}, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	if est.UsedRequests != 0 {
		t.Fatalf("token-only snapshot created synthetic requests: %+v", est)
	}
}

func TestPR4BuildLedgerRetryAfterLeavesResetEmpty(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ra := now.Add(5 * time.Minute)
	ch := model.Channel{ID: "ch"}
	led, err := BuildLedger(ctx, BuildInput{
		Channels: []model.Channel{ch},
		Blocks: []LimitObservation{{
			Channel: "ch", ObservedAt: now, RetryAfter: &ra, Source: "unknown_reset",
		}},
		Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	if !est.Blocked || !est.Reset.IsZero() || !est.RetryAfter.Equal(ra) {
		t.Fatalf("expected Blocked=true Reset=zero RetryAfter=%v, got %+v", ra, est)
	}
}

func TestPR4ZeroStartedAtDoesNotEstimateHugeDuration(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ch := model.Channel{
		ID: "ch",
		QuotaWindows: []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", ResetAt: now.Add(time.Hour), LimitTokens: 100,
		}},
	}
	led, err := BuildLedger(ctx, BuildInput{
		Channels: []model.Channel{ch},
		Attempts: []model.Attempt{{
			ID: "a1", Route: model.Route{Channel: "ch"}, Outcome: model.OutcomePassed,
			EndedAt: now.Add(-time.Minute),
		}},
		Now: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	est, err := led.Remaining(ctx, "ch")
	if err != nil {
		t.Fatal(err)
	}
	if est.UsedTokens != 1 {
		t.Fatalf("zero StartedAt produced huge duration estimate: %+v", est)
	}
}
