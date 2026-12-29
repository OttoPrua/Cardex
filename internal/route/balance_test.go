package route

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestBalanceOffLeavesReasonNil(t *testing.T) {
	req := twoPoolRequest(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC), "off")
	req.SubscriptionPolicy.Balance = nil
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "alpha" || reason.Balance != nil {
		t.Fatalf("off route %+v balance %+v err %v", got, reason.Balance, err)
	}
	raw, err := json.Marshal(reason)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) == "" || reason.Balance != nil {
		t.Fatalf("balance leaked into off reason: %s", raw)
	}
}

func TestBalanceShareDeterministicAndPoolSizeInvariant(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.SubscriptionPolicy.Balance.Pools[0].Weight = 4
	req.SubscriptionPolicy.Balance.Pools[1].Weight = 1
	counts := map[string]int{}
	for i := 0; i < 10000; i++ {
		req.Card.ID = fmt.Sprintf("card-%d", i)
		got, reason, err := Select(context.Background(), req)
		if err != nil || reason.Balance == nil || !reason.Balance.Applied {
			t.Fatalf("card %d: %+v %+v %v", i, got, reason.Balance, err)
		}
		counts[reason.Balance.ChosenPool]++
	}
	assertShare(t, counts, "alpha", 10000, 0.80)
	assertShare(t, counts, "beta", 10000, 0.20)

	req = fourPoolRequest(now)
	counts = map[string]int{}
	want := map[string]float64{"p40": 0.40, "p10": 0.10, "p20": 0.20, "p30": 0.30}
	for i := 0; i < 10000; i++ {
		req.Card.ID = fmt.Sprintf("card-%d", i)
		_, reason, err := Select(context.Background(), req)
		if err != nil || reason.Balance == nil {
			t.Fatalf("four pool card %d: %v %+v", i, err, reason.Balance)
		}
		counts[reason.Balance.ChosenPool]++
	}
	for id, share := range want {
		assertShare(t, counts, id, 10000, share)
	}

	one := twoPoolRequest(now, "balanced")
	five := twoPoolRequest(now, "balanced")
	five.Channels[1].Models = []string{"workhorse", "workhorse-b", "workhorse-c", "workhorse-d", "workhorse-e"}
	five.Positioning = append(five.Positioning,
		model.Positioning{Model: "workhorse-b", Family: "fam-b", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		model.Positioning{Model: "workhorse-c", Family: "fam-b", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		model.Positioning{Model: "workhorse-d", Family: "fam-b", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		model.Positioning{Model: "workhorse-e", Family: "fam-b", Tiers: []model.Tier{model.TierT2}, Preference: 1},
	)
	five.SubscriptionPolicy.Balance.Pools[1].Match.Models = []string{"workhorse*"}
	oneCounts, fiveCounts := map[string]int{}, map[string]int{}
	var oneShare, fiveShare float64
	for i := 0; i < 4000; i++ {
		id := fmt.Sprintf("card-%d", i)
		one.Card.ID, five.Card.ID = id, id
		_, oneReason, err := Select(context.Background(), one)
		if err != nil {
			t.Fatal(err)
		}
		_, fiveReason, err := Select(context.Background(), five)
		if err != nil {
			t.Fatal(err)
		}
		oneCounts[oneReason.Balance.ChosenPool]++
		fiveCounts[fiveReason.Balance.ChosenPool]++
		if i == 0 {
			oneShare = poolShare(oneReason.Balance, "beta")
			fiveShare = poolShare(fiveReason.Balance, "beta")
			if poolWeightOf(oneReason.Balance, "beta") != poolWeightOf(fiveReason.Balance, "beta") {
				t.Fatalf("pool weight changed with model count: %v vs %v", poolWeightOf(oneReason.Balance, "beta"), poolWeightOf(fiveReason.Balance, "beta"))
			}
		}
	}
	if math.Abs(oneShare-fiveShare) > 1e-9 {
		t.Fatalf("share changed with model count: %v vs %v", oneShare, fiveShare)
	}
	assertShare(t, oneCounts, "beta", 4000, 0.50)
	assertShare(t, fiveCounts, "beta", 4000, 0.50)
}

func TestBalanceDeterministicAndAttemptIndexSpreads(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.Card.ID = "stable-card"
	first, _, err := Select(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		got, _, err := Select(context.Background(), req)
		if err != nil || got != first {
			t.Fatalf("call %d: %+v want %+v %v", i, got, first, err)
		}
	}
	seen := map[string]bool{}
	for i := 0; i < 40; i++ {
		req.AttemptIndex = i
		got, _, err := Select(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		seen[got.Channel] = true
	}
	if !seen["alpha"] || !seen["beta"] {
		t.Fatalf("attempt index did not spread pools: %v", seen)
	}
}

func TestBalanceBoostBeatsWeightAndReserveHolds(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.SubscriptionPolicy.Balance.Pools[0].Weight = 8
	req.SubscriptionPolicy.Balance.Pools[1].Weight = 1
	req.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"beta": {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "beta", Model: "workhorse"}}},
	}
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "beta" || reason.Balance == nil || reason.Balance.ChosenPool != "beta" {
		t.Fatalf("boost lost to weight: %+v %+v %v", got, reason.Balance, err)
	}

	boosted := twoBoostedPoolRequest(now)
	counts := map[string]int{}
	for i := 0; i < 4000; i++ {
		boosted.Card.ID = fmt.Sprintf("card-%d", i)
		_, why, err := Select(context.Background(), boosted)
		if err != nil {
			t.Fatal(err)
		}
		counts[why.Balance.ChosenPool]++
	}
	assertShare(t, counts, "alpha", 4000, 0.80)
	assertShare(t, counts, "beta", 4000, 0.20)

	reserved := twoPoolRequest(now, "balanced")
	remain := 0.12
	sig := reserved.SubscriptionPolicy.Signals["beta"]
	sig.Windows[0].Remaining = &remain
	reserved.SubscriptionPolicy.Signals["beta"] = sig
	reserved.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"beta": {"workhorse": {
			{Mode: "on", Action: RuleBoost, Channel: "beta", Model: "workhorse"},
			{Mode: "on", Action: RuleReleased, Channel: "beta", Model: "workhorse"},
		}},
	}
	got, reason, err = Select(context.Background(), reserved)
	if err != nil || got.Channel != "alpha" {
		t.Fatalf("reserve broken by boost/release: %+v %+v %v", got, reason.Filtered, err)
	}
	if !filteredHas(reason, "beta", ReasonBalanceReserve) {
		t.Fatalf("missing reserve filter: %+v", reason.Filtered)
	}

	excluded := twoPoolRequest(now, "balanced")
	excluded.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"alpha": {"workhorse": {{Mode: "on", Action: RuleExclude, Channel: "alpha", Model: "workhorse"}}},
	}
	got, reason, err = Select(context.Background(), excluded)
	if err != nil || got.Channel != "beta" {
		t.Fatalf("exclude was not hard: %+v %v", got, err)
	}
	if !filteredHas(reason, "alpha", ReasonSubscriptionRedline) {
		t.Fatalf("exclude filter %+v", reason.Filtered)
	}
}

