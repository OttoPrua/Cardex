package route

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func subscriptionFixture() Request {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	return Request{
		Card: model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Now:  now,
		Channels: []model.Channel{
			{ID: "grok", SourceGroup: "a", Family: "g", Health: model.HealthOK, Models: []string{"m-g"}},
			{ID: "codex", SourceGroup: "b", Family: "c", Health: model.HealthOK, Models: []string{"m-c"}},
		},
		ChannelBilling: map[string]string{
			"grok":  string(BillingSubscription),
			"codex": string(BillingSubscription),
		},
		Positioning: []model.Positioning{
			{Model: "m-g", Tiers: []model.Tier{model.TierT2}, Preference: 1},
			{Model: "m-c", Tiers: []model.Tier{model.TierT2}, Preference: 2},
		},
		SubscriptionPolicy: &SubscriptionPolicy{
			Groups: map[string]bool{"*": true}, DefaultRedline: .1, SoftFloor: .15, ResetGrace: 20 * time.Minute,
			Signals: map[string]quota.SubscriptionSignal{
				"grok":  subscriptionSignal("group:a", now, .6, .6, now.Add(5*24*time.Hour), 10080),
				"codex": subscriptionSignal("group:b", now, .4, .4, now.Add(10*time.Hour), 10080),
			},
		},
	}
}

func subscriptionSignal(key string, now time.Time, floor, cycle float64, reset time.Time, minutes int) quota.SubscriptionSignal {
	return quota.SubscriptionSignal{Key: key, Provider: "codex", State: quota.SignalUsable, CapturedAt: now,
		Floor: &floor, FloorWindow: "week", FloorReset: reset, CycleRemaining: &cycle, CycleReset: reset, CycleWindow: "week", CycleMinutes: minutes}
}

func TestSelectSubscriptionDefaultGolden(t *testing.T) {
	req := subscriptionFixture()
	const golden = `{"candidates":[{"channel":"grok","model":"m-g","family":"g","tier":"T2","preference":1,"remaining":0},{"channel":"codex","model":"m-c","family":"c","tier":"T2","preference":2,"remaining":0}],"filtered":[],"scores":[{"channel":"grok","model":"m-g","score":0},{"channel":"codex","model":"m-c","score":0}]}`
	for _, policy := range []*SubscriptionPolicy{nil, req.SubscriptionPolicy} {
		req.SubscriptionPolicy = policy
		got, why, err := Select(context.Background(), req)
		if err != nil || got != (model.Route{Channel: "grok", Model: "m-g"}) {
			t.Fatalf("route %+v: %v", got, err)
		}
		data, err := json.Marshal(why)
		if err != nil || string(data) != golden {
			t.Fatalf("default route reason drift: %s (%v)", data, err)
		}
	}
}

func TestSelectSubscriptionRedline(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*Request)
		chosen string
		tier   model.Tier
	}{
		{"same tier", func(*Request) {}, "codex", model.TierT2},
		{"borrow one", func(r *Request) { r.Positioning[1].Tiers = []model.Tier{model.TierT1} }, "codex", model.TierT1},
		{"do not skip a tier", func(r *Request) {
			r.Card.Tier = model.TierT3
			r.Positioning[0].Tiers = []model.Tier{model.TierT3}
			r.Positioning[1].Tiers = []model.Tier{model.TierT1}
		}, "", model.TierNone},
		{"T1 cannot borrow", func(r *Request) {
			r.Card.Tier = model.TierT1
			r.Positioning[0].Tiers = []model.Tier{model.TierT1}
		}, "", model.TierNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := subscriptionFixture()
			p := req.SubscriptionPolicy
			p.EnforceRedline = true
			p.Signals["grok"] = subscriptionSignal("group:a", req.Now, .1, .1, req.Now.Add(time.Hour), 10080)
			tc.edit(&req)
			got, why, err := Select(context.Background(), req)
			if got.Channel != tc.chosen || why.SelectedTier(got) != tc.tier || (tc.chosen == "" && !errors.Is(err, ErrNoCandidate)) ||
				(tc.chosen != "" && err != nil) {
				t.Fatalf("route %+v, reason %+v, err %v", got, why, err)
			}
			if len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonSubscriptionRedline || why.Filtered[0].Channel != "grok" {
				t.Fatalf("filtered: %+v", why.Filtered)
			}
			e := why.Subscription[0]
			if e.Channel != "grok" || !e.RedlineHeld || e.RedlineSource != "live" || e.RedlineUntil == nil || !e.RedlineUntil.Equal(req.Now.Add(time.Hour)) {
				t.Fatalf("redline evidence: %+v", e)
			}
		})
	}
	if _, ok := upOne(model.TierT1); ok {
		t.Fatal("T1 can borrow")
	}
}

