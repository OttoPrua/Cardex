package route

import (
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func crossTierProfileRequest(tier model.Tier) Request {
	req := twoPoolRequest(time.Now(), "balanced")
	req.Card.Tier = tier
	req.Channels[1].Models = []string{"sidekick"}
	req.Positioning[0].Tiers = []model.Tier{tier}
	req.Positioning = append(req.Positioning, model.Positioning{
		Model: "sidekick", Tiers: []model.Tier{model.TierT1}, Kinds: []model.CardKind{model.KindDesign},
	})
	req.Profile = &DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{
		model.KindDev: {Channel: "beta", Model: "sidekick"},
	}}
	req.SubscriptionPolicy.Balance.EligibleTiers = []string{string(tier)}
	req.SubscriptionPolicy.Balance.Pools[1].MaxInflight = 1
	return req
}

func TestProfileCrossTierDev(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	for _, tier := range []model.Tier{model.TierT2, model.TierT3} {
		for _, tc := range []struct {
			name, fallback string
			change         func(*Request)
		}{
			{"admitted", "", func(*Request) {}},
			{"reserve", ReasonBalanceReserve, func(r *Request) { setRemain(*r, "beta", .20) }},
			{"inflight", ReasonPoolConcurrency, func(r *Request) {
				r.SubscriptionPolicy.PoolInFlight = map[string]int{"beta": 1}
			}},
			{"cooldown", ReasonBlocked, func(r *Request) {
				r.Quota = fixedQuota{"beta": {Blocked: true, RetryAfter: r.Now.Add(time.Hour)}}
			}},
			{"redline", ReasonSubscriptionRedline, func(r *Request) {
				r.SubscriptionPolicy.RuleHits = map[string]map[string][]model.SubscriptionRuleHit{
					"beta": {"sidekick": {{Mode: "on", Action: RuleExclude, Channel: "beta", Model: "sidekick"}}},
				}
			}},
			{"exhausted", ReasonExhaustionPool, func(r *Request) {
				r.SubscriptionPolicy.PoolBlocks = map[string]PoolBlock{"beta": {Scopes: quota.ExhaustionScopes{"*": true}}}
			}},
			{"manual", ReasonManualOnly, func(r *Request) { r.SubscriptionPolicy.ManualOnlyModels = []string{"sidekick"} }},
			{"runtime", ReasonCompatibleRuntime, func(r *Request) { r.Channels[1].EngineProfile = model.CompatibleEnginePrefix + "hold" }},
			{"capability", ReasonCapability, func(r *Request) {
				r.Card.Requires = []string{"exec"}
				r.Positioning[0].Capabilities = []string{"exec"}
			}},
			{"missing", "not_eligible", func(r *Request) { r.Channels[1].Models = nil }},
			{"unknown", "fallback_only", func(r *Request) { delete(r.SubscriptionPolicy.Signals, "beta") }},
			{"unmanaged", "", func(r *Request) { r.SubscriptionPolicy.Balance.Pools = r.SubscriptionPolicy.Balance.Pools[:1] }},
		} {
			t.Run(string(tier)+"/"+tc.name, func(t *testing.T) {
				req := crossTierProfileRequest(tier)
				req.SubscriptionPolicy.Groups = map[string]bool{"*": true}
				req.SubscriptionPolicy.RecordSignals = true
				tc.change(&req)
				rt, why, err := Select(t.Context(), req)
				if err != nil || why.Profile == nil || why.Profile.FallbackReason != tc.fallback ||
					why.Profile.Applied != (tc.fallback == "") || why.PinSelected != nil && *why.PinSelected {
					t.Fatalf("route=%+v profile=%+v filtered=%+v err=%v", rt, why.Profile, why.Filtered, err)
				}
				if tc.fallback != "" {
					if rt.Channel != "alpha" || why.Balance.ChosenPool != "alpha" ||
						(tc.fallback == "not_eligible" && len(why.Filtered) != 0) ||
						(tc.fallback != "not_eligible" && (len(why.Filtered) != 1 || !filteredHas(why, "beta", tc.fallback))) {
						t.Fatalf("fallback=%+v balance=%+v filtered=%+v", rt, why.Balance, why.Filtered)
					}
					if tc.name == "redline" && (len(why.SubscriptionRules) != 1 || len(why.Subscription) != 2) {
						t.Fatalf("missing profile evidence: %+v / %+v", why.SubscriptionRules, why.Subscription)
					}
					return
				}
				pool := "beta"
				if tc.name == "unmanaged" {
					pool = "unmanaged"
				}
				if rt != req.Profile.Kinds[model.KindDev] || why.RequestedTier != tier || why.ActualTier != model.TierT1 ||
					why.BorrowReason != "" || why.Candidates[0].Tier != model.TierT1 || why.Balance.ChosenPool != pool {
					t.Fatalf("route=%+v reason=%+v balance=%+v", rt, why, why.Balance)
				}
			})
		}
	}
}