func TestBalanceBoostFallbackBeatsOrdinaryKnownPool(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	unmanaged := boostVsOrdinaryRequest(now, "balanced")
	unmanaged.ChannelBilling = map[string]string{"alpha": string(BillingSubscription), "beta": string(BillingSubscription), "gamma": string(BillingSubscription)}
	unmanaged.Channels = append(unmanaged.Channels, model.Channel{ID: "gamma", Family: "fam-c", Health: model.HealthOK, Models: []string{"sidekick"}})
	unmanaged.Positioning = append(unmanaged.Positioning, model.Positioning{Model: "sidekick", Family: "fam-c", Tiers: []model.Tier{model.TierT2}, Preference: 1})
	unmanaged.SubscriptionPolicy.RuleHits = boostHit("gamma", "sidekick")
	for i := 0; i < 40; i++ {
		unmanaged.Card.ID = fmt.Sprintf("card-%d", i)
		got, reason, err := Select(context.Background(), unmanaged)
		if err != nil || got.Channel != "gamma" || got.Model != "sidekick" {
			t.Fatalf("boosted unmanaged lost to known pool at %d: %+v %+v %v", i, got, reason.Balance, err)
		}
		if reason.Balance == nil || reason.Balance.FallbackReason != "known_pools_unavailable" {
			t.Fatalf("boosted unmanaged fallback reason %+v", reason.Balance)
		}
	}
	assertShadowMatchesOff(t, unmanaged)

	unknown := twoPoolRequest(now, "balanced")
	unknown.SubscriptionPolicy.Balance.Pools[1].UnknownPolicy = "fallback_only"
	unknown.SubscriptionPolicy.Signals["beta"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
	unknown.SubscriptionPolicy.RuleHits = boostHit("beta", "workhorse")
	got, reason, err := Select(context.Background(), unknown)
	if err != nil || got.Channel != "beta" {
		t.Fatalf("boosted fallback_only lost to known pool: %+v %+v %v", got, reason.Balance, err)
	}
	if reason.Balance == nil || reason.Balance.FallbackReason != "stale" || reason.Balance.Remaining != nil {
		t.Fatalf("boosted unknown fallback record %+v", reason.Balance)
	}
	assertShadowMatchesOff(t, unknown)

	reserved := twoPoolRequest(now, "balanced")
	remain := 0.12
	sig := reserved.SubscriptionPolicy.Signals["beta"]
	sig.Windows[0].Remaining = &remain
	reserved.SubscriptionPolicy.Signals["beta"] = sig
	reserved.SubscriptionPolicy.RuleHits = boostHit("beta", "workhorse")
	got, reason, err = Select(context.Background(), reserved)
	if err != nil || got.Channel != "alpha" {
		t.Fatalf("reserved boost did not fall back to ordinary known pool: %+v %+v %v", got, reason.Filtered, err)
	}
	if !filteredHas(reason, "beta", ReasonBalanceReserve) {
		t.Fatalf("missing reserve filter: %+v", reason.Filtered)
	}
	assertShadowMatchesOff(t, reserved)

	excluded := twoPoolRequest(now, "balanced")
	excluded.SubscriptionPolicy.Balance.Pools[1].UnknownPolicy = "exclude"
	excluded.SubscriptionPolicy.Signals["beta"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
	excluded.SubscriptionPolicy.RuleHits = boostHit("beta", "workhorse")
	got, reason, err = Select(context.Background(), excluded)
	if err != nil || got.Channel != "alpha" {
		t.Fatalf("unknown exclude boost did not fall back: %+v %+v %v", got, reason.Filtered, err)
	}
	if reason.Balance == nil || poolState(reason.Balance, "beta") != "excluded" {
		t.Fatalf("unknown exclude boost state %+v", reason.Balance)
	}
	assertShadowMatchesOff(t, excluded)
}

func TestBalanceUnknownAndUnmanagedFallback(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.ChannelBilling = map[string]string{"alpha": string(BillingSubscription), "beta": string(BillingSubscription)}
	req.SubscriptionPolicy.Balance.Pools[1].UnknownPolicy = "exclude"
	req.SubscriptionPolicy.Signals["beta"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "alpha" {
		t.Fatalf("exclude unknown chose %+v %v", got, err)
	}
	if reason.Balance == nil || poolState(reason.Balance, "beta") != "excluded" {
		t.Fatalf("unknown exclude state %+v", reason.Balance)
	}
	if reason.Balance.Remaining != nil && got.Channel == "beta" {
		t.Fatal("unknown remaining was fabricated")
	}

	req = twoPoolRequest(now, "balanced")
	req.SubscriptionPolicy.Balance.Pools[1].UnknownPolicy = "fallback_only"
	req.SubscriptionPolicy.Signals["beta"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
	got, reason, err = Select(context.Background(), req)
	if err != nil || got.Channel != "alpha" || reason.Balance.ChosenPool != "alpha" {
		t.Fatalf("fallback_only stole known pool: %+v %+v %v", got, reason.Balance, err)
	}

	remain := 0.12
	sig := req.SubscriptionPolicy.Signals["alpha"]
	sig.Windows[0].Remaining = &remain
	req.SubscriptionPolicy.Signals["alpha"] = sig
	got, reason, err = Select(context.Background(), req)
	if err != nil || got.Channel != "beta" || reason.Balance.FallbackReason != "stale" {
		t.Fatalf("fallback_only did not cover: %+v %+v %v", got, reason.Balance, err)
	}
	if reason.Balance.Remaining != nil || reason.Balance.Available != nil {
		t.Fatalf("unknown fallback fabricated quota: %+v", reason.Balance)
	}

	req = twoPoolRequest(now, "balanced")
	req.ChannelBilling["gamma"] = string(BillingSubscription)
	req.Channels = append(req.Channels, model.Channel{ID: "gamma", Family: "fam-c", Health: model.HealthOK, Models: []string{"sidekick"}})
	req.Positioning = append(req.Positioning, model.Positioning{Model: "sidekick", Family: "fam-c", Tiers: []model.Tier{model.TierT2}, Preference: 1})
	got, reason, err = Select(context.Background(), req)
	if err != nil || got.Channel == "gamma" {
		t.Fatalf("unmanaged stole known pools: %+v %v", got, err)
	}
	remain = 0.12
	for _, id := range []string{"alpha", "beta"} {
		sig := req.SubscriptionPolicy.Signals[id]
		sig.Windows[0].Remaining = &remain
		req.SubscriptionPolicy.Signals[id] = sig
	}
	got, reason, err = Select(context.Background(), req)
	if err != nil || got.Channel != "gamma" || reason.Balance.FallbackReason != "reserve" {
		t.Fatalf("unmanaged fallback %+v %+v %v", got, reason.Balance, err)
	}
}

func unmeasuredRequest(now time.Time) Request {
	req := twoPoolRequest(now, "balanced")
	pool := &req.SubscriptionPolicy.Balance.Pools[1]
	pool.Windows, pool.UnknownPolicy = nil, "participate"
	delete(req.SubscriptionPolicy.Signals, "beta")
	return req
}

func TestUnmeasuredAnchorsToKnownThroughput(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		period                string
		hours                 time.Duration
		remaining, throughput float64
	}{
		{"5h", time.Hour, 1, 40},
		{"weekly", 100 * time.Hour, .7, .25},
	} {
		t.Run(tc.period, func(t *testing.T) {
			req := unmeasuredRequest(now)
			policy := req.SubscriptionPolicy
			window := &policy.Balance.Pools[0].Windows[0]
			window.Period, window.EstimatedCost, window.MinHorizon = tc.period, .02, time.Hour
			sig := knownSignal(now, window.ID, tc.remaining)
			sig.Windows[0].Period, sig.Windows[0].ResetAt = tc.period, now.Add(tc.hours)
			policy.Signals["alpha"] = sig
			const draws = 4000
			counts := map[string]int{}
			for i := range draws {
				req.Card.ID = fmt.Sprintf("card-%d", i)
				rt, why, err := Select(t.Context(), req)
				rec := why.Balance
				if err != nil || rec == nil || !rec.Applied || rec.ChosenPool != rt.Channel || rec.FallbackReason != "" {
					t.Fatalf("route %+v balance %+v err %v", rt, rec, err)
				}
				counts[rt.Channel]++
				p := poolByID(rec.Pools, "beta")
				if p == nil || p.State != "unmeasured" || p.Remaining != nil || p.Available != nil || p.HardReserve != nil ||
					p.HashKey == nil || p.Share != .5 || math.Abs(p.Weight-tc.throughput) > 1e-9 {
					t.Fatalf("unmeasured pool %+v", p)
				}
				if rt.Channel == "beta" && (rec.Confidence != "unknown" || rec.Remaining != nil || rec.Available != nil ||
					rec.HardReserve != nil || rec.EstimatedCost != nil || rec.HoursUntilReset != nil || rec.Share == nil || *rec.Share != .5) {
					t.Fatalf("chosen %+v", rec)
				}
			}
			assertShare(t, counts, "beta", draws, .5)
			for _, n := range []int{1, 3, 5} {
				policy.PoolInFlight = map[string]int{"beta": n}
				_, why, err := Select(t.Context(), req)
				want := 1 / (2 + .2*float64(n))
				if err != nil || math.Abs(poolShare(why.Balance, "beta")-want) > 1e-9 {
					t.Fatalf("load %d: want share %v, balance %+v err %v", n, want, why.Balance, err)
				}
			}
		})
	}
}

func TestUnmeasuredMeanUsesBaseBottlenecksInBand(t *testing.T) {
	now := time.Now()
	req := unmeasuredRequest(now)
	p := req.SubscriptionPolicy
	// Alpha's second window caps its throughput at .125, gamma's at .25.
	// Neither alpha's weight nor gamma's load should change the anchor.
	p.Balance.Pools[0].Weight = 10
	p.Balance.Pools[0].Windows = append(p.Balance.Pools[0].Windows, BalanceWindow{ID: "slow", EstimatedCost: .05})
	sig := p.Signals["alpha"]
	remaining := .3
	sig.Windows = append(sig.Windows, quota.SubscriptionWindow{ID: "slow", Remaining: &remaining, ResetAt: now.Add(48 * time.Hour)})
	p.Signals["alpha"] = sig
	req.Channels = append(req.Channels, model.Channel{ID: "gamma", Health: model.HealthOK, Models: []string{"sidekick"}})
	req.Positioning = append(req.Positioning, model.Positioning{Model: "sidekick", Tiers: []model.Tier{model.TierT2}, Preference: 1})
	p.Balance.Pools = append(p.Balance.Pools, poolFixture("gamma", "gamma", "other", 1))
	p.Signals["gamma"] = knownSignal(now, "other", .8)
	for _, id := range []string{"reserved", "unknown"} {
		req.Channels = append(req.Channels, model.Channel{ID: id, Health: model.HealthOK, Models: []string{"workhorse"}})
		req.ChannelBilling[id] = string(BillingSubscription)
		p.Balance.Pools = append(p.Balance.Pools, poolFixture(id, id, "week", 1))
	}
	p.Signals["reserved"] = knownSignal(now, "week", .22)
	p.PoolInFlight = map[string]int{"gamma": 5}
	p.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"alpha": {"workhorse": {{Mode: "on", Action: RuleDemote, Channel: "alpha", Model: "workhorse"}}},
		"beta":  {"workhorse": {{Mode: "on", Action: RuleDemote, Channel: "beta", Model: "workhorse"}}},
	}
	for _, tc := range []struct {
		pref   int
		anchor float64
	}{{1, .1875}, {2, .125}} {
		req.Positioning[1].Preference = tc.pref
		_, why, err := Select(t.Context(), req)
		if err != nil || !filteredHas(why, "reserved", ReasonBalanceReserve) || poolState(why.Balance, "unknown") != "unknown" ||
			math.Abs(poolWeightOf(why.Balance, "alpha")-.125*10*.25) > 1e-9 ||
			math.Abs(poolWeightOf(why.Balance, "beta")-tc.anchor*.25) > 1e-9 {
			t.Fatalf("preference %d: balance %+v err %v", tc.pref, why.Balance, err)
		}
	}
}

func TestUnmeasuredRejectsInvalidWindowThroughput(t *testing.T) {
	for _, invalid := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0, -1} {
		eval := quota.PoolBalanceEval{Windows: []quota.WindowBalance{
			{State: quota.WindowKnown, Throughput: 2},
			{State: quota.WindowKnown, Throughput: invalid},
		}}
		if got := baseThroughput(eval); got != 0 {
			t.Errorf("throughput with second window %v = %v, want 0", invalid, got)
		}
	}
}

func TestUnmeasuredMeanOverflowKeepsUnitThroughput(t *testing.T) {
	req := fourPoolRequest(time.Now())
	pools := req.SubscriptionPolicy.Balance.Pools
	pools[0].Windows, pools[0].UnknownPolicy = nil, "participate"
	// Each base throughput is 1.25e308. Only their unweighted sum overflows.
	for i := 1; i < len(pools); i++ {
		pools[i].Windows[0].EstimatedCost = 1e-310
		pools[i].Weight = .25
	}
	_, why, err := Select(t.Context(), req)
	if err != nil || why.Balance == nil || poolWeightOf(why.Balance, "p10") < 1e307 ||
		poolWeightOf(why.Balance, "p40") != 40 || math.IsNaN(poolShare(why.Balance, "p40")) {
		t.Fatalf("overflowed mean: balance %+v err %v", why.Balance, err)
	}
}

func TestUnmeasuredOnlyWeightedByLoad(t *testing.T) {
	req := unmeasuredRequest(time.Now())
	p := req.SubscriptionPolicy
	p.Balance.Pools[0].Windows, p.Balance.Pools[0].UnknownPolicy = nil, "participate"
	p.Balance.Pools[0].Weight = 4
	p.PoolInFlight = map[string]int{"alpha": 5}
	// A usable signal on an undeclared window must not turn alpha into a measured pool.
	_, why, err := Select(t.Context(), req)
	if err != nil || !why.Balance.Applied || poolState(why.Balance, "alpha") != "unmeasured" ||
		poolWeightOf(why.Balance, "alpha") != 2 || poolWeightOf(why.Balance, "beta") != 1 ||
		poolShare(why.Balance, "alpha") != 2.0/3 || poolShare(why.Balance, "beta") != 1.0/3 {
		t.Fatalf("balance %+v err %v", why.Balance, err)
	}
}

func TestUnmeasuredRespectsReserveAndUnmanagedFallback(t *testing.T) {
	req := unmeasuredRequest(time.Now())
	setRemain(req, "alpha", .20)
	req.Channels = append(req.Channels, model.Channel{ID: "extra", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"workhorse"}})
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt.Channel != "beta" || !why.Balance.Applied || !filteredHas(why, "alpha", ReasonBalanceReserve) ||
		poolShare(why.Balance, "beta") != 1 || poolState(why.Balance, "unmanaged") != "unmanaged" {
		t.Fatalf("route %+v reason %+v err %v", rt, why, err)
	}
	req.SubscriptionPolicy.Balance.Pools[1].MaxInflight = 1
	req.SubscriptionPolicy.PoolInFlight = map[string]int{"beta": 1}
	rt, why, err = Select(t.Context(), req)
	if err != nil || rt.Channel != "extra" || why.Balance.Applied || !filteredHas(why, "beta", ReasonPoolConcurrency) {
		t.Fatalf("fallback route %+v reason %+v err %v", rt, why, err)
	}
}

