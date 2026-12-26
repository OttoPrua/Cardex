package route

import (
	"errors"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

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