func TestProfileEmptyBaseline(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := crossTierProfileRequest(model.TierT3)
	req.AttemptIndex = 4
	req.Positioning = req.Positioning[1:]
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt != req.Profile.Kinds[model.KindDev] || !why.Profile.Applied || why.Balance == nil ||
		why.Balance.AttemptIndex != 4 || why.Balance.ChosenPool != "beta" || why.ActualTier != model.TierT1 {
		t.Fatalf("empty baseline: %+v %+v %+v %v", rt, why.Profile, why.Balance, err)
	}
	setRemain(req, "beta", .20)
	if _, why, err := Select(t.Context(), req); !errors.Is(err, ErrNoCandidate) || why.Balance == nil ||
		why.Profile.Applied || why.Profile.FallbackReason != ReasonBalanceReserve || !filteredHas(why, "beta", ReasonBalanceReserve) {
		t.Fatalf("empty baseline reserve: %+v %+v %v", why.Profile, why.Balance, err)
	}
}

func TestProfileBorrowedWinnerStillChecksRequestedTier(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := crossTierProfileRequest(model.TierT2)
	req.Positioning = req.Positioning[1:]
	req.Positioning[0].Kinds = nil // The preferred model is also the automatic T1 borrow.
	setRemain(req, "beta", .20)
	rt, why, err := Select(t.Context(), req)
	if !errors.Is(err, ErrNoCandidate) || why.Profile.Applied || why.Profile.FallbackReason != ReasonBalanceReserve {
		t.Fatalf("borrowed route=%+v profile=%+v balance=%+v err=%v", rt, why.Profile, why.Balance, err)
	}
}

func TestProfileBorrowEvidence(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	for _, tc := range []struct {
		name      string
		tier      model.Tier
		protected bool
		borrow    string
	}{
		{"baseline borrow", model.TierT1, false, "tier_unavailable"},
		{"protected on borrow", model.TierT1, true, ""},
		{"downward override", model.TierT3, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := crossTierProfileRequest(model.TierT2)
			req.Positioning[0].Tiers = []model.Tier{model.TierT1}
			req.Positioning[1].Tiers, req.Positioning[1].Kinds = []model.Tier{tc.tier}, nil
			req.SubscriptionPolicy.ProtectedChannels = map[string]bool{"beta": tc.protected}
			rt, why, err := Select(t.Context(), req)
			if err != nil || rt != req.Profile.Kinds[model.KindDev] || !why.Profile.Applied ||
				why.ActualTier != tc.tier || why.BorrowReason != tc.borrow || len(why.Filtered) != 0 {
				t.Fatalf("winner=%+v borrow=%q filtered=%+v err=%v", rt, why.BorrowReason, why.Filtered, err)
			}
		})
	}
}

func TestProfileCatalogTierAndAlias(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := crossTierProfileRequest(model.TierT3)
	name := "sidekick" + ChannelModelSeparator + "beta"
	req.Channels[1].Models = []string{name}
	req.Channels[1].Tier = model.TierT1
	req.Positioning = req.Positioning[:1]
	check := func(want model.Tier) {
		t.Helper()
		rt, why, err := Select(t.Context(), req)
		if err != nil || rt.Model != name || !why.Profile.Applied || why.SelectedTier(rt) != want {
			t.Fatalf("want %s, route=%+v profile=%+v candidates=%+v err=%v", want, rt, why.Profile, why.Candidates, err)
		}
	}
	check(model.TierT1)
	req.Channels[1].Tier = model.TierNone
	check(model.TierT3)
	req.Positioning = append(req.Positioning, model.Positioning{
		Model: name, Kinds: []model.CardKind{model.KindDesign}, Tiers: []model.Tier{model.TierT1, model.TierT2},
	})
	check(model.TierT2)
	req.Card.Tier = model.TierT2
	req.Positioning[1].Tiers = []model.Tier{model.TierT3, model.TierT1}
	check(model.TierT1)
}