func TestParticipateChecksEveryMembersBilling(t *testing.T) {
	req := unmeasuredRequest(time.Now())
	pool := req.SubscriptionPolicy.Balance.Pools[1]
	pool.Match = BalancePoolMatch{Models: []string{"workhorse"}}
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{pool}
	req.ChannelBilling["alpha"] = string(BillingMeteredAPI)
	req.Quota = fixedQuota{"alpha": {LimitTokens: 1000, UsedTokens: 100, Ratio: .9}}
	if why := CandidateQuotaRefusal(t.Context(), req, req.Channels[0], "workhorse"); why != "" {
		t.Fatalf("local estimate should reach balance, got %s", why)
	}
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt.Channel != "beta" || !filteredHas(why, "alpha", ReasonUnknownQuota) ||
		len(why.Candidates) != 1 || poolState(why.Balance, "beta") != "unmeasured" {
		t.Fatalf("mixed billing route %+v reason %+v err %v", rt, why, err)
	}
	req.UnknownQuota = "allow"
	delete(req.ChannelBilling, "beta")
	_, why, err = Select(t.Context(), req)
	if !errors.Is(err, ErrNoCandidate) || !filteredHas(why, "alpha", ReasonUnknownQuota) || !filteredHas(why, "beta", ReasonUnknownQuota) ||
		poolState(why.Balance, "beta") != "excluded" {
		t.Fatalf("metered or unclassified member admitted: %+v err %v", why, err)
	}
}

func TestParticipateProfileAdmission(t *testing.T) {
	req := crossTierProfileRequest(model.TierT2)
	pool := &req.SubscriptionPolicy.Balance.Pools[1]
	pool.Windows, pool.UnknownPolicy = nil, "participate"
	delete(req.SubscriptionPolicy.Signals, "beta")
	rt, why, err := Select(t.Context(), req)
	rec := why.Balance
	if err != nil || rt.Channel != "beta" || !why.Profile.Applied || !rec.Applied || rec.ChosenPool != "beta" ||
		rec.FallbackReason != "" || rec.Confidence != "unknown" || rec.Remaining != nil || rec.Available != nil || rec.HardReserve != nil {
		t.Fatalf("profile %+v route %+v balance %+v err %v", why.Profile, rt, rec, err)
	}
	req.SubscriptionPolicy.PoolInFlight = map[string]int{"beta": 1}
	rt, why, err = Select(t.Context(), req)
	if err != nil || rt.Channel != "alpha" || why.Profile.Applied || why.Profile.FallbackReason != ReasonPoolConcurrency {
		t.Fatalf("full pool profile %+v route %+v err %v", why.Profile, rt, err)
	}
	req.SubscriptionPolicy.PoolInFlight = nil
	req.UnknownQuota = "allow"
	req.ChannelBilling["beta"] = string(BillingMeteredAPI)
	rt, why, err = Select(t.Context(), req)
	if err != nil || rt.Channel != "alpha" || why.Profile.Applied || why.Profile.FallbackReason != ReasonUnknownQuota ||
		!filteredHas(why, "beta", ReasonUnknownQuota) {
		t.Fatalf("metered profile %+v route %+v filtered %+v err %v", why.Profile, rt, why.Filtered, err)
	}
}

func TestBalanceProtectionBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	policy := balancedPolicy()
	req := Request{
		Card: model.Card{ID: "research", Kind: model.KindResearch, Tier: model.TierT1},
		Now:  now,
		Channels: []model.Channel{
			{ID: "t1", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
		},
		Positioning:        []model.Positioning{{Model: "workhorse", Family: "f", Tiers: []model.Tier{model.TierT1}, Preference: 1}},
		SubscriptionPolicy: &SubscriptionPolicy{Balance: policy, Signals: map[string]quota.SubscriptionSignal{"t1": knownSignal(now, "alpha-week", 0.9)}},
	}
	if _, _, err := Select(context.Background(), req); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("research borrowed T1: %v", err)
	}

	req = Request{
		Card: model.Card{ID: "borrow", Kind: model.KindDesign, Tier: model.TierT2},
		Now:  now,
		Channels: []model.Channel{
			{ID: "scarce", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
		},
		Positioning: []model.Positioning{{Model: "workhorse", Family: "f", Tiers: []model.Tier{model.TierT1}, Preference: 1}},
		SubscriptionPolicy: &SubscriptionPolicy{
			ProtectedChannels: map[string]bool{"scarce": true},
			Balance:           policy,
			Signals:           map[string]quota.SubscriptionSignal{"scarce": knownSignal(now, "alpha-week", 0.9)},
		},
	}
	if _, why, err := Select(context.Background(), req); !errors.Is(err, ErrNoCandidate) || len(why.Filtered) == 0 || why.Filtered[0].Reason != ReasonProtectedTier {
		t.Fatalf("protected borrow changed: %+v %v", why, err)
	}

	req = Request{
		Card:         model.Card{ID: "review", Kind: model.KindReview, Tier: model.TierT2, AuthorFamily: "author"},
		AuthorFamily: "author",
		Now:          now,
		Channels: []model.Channel{
			{ID: "same", Family: "author", Health: model.HealthOK, Models: []string{"workhorse"}},
			{ID: "other", Family: "other", Health: model.HealthOK, Models: []string{"sidekick"}},
		},
		Positioning: []model.Positioning{
			{Model: "workhorse", Family: "author", Tiers: []model.Tier{model.TierT2}, Preference: 1},
			{Model: "sidekick", Family: "other", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		},
		ReviewRouting: ReviewRouting{Mode: PreferDifferent, AuthorModel: "author-model"},
		SubscriptionPolicy: &SubscriptionPolicy{
			Balance: policy,
			Signals: map[string]quota.SubscriptionSignal{
				"same":  knownSignal(now, "alpha-week", 0.95),
				"other": knownSignal(now, "beta-week", 0.40),
			},
		},
	}
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "other" {
		t.Fatalf("review diversity lost: %+v %+v %v", got, reason.Filtered, err)
	}
	if !filteredHas(reason, "same", ReasonFamily) && !filteredHas(reason, "same", ReasonAuthorModel) {
		t.Fatalf("review filter missing: %+v", reason.Filtered)
	}
}

func TestBalanceShadowMatchesActiveEligibilityAndOccupancy(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		eligibleTiers []string
		wantLive      string
	}{
		{name: "eligible", eligibleTiers: []string{string(model.TierT2)}, wantLive: "beta"},
		{name: "ineligible tier", eligibleTiers: []string{string(model.TierT1)}, wantLive: "alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := twoPoolRequest(now, "balanced")
			active.SubscriptionPolicy.Balance.EligibleTiers = tc.eligibleTiers
			active.SubscriptionPolicy.Balance.Pools[0].MaxInflight = 1
			active.SubscriptionPolicy.PoolInFlight = map[string]int{"alpha": 1}
			active.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{"beta": {"beta-week": 0.05}}

			shadow := active
			shadow.Channels = append([]model.Channel(nil), active.Channels...)
			shadow.Positioning = append([]model.Positioning(nil), active.Positioning...)
			shadow.SubscriptionPolicy = clonePolicy(active.SubscriptionPolicy)
			shadow.SubscriptionPolicy.Balance = cloneBalance(active.SubscriptionPolicy.Balance)
			shadow.SubscriptionPolicy.Balance.Mode = "shadow"
			off := active
			off.Channels = append([]model.Channel(nil), active.Channels...)
			off.Positioning = append([]model.Positioning(nil), active.Positioning...)
			off.SubscriptionPolicy = clonePolicy(active.SubscriptionPolicy)
			off.SubscriptionPolicy.Balance = nil

			gotActive, activeReason, activeErr := Select(context.Background(), active)
			gotShadow, shadowReason, shadowErr := Select(context.Background(), shadow)
			gotOff, _, offErr := Select(context.Background(), off)
			if activeErr != nil || shadowErr != nil || offErr != nil {
				t.Fatalf("select errors active=%v shadow=%v off=%v", activeErr, shadowErr, offErr)
			}
			if gotActive.Channel != tc.wantLive || gotShadow != gotOff || gotShadow.Channel != "alpha" {
				t.Fatalf("routes active=%+v shadow=%+v off=%+v", gotActive, gotShadow, gotOff)
			}
			activeBalance, shadowBalance := activeReason.Balance, shadowReason.Balance
			if activeBalance == nil || shadowBalance == nil {
				t.Fatalf("missing balance records active=%+v shadow=%+v", activeBalance, shadowBalance)
			}
			if activeBalance.Chosen != shadowBalance.Chosen || activeBalance.ChosenPool != shadowBalance.ChosenPool ||
				activeBalance.FallbackReason != shadowBalance.FallbackReason || !reflect.DeepEqual(activeBalance.Pools, shadowBalance.Pools) {
				t.Fatalf("shadow trial differs active=%+v shadow=%+v", activeBalance, shadowBalance)
			}
			if shadowBalance.Applied || shadowBalance.Mode != "shadow" {
				t.Fatalf("shadow applied live balance: %+v", shadowBalance)
			}
			alpha := poolByID(shadowBalance.Pools, "alpha")
			beta := poolByID(shadowBalance.Pools, "beta")
			if alpha == nil || alpha.InFlightCount != 1 || alpha.ExcludeReason != ReasonPoolConcurrency ||
				beta == nil || beta.InFlightReserved == nil || *beta.InFlightReserved != 0.05 {
				t.Fatalf("shadow occupancy alpha=%+v beta=%+v", alpha, beta)
			}
		})
	}
}

func TestBalanceShadowMatchesActiveWhenAllPoolsExcluded(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		wantFallback string
		setup        func(*Request)
	}{
		{
			name:         "all pools at max_inflight",
			wantFallback: ReasonPoolConcurrency,
			setup: func(req *Request) {
				req.SubscriptionPolicy.Balance.Pools[0].MaxInflight = 1
				req.SubscriptionPolicy.Balance.Pools[1].MaxInflight = 1
				req.SubscriptionPolicy.PoolInFlight = map[string]int{"alpha": 1, "beta": 1}
			},
		},
		{
			name:         "all pools below hard reserve",
			wantFallback: "reserve",
			setup: func(req *Request) {
				setRemain(*req, "alpha", 0.12)
				setRemain(*req, "beta", 0.12)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := twoPoolRequest(now, "balanced")
			tc.setup(&active)

			shadow := active
			shadow.Channels = append([]model.Channel(nil), active.Channels...)
			shadow.Positioning = append([]model.Positioning(nil), active.Positioning...)
			shadow.SubscriptionPolicy = clonePolicy(active.SubscriptionPolicy)
			shadow.SubscriptionPolicy.Balance = cloneBalance(active.SubscriptionPolicy.Balance)
			shadow.SubscriptionPolicy.Balance.Mode = "shadow"

			off := active
			off.Channels = append([]model.Channel(nil), active.Channels...)
			off.Positioning = append([]model.Positioning(nil), active.Positioning...)
			off.SubscriptionPolicy = clonePolicy(active.SubscriptionPolicy)
			off.SubscriptionPolicy.Balance = nil

			_, activeReason, activeErr := Select(context.Background(), active)
			gotShadow, shadowReason, shadowErr := Select(context.Background(), shadow)
			gotOff, offReason, offErr := Select(context.Background(), off)
			if !errors.Is(activeErr, ErrNoCandidate) {
				t.Fatalf("active err=%v want ErrNoCandidate", activeErr)
			}
			if shadowErr != nil || offErr != nil {
				t.Fatalf("select errors shadow=%v off=%v", shadowErr, offErr)
			}
			if gotShadow != gotOff || gotShadow.Channel != "alpha" {
				t.Fatalf("shadow altered live route shadow=%+v off=%+v", gotShadow, gotOff)
			}
			if !reflect.DeepEqual(shadowReason.Filtered, offReason.Filtered) {
				t.Fatalf("shadow leaked filtered candidates shadow=%+v off=%+v", shadowReason.Filtered, offReason.Filtered)
			}
			activeBalance, shadowBalance := activeReason.Balance, shadowReason.Balance
			if activeBalance == nil || shadowBalance == nil {
				t.Fatalf("missing balance records active=%+v shadow=%+v", activeBalance, shadowBalance)
			}
			if activeBalance.Chosen != "" || shadowBalance.Chosen != "" {
				t.Fatalf("all-excluded chosen active=%q shadow=%q want empty string", activeBalance.Chosen, shadowBalance.Chosen)
			}
			if activeBalance.ChosenPool != "" || shadowBalance.ChosenPool != "" ||
				activeBalance.FallbackReason != tc.wantFallback || shadowBalance.FallbackReason != tc.wantFallback ||
				!reflect.DeepEqual(activeBalance.Pools, shadowBalance.Pools) {
				t.Fatalf("all-excluded balance mismatch active=%+v shadow=%+v", activeBalance, shadowBalance)
			}
			if shadowBalance.Applied || shadowBalance.Mode != "shadow" {
				t.Fatalf("shadow applied live balance: %+v", shadowBalance)
			}
		})
	}
}

func TestBalanceShadowOccupancyUnavailablePreservesBaseline(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	shadow := twoPoolRequest(now, "shadow")
	shadow.SubscriptionPolicy.BalanceOccupancyUnavailable = true

	off := twoPoolRequest(now, "off")
	off.SubscriptionPolicy.Balance = nil

	gotShadow, shadowReason, shadowErr := Select(context.Background(), shadow)
	gotOff, offReason, offErr := Select(context.Background(), off)
	if shadowErr != nil || offErr != nil {
		t.Fatalf("select errors shadow=%v off=%v", shadowErr, offErr)
	}
	if gotShadow != gotOff || gotShadow.Channel != "alpha" {
		t.Fatalf("shadow altered baseline route shadow=%+v off=%+v", gotShadow, gotOff)
	}
	if !reflect.DeepEqual(shadowReason.Filtered, offReason.Filtered) {
		t.Fatalf("shadow leaked filtered candidates shadow=%+v off=%+v", shadowReason.Filtered, offReason.Filtered)
	}
	bal := shadowReason.Balance
	if bal == nil || bal.Mode != "shadow" || bal.Applied || bal.Baseline != "alpha/workhorse" ||
		bal.Chosen != "" || bal.ChosenPool != "" || bal.FallbackReason != "occupancy_unavailable" ||
		bal.Confidence != "unknown" || len(bal.Pools) != 0 {
		t.Fatalf("unexpected shadow unavailable balance record: %+v", bal)
	}
}

