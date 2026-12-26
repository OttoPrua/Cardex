package route

import (
	"errors"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestReviewModelModes(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	for _, tc := range []struct {
		name string
		mode ReviewModelMode
		busy bool
		pin  string
		want string
	}{
		{name: "default prefers a same-tier model even within the author family", want: "other"},
		{name: "default falls back on the requested tier when a peer is busy", busy: true, want: "author"},
		{name: "require different rejects a same-family peer and borrows", mode: RequireDifferent, want: "up"},
		{name: "require different can borrow", mode: RequireDifferent, busy: true, want: "up"},
		{name: "require different rejects a model pin", mode: RequireDifferent, pin: "draft"},
		{name: "allow same uses normal ranking", mode: AllowSame, want: "author"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{
				Card: model.Card{Kind: model.KindReview, Tier: model.TierT3, Model: tc.pin, AuthorFamily: "f"},
				Channels: []model.Channel{
					{ID: "author", Family: "f", Models: []string{"draft"}, Health: model.HealthOK},
					{ID: "second-carrier", Family: "another-family", Models: []string{"draft"}, Health: model.HealthOK},
					{ID: "other", Family: "f", Models: []string{"peer"}, Health: model.HealthOK, Concurrency: 1},
					{ID: "up", Models: []string{"strong"}, Health: model.HealthOK},
				},
				ChannelBilling: map[string]string{
					"author":         string(BillingSubscription),
					"second-carrier": string(BillingSubscription),
					"other":          string(BillingSubscription),
					"up":             string(BillingSubscription),
				},
				Positioning: []model.Positioning{
					{Model: "draft", Tiers: []model.Tier{model.TierT3}},
					{Model: "peer", Tiers: []model.Tier{model.TierT3}, Preference: 1},
					{Model: "strong", Tiers: []model.Tier{model.TierT2}},
				},
				ReviewRouting: ReviewRouting{Mode: tc.mode, AuthorModel: "draft"},
			}
			if tc.busy {
				req.InUse = map[string]int{"other": 1}
			}
			got, why, err := Select(t.Context(), req)
			if tc.want == "" {
				if !errors.Is(err, ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonAuthorModel {
					t.Fatalf("got %+v, %+v, %v; want same-model refusal", got, why, err)
				}
			} else if err != nil || got.Channel != tc.want {
				t.Fatalf("got %+v, %+v, %v; want %s", got, why, err, tc.want)
			}
		})
	}
}

func TestReviewModelChannelOnlyRetry(t *testing.T) {
	req := Request{
		Card: model.Card{Kind: model.KindReview, Tier: model.TierT1},
		Channels: []model.Channel{
			{ID: "preferred", Models: []string{"author", "reviewer"}, Health: model.HealthOK},
		},
		ChannelBilling: map[string]string{"preferred": string(BillingSubscription)},
		Positioning: []model.Positioning{
			{Model: "author", Tiers: []model.Tier{model.TierT1}},
			{Model: "reviewer", Tiers: []model.Tier{model.TierT1}, Preference: 1},
		},
		ReviewRouting: ReviewRouting{Mode: RequireDifferent, AuthorModel: "author"},
	}
	initial, _, err := Select(t.Context(), req)
	if err != nil || initial.Model != "reviewer" {
		t.Fatalf("initial route %v, err %v", initial, err)
	}
	req.Card.Channel = initial.Channel
	got, why, err := Select(t.Context(), req)
	if err != nil || got != initial || len(why.Filtered) != 1 || why.Filtered[0].Reason != ReasonAuthorModel {
		t.Fatalf("retry route %v, reason %+v, err %v; want %v", got, why, err, initial)
	}

	req.Card.Requires = []string{"exec"}
	req.Channels[0].Models = append(req.Channels[0].Models, "exec-reviewer")
	req.Positioning = append(req.Positioning, model.Positioning{
		Model: "exec-reviewer", Tiers: []model.Tier{model.TierT1}, Capabilities: []string{"exec"},
	})
	got, why, err = Select(t.Context(), req)
	if err != nil || got.Channel != initial.Channel || got.Model != "exec-reviewer" ||
		len(why.Filtered) != 2 || why.Filtered[0].Reason != ReasonAuthorModel || why.Filtered[1].Reason != ReasonCapability {
		t.Fatalf("exec retry route %v, reason %+v, err %v; want exec-reviewer on %s", got, why, err, initial.Channel)
	}
}