func TestProfileBalanceAdmission(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now := time.Now()
	for _, tc := range []struct {
		name      string
		remaining float64
		busy      int
		want      string
	}{
		{"admitted", .80, 0, ""},
		{"reserve", .20, 0, ReasonBalanceReserve},
		{"below", .15, 0, ReasonBalanceReserve},
		{"inflight", .80, 1, ReasonPoolConcurrency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := twoPoolRequest(now, "balanced")
			// The first preference band wins before balance visits beta.
			req.Channels[1].Models = []string{"sidekick"}
			req.Positioning = append(req.Positioning, model.Positioning{Model: "sidekick", Tiers: []model.Tier{model.TierT2}, Preference: 2})
			req.SubscriptionPolicy.Balance.Pools[1].MaxInflight = 1
			req.SubscriptionPolicy.PoolInFlight = map[string]int{"beta": tc.busy}
			setRemain(req, "beta", tc.remaining)
			preferred := model.Route{Channel: "beta", Model: "sidekick"}
			req.Profile = &DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{model.KindDev: preferred}}
			if ch, name := EffectivePin(req); ch != "" || name != "" {
				t.Fatal("profile became a pin")
			}
			got, why, err := Select(t.Context(), req)
			want := preferred
			if tc.want != "" {
				want = model.Route{Channel: "alpha", Model: "workhorse"}
			}
			if err != nil || got != want || why.Profile == nil || why.Profile.Preferred != preferred ||
				why.Profile.Applied != (tc.want == "") || why.Profile.FallbackReason != tc.want ||
				(why.PinSelected != nil && *why.PinSelected) || why.Balance.ChosenPool != want.Channel ||
				why.Candidates[0].Channel != want.Channel || why.Scores[0].Channel != want.Channel {
				t.Fatalf("got %+v reason %+v profile %+v balance %+v err %v", got, why, why.Profile, why.Balance, err)
			}
			if tc.want != "" && !filteredHas(why, "beta", tc.want) {
				t.Fatalf("missing pool refusal %+v", why.Filtered)
			}
		})
	}
}

func TestProfilePrecedenceAndHardFilters(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := twoPoolRequest(time.Now(), "off")
	req.Profile = &DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{
		model.KindDev: {Channel: "beta", Model: "workhorse"},
	}}
	req.Objective.Channel = "alpha"
	req.Card.Channel = "beta"
	for _, want := range []string{"beta", "alpha"} {
		rt, why, err := Select(t.Context(), req)
		if err != nil || rt.Channel != want || why.PinSelected == nil || !*why.PinSelected || why.Profile.Applied {
			t.Fatalf("pin %s: %+v %+v %v", want, rt, why, err)
		}
		req.Card.Channel = ""
	}
	req.Objective.Channel = ""
	req.AvoidChannels = map[string]bool{"beta": true}
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt.Channel != "alpha" || why.Profile.Applied || why.Profile.FallbackReason != ReasonPriorFailure {
		t.Fatalf("prior failure: %+v %+v %v", rt, why.Profile, err)
	}
}

func TestProfileReviewExcludesMultipleFamiliesWithAuthorModel(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := Request{
		Card:          model.Card{Kind: model.KindReview, Tier: model.TierT1, AuthorFamily: "one"},
		UnknownQuota:  "allow",
		ReviewRouting: ReviewRouting{AuthorModel: "draft", ExcludeFamilies: []string{"two", "three"}},
		Profile:       &DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{model.KindReview: {Channel: "two", Model: "peer-two"}}},
	}
	for _, family := range []string{"one", "two", "three", "other"} {
		name := "peer-" + family
		req.Channels = append(req.Channels, model.Channel{ID: family, Models: []string{name}, Health: model.HealthOK})
		req.Positioning = append(req.Positioning, model.Positioning{Model: name, Family: family, Tiers: []model.Tier{model.TierT1}})
	}
	for _, mode := range []ReviewModelMode{PreferDifferent, RequireDifferent} {
		req.ReviewRouting.Mode = mode
		rt, why, err := Select(t.Context(), req)
		if err != nil || rt.Channel != "other" || len(why.Filtered) != 3 || why.Profile.FallbackReason != ReasonFamily {
			t.Fatalf("%s: %+v %+v %v", mode, rt, why, err)
		}
	}
	req.Channels = req.Channels[:3]
	if _, _, err := Select(t.Context(), req); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("strict mode reused an excluded family: %v", err)
	}
}