func TestBalanceShadowMatchesOff(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 1000; i++ {
		off := twoPoolRequest(now, "off")
		off.Card.ID = fmt.Sprintf("card-%d", i)
		off.AttemptIndex = i % 5
		remainA := 0.30 + float64(i%50)/100
		remainB := 0.25 + float64((i*3)%50)/100
		setRemain(off, "alpha", remainA)
		setRemain(off, "beta", remainB)
		shadow := off
		shadow.Channels = append([]model.Channel(nil), off.Channels...)
		shadow.Positioning = append([]model.Positioning(nil), off.Positioning...)
		shadow.SubscriptionPolicy = clonePolicy(off.SubscriptionPolicy)
		shadow.SubscriptionPolicy.Balance = cloneBalance(off.SubscriptionPolicy.Balance)
		shadow.SubscriptionPolicy.Balance.Mode = "shadow"
		off.SubscriptionPolicy.Balance = nil
		gotOff, reasonOff, errOff := Select(context.Background(), off)
		gotShadow, reasonShadow, errShadow := Select(context.Background(), shadow)
		if errOff != nil || errShadow != nil || gotOff != gotShadow || reasonOff.Balance != nil {
			t.Fatalf("shadow diverged at %d: off %+v %v shadow %+v %v", i, gotOff, errOff, gotShadow, errShadow)
		}
		if reasonShadow.Balance == nil || reasonShadow.Balance.Applied || reasonShadow.Balance.Mode != "shadow" {
			t.Fatalf("shadow record %+v", reasonShadow.Balance)
		}
	}
}

func boostVsOrdinaryRequest(now time.Time, mode string) Request {
	return twoPoolRequest(now, mode)
}

func boostHit(channel, modelName string) map[string]map[string][]model.SubscriptionRuleHit {
	return map[string]map[string][]model.SubscriptionRuleHit{
		channel: {modelName: {{Mode: "on", Action: RuleBoost, Channel: channel, Model: modelName}}},
	}
}

func assertShadowMatchesOff(t *testing.T, balanced Request) {
	t.Helper()
	off := balanced
	off.Channels = append([]model.Channel(nil), balanced.Channels...)
	off.Positioning = append([]model.Positioning(nil), balanced.Positioning...)
	off.SubscriptionPolicy = clonePolicy(balanced.SubscriptionPolicy)
	off.SubscriptionPolicy.Balance = nil
	shadow := balanced
	shadow.Channels = append([]model.Channel(nil), balanced.Channels...)
	shadow.Positioning = append([]model.Positioning(nil), balanced.Positioning...)
	shadow.SubscriptionPolicy = clonePolicy(balanced.SubscriptionPolicy)
	shadow.SubscriptionPolicy.Balance = cloneBalance(balanced.SubscriptionPolicy.Balance)
	shadow.SubscriptionPolicy.Balance.Mode = "shadow"
	if balanced.SubscriptionPolicy.RuleHits != nil {
		off.SubscriptionPolicy.RuleHits = balanced.SubscriptionPolicy.RuleHits
		shadow.SubscriptionPolicy.RuleHits = balanced.SubscriptionPolicy.RuleHits
	}
	gotOff, reasonOff, errOff := Select(context.Background(), off)
	gotShadow, reasonShadow, errShadow := Select(context.Background(), shadow)
	if errOff != nil || errShadow != nil || gotOff != gotShadow || reasonOff.Balance != nil {
		t.Fatalf("shadow diverged from off: off %+v %v shadow %+v %v", gotOff, errOff, gotShadow, errShadow)
	}
	if reasonShadow.Balance == nil || reasonShadow.Balance.Applied || reasonShadow.Balance.Mode != "shadow" {
		t.Fatalf("shadow record %+v", reasonShadow.Balance)
	}
}

func twoPoolRequest(now time.Time, mode string) Request {
	return Request{
		Card:           model.Card{ID: "card", Kind: model.KindDev, Tier: model.TierT2},
		Now:            now,
		ChannelBilling: map[string]string{"alpha": string(BillingSubscription), "beta": string(BillingSubscription)},
		Channels: []model.Channel{
			{ID: "alpha", Family: "fam-a", Health: model.HealthOK, Models: []string{"workhorse"}},
			{ID: "beta", Family: "fam-b", Health: model.HealthOK, Models: []string{"workhorse"}},
		},
		Positioning: []model.Positioning{
			{Model: "workhorse", Family: "fam-a", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		},
		SubscriptionPolicy: &SubscriptionPolicy{
			Balance: &BalancePolicy{
				Mode: mode, InflightPenalty: 0.2, UnmanagedPolicy: "fallback_only",
				Pools: []BalancePool{
					poolFixture("alpha", "alpha", "alpha-week", 1),
					poolFixture("beta", "beta", "beta-week", 1),
				},
			},
			Signals: map[string]quota.SubscriptionSignal{
				"alpha": knownSignal(now, "alpha-week", 0.80),
				"beta":  knownSignal(now, "beta-week", 0.80),
			},
		},
	}
}

func fourPoolRequest(now time.Time) Request {
	req := twoPoolRequest(now, "balanced")
	req.Channels = []model.Channel{
		{ID: "c40", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
		{ID: "c10", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
		{ID: "c20", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
		{ID: "c30", Family: "f", Health: model.HealthOK, Models: []string{"workhorse"}},
	}
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{
		poolFixture("p40", "c40", "w40", 40),
		poolFixture("p10", "c10", "w10", 10),
		poolFixture("p20", "c20", "w20", 20),
		poolFixture("p30", "c30", "w30", 30),
	}
	req.SubscriptionPolicy.Signals = map[string]quota.SubscriptionSignal{
		"c40": knownSignal(now, "w40", 0.80),
		"c10": knownSignal(now, "w10", 0.80),
		"c20": knownSignal(now, "w20", 0.80),
		"c30": knownSignal(now, "w30", 0.80),
	}
	return req
}

func twoBoostedPoolRequest(now time.Time) Request {
	req := twoPoolRequest(now, "balanced")
	req.SubscriptionPolicy.Balance.Pools[0].Weight = 4
	req.SubscriptionPolicy.Balance.Pools[1].Weight = 1
	req.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"alpha": {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "alpha", Model: "workhorse"}}},
		"beta":  {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "beta", Model: "workhorse"}}},
	}
	return req
}

func balancedPolicy() *BalancePolicy {
	return &BalancePolicy{
		Mode: "balanced", InflightPenalty: 0.2, UnmanagedPolicy: "fallback_only",
		Pools: []BalancePool{
			poolFixture("alpha", "t1", "alpha-week", 1),
			poolFixture("alpha", "scarce", "alpha-week", 1),
			poolFixture("alpha", "same", "alpha-week", 1),
			poolFixture("beta", "other", "beta-week", 1),
		},
	}
}

func poolFixture(id, channel, window string, weight float64) BalancePool {
	return BalancePool{
		ID: id, Weight: weight, UnknownPolicy: "fallback_only",
		Match:   BalancePoolMatch{Channels: []string{channel}, Models: []string{"workhorse", "sidekick"}},
		Windows: []BalanceWindow{{ID: window, Period: "weekly", Reserve: 0.20, EstimatedCost: 0.05, MinHorizon: 6 * time.Hour}},
	}
}

func knownSignal(now time.Time, window string, remaining float64) quota.SubscriptionSignal {
	remain := remaining
	return quota.SubscriptionSignal{
		Provider: "prov", State: quota.SignalUsable, CapturedAt: now,
		Windows: []quota.SubscriptionWindow{{ID: window, Period: "weekly", Remaining: &remain, ResetAt: now.Add(48 * time.Hour)}},
	}
}

func setRemain(req Request, channel string, remaining float64) {
	sig := req.SubscriptionPolicy.Signals[channel]
	remain := remaining
	sig.Windows[0].Remaining = &remain
	req.SubscriptionPolicy.Signals[channel] = sig
}

func clonePolicy(p *SubscriptionPolicy) *SubscriptionPolicy {
	copied := *p
	copied.Signals = map[string]quota.SubscriptionSignal{}
	for k, v := range p.Signals {
		copied.Signals[k] = v
	}
	return &copied
}

func cloneBalance(p *BalancePolicy) *BalancePolicy {
	copied := *p
	copied.Pools = append([]BalancePool(nil), p.Pools...)
	return &copied
}

func assertShare(t *testing.T, counts map[string]int, pool string, total int, want float64) {
	t.Helper()
	got := float64(counts[pool]) / float64(total)
	if math.Abs(got-want) > 0.02 {
		t.Fatalf("pool %s share %.4f want %.2f ± 0.02 (counts %v)", pool, got, want, counts)
	}
}

func poolShare(record *model.BalanceRecord, id string) float64 {
	for _, pool := range record.Pools {
		if pool.PoolID == id {
			return pool.Share
		}
	}
	return 0
}

func poolWeightOf(record *model.BalanceRecord, id string) float64 {
	for _, pool := range record.Pools {
		if pool.PoolID == id {
			return pool.Weight
		}
	}
	return 0
}

func poolState(record *model.BalanceRecord, id string) string {
	for _, pool := range record.Pools {
		if pool.PoolID == id {
			return pool.State
		}
	}
	return ""
}

func filteredHas(reason model.RouteReason, channel, why string) bool {
	for _, item := range reason.Filtered {
		if item.Channel == channel && item.Reason == why {
			return true
		}
	}
	return false
}

