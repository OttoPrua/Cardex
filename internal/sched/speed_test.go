package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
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
		UnknownQuota: "allow",
	}
	out := &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(t.Context(), out, req, req.Channels)
	if out.Current == nil || out.Current.Error != "" || out.Current.Route.Channel != "codex" || out.Current.Route.Model != "m" || out.Current.Route.Speed != model.SpeedFast {
		t.Fatalf("mixed pin %+v", out.Current)
	}
	if len(out.Current.Reason.Filtered) != 1 || out.Current.Reason.Filtered[0].Channel != "slow" || out.Current.Reason.Filtered[0].Reason != route.ReasonSpeedUnsupported {
		t.Fatalf("mixed filtered %+v", out.Current.Reason.Filtered)
	}
	sick := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthAuthFailed, Models: []string{"m"}}
	req.Card.Channel = "codex"
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(t.Context(), out, req, []model.Channel{sick})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route != (model.Route{}) {
		t.Fatalf("unhealthy pin %+v", out.Current)
	}
	held := fast
	held.EngineProfile = model.CompatibleEnginePrefix + "vendor"
	req.Card.Channel = ""
	req.SpeedSupported = func(model.Channel, string) bool { return true }
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(t.Context(), out, req, []model.Channel{held})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route.Channel != "" {
		t.Fatalf("held pin %+v", out.Current)
	}
	req.SpeedSupported = support
	req.SubscriptionPolicy = &route.SubscriptionPolicy{ManualOnlyModels: []string{"m"}}
	req.Card = model.Card{Kind: model.KindDev, Channel: "codex"}
	out = &RouteSimulation{Path: "pinned"}
	annotatePinnedSpeed(t.Context(), out, req, []model.Channel{fast})
	if out.Current == nil || out.Current.Error == "" || out.Current.Route.Model != "" {
		t.Fatalf("manual-only pin %+v", out.Current)
	}
	none := &RouteSimulation{Path: "pinned"}
	req = route.Request{Card: model.Card{Model: "m"}, RequestedSpeed: model.SpeedFast, SpeedSupported: support}
	annotatePinnedSpeed(t.Context(), none, req, []model.Channel{slow})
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

func TestSpeedSimulateRouteMatchesSelect(t *testing.T) {
	now := time.Date(2026, 12, 28, 5, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		card    model.Card
		channel model.Channel
		pool    bool
	}{
		{
			name:    "channel-without-model",
			card:    model.Card{ID: "c-missing", Kind: model.KindDev, Title: "missing", Status: model.CardReady, Tier: model.TierT2, Channel: "codex", Model: "missing", ManualChannel: "codex", ManualModel: "missing"},
			channel: model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"other"}, Tier: model.TierT2},
		},
		{
			name:    "empty-models",
			card:    model.Card{ID: "c-empty", Kind: model.KindDev, Title: "empty", Status: model.CardReady, Tier: model.TierT2, Model: "m"},
			channel: model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Tier: model.TierT2},
		},
		{
			name:    "pool-blocked",
			card:    model.Card{ID: "c-pool", Kind: model.KindDev, Title: "pool", Status: model.CardReady, Tier: model.TierT2, Model: "m"},
			channel: model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2},
			pool:    true,
		},
		{
			name:    "unhealthy",
			card:    model.Card{ID: "c-sick", Kind: model.KindDev, Title: "sick", Status: model.CardReady, Tier: model.TierT2, Channel: "codex", Model: "m"},
			channel: model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthAuthFailed, Models: []string{"m"}, Tier: model.TierT2},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, db, obj, r := speedWorld(t, now)
			ctx := t.Context()
			ch := tc.channel
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if tc.pool {
				pool := quota.ChannelExhaustionPool(ch)
				if err := quota.ObserveRuntimeExhaustion(home, pool, "m", now, now.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
			}
			card := tc.card
			card.Objective = obj.ID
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
			sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
			if err != nil {
				t.Fatal(err)
			}
			if sim.Path != "pinned" || sim.Current == nil {
				t.Fatalf("simulation path %s current %+v", sim.Path, sim.Current)
			}
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			rt, reason, selErr := selectPinnedSpeed(t, home, now, card, obj, channels)
			filteredOK := sameFiltered(sim.Current.Reason.Filtered, reason.Filtered)
			if tc.name == "unhealthy" {
				filteredOK = hasLaunchReason(sim.Current.Reason.Filtered, ch.ID, route.ReasonHealth)
				for _, item := range reason.Filtered {
					if !hasLaunchReason(sim.Current.Reason.Filtered, item.Channel, item.Reason) {
						filteredOK = false
					}
				}
			}
			if sim.Current.Error != errorText(selErr) || sim.Current.Route.Channel != rt.Channel || sim.Current.Route.Model != rt.Model || sim.Current.Route.Speed != rt.Speed || !filteredOK {
				t.Fatalf("simulate %+v\nselect %+v err %v filtered %+v", sim.Current, rt, selErr, reason.Filtered)
			}
			if sim.Current.Route.Channel != "" || sim.Current.Error == "" {
				t.Fatalf("pinned fast card looked dispatchable %+v", sim.Current)
			}
		})
	}
}

