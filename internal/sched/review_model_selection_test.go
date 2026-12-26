package sched

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestReviewModelSelectionBySubjectKind(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	config := `{"review_model_selection":{"default":"allow_same","by_kind":{"dev":"prefer_different","design":"require_different"}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if warnings := loop.LoadConfig(home).Warnings; len(warnings) != 0 {
		t.Fatalf("config warnings: %v", warnings)
	}
	channels := []model.Channel{
		{ID: "main", Runner: model.RunnerFake, Models: []string{"author-model"}, Family: "same-family", Health: model.HealthOK},
		{ID: "peer", Runner: model.RunnerFake, Models: []string{"other-model"}, Family: "same-family", Health: model.HealthOK, Concurrency: 1},
	}
	pos := []model.Positioning{
		{Model: "author-model", Tiers: []model.Tier{model.TierT1}},
		{Model: "other-model", Tiers: []model.Tier{model.TierT1}, Preference: 1},
	}
	r := New(home)
	for _, tc := range []struct {
		kind model.CardKind
		want string
		busy string
	}{
		{model.KindDev, "peer", "main"},
		{model.KindDesign, "", ""}, // Both available models belong to the author's family.
		{model.KindRepair, "main", "main"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			id := string(tc.kind)
			card := model.Card{ID: id, Objective: objID, Kind: tc.kind, Title: id, Status: model.CardDone}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			for _, a := range []model.Attempt{
				{ID: id + "-pass", Card: id, Index: 1, Outcome: model.OutcomePassed, Route: model.Route{Channel: "main", Model: "author-model"}},
				{ID: id + "-fail", Card: id, Index: 2, Outcome: model.OutcomeLaunchFailed, Route: model.Route{Channel: "peer", Model: "other-model"}},
			} {
				if err := db.CreateAttempt(ctx, &a); err != nil {
					t.Fatal(err)
				}
			}
			review := model.Card{ID: "rv-" + id, Objective: objID, Kind: model.KindReview, Tier: model.TierT1, AuthorFamily: "same-family", Deps: []string{id}}
			assertRoute := func(inUse map[string]int, want string) {
				t.Helper()
				rt, why, _, settled, err := r.resolveLaunchRoute(ctx, db, review, obj, channels, pos, inUse, nil, model.TierNone)
				if want == "" {
					if !errors.Is(err, route.ErrNoCandidate) || settled {
						t.Fatalf("got %+v (%+v), settled=%v, err=%v; want no candidate", rt, why, settled, err)
					}
				} else if err != nil || settled || rt.Channel != want {
					t.Fatalf("got %+v (%+v), settled=%v, err=%v; want %s", rt, why, settled, err, want)
				}
			}
			assertRoute(nil, tc.want)
			assertRoute(map[string]int{"peer": 1}, tc.busy)
		})
	}
}

func TestReviewModelSelectionRejectsEngineAlias(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow","review_model_selection":{"default":"require_different"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dev := model.Card{ID: "dev", Objective: objID, Kind: model.KindDev, Title: "dev", Status: model.CardDone}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "kimi", Runner: model.RunnerClaude, EngineProfile: "kimi", Models: []string{"sonnet", "haiku", "opus"}, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	author := model.Attempt{
		ID: "author", Card: dev.ID, Outcome: model.OutcomePassed, Route: model.Route{Channel: ch.ID, Model: "sonnet"},
		RouteReason: model.RouteReason{ResolvedModel: "kimi-for-coding"},
	}
	if err := db.CreateAttempt(ctx, &author); err != nil {
		t.Fatal(err)
	}
	review := model.Card{ID: "rv-dev", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, Deps: []string{dev.ID}}
	pos := []model.Positioning{
		{Model: "haiku", Tiers: []model.Tier{model.TierT1}},
		{Model: "opus", Tiers: []model.Tier{model.TierT1}, Preference: 1},
	}
	r := New(home)
	assertRejectsAlias := func() {
		t.Helper()
		rt, why, _, settled, err := r.resolveLaunchRoute(ctx, db, review, obj, []model.Channel{ch}, pos, nil, nil, model.TierNone)
		if err != nil || settled || rt.Model != "opus" || len(why.Filtered) != 1 || why.Filtered[0].Reason != route.ReasonAuthorModel {
			t.Fatalf("got %+v (%+v), settled=%v, err=%v; want opus and a same-model refusal for haiku", rt, why, settled, err)
		}
	}
	assertRejectsAlias()

	// The host snapshot takes precedence if the author's channel is later reconfigured.
	changed := ch
	changed.EngineProfile = "glm-cn"
	if err := db.UpdateChannel(ctx, &changed); err != nil {
		t.Fatal(err)
	}
	ch.ID = "kimi-review"
	assertRejectsAlias()
}

func TestHeldReviewWaitsForDifferentModel(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow","review_model_selection":{"default":"require_different"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	dev := model.Card{ID: "dev", Objective: objID, Kind: model.KindDev, Title: "dev", Status: model.CardReviewing}
	review := model.Card{
		ID: "rv-dev", Objective: objID, Kind: model.KindReview, Title: "review",
		Status: model.CardReady, Tier: model.TierT1, Deps: []string{dev.ID},
		Body: loop.AppendReviewHold("held", model.TierT1, "", ""),
	}
	for _, card := range []*model.Card{&dev, &review} {
		if err := db.CreateCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	author := model.Attempt{ID: "author", Card: dev.ID, Outcome: model.OutcomePassed, Route: model.Route{Channel: "a", Model: "author"}}
	if err := db.CreateAttempt(ctx, &author); err != nil {
		t.Fatal(err)
	}
	channels := []model.Channel{
		{ID: "a", Runner: model.RunnerFake, Models: []string{"author"}, Health: model.HealthOK},
		{ID: "b", Runner: model.RunnerFake, Models: []string{"reviewer"}, Health: model.HealthAuthFailed},
	}
	pos := []model.Positioning{
		{Model: "author", Tiers: []model.Tier{model.TierT1}},
		{Model: "reviewer", Tiers: []model.Tier{model.TierT1}},
	}
	r := New(home)
	if rt, _, _, settled, err := r.resolveLaunchRoute(ctx, db, review, obj, channels, pos, nil, nil, model.TierNone); settled || !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("route=%v settled=%v err=%v; want retryable no candidate", rt, settled, err)
	}
	current, err := db.GetCard(ctx, review.ID)
	if err != nil || current.Status != model.CardReady || !canDispatch(current) {
		t.Fatalf("review=%+v err=%v; want review to remain dispatchable", current, err)
	}
	channels[1].Health = model.HealthOK
	if rt, _, _, settled, err := r.resolveLaunchRoute(ctx, db, current, obj, channels, pos, nil, nil, model.TierNone); settled || err != nil || rt.Model != "reviewer" {
		t.Fatalf("route=%v settled=%v err=%v; want reviewer after recovery", rt, settled, err)
	}
}

func TestReviewModelSelectionUsesHistoricalAuthor(t *testing.T) {
	for _, tc := range []struct {
		name, authorModel, candidate, family, rejection string
	}{
		{"family_only", "", "opus", "author-family", route.ReasonFamily},
		{"named_model", "sonnet", "sonnet", "other-family", route.ReasonAuthorModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home, db, repo := newHome(t)
			_, objID := seedRepo(t, db, repo, "true")
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"review_model_selection":{"default":"require_different"},"engines":{"changed":{"base_url":"https://example.test","default_model":"new-model","models":{"sonnet":"new-model"}}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			dev := model.Card{ID: "dev", Objective: objID, Kind: model.KindDev, Title: "dev", Status: model.CardDone}
			if err := db.CreateCard(ctx, &dev); err != nil {
				t.Fatal(err)
			}
			ch := model.Channel{ID: "author", Runner: model.RunnerClaude, Health: model.HealthOK}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			author := model.Attempt{ID: "author", Card: dev.ID, Outcome: model.OutcomePassed, Route: model.Route{Channel: ch.ID, Model: tc.authorModel}}
			if err := db.CreateAttempt(ctx, &author); err != nil {
				t.Fatal(err)
			}
			review := model.Card{ID: "rv-dev", Objective: objID, Kind: model.KindReview, Tier: model.TierT1, AuthorFamily: "author-family", Deps: []string{dev.ID}}
			review.Channel, review.Model = "reviewer", tc.candidate
			channels := []model.Channel{{ID: "reviewer", Runner: model.RunnerClaude, Models: []string{tc.candidate}, Family: tc.family, Health: model.HealthOK}}
			pos := []model.Positioning{{Model: tc.candidate, Tiers: []model.Tier{model.TierT1}}}
			assertRejects := func() {
				t.Helper()
				policy, err := loop.LoadConfig(home).ReviewModelSelection.Routing(ctx, db, home, review)
				if err != nil {
					t.Fatal(err)
				}
				rt, why, err := route.Select(ctx, route.Request{Card: review, Channels: channels, Positioning: pos, ReviewRouting: policy})
				if !errors.Is(err, route.ErrNoCandidate) || len(why.Filtered) != 1 || why.Filtered[0].Reason != tc.rejection {
					t.Fatalf("got %+v (%+v), author model=%q, err=%v; want %s", rt, why, policy.AuthorModel, err, tc.rejection)
				}
			}
			assertRejects()
			ch.EngineProfile = "changed"
			if err := db.UpdateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			assertRejects()
		})
	}
}