func TestBalanceCrossBandBoundary(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, firstPool, winner string
		remaining               float64
	}{
		{"unmanaged first", "", "beta", 0.8},
		{"unknown first", "alpha", "beta", 0.8},
		{"unknown sibling in shared pool", "beta", "beta", 0.8},
		{"reserved uses first unmanaged", "", "alpha", 0.2},
		{"reserved uses first unknown", "alpha", "alpha", 0.2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CARDEX_HOME", t.TempDir())
			t.Setenv("GOCACHE", t.TempDir())
			req := twoPoolRequest(now, "balanced")
			req.Channels[1].Models = []string{"sidekick"}
			req.Channels = append([]model.Channel{{ID: "gamma", Health: model.HealthOK, Models: []string{"last"}}}, req.Channels...)
			req.ChannelBilling["gamma"] = string(BillingSubscription)
			req.Positioning = append(req.Positioning,
				model.Positioning{Model: "sidekick", Tiers: []model.Tier{model.TierT2}, Preference: 2},
				model.Positioning{Model: "last", Tiers: []model.Tier{model.TierT2}, Preference: 3})
			p := req.SubscriptionPolicy
			if tc.firstPool != "" {
				p.Signals["alpha"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
			}
			setRemain(req, "beta", tc.remaining)
			if tc.firstPool != "alpha" {
				p.Balance.Pools = p.Balance.Pools[1:]
				if tc.firstPool == "beta" {
					p.Balance.Pools[0].Match.Channels = []string{"alpha", "beta"}
				}
			}
			got, why, err := Select(t.Context(), req)
			rec := why.Balance
			if err != nil || got.Channel != tc.winner || rec == nil || rec.Baseline != "alpha/workhorse" ||
				rec.Chosen != rankedRoute(got) || rec.Applied != (tc.winner == "beta") {
				t.Fatalf("route=%+v record=%+v err=%v", got, rec, err)
			}
			if rec.Applied {
				pool := poolByID(rec.Pools, "beta")
				if pool == nil || pool.State != "known" || pool.TopCandidate != rec.Chosen || pool.Share != 1 || pool.HashKey == nil || rec.Confidence != "confirmed" {
					t.Fatalf("winning band not reflected in record: %+v", rec)
				}
			} else if !filteredHas(why, "beta", ReasonBalanceReserve) || rec.Weight != nil || rec.Share != nil {
				t.Fatalf("fallback scored or reserve missing: %+v", why)
			}
			for _, pool := range rec.Pools {
				if pool.State != "known" && (pool.Weight != 0 || pool.Share != 0 || pool.HashKey != nil) {
					t.Fatalf("fallback entered scoring: %+v", pool)
				}
			}
			p.Balance.Mode = "shadow"
			live, shadow, err := Select(t.Context(), req)
			if err != nil || live.Channel != "alpha" || shadow.Balance == nil || shadow.Balance.Applied ||
				shadow.Balance.Chosen != rec.Chosen || !reflect.DeepEqual(shadow.Balance.Pools, rec.Pools) || len(shadow.Filtered) != 0 {
				t.Fatalf("shadow route=%+v record=%+v filtered=%+v err=%v", live, shadow.Balance, shadow.Filtered, err)
			}
		})
	}
}

func TestBalanceCrossBandFallbackPreservesDemotion(t *testing.T) {
	for _, poolID := range []string{"unmanaged", "shared"} {
		t.Run(poolID, func(t *testing.T) {
			t.Setenv("CARDEX_HOME", t.TempDir())
			t.Setenv("GOCACHE", t.TempDir())
			req := twoPoolRequest(time.Now(), "off")
			req.Channels[1].Models = []string{"sidekick"}
			req.Positioning = append(req.Positioning, model.Positioning{Model: "sidekick", Tiers: []model.Tier{model.TierT2}, Preference: 2})
			p := req.SubscriptionPolicy
			p.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
				"alpha": {"workhorse": {{Mode: "on", Action: RuleDemote, Channel: "alpha", Model: "workhorse"}}},
			}
			p.Balance.Pools = nil
			if poolID == "shared" {
				pool := poolFixture(poolID, "alpha", "week", 1)
				pool.Match.Channels = []string{"alpha", "beta"}
				p.Balance.Pools = []BalancePool{pool}
				delete(p.Signals, "alpha")
				p.Signals["beta"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
			}
			baseline, _, err := Select(t.Context(), req)
			if err != nil || baseline.Channel != "beta" {
				t.Fatalf("demoted baseline=%+v err=%v", baseline, err)
			}
			for _, mode := range []string{"balanced", "shadow"} {
				p.Balance.Mode = mode
				got, why, err := Select(t.Context(), req)
				rec := why.Balance
				if err != nil || got != baseline || rec == nil || rec.Applied || rec.Baseline != rankedRoute(baseline) || rec.Chosen != rec.Baseline {
					t.Errorf("%s route=%+v record=%+v err=%v", mode, got, rec, err)
					continue
				}
				pool := poolByID(rec.Pools, poolID)
				if pool == nil || pool.TopCandidate != rec.Chosen || pool.HashKey != nil || pool.Weight != 0 ||
					(poolID == "shared" && pool.ExcludeReason != quota.ReasonStale) {
					t.Errorf("%s fallback evidence=%+v", mode, pool)
				}
			}
		})
	}
}

func TestBalanceCrossBandStaysInSelectedTier(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	tiers := []model.Tier{model.TierT1, model.TierT2, model.TierT3}
	for _, tier := range tiers {
		req := twoPoolRequest(time.Now(), "balanced")
		req.Card.Tier = tier
		req.Positioning[0].Tiers = []model.Tier{tier}
		req.SubscriptionPolicy.Balance.Pools = req.SubscriptionPolicy.Balance.Pools[1:]
		req.Channels[1].Models = []string{"sidekick"}
		for _, other := range tiers {
			if other != tier {
				req.Positioning = append(req.Positioning, model.Positioning{Model: "sidekick", Tiers: []model.Tier{other}, Preference: 2})
			}
		}
		for _, mode := range []string{"balanced", "shadow"} {
			req.SubscriptionPolicy.Balance.Mode = mode
			got, why, err := Select(t.Context(), req)
			if err != nil || got.Channel != "alpha" || why.Balance == nil || why.Balance.ChosenPool != "unmanaged" ||
				why.SelectedTier(got) != tier || why.BorrowReason != "" || poolByID(why.Balance.Pools, "beta") != nil {
				t.Fatalf("%s %s: route=%+v reason=%+v err=%v", tier, mode, got, why, err)
			}
		}
	}
}

func TestBalancePoolIDUnknownSnapshotProvider(t *testing.T) {
	for _, tc := range []struct {
		name, provider, reason, wantPool string
		changeProfile, stale             bool
	}{
		{"mismatch", "claude", quota.ReasonProviderMismatch, "alpha", false, false},
		{"changed", "codex", quota.ReasonMappingChanged, "", true, false},
		{"unconfirmed", "codex", quota.ReasonUnconfirmed, "", false, false},
		{"stale after profile change", "codex", quota.ReasonStale, "", true, true},
		{"stale before provider check", "claude", quota.ReasonStale, "alpha", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CARDEX_HOME", home)
			t.Setenv("GOCACHE", t.TempDir())
			now := time.Now().UTC()
			req := twoPoolRequest(now, "balanced")
			req.Channels = req.Channels[:1]
			ch := &req.Channels[0]
			ch.Runner = model.RunnerFake
			if tc.reason != quota.ReasonUnconfirmed {
				if _, err := quota.SaveMappingConfirmation(home, *ch, "codex", now); err != nil {
					t.Fatal(err)
				}
			}
			if tc.changeProfile {
				ch.EngineProfile = "changed"
			}
			snap := quota.Subscription{Provider: tc.provider, Source: "oauth", CapturedAt: now,
				Windows: knownSignal(now, "alpha-week", 0.8).Windows}
			if tc.stale {
				snap.CapturedAt = now.Add(-time.Hour)
			}
			if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, snap); err != nil {
				t.Fatal(err)
			}
			p := req.SubscriptionPolicy
			p.Balance.Pools = p.Balance.Pools[:1]
			p.Balance.Pools[0].Match = BalancePoolMatch{Provider: "codex"}
			p.Balance.Pools[0].UnknownPolicy = ""
			p.Signals, p.Confirmations = quota.LoadSignalsWithConfirmations(home, req.Channels, now, 0)
			if sig := p.Signals[ch.ID]; sig.UnknownWhy != tc.reason || sig.Provider != tc.provider {
				t.Fatalf("unexpected snapshot signal: %+v", sig)
			}
			if got := p.BalancePoolID(*ch, ch.Models[0]); got != tc.wantPool {
				t.Fatalf("pool = %q, want %q", got, tc.wantPool)
			}
			rt, why, err := Select(t.Context(), req)
			if tc.wantPool != "" {
				if !errors.Is(err, ErrNoCandidate) || !filteredHas(why, ch.ID, tc.reason) {
					t.Fatalf("unproven reserve admitted: route=%+v filtered=%+v err=%v", rt, why.Filtered, err)
				}
			} else if err != nil || rt.Channel != ch.ID || why.Balance.ChosenPool != "unmanaged" {
				t.Fatalf("unexpected provider binding: route=%+v balance=%+v err=%v", rt, why.Balance, err)
			}
		})
	}
}

