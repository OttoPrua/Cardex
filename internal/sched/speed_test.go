package sched

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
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