func TestSelectSubscriptionShadowAndHold(t *testing.T) {
	req := subscriptionFixture()
	p := req.SubscriptionPolicy
	key := "group:a"
	ch := req.Channels[0]
	fp := quota.MappingFingerprint(ch, "codex")
	p.Signals[ch.ID] = quota.SubscriptionSignal{Key: key, State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
	p.Holds = map[string]*quota.RedlineHold{key: {Key: key, Provider: "codex", Fingerprint: fp, Floor: .05, ResetAt: req.Now.Add(time.Hour)}}
	p.Confirmations = map[string]*quota.MappingConfirmation{key: {Key: key, Provider: "codex", Fingerprint: fp}}
	p.ShadowRedline, p.ShadowResetBoost = true, true
	got, why, err := Select(context.Background(), req)
	if err != nil || got.Channel != "grok" || len(why.Filtered) != 0 || !why.Subscription[0].RedlineHeld ||
		why.Subscription[0].RedlineSource != "persisted_hold" || why.ResetBoost.Applied || why.ResetBoost.Chosen != "codex/m-c" {
		t.Fatalf("shadow changed route or missed evidence: %+v %+v %v", got, why, err)
	}
	p.EnforceRedline = true
	got, _, err = Select(context.Background(), req)
	if err != nil || got.Channel != "codex" {
		t.Fatalf("valid persisted hold not enforced: %+v %v", got, err)
	}
	delete(p.Confirmations, key)
	got, why, err = Select(context.Background(), req)
	if err != nil || got.Channel != "grok" || why.Subscription[0].RedlineHeld {
		t.Fatalf("unknown signal with revoked mapping blocked a route: %+v %+v %v", got, why, err)
	}
}

func TestSelectSubscriptionResetBoost(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Request, *quota.SubscriptionSignal)
		want string
	}{
		{"cross preference", func(*Request, *quota.SubscriptionSignal) {}, "codex"},
		{"five hour window", func(_ *Request, s *quota.SubscriptionSignal) { s.CycleMinutes = 300 }, "grok"},
		{"legacy window length", func(_ *Request, s *quota.SubscriptionSignal) { s.CycleMinutes = 0 }, "grok"},
		{"low cycle balance", func(_ *Request, s *quota.SubscriptionSignal) { v := .19; s.CycleRemaining = &v }, "grok"},
		{"redline buffer", func(r *Request, _ *quota.SubscriptionSignal) { r.Channels[1].Redline = .36 }, "grok"},
		{"unconfirmed", func(_ *Request, s *quota.SubscriptionSignal) { s.State = quota.SignalUnknown }, "grok"},
		{"outside group", func(r *Request, _ *quota.SubscriptionSignal) {
			r.SubscriptionPolicy.Groups = map[string]bool{"group:a": true}
		}, "grok"},
		{"past reset", func(r *Request, s *quota.SubscriptionSignal) { s.CycleReset = r.Now }, "grok"},
		{"late by relative cap", func(_ *Request, s *quota.SubscriptionSignal) { s.CycleMinutes = 1440 }, "grok"},
		{"soft demoted", func(_ *Request, s *quota.SubscriptionSignal) { v := .12; s.Floor = &v }, "grok"},
		{"review keeps other family", func(r *Request, _ *quota.SubscriptionSignal) {
			r.Card.Kind, r.AuthorFamily = model.KindReview, "c"
		}, "grok"},
		{"strict pin", func(r *Request, _ *quota.SubscriptionSignal) {
			r.Card = model.Card{Kind: model.KindResearch, Body: "fixture", Requires: []string{model.RequireStrictComparison}, Channel: "grok", Model: "m-g"}
			r.Channels[0].Runner = model.RunnerClaude
			r.Channels[0].EngineProfile = "anthropic-compatible:a@" + strings.Repeat("a", 64)
			r.UnknownQuota = "allow"
		}, "grok"},
		{"earliest reset before balance", func(r *Request, _ *quota.SubscriptionSignal) {
			r.SubscriptionPolicy.Signals["grok"] = subscriptionSignal("group:a", r.Now, .8, .8, r.Now.Add(12*time.Hour), 10080)
		}, "codex"},
		{"equal reset favors higher remaining", func(r *Request, _ *quota.SubscriptionSignal) {
			r.SubscriptionPolicy.Signals["grok"] = subscriptionSignal("group:a", r.Now, .3, .3, r.Now.Add(10*time.Hour), 10080)
		}, "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := subscriptionFixture()
			p := req.SubscriptionPolicy
			p.ApplyResetBoost, p.EnforceRedline = true, true
			sig := p.Signals["codex"]
			tc.edit(&req, &sig)
			p.Signals["codex"] = sig
			if req.Card.StrictComparison() {
				p.Signals["grok"] = subscriptionSignal("group:a", req.Now, .05, .05, req.Now.Add(time.Hour), 10080)
			}
			got, why, err := Select(context.Background(), req)
			if err != nil || got.Channel != tc.want {
				t.Fatalf("route %+v, reason %+v, err %v", got, why, err)
			}
			if req.Card.StrictComparison() {
				if why.ResetBoost != nil || len(why.Subscription) != 0 {
					t.Fatalf("policy reached a strict pin: %+v", why)
				}
			} else if want := got.Channel + "/" + got.Model; why.ResetBoost == nil || why.ResetBoost.Chosen != want ||
				!why.ResetBoost.Applied || why.ResetBoost.Baseline != "grok/m-g" {
				t.Fatalf("reset explanation: %+v", why.ResetBoost)
			}
		})
	}
}