func TestBalanceUnknownQuotaReserve(t *testing.T) {
	for _, tc := range []struct {
		name, policy, reason string
		reserve              float64
		exclude              bool
	}{
		{"missing", "", quota.ReasonMissing, 0.20, true},
		{"stale", "", quota.ReasonStale, 0.20, true},
		{"override", "fallback_only", quota.ReasonStale, 0.20, false},
		{"zero", "", quota.ReasonMissing, 0, false},
		{"explicit exclude", "exclude", quota.ReasonMissing, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CARDEX_HOME", t.TempDir())
			t.Setenv("GOCACHE", t.TempDir())
			req := twoPoolRequest(time.Now(), "balanced")
			req.Channels = req.Channels[:1]
			p := req.SubscriptionPolicy
			pool := &p.Balance.Pools[0]
			pool.UnknownPolicy, pool.Windows[0].Reserve = tc.policy, tc.reserve
			delete(p.Signals, "alpha")
			if tc.reason == quota.ReasonStale {
				p.Signals["alpha"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: tc.reason}
			}
			got, why, err := Select(t.Context(), req)
			if why.Balance == nil || why.Balance.Applied || why.Balance.FallbackReason != tc.reason {
				t.Fatalf("record=%+v err=%v", why.Balance, err)
			}
			cand := poolByID(why.Balance.Pools, "alpha")
			if cand == nil || cand.ExcludeReason != tc.reason || cand.Available != nil || cand.Remaining != nil {
				t.Fatalf("unknown quota evidence: %+v", cand)
			}
			if tc.exclude {
				if !errors.Is(err, ErrNoCandidate) || got.Channel != "" || cand.State != "excluded" || !filteredHas(why, "alpha", tc.reason) {
					t.Fatalf("unproven reserve admitted: route=%+v pool=%+v filtered=%+v err=%v", got, cand, why.Filtered, err)
				}
			} else if err != nil || got.Channel != "alpha" || cand.State != "unknown" || len(why.Filtered) != 0 {
				t.Fatalf("expected fallback: route=%+v pool=%+v err=%v", got, cand, err)
			}
			p.Balance.Mode = "shadow"
			live, shadow, err := Select(t.Context(), req)
			if err != nil || live.Channel != "alpha" || len(shadow.Filtered) != 0 || shadow.Balance == nil ||
				shadow.Balance.Chosen != why.Balance.Chosen || !reflect.DeepEqual(shadow.Balance.Pools, why.Balance.Pools) {
				t.Fatalf("shadow route=%+v record=%+v err=%v", live, shadow.Balance, err)
			}
		})
	}
}

func TestBalancePrefersLowerBandWhenHigherBandReserved(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.Channels = []model.Channel{
		{ID: "alpha", Family: "fam-a", Health: model.HealthOK, Models: []string{"workhorse"}},
		{ID: "beta", Family: "fam-b", Health: model.HealthOK, Models: []string{"sidekick"}},
	}
	req.Positioning = []model.Positioning{
		{Model: "workhorse", Family: "fam-a", Tiers: []model.Tier{model.TierT2}, Preference: 0},
		{Model: "sidekick", Family: "fam-b", Tiers: []model.Tier{model.TierT2}, Preference: 1},
	}
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{
		poolFixture("alpha", "alpha", "alpha-week", 1),
		poolFixture("beta", "beta", "beta-week", 1),
	}
	req.SubscriptionPolicy.Balance.Pools[1].Match.Models = []string{"sidekick"}
	setRemain(req, "alpha", 0.12)
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "beta" || got.Model != "sidekick" {
		t.Fatalf("reserved pref0 should yield pref1: %+v %+v %v", got, reason.Filtered, err)
	}
	if got.Channel == "alpha" {
		t.Fatal("selected the reserve-filtered pref0 candidate")
	}
	if reason.Balance == nil || reason.Balance.Chosen != "beta/sidekick" {
		t.Fatalf("chosen %+v", reason.Balance)
	}
}

func TestBalanceBoostLowerBandBeatsOrdinaryPref0(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.Channels = []model.Channel{
		{ID: "boost0", Family: "fam-0", Health: model.HealthOK, Models: []string{"workhorse"}},
		{ID: "boost1", Family: "fam-1", Health: model.HealthOK, Models: []string{"sidekick"}},
		{ID: "normal", Family: "fam-n", Health: model.HealthOK, Models: []string{"workhorse"}},
	}
	req.Positioning = []model.Positioning{
		{Model: "workhorse", Family: "fam-0", Tiers: []model.Tier{model.TierT2}, Preference: 0},
		{Model: "sidekick", Family: "fam-1", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{Model: "workhorse", Family: "fam-n", Tiers: []model.Tier{model.TierT2}, Preference: 0},
	}
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{
		poolFixture("boost0", "boost0", "b0-week", 1),
		poolFixture("boost1", "boost1", "b1-week", 1),
		poolFixture("normal", "normal", "n-week", 8),
	}
	req.SubscriptionPolicy.Balance.Pools[1].Match.Models = []string{"sidekick"}
	req.SubscriptionPolicy.Signals = map[string]quota.SubscriptionSignal{
		"boost0": knownSignal(now, "b0-week", 0.12),
		"boost1": knownSignal(now, "b1-week", 0.80),
		"normal": knownSignal(now, "n-week", 0.90),
	}
	req.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"boost0": {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "boost0", Model: "workhorse"}}},
		"boost1": {"sidekick": {{Mode: "on", Action: RuleBoost, Channel: "boost1", Model: "sidekick"}}},
	}
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "boost1" || got.Model != "sidekick" {
		t.Fatalf("boost pref1 lost to ordinary pref0: %+v %+v %v", got, reason.Balance, err)
	}
}

func TestBalanceAllReservedReturnsNoCandidate(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	setRemain(req, "alpha", 0.12)
	setRemain(req, "beta", 0.12)
	got, reason, err := Select(context.Background(), req)
	if !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("all reserved should be ErrNoCandidate, got %+v %v", got, err)
	}
	if got.Channel != "" {
		t.Fatalf("filtered candidate returned: %+v", got)
	}
	if reason.Balance == nil || reason.Balance.Chosen != "" {
		t.Fatalf("chosen leaked %+v", reason.Balance)
	}
}

func TestBalanceIneligibleAlignsChosenPoolToBaseline(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.Card.Kind = model.KindResearch
	req.SubscriptionPolicy.Balance.EligibleKinds = []string{string(model.KindDev)}
	req.SubscriptionPolicy.Balance.Pools[0].Weight = 1
	req.SubscriptionPolicy.Balance.Pools[1].Weight = 8
	setRemain(req, "alpha", 0.40)
	setRemain(req, "beta", 0.90)
	got, reason, err := Select(context.Background(), req)
	if err != nil || reason.Balance == nil {
		t.Fatalf("ineligible select %+v %+v %v", got, reason.Balance, err)
	}
	if reason.Balance.Applied || reason.Balance.FallbackReason != "ineligible" {
		t.Fatalf("ineligible record %+v", reason.Balance)
	}
	if reason.Balance.Chosen != reason.Balance.Baseline || rankedRoute(got) != reason.Balance.Baseline {
		t.Fatalf("baseline mismatch got %+v record %+v", got, reason.Balance)
	}
	wantPool := "alpha"
	if got.Channel == "beta" {
		wantPool = "beta"
	}
	if reason.Balance.ChosenPool != wantPool {
		t.Fatalf("chosen_pool %q want %q for baseline route %+v (trial leftover)", reason.Balance.ChosenPool, wantPool, got)
	}
	if reason.Balance.ChosenPool == "beta" && got.Channel == "alpha" {
		t.Fatal("ineligible record kept the trial pool")
	}
}

func rankedRoute(rt model.Route) string {
	return rt.Channel + "/" + rt.Model
}

func TestBalanceFallbackReasonsAreExact(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		want  string
		setup func(*Request)
	}{
		{name: "missing", want: "missing", setup: func(req *Request) {
			req.SubscriptionPolicy.Signals["alpha"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
		}},
		{name: "stale", want: "stale", setup: func(req *Request) {
			req.SubscriptionPolicy.Signals["alpha"] = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonStale}
		}},
		{name: "reset elapsed", want: "reset_elapsed_awaiting_snapshot", setup: func(req *Request) {
			sig := req.SubscriptionPolicy.Signals["alpha"]
			sig.Windows[0].ResetAt = now
			req.SubscriptionPolicy.Signals["alpha"] = sig
		}},
		{name: "partial", want: "partial", setup: func(req *Request) {
			sig := req.SubscriptionPolicy.Signals["alpha"]
			sig.Windows[0].Remaining = nil
			req.SubscriptionPolicy.Signals["alpha"] = sig
		}},
		{name: "reserve", want: "reserve", setup: func(req *Request) {
			setRemain(*req, "alpha", 0.12)
			req.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{"alpha": {"alpha-week": 0.01}}
		}},
		{name: "in flight reservation", want: "in_flight", setup: func(req *Request) {
			setRemain(*req, "alpha", 0.30)
			req.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{"alpha": {"alpha-week": 0.10}}
		}},
		{name: "pool concurrency", want: "pool_concurrency", setup: func(req *Request) {
			req.SubscriptionPolicy.Balance.Pools[0].MaxInflight = 1
			req.SubscriptionPolicy.PoolInFlight = map[string]int{"alpha": 1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := twoPoolRequest(now, "balanced")
			req.SubscriptionPolicy.Balance.Pools = req.SubscriptionPolicy.Balance.Pools[:1]
			req.SubscriptionPolicy.Balance.Pools[0].UnknownPolicy = "exclude"
			tc.setup(&req)
			got, reason, err := Select(context.Background(), req)
			if err != nil || got.Channel != "beta" {
				t.Fatalf("unmanaged fallback route %+v: %v", got, err)
			}
			if reason.Balance == nil || reason.Balance.FallbackReason != tc.want {
				t.Fatalf("fallback reason %+v, want %q", reason.Balance, tc.want)
			}
		})
	}
}