func TestSpeedPinnedRefusalKeepsSpeedUnsupported(t *testing.T) {
	now := time.Date(2026, 12, 28, 6, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := model.Channel{ID: "fake", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	codex := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m", "other"}, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &fake); err != nil || db.CreateChannel(ctx, &codex) != nil {
		t.Fatal(err)
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	other := model.Positioning{ID: "pos-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil || db.CreatePositioning(ctx, &other) != nil {
		t.Fatal(err)
	}
	channelPin := model.Card{ID: "c-channel", Objective: obj.ID, Kind: model.KindDev, Title: "channel", Status: model.CardReady, Tier: model.TierT2, Channel: fake.ID, Model: "m"}
	if err := db.CreateCard(ctx, &channelPin); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, channelPin.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	channelPin, err := db.GetCard(ctx, channelPin.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt, _, rel, settled, err := r.chooseLaunchRoute(ctx, db, channelPin, obj, []model.Channel{fake, codex}, []model.Positioning{row, other}, nil, nil, model.TierT2)
	if err != nil || settled || !rel.released || rel.reason != route.ReasonSpeedUnsupported || rel.reason == route.ReasonHealth || rt.Channel != codex.ID || rt.Speed != model.SpeedFast {
		t.Fatalf("channel pin route %+v rel %+v settled %v err %v", rt, rel, settled, err)
	}
	assertNoHealthRelease(t, db, channelPin.ID)
	modelPin := model.Card{ID: "c-model", Objective: obj.ID, Kind: model.KindDev, Title: "model", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
	if err := db.CreateCard(ctx, &modelPin); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, modelPin.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	modelPin, err = db.GetCard(ctx, modelPin.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt, _, rel, settled, err = r.chooseLaunchRoute(ctx, db, modelPin, obj, []model.Channel{fake}, nil, nil, nil, "")
	if err != nil || !settled || rt.Channel != "" {
		t.Fatalf("model pin route %+v rel %+v settled %v err %v", rt, rel, settled, err)
	}
	assertSpeedRefusal(t, db, obj.ID, modelPin.ID)
	kept := model.Card{ID: "c-kept", Objective: obj.ID, Kind: model.KindDev, Title: "kept", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
	if err := db.CreateCard(ctx, &kept); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, kept.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	kept, err = db.GetCard(ctx, kept.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt, _, rel, settled, err = r.chooseLaunchRoute(ctx, db, kept, obj, []model.Channel{fake, codex}, []model.Positioning{row}, nil, nil, model.TierT2)
	if err != nil || settled || rel.released || rel.reason == route.ReasonHealth || rt.Channel != codex.ID || rt.Model != "m" || rt.Speed != model.SpeedFast {
		t.Fatalf("capable carrier %+v rel %+v settled %v err %v", rt, rel, settled, err)
	}
	for _, id := range []string{channelPin.ID, modelPin.ID, kept.ID} {
		sim, err := r.SimulateRoute(ctx, db, id, "current")
		if err != nil || sim.Current == nil {
			t.Fatalf("%s simulate %+v %v", id, sim.Current, err)
		}
		blob := sim.Current.Error + filteredText(sim.Current.Reason.Filtered)
		if strings.Contains(blob, route.ReasonHealth) || !strings.Contains(blob, route.ReasonSpeedUnsupported) {
			t.Fatalf("%s simulate lost speed_unsupported %+v", id, sim.Current)
		}
	}
}

func TestSpeedPinnedUnknownQuotaMatchesDispatch(t *testing.T) {
	now := time.Date(2026, 12, 28, 7, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	body := `{"unknown_quota":"allow","channel_billing":{"codex":"subscription"}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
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
	card := model.Card{ID: "c-unknown", Objective: obj.ID, Kind: model.KindDev, Title: "unknown", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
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
	sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
	if err != nil {
		t.Fatal(err)
	}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, []model.Positioning{row}, nil, nil, model.TierT2)
	if err != nil || settled || rel.released || rt.Channel != ch.ID || rt.Model != "m" || rt.Speed != model.SpeedFast {
		t.Fatalf("dispatch %+v rel %+v settled %v err %v", rt, rel, settled, err)
	}
	if sim.Path != "pinned" || sim.Current == nil || sim.Current.Error != "" || sim.Current.Route.Channel != rt.Channel || sim.Current.Route.Model != rt.Model || sim.Current.Route.Speed != rt.Speed || !sameFiltered(sim.Current.Reason.Filtered, reason.Filtered) {
		t.Fatalf("simulate %+v\ndispatch %+v filtered %+v", sim.Current, rt, reason.Filtered)
	}
	if strings.Contains(sim.Current.Error+filteredText(sim.Current.Reason.Filtered), route.ReasonUnknownQuota) {
		t.Fatalf("allow still reported unknown quota %+v", sim.Current)
	}
}

func TestSpeedModelPinWaitsForFastQuotaReset(t *testing.T) {
	now := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	alt := model.Channel{ID: "alt", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"other"}, Tier: model.TierT2}
	for _, ch := range []model.Channel{slow, fast, alt} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	other := model.Positioning{ID: "pos-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil || db.CreatePositioning(ctx, &other) != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-wait", Objective: obj.ID, Kind: model.KindDev, Title: "wait", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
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
	quotas := speedQuota{fast.ID: {Blocked: true, Reset: now.Add(time.Hour)}}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{slow, fast, alt}, []model.Positioning{row, other}, nil, quotas, model.TierT2)
	if settled || rel.released || rel.reason == route.ReasonHealth || rt.Channel != "" || rt.Model != "" || !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("route %+v rel %+v settled %v err %v filtered %+v", rt, rel, settled, err, reason.Filtered)
	}
	if !hasLaunchReason(reason.Filtered, fast.ID, route.ReasonBlocked) {
		t.Fatalf("lost quota block %+v", reason.Filtered)
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Model != "m" || stored.Status != model.CardReady {
		t.Fatalf("pin changed %+v %v", stored, err)
	}
	questions, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(questions) != 0 {
		t.Fatalf("wait opened a question %+v %v", questions, err)
	}
}

func TestSpeedModelPinWaitsForRedlineCooldown(t *testing.T) {
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2, Redline: 0.2}
	alt := model.Channel{ID: "alt", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"other"}, Tier: model.TierT2}
	for _, ch := range []model.Channel{slow, fast, alt} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	other := model.Positioning{ID: "pos-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil || db.CreatePositioning(ctx, &other) != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-redline", Objective: obj.ID, Kind: model.KindDev, Title: "redline", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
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
	ledger := quota.New()
	ledger.SetClock(func() time.Time { return now })
	ledger.Configure(model.Channel{ID: fast.ID, QuotaWindows: []model.QuotaWindow{{
		Name: "5h", ResetRule: "rolling", ResetAt: now.Add(5 * time.Hour), LimitTokens: 100,
	}}})
	if err := ledger.Record(ctx, fast.ID, model.Usage{Tokens: 100, Source: "measured", Confidence: 1}, now.Add(-time.Minute), now); err != nil {
		t.Fatal(err)
	}
	if err := ledger.ObserveLimit(ctx, fast.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	est, err := ledger.Remaining(ctx, fast.ID)
	if err != nil || !est.Blocked || est.Unknown || est.Uncertain || est.LimitTokens <= 0 || est.Ratio > fast.Redline || est.Reset.IsZero() || !now.Before(est.Reset) {
		t.Fatalf("ledger did not exhaust and cool %+v %v", est, err)
	}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{slow, fast, alt}, []model.Positioning{row, other}, nil, ledger, model.TierT2)
	if settled || rel.released || rt.Channel != "" || rt.Model != "" || !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("route %+v rel %+v settled %v err %v filtered %+v", rt, rel, settled, err, reason.Filtered)
	}
	if !hasLaunchReason(reason.Filtered, fast.ID, route.ReasonRedline) {
		t.Fatalf("redline cooldown lost %+v", reason.Filtered)
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Model != "m" || stored.Status != model.CardReady {
		t.Fatalf("pin changed %+v %v", stored, err)
	}
	questions, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(questions) != 0 {
		t.Fatalf("redline wait opened a question %+v %v", questions, err)
	}
}

func TestSpeedManualModelPinSkipsCoolingFast(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	alt := model.Channel{ID: "alt", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"other"}, Tier: model.TierT2}
	for _, ch := range []model.Channel{slow, fast, alt} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	other := model.Positioning{ID: "pos-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil || db.CreatePositioning(ctx, &other) != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-manual", Objective: obj.ID, Kind: model.KindDev, Title: "manual", Status: model.CardReady, Tier: model.TierT2, Model: "m", ManualModel: "m"}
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
	if card.ManualModel != card.Model || card.ManualModel == "" {
		t.Fatalf("manual pin not loaded %+v", card)
	}
	quotas := speedQuota{fast.ID: {Blocked: true, Reset: now.Add(time.Hour)}}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{slow, fast, alt}, []model.Positioning{row, other}, nil, quotas, model.TierT2)
	if settled || rel.released || rt.Channel != "" || rt.Model != "" || rt.Channel == fast.ID || !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("route %+v rel %+v settled %v err %v filtered %+v", rt, rel, settled, err, reason.Filtered)
	}
	if !hasLaunchReason(reason.Filtered, fast.ID, route.ReasonBlocked) {
		t.Fatalf("lost quota block %+v", reason.Filtered)
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Model != "m" || stored.ManualModel != "m" || stored.Status != model.CardReady {
		t.Fatalf("pin changed %+v %v", stored, err)
	}
	questions, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(questions) != 0 {
		t.Fatalf("manual wait opened a question %+v %v", questions, err)
	}
}

func TestSpeedSimulateManualPinQuotaCooldownMatchesLaunch(t *testing.T) {
	now := time.Date(2026, 12, 28, 11, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	fast := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	alt := model.Channel{ID: "alt", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"other"}, Tier: model.TierT2}
	for _, ch := range []model.Channel{slow, fast, alt} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	other := model.Positioning{ID: "pos-other", Model: "other", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil || db.CreatePositioning(ctx, &other) != nil {
		t.Fatal(err)
	}
	reset := now.Add(time.Hour).UTC()
	payload := fmt.Sprintf(`{"channel":%q,"reset":%q}`, fast.ID, reset.Format(time.RFC3339Nano))
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "channel:" + fast.ID, Type: "quota_block", TS: now, Data: []byte(payload),
	}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-manual-sim", Objective: obj.ID, Kind: model.KindDev, Title: "manual", Status: model.CardReady, Tier: model.TierT2, Model: "m", ManualModel: "m"}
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
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	quotas, err := r.quotaView(ctx, db, channels)
	if err != nil {
		t.Fatal(err)
	}
	est, err := quotas.Remaining(ctx, fast.ID)
	if err != nil || !est.Blocked || est.Reset.IsZero() || !now.Before(est.Reset) {
		t.Fatalf("persisted cooldown %+v %v", est, err)
	}
	sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
	if err != nil {
		t.Fatal(err)
	}
	rt, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, rows, nil, quotas, model.TierT2)
	if settled || rel.released || rt.Channel != "" || rt.Model != "" || !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("dispatch %+v rel %+v settled %v err %v filtered %+v", rt, rel, settled, err, reason.Filtered)
	}
	if !hasLaunchReason(reason.Filtered, fast.ID, route.ReasonBlocked) {
		t.Fatalf("dispatch lost quota block %+v", reason.Filtered)
	}
	if sim.Path != "pinned" || sim.Current == nil || sim.Current.Error == "" || sim.Current.Route.Channel != "" || sim.Current.Route.Model != "" {
		t.Fatalf("simulate dispatched %+v", sim.Current)
	}
	if sim.Current.Error != errorText(err) || !hasLaunchReason(sim.Current.Reason.Filtered, fast.ID, route.ReasonBlocked) {
		t.Fatalf("simulate %+v\ndispatch err %v filtered %+v", sim.Current, err, reason.Filtered)
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Model != "m" || stored.ManualModel != "m" || stored.Status != model.CardReady {
		t.Fatalf("pin changed %+v %v", stored, err)
	}
}

func TestSpeedSimulateUnhealthyPinKeepsHealth(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	home, db, obj, r := speedWorld(t, now)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sick := model.Channel{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthAuthFailed, Models: []string{"m"}, Tier: model.TierT2}
	slow := model.Channel{ID: "slow", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &sick); err != nil || db.CreateChannel(ctx, &slow) != nil {
		t.Fatal(err)
	}
	row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT2}, Kinds: []model.CardKind{model.KindDev}}
	if err := db.CreatePositioning(ctx, &row); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-sick-pin", Objective: obj.ID, Kind: model.KindDev, Title: "sick", Status: model.CardReady, Tier: model.TierT2, Channel: sick.ID, Model: "m"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, card.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
	if err != nil || sim.Path != "pinned" || sim.Current == nil || sim.Current.Error == "" || sim.Current.Route != (model.Route{}) {
		t.Fatalf("channel pin %+v %v", sim.Current, err)
	}
	if !hasLaunchReason(sim.Current.Reason.Filtered, sick.ID, route.ReasonHealth) {
		t.Fatalf("channel pin dropped health %+v", sim.Current.Reason.Filtered)
	}
	modelPin := model.Card{ID: "c-sick-model", Objective: obj.ID, Kind: model.KindDev, Title: "sick-model", Status: model.CardReady, Tier: model.TierT2, Model: "m"}
	if err := db.CreateCard(ctx, &modelPin); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCardSpeed(ctx, modelPin.ID, model.SpeedFast); err != nil {
		t.Fatal(err)
	}
	sim, err = r.SimulateRoute(ctx, db, modelPin.ID, "current")
	if err != nil || sim.Current == nil || sim.Current.Error == "" || sim.Current.Route.Channel != "" {
		t.Fatalf("model pin %+v %v", sim.Current, err)
	}
	if !hasLaunchReason(sim.Current.Reason.Filtered, sick.ID, route.ReasonHealth) || !hasLaunchReason(sim.Current.Reason.Filtered, slow.ID, route.ReasonSpeedUnsupported) {
		t.Fatalf("model pin dropped health %+v", sim.Current.Reason.Filtered)
	}
}

type speedQuota map[string]quota.Estimate

func (q speedQuota) Remaining(_ context.Context, channelID string) (quota.Estimate, error) {
	if est, ok := q[channelID]; ok {
		return est, nil
	}
	return quota.Estimate{Unknown: true}, nil
}

func hasLaunchReason(filtered []model.FilteredCandidate, channel, why string) bool {
	for _, item := range filtered {
		if item.Channel == channel && item.Reason == why {
			return true
		}
	}
	return false
}

func assertNoHealthRelease(t *testing.T, db *store.Store, cardID string) {
	t.Helper()
	events, err := db.ListEvents(t.Context(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == eventPinReleased && (strings.Contains(string(ev.Data), `"reason":"health"`) || strings.Contains(string(ev.Data), `"reason": "health"`)) {
			t.Fatalf("health pin release %s", ev.Data)
		}
	}
}

func assertSpeedRefusal(t *testing.T, db *store.Store, objective, cardID string) {
	t.Helper()
	questions, err := db.ListQuestions(t.Context(), objective)
	if err != nil {
		t.Fatal(err)
	}
	var saw bool
	for _, question := range questions {
		if question.Scope != cardID {
			continue
		}
		if strings.Contains(question.Text, "(health)") || strings.Contains(question.Text, "reason=health") {
			t.Fatalf("health question %q", question.Text)
		}
		if strings.Contains(question.Text, route.ReasonSpeedUnsupported) {
			saw = true
		}
	}
	if !saw {
		t.Fatalf("missing speed_unsupported question %+v", questions)
	}
	events, err := db.ListEvents(t.Context(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == eventPinReleased && strings.Contains(string(ev.Data), `"reason":"health"`) {
			t.Fatalf("health pin release %s", ev.Data)
		}
	}
}

func speedWorld(t *testing.T, now time.Time) (string, *store.Store, model.Objective, *Runner) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	db := openSpeedDB(t, home)
	if err := db.CreateProject(t.Context(), &model.Project{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast}
	if err := db.CreateObjective(t.Context(), &obj); err != nil {
		t.Fatal(err)
	}
	return home, db, obj, &Runner{Home: home, Now: func() time.Time { return now }}
}

func selectPinnedSpeed(t *testing.T, home string, now time.Time, card model.Card, obj model.Objective, channels []model.Channel) (model.Route, model.RouteReason, error) {
	t.Helper()
	cfg := loop.LoadConfig(home)
	req := route.Request{Card: card, Objective: obj, Channels: channels, Now: now, Positioning: nil}
	profile, err := cfg.EffectiveProfile(t.Context(), nil, obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	req.Profile = profile
	req.SubscriptionPolicy = loop.SubscriptionPolicyFor(home, channels, now, cfg.SubscriptionRouting)
	req = loop.BindSpeed(req, cfg.ChannelSpeedArgs)
	return route.Select(t.Context(), req)
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func sameFiltered(got, want []model.FilteredCandidate) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].Channel != want[i].Channel || got[i].Model != want[i].Model || got[i].Reason != want[i].Reason {
			return false
		}
	}
	return true
}

func filteredText(filtered []model.FilteredCandidate) string {
	var b strings.Builder
	for _, item := range filtered {
		b.WriteString(item.Channel)
		b.WriteString(item.Reason)
	}
	return b.String()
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