func TestSelectSubscriptionSoftAvoidAndPin(t *testing.T) {
	req := subscriptionFixture()
	req.Positioning[1].Preference = req.Positioning[0].Preference
	p := req.SubscriptionPolicy
	p.Signals["grok"] = subscriptionSignal("group:a", req.Now, .12, .4, req.Now.Add(time.Hour), 10080)
	p.ShadowSoftAvoid = true
	got, why, err := Select(context.Background(), req)
	if err != nil || got.Channel != "grok" || why.Shadow == nil || why.Shadow.Applied ||
		why.Shadow.Baseline != "grok/m-g" || why.Shadow.Chosen != "codex/m-c" ||
		len(why.Shadow.Demoted) != 1 || why.Shadow.Demoted[0] != "grok" || why.Soft != nil {
		t.Fatalf("shadow: %+v %+v %v", got, why, err)
	}
	p.ApplySoftAvoid = true
	got, why, err = Select(context.Background(), req)
	if err != nil || got.Channel != "codex" || why.Soft == nil || !why.Soft.Applied || len(why.Filtered) != 0 {
		t.Fatalf("soft: %+v %+v %v", got, why, err)
	}
	codex := p.Signals["codex"]
	p.Signals["codex"] = subscriptionSignal("group:b", req.Now, .14, .4, req.Now.Add(time.Hour), 10080)
	got, why, err = Select(context.Background(), req)
	if err != nil || got.Channel != "grok" || len(why.Soft.Demoted) != 2 || len(why.Filtered) != 0 {
		t.Fatalf("all demoted: %+v %+v %v", got, why, err)
	}
	p.Signals["codex"] = codex
	p.ResetGrace = time.Hour
	got, _, err = Select(context.Background(), req)
	if err != nil || got.Channel != "grok" {
		t.Fatalf("reset grace: %+v %v", got, err)
	}
	req.Card.Channel = "grok"
	p.EnforceRedline, p.ApplyResetBoost = true, true
	req.Channels[0].Redline = .2
	got, why, err = Select(context.Background(), req)
	if err != nil || got.Channel != "grok" || why.Soft != nil || why.ResetBoost != nil || len(why.Subscription) != 0 {
		t.Fatalf("explicit pin was changed: %+v %+v %v", got, why, err)
	}
}
