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
		{ID: "main", Models: []string{"author-model"}, Family: "same-family", Health: model.HealthOK},
		{ID: "peer", Models: []string{"other-model"}, Family: "same-family", Health: model.HealthOK, Concurrency: 1},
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
		{model.KindDesign, "peer", ""},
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
