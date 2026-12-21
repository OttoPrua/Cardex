package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRouteShadowReportFixture(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	for _, id := range []string{"one", "two", "three", "four"} {
		mustHome(t, home, "card", "add", "--id", id, "--objective", "o1", "--title", id)
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	capture1, capture2 := start.Add(-2*time.Minute), start
	db := openBriefDB(t, home)
	for _, a := range []model.Attempt{
		{ID: "a1", Card: "one", Route: model.Route{Channel: "a", Model: "m"}, StartedAt: start, EndedAt: start.Add(5 * time.Minute), Outcome: model.OutcomeQuotaHit,
			RouteReason: model.RouteReason{Shadow: &model.SoftAvoidRecord{Baseline: "a/m", Chosen: "b/m"}, Subscription: []model.SubscriptionEvidence{
				{Channel: "a", Key: "group:history", State: "usable", CapturedAt: &capture1}, {Channel: "b", State: "unknown", UnknownWhy: "stale"},
			}}},
		{ID: "a2", Card: "one", Index: 1, Route: model.Route{Channel: "b", Model: "m"}, StartedAt: start.Add(6 * time.Minute), Outcome: model.OutcomePassed},
		{ID: "b1", Card: "two", Route: model.Route{Channel: "b", Model: "m"}, StartedAt: start.Add(time.Minute), EndedAt: start.Add(3 * time.Minute), Outcome: model.OutcomeQuotaHit},
		{ID: "c1", Card: "three", Route: model.Route{Channel: "a", Model: "m"}, StartedAt: start.Add(4 * time.Minute),
			RouteReason: model.RouteReason{Shadow: &model.SoftAvoidRecord{Baseline: "a/m", Chosen: "a/m"}, Soft: &model.SoftAvoidRecord{Applied: true, Baseline: "b/m", Chosen: "a/m"}, Subscription: []model.SubscriptionEvidence{
				{Channel: "a", Key: "group:history", State: "usable", CapturedAt: &capture2}, {Channel: "b", State: "unknown", UnknownWhy: "unconfirmed"},
			}}},
		{ID: "d1", Card: "four", Route: model.Route{Channel: "a", Model: "m"}, StartedAt: start.Add(-time.Hour), Outcome: model.OutcomeQuotaHit,
			RouteReason: model.RouteReason{Subscription: []model.SubscriptionEvidence{{Channel: "a", Key: "group:history"}}}},
	} {
		if err := db.CreateAttempt(t.Context(), &a); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw := mustHome(t, home, "route", "shadow-report", "--compare", "2026-12-01..2026-12-08", "--json")
	var got struct{ Periods []shadowPeriod }
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got.Periods) != 2 {
		t.Fatalf("%v: %s", err, raw)
	}
	before, after := got.Periods[0].Groups["group:history"], got.Periods[1].Groups["group:history"]
	if before == nil || before.Attempts != 1 || before.QuotaHitRate != 1 ||
		after == nil || after.Attempts != 2 || after.QuotaHitRate != .5 || after.Redispatches != 1 ||
		after.Decisions != 2 || after.Diverged != 1 || after.DivergedShare != .5 ||
		after.BaselineQuotaHit != 1 || after.RedispatchAfterHit != 1 || after.WouldTargetHit != 1 ||
		after.Signals != 2 || after.UnknownShare != 0 || len(after.Unknown) != 0 ||
		after.MedianAgeSeconds == nil || *after.MedianAgeSeconds != 180 || after.MedianQueueSeconds != nil {
		t.Fatalf("unexpected report: %s", raw)
	}
	soft := got.Periods[1].Groups["channel:b"]
	if after.SoftSwitches != 0 || soft == nil || soft.SoftSwitches != 1 || soft.SoftSwitchHitRate == nil || *soft.SoftSwitchHitRate != 0 {
		t.Fatalf("unexpected soft switch attribution: %s", raw)
	}
	if soft.Signals != 2 || soft.UnknownShare != 1 || soft.Unknown["stale"] != 1 || soft.Unknown["unconfirmed"] != 1 {
		t.Fatalf("unexpected candidate signal attribution: %s", raw)
	}
}

func TestRouteShadowReportSubscriptionRules(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := model.Attempt{
		Route: model.Route{Channel: "codex", Model: "gpt-6.2-sol"}, StartedAt: start,
		RouteReason: model.RouteReason{SubscriptionRules: []model.SubscriptionRuleHit{
			{Rule: "agy-week", Channel: "agy", Key: "group:agy", Model: "gemini-4-neon-xhigh", Mode: "shadow", Action: "exclude"},
			{Rule: "cursor-month", Channel: "cursor", Key: "channel:cursor", Model: "grok-4.7-high", Mode: "on", Action: "boost"},
		}},
	}
	groups := summarizeShadow([]model.Attempt{a}, nil, start, start.Add(time.Hour)).Groups
	if groups["group:agy"].RuleHits["agy-week"]["shadow:exclude"] != 1 ||
		groups["channel:cursor"].RuleHits["cursor-month"]["on:boost"] != 1 ||
		len(groups["channel:codex"].RuleHits) != 0 {
		t.Fatalf("unexpected rule attribution: %+v", groups)
	}
}

func TestRouteShadowReportAttributesSoftSwitchToBaselineGroup(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	a := model.Attempt{
		Route: model.Route{Channel: "spare", Model: "m"}, StartedAt: start, Outcome: model.OutcomeQuotaHit,
		RouteReason: model.RouteReason{
			Soft: &model.SoftAvoidRecord{Applied: true, Baseline: "trial/m", Chosen: "spare/m"},
			Subscription: []model.SubscriptionEvidence{
				{Channel: "trial", Key: "group:trial-at-dispatch"}, {Channel: "spare", Key: "group:receiving"},
			},
		},
	}
	groups := summarizeShadow([]model.Attempt{a}, []model.Channel{{ID: "trial", SourceGroup: "renamed"}}, start, start.Add(time.Hour)).Groups
	source, receive := groups["group:trial-at-dispatch"], groups["group:receiving"]
	if source == nil || source.Attempts != 0 || source.QuotaHits != 0 || source.QuotaHitRate != 0 ||
		source.SoftSwitches != 1 || source.SoftSwitchQuotaHits != 1 || source.SoftSwitchHitRate == nil || *source.SoftSwitchHitRate != 1 {
		t.Fatalf("wrong trial counters: %+v", source)
	}
	if receive == nil || receive.Attempts != 1 || receive.QuotaHits != 1 || receive.SoftSwitches != 0 {
		t.Fatalf("wrong receiving counters: %+v", receive)
	}
}

func TestRouteShadowReportGroupsCandidateSignals(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	captured := start.Add(-time.Minute)
	a := model.Attempt{
		Route: model.Route{Channel: "actual", Model: "m"}, StartedAt: start,
		RouteReason: model.RouteReason{
			Shadow: &model.SoftAvoidRecord{Baseline: "actual/m", Chosen: "candidate/m"},
			Subscription: []model.SubscriptionEvidence{
				{Channel: "actual", State: "unknown", UnknownWhy: "unconfirmed"},
				{Channel: "candidate", Key: "group:old", State: "usable", CapturedAt: &captured},
			},
		},
	}
	channels := []model.Channel{{ID: "actual", SourceGroup: "actual"}, {ID: "candidate", SourceGroup: "renamed"}}
	groups := summarizeShadow([]model.Attempt{a}, channels, start, start.Add(time.Hour)).Groups
	actual, candidate := groups["group:actual"], groups["group:old"]
	if actual == nil || actual.Signals != 1 || actual.UnknownShare != 1 || actual.MedianAgeSeconds != nil {
		t.Fatalf("wrong actual group signals: %+v", actual)
	}
	if candidate == nil || candidate.Signals != 1 || candidate.Attempts != 0 || candidate.UnknownShare != 0 ||
		candidate.MedianAgeSeconds == nil || *candidate.MedianAgeSeconds != 60 || groups["group:renamed"] != nil {
		t.Fatalf("wrong candidate group signals: %+v", candidate)
	}
}

func TestRouteShadowReportKeepsBalanceWhenSubscriptionShadowMissing(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	t.Cleanup(func() { db.Close() })
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	remain := 0.7
	if err := db.CreateAttempt(t.Context(), &model.Attempt{
		ID: "bal1", Card: "work", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, EndedAt: start.Add(time.Minute), Outcome: model.OutcomePassed,
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Version: "v1", Mode: "shadow", Applied: false, Baseline: "beta/sidekick", Chosen: "alpha/workhorse",
			ChosenPool: "alpha", Remaining: &remain, Confidence: "confirmed",
			Pools: []model.BalancePoolCandidate{
				{PoolID: "alpha", State: "known", Remaining: &remain, TopCandidate: "alpha/workhorse"},
				{PoolID: "beta", State: "known", TopCandidate: "beta/sidekick"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(t.Context(), &model.Event{
		Entity: "card:work", Type: "route_balance_shadow_diverged", TS: start,
		Data: []byte(`{"attempt":"bal1","baseline":"beta/sidekick","chosen":"alpha/workhorse","mode":"shadow"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw := mustHome(t, home, "route", "shadow", "--compare", "2026-12-01..2026-12-08", "--json")
	var got struct {
		Periods []shadowPeriod
		Balance *struct {
			BalanceRecords int `json:"balance_records"`
			Shadow         struct {
				DivergenceCount  int `json:"divergence_count"`
				DivergenceEvents int `json:"divergence_events"`
			} `json:"shadow"`
		} `json:"balance"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if got.Balance == nil || got.Balance.BalanceRecords != 1 || got.Balance.Shadow.DivergenceCount != 1 || got.Balance.Shadow.DivergenceEvents != 1 {
		t.Fatalf("balanced shadow dropped: %s", raw)
	}
	text := mustHome(t, home, "route", "shadow-report", "--compare", "2026-12-01..2026-12-08")
	if !strings.Contains(text, "均衡消耗影子统计") || !strings.Contains(text, "shadow_diverged=1") {
		t.Fatalf("human shadow missing balance: %s", text)
	}
}

func TestRouteShadowReportOmitsBalanceWhenOff(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	t.Cleanup(func() { db.Close() })
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := db.CreateAttempt(t.Context(), &model.Attempt{
		ID: "off1", Card: "work", Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: start, Outcome: model.OutcomePassed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw := mustHome(t, home, "route", "shadow-report", "--compare", "2026-12-01..2026-12-08", "--json")
	if strings.Contains(raw, `"balance"`) {
		t.Fatalf("off baseline grew a balance section: %s", raw)
	}
}