func TestBalanceReportsTrueBottleneckReservation(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	req.SubscriptionPolicy.Balance.Pools = req.SubscriptionPolicy.Balance.Pools[:1]
	req.SubscriptionPolicy.Balance.Pools[0].Windows = []BalanceWindow{
		{ID: "first", Period: "weekly", Reserve: 0.10, EstimatedCost: 0.05, MinHorizon: time.Hour},
		{ID: "second", Period: "daily", Reserve: 0.25, EstimatedCost: 0.05, MinHorizon: time.Hour},
	}
	first, second := 0.90, 0.40
	req.SubscriptionPolicy.Signals["alpha"] = quota.SubscriptionSignal{
		State: quota.SignalUsable,
		Windows: []quota.SubscriptionWindow{
			{ID: "first", Period: "weekly", Remaining: &first, ResetAt: now.Add(48 * time.Hour)},
			{ID: "second", Period: "daily", Remaining: &second, ResetAt: now.Add(48 * time.Hour)},
		},
	}
	req.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{"alpha": {"first": 0.11, "second": 0.07}}
	_, reason, err := Select(context.Background(), req)
	if err != nil || reason.Balance == nil {
		t.Fatalf("select: %+v %v", reason.Balance, err)
	}
	record := reason.Balance
	if record.BottleneckWindow != "second" || record.InFlightReserved == nil || *record.InFlightReserved != 0.07 ||
		record.HardReserve == nil || *record.HardReserve != 0.25 {
		t.Fatalf("bottleneck reservation %+v", record)
	}
}

func TestBalanceExplicitZeroInflightPenalty(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	without := twoPoolRequest(now, "balanced")
	_, withoutReason, err := Select(context.Background(), without)
	if err != nil {
		t.Fatal(err)
	}
	zero := twoPoolRequest(now, "balanced")
	zero.SubscriptionPolicy.Balance.InflightPenalty = 0
	zero.SubscriptionPolicy.PoolInFlight = map[string]int{"alpha": 4}
	_, zeroReason, err := Select(context.Background(), zero)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := poolWeightOf(zeroReason.Balance, "alpha"), poolWeightOf(withoutReason.Balance, "alpha"); got != want {
		t.Fatalf("explicit zero penalty weight %v, want unpenalized %v", got, want)
	}
	zero.SubscriptionPolicy.Balance.InflightPenalty = 0.2
	_, penalizedReason, err := Select(context.Background(), zero)
	if err != nil {
		t.Fatal(err)
	}
	if poolWeightOf(penalizedReason.Balance, "alpha") >= poolWeightOf(zeroReason.Balance, "alpha") {
		t.Fatalf("nonzero penalty did not reduce weight: before %+v after %+v", zeroReason.Balance, penalizedReason.Balance)
	}
}

func TestBalanceMultiChannelPoolUsesEligibleSibling(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	shared := poolFixture("shared", "alpha", "shared-week", 1)
	shared.Match.Channels = []string{"alpha", "beta"}
	shared.UnknownPolicy = "exclude"
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{shared}
	req.SubscriptionPolicy.Signals = map[string]quota.SubscriptionSignal{
		"alpha": {State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing},
		"beta":  knownSignal(now, "shared-week", 0.80),
	}
	got, reason, err := Select(context.Background(), req)
	if err != nil || got.Channel != "beta" {
		t.Fatalf("eligible sibling was dropped: %+v %+v %v", got, reason.Filtered, err)
	}
	pool := poolByID(reason.Balance.Pools, "shared")
	if pool == nil || pool.TopCandidate != "beta/workhorse" || pool.State != "known" {
		t.Fatalf("shared pool representative %+v", pool)
	}
	if !filteredHas(reason, "alpha", quota.ReasonMissing) {
		t.Fatalf("top candidate was not filtered independently: %+v", reason.Filtered)
	}
}

func TestBalanceMultiChannelUnknownFallbackIgnoresExcludedSibling(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for _, boosted := range []bool{false, true} {
		name := "ordinary fallback"
		if boosted {
			name = "boost fallback"
		}
		t.Run(name, func(t *testing.T) {
			req := twoPoolRequest(now, "balanced")
			shared := poolFixture("shared", "alpha", "shared-week", 1)
			shared.Match.Channels = []string{"alpha", "beta"}
			req.SubscriptionPolicy.Balance.Pools = []BalancePool{shared}
			req.SubscriptionPolicy.Signals = map[string]quota.SubscriptionSignal{
				"alpha": {State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing},
				"beta":  knownSignal(now, "shared-week", 0.12),
			}
			if boosted {
				req.Channels = append(req.Channels, model.Channel{ID: "gamma", Family: "fam-c", Health: model.HealthOK, Models: []string{"workhorse"}})
				req.SubscriptionPolicy.Balance.Pools = append(req.SubscriptionPolicy.Balance.Pools, poolFixture("gamma", "gamma", "gamma-week", 1))
				req.SubscriptionPolicy.Signals["gamma"] = knownSignal(now, "gamma-week", 0.80)
				req.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
					"alpha": {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "alpha", Model: "workhorse"}}},
					"beta":  {"workhorse": {{Mode: "on", Action: RuleBoost, Channel: "beta", Model: "workhorse"}}},
				}
			}
			got, reason, err := Select(context.Background(), req)
			if err != nil || got.Channel != "alpha" {
				t.Fatalf("unknown sibling lost to excluded sibling: %+v %+v %v", got, reason.Balance, err)
			}
			pool := poolByID(reason.Balance.Pools, "shared")
			if pool == nil || pool.State != "unknown" || pool.ExcludeReason != "missing" || pool.TopCandidate != "alpha/workhorse" {
				t.Fatalf("shared pool representative %+v", pool)
			}
			if reason.Balance.FallbackReason != "missing" || !filteredHas(reason, "beta", ReasonBalanceReserve) {
				t.Fatalf("fallback attribution %+v filtered %+v", reason.Balance, reason.Filtered)
			}
		})
	}
}

func TestBalanceAllInFlightExclusionsReportInFlight(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	setRemain(req, "alpha", 0.30)
	setRemain(req, "beta", 0.30)
	req.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{
		"alpha": {"alpha-week": 0.10},
		"beta":  {"beta-week": 0.10},
	}
	_, reason, err := Select(context.Background(), req)
	if !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("all in-flight exclusions returned %v", err)
	}
	if reason.Balance == nil || reason.Balance.FallbackReason != "in_flight" {
		t.Fatalf("fallback reason %+v, want in_flight", reason.Balance)
	}
}

func TestBalanceMultiChannelWeightUsesRepresentativeDemotion(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	shared := poolFixture("shared", "alpha", "shared-week", 1)
	shared.Match.Channels = []string{"alpha", "beta"}
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{shared}
	req.SubscriptionPolicy.Signals = map[string]quota.SubscriptionSignal{
		"alpha": knownSignal(now, "shared-week", 0.12),
		"beta":  knownSignal(now, "shared-week", 0.80),
	}
	req.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
		"alpha": {"workhorse": {{Mode: "on", Action: RuleDemote, Channel: "alpha", Model: "workhorse"}}},
	}
	_, reason, err := Select(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	reference := req
	reference.SubscriptionPolicy = clonePolicy(req.SubscriptionPolicy)
	reference.SubscriptionPolicy.Balance = cloneBalance(req.SubscriptionPolicy.Balance)
	reference.SubscriptionPolicy.RuleHits = nil
	_, wantReason, err := Select(context.Background(), reference)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := poolWeightOf(reason.Balance, "shared"), poolWeightOf(wantReason.Balance, "shared"); got != want || got == 0 {
		t.Fatalf("representative weight %v, want undemoted %v", got, want)
	}
}

func TestBalanceUnknownIDOnlyWindowHasNoReservedBottleneck(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	req := twoPoolRequest(now, "balanced")
	pool := poolFixture("alpha", "alpha", "custom", 1)
	pool.Windows[0].Period = ""
	pool.UnknownPolicy = "exclude"
	req.SubscriptionPolicy.Balance.Pools = []BalancePool{pool}
	req.SubscriptionPolicy.Signals["alpha"] = quota.SubscriptionSignal{
		State: quota.SignalUsable,
		Windows: []quota.SubscriptionWindow{{
			ID: "custom", ResetAt: now.Add(time.Hour),
		}},
	}
	req.SubscriptionPolicy.PoolReserved = map[string]map[string]float64{"alpha": {"custom": 0.05}}
	_, reason, err := Select(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	poolRecord := poolByID(reason.Balance.Pools, "alpha")
	if poolRecord == nil || poolRecord.State != "excluded" || poolRecord.InFlightReserved != nil {
		t.Fatalf("unknown id-only window reserved bottleneck %+v", poolRecord)
	}
}
