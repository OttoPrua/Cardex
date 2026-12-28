package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestSpeedConfigAndProfile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	body := `{
	  "unknown_quota": "allow",
	  "channel_speed_args": {
	    "custom": {"fast": ["--effort", "high"]},
	    "bad": {"fast": ["--sandbox", "workspace"]}
	  },
	  "dispatch_profiles": {
	    "burst": {"kinds": {
	      "dev": {"channel": "codex", "model": "m", "speed": "fast"},
	      "repair": {"channel": "codex", "model": "m", "speed": "turbo"}
	    }}
	  }
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	if got := cfg.ChannelSpeedArgs["custom"][model.SpeedFast]; len(got) != 2 || got[0] != "--effort" {
		t.Fatalf("custom args %+v", cfg.ChannelSpeedArgs)
	}
	if _, ok := cfg.ChannelSpeedArgs["bad"]; ok {
		t.Fatalf("loaded denylisted args %+v", cfg.ChannelSpeedArgs["bad"])
	}
	warnings := strings.Join(cfg.Warnings, "\n")
	if !strings.Contains(warnings, "channel_speed_args bad") || !strings.Contains(warnings, "invalid dispatch_profiles.burst.kinds.repair") {
		t.Fatalf("warnings %s", warnings)
	}
	if strings.Contains(warnings, "unknown config key channel_speed_args") {
		t.Fatalf("speed args treated as unknown: %s", warnings)
	}
	dev := cfg.DispatchProfiles["burst"].Kinds[model.KindDev]
	if dev.Speed != model.SpeedFast || cfg.DispatchProfiles["burst"].Kinds[model.KindRepair].Channel != "" {
		t.Fatalf("profile kinds %+v", cfg.DispatchProfiles["burst"].Kinds)
	}
	req := BindSpeed(route.Request{Card: model.Card{Kind: model.KindDev}, Profile: cfg.DispatchProfile("burst")}, cfg.ChannelSpeedArgs)
	if req.RequestedSpeed != model.SpeedFast || req.SpeedSource != model.SpeedSourceProfile || req.SpeedSupported == nil {
		t.Fatalf("bind %+v", req.RequestedSpeed)
	}
	if !req.SpeedSupported(model.Channel{ID: "custom", Runner: model.RunnerFake}, model.SpeedFast) {
		t.Fatal("custom override was not visible to the predicate")
	}
	if req.SpeedSupported(model.Channel{ID: "fake", Runner: model.RunnerFake}, model.SpeedFast) {
		t.Fatal("unsupported runner accepted fast")
	}
}
