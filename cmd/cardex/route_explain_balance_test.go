package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/sched"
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
	t.Cleanup(func() { _ = db.Close() })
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
	t.Cleanup(func() { _ = db.Close() })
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

func TestRouteExplainSimulateUnknownQuotaBeforeFirstAttempt(t *testing.T) {
	home := balancedCLIHome(t)
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	now := time.Now().UTC()
	for _, id := range []string{"unknown", "metered", "confirmed", "plain", "windowed", "fallback"} {
		ch := model.Channel{ID: id, Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{id}, Tier: model.TierT2}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{ID: "pos-" + id, Model: id, Tiers: []model.Tier{model.TierT2}, Preference: 1}); err != nil {
			t.Fatal(err)
		}
		if id == "confirmed" {
			if _, err := quota.SaveMappingConfirmation(home, ch, string(ch.Runner), now); err != nil {
				t.Fatal(err)
			}
		}
	}
	snap, err := quota.ReadSubscription(home, "alpha", "alpha", now)
	if err != nil || snap == nil {
		t.Fatalf("missing fixture snapshot: %v", err)
	}
	snap.CapturedAt = now.Add(-time.Hour)
	if err := quota.SaveSubscription(home, "alpha", "alpha", *snap); err != nil {
		t.Fatal(err)
	}
	cfg := `{
		"channel_billing":{"plain":"subscription","windowed":"subscription","fallback":"subscription","metered":"metered_api"},
		"active_profile":"prefer","dispatch_profiles":{"prefer":{"kinds":{"dev":{"channel":"fallback","model":"fallback"}}}},
		"subscription_routing":{"balance":{"mode":"balanced","pools":[
			{"id":"reserved","match":{"channels":["alpha","confirmed","windowed"]},"windows":[{"id":"alpha-week","reserve":0.2,"estimated_cost":0.05}]},
			{"id":"ready","match":{"channels":["beta"]},"windows":[{"id":"beta-week","estimated_cost":0.05}]},
			{"id":"spare","match":{"models":["fall*"]},"windows":[{"id":"week","estimated_cost":0.05}]}
		]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	var explain routeExplanation
	var sim struct {
		Current *sched.SimulatedRoute `json:"current"`
		Signals []routeSubscription   `json:"signals"`
	}
	if err := json.Unmarshal([]byte(mustHome(t, home, "--json", "route", "explain", "work")), &explain); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(mustHome(t, home, "--json", "route", "simulate", "work", "--policy", "current")), &sim); err != nil {
		t.Fatal(err)
	}
	// HoursUntilReset and weights vary between separate CLI calls.
	b := explain.Balance
	if sim.Current == nil || b == nil || b.ChosenPool != "ready" || !b.Applied || b.BottleneckWindow != "beta-week" ||
		b.Remaining == nil || *b.Remaining != .8 || b.Weight == nil || *b.Weight <= 0 || b.HoursUntilReset == nil || len(b.Pools) < 3 ||
		len(explain.Candidates) == 0 || len(explain.Scores) == 0 || !slices.Equal(explain.Candidates, sim.Current.Reason.Candidates) ||
		!slices.Equal(explain.Filtered, sim.Current.Reason.Filtered) || !slices.Equal(explain.Scores, sim.Current.Reason.Scores) {
		t.Fatalf("explain lost simulation evidence: %+v vs %+v (warnings %v)", explain.RouteReason, sim.Current, explain.ConfigWarnings)
	}
	for channel, reason := range map[string]string{"unknown": "unknown_quota", "metered": "unknown_quota", "alpha": "stale", "windowed": "missing", "confirmed": "missing", "fallback": "fallback_only"} {
		if !slices.ContainsFunc(explain.Filtered, func(f model.FilteredCandidate) bool { return f.Channel == channel && f.Reason == reason }) {
			t.Errorf("missing %s/%s: %+v", channel, reason, explain.Filtered)
		}
	}
	for _, statuses := range [][]routeSubscription{explain.Current, sim.Signals} {
		for id, want := range map[string]string{
			"alpha": "synthetic fault:stale", "beta": "synthetic usable", "confirmed": "confirmed_subscription missing_snapshot",
			"plain": "explicit_subscription unmeasured", "windowed": "explicit_subscription missing_snapshot",
			"metered": "metered_api missing_snapshot", "unknown": "unknown_billing missing_snapshot",
		} {
			if !slices.ContainsFunc(statuses, func(s routeSubscription) bool {
				return s.Channel == id && s.BillingBasis+" "+s.TelemetryState == want
			}) {
				t.Errorf("missing %s %s in %+v", id, want, statuses)
			}
		}
	}
	for _, verb := range []string{"explain", "simulate"} {
		text := mustHome(t, home, "route", verb, "work")
		for _, want := range []string{"filtered unknown/unknown unknown_quota", "filtered windowed/windowed missing", "filtered alpha/workhorse stale", "filtered fallback/fallback fallback_only",
			"channel plain billing_basis=explicit_subscription telemetry_state=unmeasured", "telemetry_state=fault:stale", "chosen_pool=ready"} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", verb, want)
			}
		}
	}
}

func TestRouteExplainDoctorChannelCheckWarningsAndHealth(t *testing.T) {
	home := balancedCLIHome(t)
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	for _, ch := range []model.Channel{
		{ID: "partial", Runner: model.RunnerFake, Health: model.HealthDegraded, Models: []string{"down", "up"}, LastError: model.JoinHealthScope("models", []string{"down"}, "private failure detail")},
		{ID: "locked", Runner: model.RunnerFake, Health: model.HealthAuthFailed, Models: []string{"locked"}},
	} {
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
	}
	cfg := `{"subscription_routing":{"balance":{"mode":"balanced","pools":[
		{"id":"valid","match":{"channels":["alpha"]},"windows":[{"id":"alpha-week","estimated_cost":0.05}]},
		{"id":"broken","match":{"channels":["beta"]},"unknown_policy":"allow","windows":[{"id":"beta-week","estimated_cost":0.05}]}
	]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	const warning = "invalid subscription_routing.balance.pools[1].unknown_policy"
	for _, args := range [][]string{{"route", "explain", "work"}, {"route", "simulate", "work", "--policy", "current"}, {"channel", "check"}, {"doctor"}} {
		text := mustHome(t, home, args...)
		for _, want := range []string{"scoped_models=down", "cardex channel set -id partial -health ok", "cardex channel set -id locked -health ok"} {
			if !strings.Contains(text, want) || strings.Contains(text, "private failure detail") {
				t.Errorf("%v: bad health diagnostic for %q", args, want)
			}
		}
		if args[0] == "doctor" {
			continue
		}
		if !strings.Contains(text, "config_warnings (balance_mode=off)") || !strings.Contains(text, warning) {
			t.Errorf("%v: missing warning", args)
		}
		raw := mustHome(t, home, append([]string{"--json"}, args...)...)
		var got routeConfigDiagnostics
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.BalanceMode != "off" || !slices.Contains(got.ConfigWarnings, warning) {
			t.Errorf("%v: invalid warning JSON: %+v %v", args, got, err)
		}
		if !strings.Contains(raw, "cardex channel set -id locked -health ok") || !strings.Contains(raw, "scoped_models") || strings.Contains(raw, "private failure detail") {
			t.Errorf("%v: incorrect health JSON", args)
		}
	}
}

func TestRouteExplainAllFilterReasonsWithoutBalance(t *testing.T) {
	var text strings.Builder
	for _, why := range []string{"partial", "read_failed", "unconfirmed", "unmeasured", "unknown_quota", "future_reason"} {
		writeBalanceExplain(&text, model.RouteReason{Filtered: []model.FilteredCandidate{{Channel: "ch", Model: "m", Reason: why}}})
		if !strings.Contains(text.String(), "filtered ch/m "+why+"\n") {
			t.Errorf("filter not printed: %s", why)
		}
	}
}
