package route

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestDegradedChannelKeepsOtherModels(t *testing.T) {
	channels := []model.Channel{{
		ID:          "agy",
		Runner:      model.RunnerAGY,
		Family:      "gemini",
		Models:      []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Concurrency: 6,
		Health:      model.HealthDegraded,
		LastError:   "unavailable: model gemini-4-carbon-high: error: invalid model selection",
	}}
	pos := []model.Positioning{
		{ID: "carbon", Model: "gemini-4-carbon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{ID: "neon", Model: "gemini-4-neon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 2},
	}
	rt, reason, err := Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Channel != "agy" || rt.Model != "gemini-4-neon-high" {
		t.Fatalf("route %s/%s, want agy/gemini-4-neon-high; filtered=%+v", rt.Channel, rt.Model, reason.Filtered)
	}
	found := false
	for _, f := range reason.Filtered {
		if f.Model == "gemini-4-carbon-high" && f.Reason == ReasonHealth {
			found = true
		}
		if f.Model == "gemini-4-neon-high" && f.Reason == ReasonHealth {
			t.Fatalf("healthy model filtered by health: %+v", reason.Filtered)
		}
	}
	if !found {
		t.Fatalf("failed model was not filtered by health: %+v", reason.Filtered)
	}

	channels[0].LastError = ""
	_, reason, err = Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription)},
	})
	if err == nil {
		t.Fatal("manual degraded channel should still exclude every model")
	}
	for _, modelName := range []string{"gemini-4-carbon-high", "gemini-4-neon-high"} {
		ok := false
		for _, f := range reason.Filtered {
			if f.Model == modelName && f.Reason == ReasonHealth {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s not filtered on manual degradation: %+v", modelName, reason.Filtered)
		}
	}
}