func TestBatchReviewCrossTierProfile(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	for _, tc := range []struct {
		name, reason string
		remaining    float64
		inflight     int
	}{
		{"reserve", ReasonBalanceReserve, .20, 0},
		{"inflight", ReasonPoolConcurrency, .80, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := crossTierProfileRequest(model.TierT1)
			req.Objective.Review = string(model.ReviewBatch)
			req.Card.Kind = model.KindReview
			req.ReviewRouting = ReviewRouting{Mode: PreferDifferent, ExcludeFamilies: []string{"fam-a"}}
			req.Profile.Kinds[model.KindReview] = req.Profile.Kinds[model.KindDev]
			req.Positioning[1].Tiers = []model.Tier{model.TierT2}
			req.Positioning[1].Kinds = []model.CardKind{model.KindReview}
			req.Channels[1].Family = "fam-a"
			req.Positioning[1].Family = "fam-b"
			setRemain(req, "beta", tc.remaining)
			req.SubscriptionPolicy.PoolInFlight = map[string]int{"beta": tc.inflight}

			rt, why, err := Select(t.Context(), req)
			if !errors.Is(err, ErrNoCandidate) || rt != (model.Route{}) || why.Profile == nil ||
				why.Profile.FallbackReason != tc.reason || !filteredHas(why, "beta", tc.reason) || !filteredHas(why, "alpha", ReasonFamily) {
				t.Fatalf("route=%+v profile=%+v filtered=%+v err=%v", rt, why.Profile, why.Filtered, err)
			}
		})
	}
}

func TestBatchReviewUnhealthyAlternative(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := crossTierProfileRequest(model.TierT1)
	req.Objective.Review = string(model.ReviewBatch)
	req.Card.Kind = model.KindReview
	req.ReviewRouting = ReviewRouting{Mode: PreferDifferent, ExcludeFamilies: []string{"fam-a"}}
	req.Positioning[1].Kinds = []model.CardKind{model.KindReview}
	req.Channels[1].Health = model.HealthAuthFailed
	// The failed channel is visible both in T1 positioning and in the profile.
	req.Profile.Kinds[model.KindReview] = req.Profile.Kinds[model.KindDev]
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt != (model.Route{Channel: "alpha", Model: "workhorse"}) || !filteredHas(why, "beta", ReasonHealth) {
		t.Fatalf("route=%+v filtered=%+v err=%v", rt, why.Filtered, err)
	}
}

func TestProfileCrossTierReviewConflicts(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	req := crossTierProfileRequest(model.TierT1)
	req.Card.Kind, req.Card.AuthorFamily = model.KindReview, "author"
	req.Profile.Kinds[model.KindReview] = req.Profile.Kinds[model.KindDev]
	req.Positioning[1].Tiers = []model.Tier{model.TierT2}
	req.Positioning[1].Kinds = []model.CardKind{model.KindReview}
	req.ReviewRouting = ReviewRouting{Mode: RequireDifferent, AuthorModel: "draft", ExcludeFamilies: []string{"excluded"}}
	for _, tc := range []struct{ family, author, fallback string }{
		{"other", "draft", ""},
		{"author", "draft", ReasonFamily},
		{"excluded", "draft", ReasonFamily},
		{"other", "sidekick", ReasonAuthorModel},
	} {
		req.Positioning[1].Family, req.ReviewRouting.AuthorModel = tc.family, tc.author
		rt, why, err := Select(t.Context(), req)
		if err != nil || why.Profile == nil || why.Profile.FallbackReason != tc.fallback ||
			(tc.fallback == "" && (!why.Profile.Applied || rt.Channel != "beta" || why.ActualTier != model.TierT2)) ||
			(tc.fallback != "" && (why.Profile.Applied || rt.Channel != "alpha" || !filteredHas(why, "beta", tc.fallback))) {
			t.Fatalf("%+v: route=%+v profile=%+v filtered=%+v err=%v", tc, rt, why.Profile, why.Filtered, err)
		}
	}
	// Even in preference mode, a peer outranks the author.
	req.ReviewRouting.Mode = PreferDifferent
	req.Positioning[0].Family = req.Card.AuthorFamily
	rt, why, err := Select(t.Context(), req)
	if err != nil || rt.Channel != "alpha" || why.Profile.FallbackReason != ReasonAuthorModel {
		t.Fatalf("peer: %+v %+v %v", rt, why.Profile, err)
	}
	// The other family lost admission after ranking. The preferred peer
	// is now eligible and must no longer appear as a family exclusion.
	req.ReviewRouting.AuthorModel = "draft"
	req.Positioning[0].Family, req.Positioning[1].Family = "other", req.Card.AuthorFamily
	req.Positioning[1].Tiers = []model.Tier{req.Card.Tier}
	setRemain(req, "alpha", .20)
	rt, why, err = Select(t.Context(), req)
	if err != nil || rt.Channel != "beta" || !why.Profile.Applied || len(why.Filtered) != 1 || !filteredHas(why, "alpha", ReasonBalanceReserve) {
		t.Fatalf("peer after balance: %+v %+v %v", rt, why, err)
	}
}
