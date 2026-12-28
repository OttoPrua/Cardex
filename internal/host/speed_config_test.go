package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/runner"
)

func TestSpeedConfigIsolatesBadArgs(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	home := t.TempDir()
	body := `{
	  "progress_events": true,
	  "grok_approval": {"channels": {"g": {"mode": "always"}}},
	  "engines": {"demo": {"name": "demo"}},
	  "channel_speed_args": "nope"
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadConfig(home)
	if cfg.invalid || !cfg.loaded || !cfg.ProgressEvents {
		t.Fatalf("config %+v", cfg)
	}
	if _, ok := cfg.Engines["demo"]; !ok {
		t.Fatalf("engines dropped %+v", cfg.Engines)
	}
	approval, reason := resolveGrokApproval(cfg, "g", "")
	if reason != "" || approval.Mode != runner.GrokApprovalAlways {
		t.Fatalf("approval %+v %s", approval, reason)
	}
	if len(cfg.ChannelSpeedArgs) != 0 || !strings.Contains(strings.Join(cfg.speedWarnings, "\n"), "invalid channel_speed_args") {
		t.Fatalf("warnings %v args %+v", cfg.speedWarnings, cfg.ChannelSpeedArgs)
	}
	args, warnings := LoadSpeedArgs(home)
	if len(args) != 0 || strings.Contains(strings.Join(warnings, "\n"), "config.json ignored") {
		t.Fatalf("load %+v %v", args, warnings)
	}
}