func TestObjectiveChannelPinChecksReplacementModel(t *testing.T) {
	channels := []model.Channel{
		{
			ID:          "agy",
			Runner:      model.RunnerAGY,
			Family:      "gemini",
			Models:      []string{"carbon", "neon"},
			Concurrency: 6,
			Health:      model.HealthDegraded,
			LastError:   "unavailable: model carbon: invalid model selection",
		},
		{
			ID:          "web",
			Runner:      model.RunnerGrok,
			Family:      "grok",
			Models:      []string{"web-m"},
			Concurrency: 6,
			Health:      model.HealthOK,
		},
	}
	pos := []model.Positioning{
		{ID: "carbon", Model: "carbon", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 1, Capabilities: []string{"web"}},
		{ID: "neon", Model: "neon", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 2},
		{ID: "web", Model: "web-m", Family: "grok", Tiers: []model.Tier{model.TierT2}, Preference: 3, Capabilities: []string{"web"}},
	}
	rt, reason, err := Select(context.Background(), Request{
		Card:           model.Card{Kind: model.KindResearch, Tier: model.TierT2, Requires: []string{"web"}},
		Objective:      model.Objective{Channel: "agy"},
		Channels:       channels,
		Positioning:    pos,
		ChannelBilling: map[string]string{"agy": string(BillingSubscription), "web": string(BillingSubscription)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Channel != "web" || rt.Model != "web-m" {
		t.Fatalf("route %s/%s, want web/web-m; filtered=%+v", rt.Channel, rt.Model, reason.Filtered)
	}
}

func TestHealthProbeOnlyAdmitsExactScopedRoute(t *testing.T) {
	ch := model.Channel{ID: "c", Runner: model.RunnerFake, Models: []string{"a", "b"}, Health: model.HealthDegraded, LastError: model.MarkModelQuarantine("", []string{"a", "b"}, "")}
	target := model.Route{Channel: "c", Model: "b"}
	req := Request{Card: model.Card{Kind: model.KindDev, Tier: model.TierT2}, Channels: []model.Channel{ch},
		Positioning:         []model.Positioning{{Model: "a", Tiers: []model.Tier{model.TierT2}}, {Model: "b", Tiers: []model.Tier{model.TierT2}}},
		HealthProbeEligible: map[model.Route]bool{target: true}}
	if !req.healthBlocked(ch, "a"+ChannelModelSeparator+"c") || req.healthBlocked(ch, "b"+ChannelModelSeparator+"c") {
		t.Fatal("aliased names escaped exact scope")
	}
	other := ch
	other.ID = "other"
	if !req.healthBlocked(other, "b") {
		t.Fatal("allowance crossed channels")
	}
	for _, pin := range []model.Route{{}, {Channel: "c"}, {Model: "b"}, target} {
		req.Card.Channel, req.Card.Model = pin.Channel, pin.Model
		req.Quota = nil
		if rt, why, err := Select(t.Context(), req); err != nil || rt != target {
			t.Fatalf("%+v got %+v %+v %v", pin, rt, why, err)
		}
		req.Quota = blockedQuotas{reset: time.Now().Add(time.Hour)}
		if rt, _, err := Select(t.Context(), req); err == nil {
			t.Fatalf("quota bypass by %+v: %+v", pin, rt)
		}
	}
}

func TestHealthProbeAliasedPinsRespectQuotaAndPool(t *testing.T) {
	alias := "m" + ChannelModelSeparator + "c"
	ch := model.Channel{ID: "c", Runner: model.RunnerFake, Models: []string{alias}, Health: model.HealthDegraded,
		LastError: model.MarkModelQuarantine("", []string{"m"}, "")}
	for _, mode := range []string{"fixed", "manual"} {
		t.Run(mode, func(t *testing.T) {
			req := Request{Card: model.Card{Kind: model.KindDev, Channel: ch.ID, Model: alias}, Channels: []model.Channel{ch},
				HealthProbeEligible: map[model.Route]bool{{Channel: ch.ID, Model: "m"}: true}}
			if mode == "manual" {
				req.Card.ManualChannel, req.Card.ManualModel = ch.ID, alias
			}
			if rt, _, err := Select(t.Context(), req); err != nil || rt.Model != alias {
				t.Fatalf("eligible pin: %+v %v", rt, err)
			}
			check := func(want string) {
				t.Helper()
				rt, why, err := Select(t.Context(), req)
				if !errors.Is(err, ErrNoCandidate) || !hasReason(why.Filtered, ch.ID, want) {
					t.Errorf("want %s, got %+v %+v %v", want, rt, why.Filtered, err)
				}
			}
			req.Quota = blockedQuotas{reset: time.Now().Add(time.Hour)}
			check(ReasonBlocked)
			req.Quota = nil
			req.SubscriptionPolicy = &SubscriptionPolicy{PoolBlocks: map[string]PoolBlock{ch.ID: {Scopes: quota.ExhaustionScopes{"model:m": true}}}}
			check(ReasonExhaustionPool)
		})
	}
}

func TestHealthProbePinFallback(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	probe := model.Route{Channel: "c1", Model: "m1"}
	type pinCase struct {
		name, refusal                      string
		modelOnly, manual, exec, checkPool bool
		strictReview, rule                 bool
	}
	cases := []pinCase{
		{name: "manual model pool", modelOnly: true, manual: true, refusal: ReasonExhaustionPool},
		{name: "manual model quota", modelOnly: true, manual: true, refusal: ReasonBlocked},
		{name: "manual model concurrency", modelOnly: true, manual: true, refusal: ReasonConcurrency},
		{name: "channel pool", refusal: ReasonExhaustionPool},
		{name: "internal channel pool", checkPool: true, refusal: ReasonExhaustionPool},
		{name: "exec channel pool", exec: true, refusal: ReasonExhaustionPool},
		{name: "channel subscription", rule: true, refusal: ReasonSubscriptionRedline},
		{name: "exec channel subscription", exec: true, rule: true, refusal: ReasonSubscriptionRedline},
		{name: "manual channel pool", manual: true, refusal: ReasonExhaustionPool},
		{name: "manual channel redline", manual: true, refusal: ReasonRedline},
		{name: "manual channel quota", manual: true, refusal: ReasonBlocked},
	}
	for _, pin := range []pinCase{
		{name: "channel"}, {name: "checkPool", checkPool: true},
		{name: "exec", exec: true}, {name: "strictReview", strictReview: true},
	} {
		for _, refusal := range []string{ReasonRedline, ReasonBlocked, ReasonCutoff, ReasonSubscriptionRedline} {
			tc := pin
			tc.name, tc.refusal = pin.name+"/"+refusal, refusal
			cases = append(cases, tc)
		}
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{ID: probe.Channel, Runner: model.RunnerFake, Health: model.HealthDegraded,
				LastError: model.MarkModelQuarantine("", []string{probe.Model}, ""), Concurrency: 1, Redline: 0.2,
				Models: []string{"m1", "m2"}}
			req := Request{Card: model.Card{Kind: model.KindDev, Channel: ch.ID}, Channels: []model.Channel{ch},
				Now: now, HealthProbeEligible: map[model.Route]bool{probe: true}, CheckPinnedPool: tc.checkPool}
			want := model.Route{Channel: ch.ID, Model: "m2"}
			if tc.modelOnly {
				req.Card.Channel, req.Card.Model = "", probe.Model
				req.Channels[0].Models = []string{probe.Model}
				req.Channels = append(req.Channels, model.Channel{ID: "c2", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{probe.Model}})
				want = model.Route{Channel: "c2", Model: probe.Model}
			}
			if tc.manual {
				req.Card = markManualPin(req.Card)
			}
			if tc.exec {
				req.Card.Requires = []string{"exec"}
				req.Positioning = []model.Positioning{{Model: "m1", Capabilities: req.Card.Requires}, {Model: "m2", Capabilities: req.Card.Requires}}
			}
			if tc.strictReview {
				req.Card.Kind = model.KindReview
				req.ReviewRouting = ReviewRouting{Mode: RequireDifferent, AuthorModel: "author"}
			}
			if rt, why, err := Select(t.Context(), req); err != nil || rt != probe {
				t.Fatalf("admissible probe: got %+v, filtered=%+v err=%v", rt, why.Filtered, err)
			}
			switch tc.refusal {
			case ReasonExhaustionPool:
				req.SubscriptionPolicy = &SubscriptionPolicy{PoolBlocks: map[string]PoolBlock{ch.ID: {Scopes: quota.ExhaustionScopes{"model:m1": true}}}}
			case ReasonSubscriptionRedline:
				if !tc.rule {
					req.SubscriptionPolicy = &SubscriptionPolicy{Groups: map[string]bool{"*": true}, EnforceRedline: true,
						Signals: map[string]quota.SubscriptionSignal{ch.ID: subscriptionSignal(quota.SubscriptionKey(ch.SourceGroup, ch.ID), now, .1, .1, now.Add(time.Hour), 10080)}}
					break
				}
				req.SubscriptionPolicy = &SubscriptionPolicy{RuleHits: map[string]map[string][]model.SubscriptionRuleHit{
					ch.ID: {"m1": {{Mode: "on", Action: RuleExclude}}},
				}}
			case ReasonBlocked:
				req.Quota = fixedQuota{ch.ID: {Blocked: true, Reset: now.Add(time.Hour)}}
			case ReasonRedline:
				req.Quota = fixedQuota{ch.ID: {LimitTokens: 100, UsedTokens: 90}}
			case ReasonCutoff:
				req.Channels[0].Redline = 0
				req.Quota = fixedQuota{ch.ID: {LimitTokens: 100, UsedTokens: 99}}
			case ReasonConcurrency:
				req.InUse = map[string]int{ch.ID: ch.Concurrency}
			}
			if rt, why, err := Select(t.Context(), req); err != nil || rt != want {
				t.Errorf("want fallback %+v, got %+v, filtered=%+v err=%v", want, rt, why.Filtered, err)
			}
			if tc.checkPool && tc.refusal == ReasonBlocked {
				req.SubscriptionPolicy = &SubscriptionPolicy{PoolBlocks: map[string]PoolBlock{ch.ID: {Scopes: quota.ExhaustionScopes{"model:m2": true}}}}
				rt, why, err := Select(t.Context(), req)
				if !errors.Is(err, ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Model != "m2" || why.Filtered[0].Reason != ReasonExhaustionPool {
					t.Errorf("want pool refusal for m2, got %+v, filtered=%+v err=%v", rt, why.Filtered, err)
				}
			}
			req.Channels = req.Channels[:1]
			req.Channels[0].Models = []string{probe.Model}
			if rt, why, err := Select(t.Context(), req); !errors.Is(err, ErrNoCandidate) || !hasReason(why.Filtered, ch.ID, tc.refusal) {
				t.Errorf("want no candidate (%s), got %+v, filtered=%+v err=%v", tc.refusal, rt, why.Filtered, err)
			}
		})
	}
}
