package sched

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestSpeedSavedRoute(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	support := func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, nil)
	}
	codex := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}}
	fake := model.Channel{ID: "fake", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}}
	req := route.Request{
		Card: model.Card{Kind: model.KindDev}, RequestedSpeed: model.SpeedFast, SpeedSupported: support,
	}
	if _, ok := savedRouteTarget(req, fake, model.Route{Channel: "fake", Model: "m", Speed: model.SpeedFast}); ok {
		t.Fatal("reused an unsupported saved route")
	}
	rt, ok := savedRouteTarget(req, codex, model.Route{Channel: "codex", Model: "m"})
	if !ok || rt.Speed != model.SpeedFast || rt.Channel != "codex" {
		t.Fatalf("supported saved %+v %v", rt, ok)
	}
	req.RequestedSpeed = ""
	rt, ok = savedRouteTarget(req, codex, model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast})
	if !ok || rt.Speed != "" {
		t.Fatalf("standard request kept speed %+v %v", rt, ok)
	}
}

func TestSpeedPinnedSimulationAgreesWithSelect(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}}
	support := func(ch model.Channel, speed string) bool {
		return runner.SupportsSpeed(ch, speed, nil)
	}
	req := route.Request{
		Card: model.Card{Kind: model.KindDev, Tier: model.TierT2, Model: "m"}, RequestedSpeed: model.SpeedFast,
		SpeedSource: model.SpeedSourceCard, SpeedSupported: support, Channels: []model.Channel{slow, fast},
	}
	out := &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(out, req, req.Channels)
	if out.Current == nil || out.Current.Error != "" || out.Current.Route.Channel != "codex" || out.Current.Route.Model != "m" || out.Current.Route.Speed != model.SpeedFast {
		t.Fatalf("mixed pin %+v", out.Current)
	}
	if len(out.Current.Reason.Filtered) != 1 || out.Current.Reason.Filtered[0].Channel != "slow" || out.Current.Reason.Filtered[0].Reason != route.ReasonSpeedUnsupported {
		t.Fatalf("mixed filtered %+v", out.Current.Reason.Filtered)
	}
	sick := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthAuthFailed, Models: []string{"m"}}
	req.Card.Channel = "codex"
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(out, req, []model.Channel{sick})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route != (model.Route{}) {
		t.Fatalf("unhealthy pin %+v", out.Current)
	}
	held := fast
	held.EngineProfile = model.CompatibleEnginePrefix + "vendor"
	req.Card.Channel = ""
	req.SpeedSupported = func(model.Channel, string) bool { return true }
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(out, req, []model.Channel{held})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route.Channel != "" {
		t.Fatalf("held pin %+v", out.Current)
	}
	req.SpeedSupported = support
	req.SubscriptionPolicy = &route.SubscriptionPolicy{ManualOnlyModels: []string{"m"}}
	req.Card = model.Card{Kind: model.KindDev, Channel: "codex"}
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(out, req, []model.Channel{fast})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route.Model != "" {
		t.Fatalf("manual-only pin %+v", out.Current)
	}
	none := &RouteSimulation{Path: "pinned"}
	req = route.Request{Card: model.Card{Model: "m"}, RequestedSpeed: model.SpeedFast, SpeedSupported: support}
	annotatePinnedSpeed(none, req, []model.Channel{slow})
	if none.Current == nil || none.Current.Error == "" {
		t.Fatal("unsupported model pin dispatched")
	}
	for _, item := range none.Current.Reason.Filtered {
		if item.Channel == "" {
			t.Fatalf("empty filtered channel %+v", none.Current.Reason.Filtered)
		}
	}
}

func TestSpeedSavedLaunchRecheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	db := openSpeedDB(t, home)
	ctx := t.Context()
	card := model.Card{ID: "c-recheck", Kind: model.KindDev, Title: "recheck", Status: model.CardReady, Tier: model.TierT2}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	attempt := model.Attempt{
		ID: "a-recheck", Card: card.ID, Outcome: model.OutcomeLaunchFailed, StartedAt: now,
		Route: model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast},
		RouteReason: model.RouteReason{Profile: &model.ProfileRouteRecord{
			Name: "burst", Status: "active", Applied: true, Preferred: model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast},
		}},
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Home: home, Now: func() time.Time { return now }}
	if err := r.writeLaunchFailed(ctx, db, card.ID, attempt.ID, "prompt", "down", attempt.Route, nil); err != nil {
		t.Fatal(err)
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Data), `"speed":"fast"`) && !strings.Contains(string(events[0].Data), `"speed": "fast"`) {
		t.Fatalf("event %+v %v", events, err)
	}
	req := route.Request{
		Card: card, Now: now, RequestedSpeed: model.SpeedFast,
		Channels:       []model.Channel{{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}},
		SpeedSupported: func(model.Channel, string) bool { return false },
	}
	if _, ok, err := savedLaunchRoute(ctx, db, req); err != nil || ok {
		t.Fatalf("recheck reused route ok=%v err=%v", ok, err)
	}
}

func TestSpeedReuseKeepsSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openSpeedDB(t, home)
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-reuse", Objective: obj.ID, Kind: model.KindDev, Title: "reuse", Status: model.CardReady, Tier: model.TierT2, Speed: model.SpeedFast}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, card.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 2, 0, 0, 0, time.UTC)
	r := &Runner{Home: home, Now: func() time.Time { return now }}
	rt, reason, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast}, []model.Channel{ch}, []model.Positioning{row}, nil, nil, model.TierT2)
	if err != nil || settled || rt.Speed != model.SpeedFast || reason.Dispatch == nil || reason.Dispatch.SpeedSource != model.SpeedSourceCard {
		t.Fatalf("reuse %+v dispatch %+v settled %v err %v", rt, reason.Dispatch, settled, err)
	}
}

func TestSpeedNoCandidateBindsProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	db := openSpeedDB(t, home)
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "fake", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil {
		t.Fatal(err)
	}
	profileCard := model.Card{ID: "c-profile", Objective: obj.ID, Kind: model.KindDev, Title: "profile", Status: model.CardReady, Tier: model.TierT2}
	if err := db.CreateCard(ctx, &profileCard); err != nil {
		t.Fatal(err)
	}
	body := `{
	  "unknown_quota": "allow",
	  "active_profile": "burst",
	  "dispatch_profiles": {"burst": {"kinds": {"dev": {"channel": "fake", "model": "m", "speed": "fast"}}}}
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	r := &Runner{Home: home, Now: func() time.Time { return now }}
	r.noteNoCandidate(ctx, db, profileCard, obj, []model.Channel{ch}, []model.Positioning{row}, nil, nil, route.ErrNoCandidate)
	if !eventHas(t, db, profileCard.ID, "speed_unsupported") {
		t.Fatal("profile speed did not explain")
	}
	ch.Health = model.HealthAuthFailed
	if err := db.UpdateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	custom := `{
	  "unknown_quota": "allow",
	  "channel_speed_args": {"fake": {"fast": ["--effort", "max"]}}
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	fastCard := model.Card{ID: "c-fast", Objective: obj.ID, Kind: model.KindDev, Title: "fast", Status: model.CardReady, Tier: model.TierT2, Speed: model.SpeedFast}
	if err := db.CreateCard(ctx, &fastCard); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, fastCard.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	fastCard, err := db.GetCard(ctx, fastCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	r.noteNoCandidate(ctx, db, fastCard, obj, []model.Channel{ch}, []model.Positioning{row}, nil, nil, route.ErrNoCandidate)
	events, err := db.ListEvents(ctx, "card:"+fastCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	var saw bool
	for _, ev := range events {
		if ev.Type != EventRouteNoCandidate {
			continue
		}
		saw = true
		if strings.Contains(string(ev.Data), "speed_unsupported") || !strings.Contains(string(ev.Data), "health") {
			t.Fatalf("misreported %s", ev.Data)
		}
	}
	if !saw {
		t.Fatal("missing health explanation")
	}
}

func TestSingleShotRejectsSpeed(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	db := openSpeedDB(t, home)
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 4, 0, 0, 0, time.UTC)
	r := &Runner{Home: home, Now: func() time.Time { return now }}
	cardSpeed := newSpeedSpike(t, db, obj.ID, ch, "spike-card")
	if err := db.SetCardSpeed(ctx, cardSpeed.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	cardSpeed, err := db.GetCard(ctx, cardSpeed.ID)
	if err != nil {
		t.Fatal(err)
	}
	shot, err := db.SingleShot(ctx, cardSpeed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, settled, err := r.singleShotRoute(ctx, db, shot, cardSpeed, obj, []model.Channel{ch}, nil, nil, nil); err != nil || !settled {
		t.Fatalf("card speed settled %v err %v", settled, err)
	}
	stopped, err := db.GetCard(ctx, cardSpeed.ID)
	if err != nil || stopped.Status != model.CardNeedsInput || !strings.Contains(stopped.WaitReason, "speed") {
		t.Fatalf("card speed stop %+v %v", stopped, err)
	}
	body := `{"active_profile":"burst","dispatch_profiles":{"burst":{"kinds":{"spike":{"channel":"cursor","model":"m","speed":"fast"}}}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	profileCard := newSpeedSpike(t, db, obj.ID, ch, "spike-profile")
	shot, err = db.SingleShot(ctx, profileCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, settled, err := r.singleShotRoute(ctx, db, shot, profileCard, obj, []model.Channel{ch}, nil, nil, nil); err != nil || !settled {
		t.Fatalf("profile speed settled %v err %v", settled, err)
	}
	stopped, err = db.GetCard(ctx, profileCard.ID)
	if err != nil || !strings.Contains(stopped.WaitReason, "speed") {
		t.Fatalf("profile stop %+v %v", stopped, err)
	}
}

func newSpeedSpike(t *testing.T, db *store.Store, objective string, ch model.Channel, id string) model.Card {
	t.Helper()
	card := model.Card{ID: id, Objective: objective, Title: id, Kind: model.KindSpike, Status: model.CardReady, Tier: model.TierT2, Channel: ch.ID, Model: ch.Models[0], Acceptance: []string{"true"}}
	if err := db.CreateSingleShotCard(t.Context(), &card, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func eventHas(t *testing.T, db *store.Store, cardID, text string) bool {
	t.Helper()
	events, err := db.ListEvents(t.Context(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == EventRouteNoCandidate && strings.Contains(string(ev.Data), text) {
			return true
		}
	}
	return false
}

func openSpeedDB(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
