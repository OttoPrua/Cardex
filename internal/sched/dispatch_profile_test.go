package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestProfileSavedRouteAndLivePoolAdmission(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(r.Home, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["dispatch_profiles"] = json.RawMessage(`{"burst":{"kinds":{"dev":{"channel":"beta","model":"sidekick"}}}}`)
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetObjectiveProfile(ctx, obj, "burst"); err != nil {
		t.Fatal(err)
	}
	subscriptionCard(t, db, obj, "retry", model.TierT2, model.KindDev, "")
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:retry", Type: model.EventLaunchFailed, Data: []byte(`{"channel":"alpha","model":"workhorse"}`)}); err != nil {
		t.Fatal(err)
	}
	sim, err := r.SimulateRoute(ctx, db, "retry", "current")
	if err != nil || sim.Current == nil || sim.Current.Route.Channel != "beta" || sim.Current.Reason.Profile == nil || !sim.Current.Reason.Profile.Applied {
		t.Fatalf("saved route displaced profile: %+v %v", sim.Current, err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	a := subscriptionAttempt(t, db, "retry")
	why := a.RouteReason
	if a.Route != sim.Current.Route || why.Profile == nil || !why.Profile.Applied || why.Balance == nil || why.Balance.ChosenPool != "beta" ||
		(why.PinSelected != nil && *why.PinSelected) || why.Dispatch == nil || why.Dispatch.Channel != "" || why.Dispatch.Model != "" {
		t.Fatalf("launch route=%+v reason=%+v dispatch=%+v", a.Route, why, why.Dispatch)
	}
	// A second decision made before the first reservation must fail the
	// transaction-time check, even with the same automatic profile preference.
	other := model.Card{ID: "next", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, maxAge := r.liveBalanceAdmissionConfig(channels)
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, other, a.Route, why, now)
	})
	if !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("occupied profile pool admission: %v", err)
	}
	sim, err = r.SimulateRoute(ctx, db, other.ID, "current")
	if err != nil || sim.Current == nil || sim.Current.Route.Channel != "alpha" || sim.Current.Reason.Profile == nil ||
		sim.Current.Reason.Profile.FallbackReason != route.ReasonPoolConcurrency {
		t.Fatalf("occupied profile fallback %+v %v", sim.Current, err)
	}
}

func TestProfileHeldReviewAndRuntimeFocus(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := t.Context()
	_, id := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	obj, err := db.GetObjective(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	config := `{"active_profile":"global","dispatch_profiles":{
		"global":{"review_focus":"global guidance"},
		"local":{"review_focus":"local guidance","expires_at":"2030-01-01T00:00:00Z",
			"kinds":{"review":{"channel":"chb","model":"model-b"}}}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetObjectiveProfile(ctx, id, "local"); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "review", Objective: id, Kind: model.KindReview, Tier: model.TierT2, Status: model.CardReady,
		Body: loop.AppendReviewHold("original", model.TierT2, "cha", "model-a")}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := New(home)
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(-time.Second)
	r.Now = func() time.Time { return now }
	got, why, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, card.Tier)
	if err != nil || settled || got != (model.Route{Channel: "cha", Model: "model-a"}) || why.Profile == nil || why.Profile.Applied {
		t.Fatalf("held review %+v, profile %+v settled %v err %v", got, why.Profile, settled, err)
	}
	for _, phase := range []string{"active", "expired"} {
		if phase == "expired" {
			now = end
		}
		a := model.Attempt{ID: phase, Card: card.ID, Route: got, RouteReason: why, PromptPath: filepath.Join(home, "attempts", phase, "prompt.txt")}
		if err := r.writePrompt(ctx, db, card, obj, model.Project{RepoPath: repo}, &a); err != nil {
			t.Fatal(err)
		}
		text, err := os.ReadFile(a.PromptPath)
		if err != nil || strings.Contains(string(text), "local guidance") != (phase == "active") || strings.Contains(string(text), "global guidance") {
			t.Fatalf("%s prompt guidance mismatch: %v", phase, err)
		}
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Body != card.Body {
		t.Fatalf("review body changed: %v", err)
	}
}
