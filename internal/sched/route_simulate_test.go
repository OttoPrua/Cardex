package sched

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRouteSimulationCurrentMatchesTick(t *testing.T) {
	for _, tc := range []struct {
		name, cfg, want string
		kind            model.CardKind
	}{
		{"default off", `{}`, "alpha", model.KindDev},
		{"subscription enforced", `{"redline_mode":"enforce","default_redline":0.1}`, "beta", model.KindDev},
		{"cross-family review", `{}`, "beta", model.KindReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			subscriptionConfig(t, r.Home, tc.cfg)
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "model-a", pref: 1})
			addPinChannel(t, db, pinChannel{id: "beta", modelName: "model-b", pref: 2})
			writeSubscription(t, r.Home, db, "alpha", *now, now.Add(time.Hour), .05)
			writeSubscription(t, r.Home, db, "beta", *now, now.Add(time.Hour), .8)
			subscriptionCard(t, db, obj, "work", model.TierT1, tc.kind, "alpha")
			got, err := r.SimulateRoute(t.Context(), db, "work", "full")
			if err != nil || got.Current == nil || got.Full == nil || got.Current.Route.Channel != tc.want {
				t.Fatalf("simulation %+v: %v", got, err)
			}
			if tc.name == "default off" && (!got.Diverged || got.Full.Route.Channel != "beta") {
				t.Fatalf("what-if route: %+v", got.Full)
			}
			if tc.kind == model.KindReview && got.Full.Route.Channel != "beta" {
				t.Fatalf("cross-family review: %+v", got.Full)
			}
			if err := r.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if a := subscriptionAttempt(t, db, "work"); a.Route != got.Current.Route {
				t.Fatalf("tick %+v != simulation %+v", a.Route, got.Current.Route)
			}
		})
	}
}

func TestRouteSimulationSkipsLiveAttempt(t *testing.T) {
	r, db, obj, _ := subscriptionDispatch(t)
	addPinChannel(t, db, pinChannel{id: "alpha", modelName: "model-a", pref: 1})
	addPinChannel(t, db, pinChannel{id: "beta", modelName: "model-b", pref: 2})
	subscriptionCard(t, db, obj, "work", model.TierT1, model.KindDev, "")
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	attempt := subscriptionAttempt(t, db, "work")
	card, err := db.GetCard(t.Context(), "work")
	if err != nil || card.Status != model.CardRunning || card.Channel != "" || attempt.PID <= 0 {
		t.Fatalf("expected unpinned running card with a live attempt: %+v, %+v / %v", card, attempt, err)
	}
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := subscriptionAttempt(t, db, "work"); got.ID != attempt.ID || got.Route != attempt.Route {
		t.Fatalf("tick replaced live attempt: %+v", got)
	}
	got, err := r.SimulateRoute(t.Context(), db, "work", "full")
	if err != nil || got.Path != "open_attempt" || got.Current != nil || got.Full != nil {
		t.Fatalf("expected no new route for live attempt, got path=%s, current=%t, full=%t / %v", got.Path, got.Current != nil, got.Full != nil, err)
	}
}

func TestRouteSimulationReportsExplicitPaths(t *testing.T) {
	r, db, obj, _ := subscriptionDispatch(t)
	api := model.Channel{ID: "held-api", Runner: model.RunnerClaude, EngineProfile: model.CompatibleEnginePrefix + "test",
		Health: model.HealthDegraded, Models: []string{"model-a"}, Family: "test"}
	if err := db.CreateChannel(t.Context(), &api); err != nil {
		t.Fatal(err)
	}
	for path, card := range map[string]model.Card{
		"pinned":            {Kind: model.KindDev, Channel: "pinned"},
		"api_hold":          {Kind: model.KindDev, Channel: api.ID},
		"strict_comparison": {Kind: model.KindResearch, Channel: api.ID, Model: "model-a", Body: "synthetic", Requires: []string{model.RequireStrictComparison}},
		"held_review":       {Kind: model.KindReview, Body: loop.AppendReviewHold("held", model.TierT1, "pinned", "model-a")},
		"saved_route":       {Kind: model.KindDev},
	} {
		card.ID, card.Objective, card.Status = path, obj, model.CardReady
		if err := db.CreateCard(t.Context(), &card); err != nil {
			t.Fatal(err)
		}
		if path == "saved_route" {
			if err := db.AppendEvent(t.Context(), &model.Event{Entity: "card:" + card.ID, Type: model.EventLaunchFailed, Data: []byte(`{"channel":"pinned","model":"model-a"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := r.SimulateRoute(t.Context(), db, card.ID, "full"); err != nil || got.Path != path || got.Current != nil || got.Full != nil {
			t.Fatalf("%s: %+v / %v", path, got, err)
		}
	}
}
