package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRouteExplainPrintsBalanceRecord(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	remain, reserve, available, inflight, cost, hours := 0.62, 0.15, 0.40, 0.05, 0.04, 30.0
	reason := model.RouteReason{
		Filtered: []model.FilteredCandidate{
			{Channel: "beta", Model: "sidekick", Reason: "balance_reserve"},
			{Channel: "scarce", Model: "scarce-high", Reason: "manual_only"},
		},
		ResetBoost: &model.ResetBoostRecord{Applied: true, Chosen: "alpha/workhorse", Boosted: []string{"alpha/workhorse"}},
		Balance: &model.BalanceRecord{
			Version: "v1", Mode: "shadow", Applied: false, Baseline: "beta/sidekick", Chosen: "alpha/workhorse",
			ChosenPool: "alpha", BottleneckWindow: "alpha-week", Remaining: &remain, HardReserve: &reserve,
			Available: &available, InFlightReserved: &inflight, EstimatedCost: &cost, HoursUntilReset: &hours,
			Confidence: "confirmed",
			Pools: []model.BalancePoolCandidate{{
				PoolID: "alpha", State: "known", Remaining: &remain, Available: &available, HardReserve: &reserve,
				InFlightCount: 1, Weight: 1, Share: 1, TopCandidate: "alpha/workhorse",
			}},
		},
	}
	db := openBriefDB(t, home)
	t.Cleanup(func() { db.Close() })
	if err := db.CreateAttempt(t.Context(), &model.Attempt{ID: "a1", Card: "work", Index: 1, Route: model.Route{Channel: "beta", Model: "sidekick"}, RouteReason: reason}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	jsonOut := mustHome(t, home, "--json", "route", "explain", "work")
	var got routeExplanation
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil || got.Balance == nil || got.Balance.ChosenPool != "alpha" {
		t.Fatalf("json explain %s (%v)", jsonOut, err)
	}
	text := mustHome(t, home, "route", "explain", "work")
	for _, want := range []string{
		"balance", "mode=shadow", "chosen_pool=alpha", "choice=boost_priority", "bottleneck_window=alpha-week",
		"remaining=0.62", "available=0.4", "reserved=0.15", "in_flight=0.05", "estimated_cost=0.04",
		"family_reserve=0.15", "hours_until_reset=30", "shadow_diverged", "filtered beta/sidekick balance_reserve",
		"filtered scarce/scarce-high manual_only",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("explain missing %q\n%s", want, text)
		}
	}
}

func TestRouteExplainOmitsBalanceWhenAbsent(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	t.Cleanup(func() { db.Close() })
	if err := db.CreateAttempt(t.Context(), &model.Attempt{
		ID: "a1", Card: "work", RouteReason: model.RouteReason{
			Candidates: []model.RouteCandidate{{Channel: "alpha", Model: "workhorse"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	text := mustHome(t, home, "route", "explain", "work")
	if strings.Contains(text, "\nbalance\n") || strings.Contains(text, "chosen_pool=") {
		t.Fatalf("absent balance changed explain output: %s", text)
	}
}
