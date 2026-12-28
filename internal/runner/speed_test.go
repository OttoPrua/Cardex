package runner

import (
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSpeedArgv(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	codex, _, err := Codex{}.Build(LaunchSpec{Speed: model.SpeedFast, Model: "gpt"})
	if err != nil {
		t.Fatal(err)
	}
	if !hasArgPair(codex, "-c", `service_tier="fast"`) {
		t.Fatalf("codex argv %q", codex)
	}
	plain, _, err := Codex{}.Build(LaunchSpec{Model: "gpt"})
	if err != nil || hasArgPair(plain, "-c", `service_tier="fast"`) {
		t.Fatalf("empty speed changed codex %q %v", plain, err)
	}
	claude, _, err := Claude{}.Build(LaunchSpec{Speed: model.SpeedFast, Model: "opus"})
	if err != nil || !hasArgPair(claude, "--settings", `{"fastMode":true}`) {
		t.Fatalf("claude argv %q %v", claude, err)
	}
	_, _, err = Claude{}.Build(LaunchSpec{Speed: model.SpeedFast, Script: []byte(`{"name":"legacy"}`)})
	if err == nil || strings.Contains(err.Error(), "not usable") {
		t.Fatalf("legacy fast err %v", err)
	}
	_, _, err = Claude{}.Build(LaunchSpec{Speed: model.SpeedFast, SpeedArgs: []string{"--settings", `{"fastMode":true}`}, Script: []byte(`{"name":"legacy"}`)})
	if err == nil || !strings.Contains(err.Error(), "not usable") {
		t.Fatalf("override should reach profile parse, got %v", err)
	}
	compatible := LaunchSpec{Speed: model.SpeedFast, SpeedArgs: []string{"--verbose"}, Script: []byte(`{"protocol":"anthropic-compatible"}`)}
	if _, _, err := (Claude{}).Build(compatible); err == nil || !strings.Contains(err.Error(), "compatible") {
		t.Fatalf("compatible speed err %v", err)
	}
	ch := model.Channel{ID: "api", Runner: model.RunnerClaude, EngineProfile: model.CompatibleEnginePrefix + "vendor"}
	custom := ChannelSpeedArgs{"api": {model.SpeedFast: []string{"--verbose"}}}
	if SupportsSpeed(ch, model.SpeedFast, custom) {
		t.Fatal("compatible channel accepted speed")
	}
	if _, err := ResolveSpeedArgs(ch, model.SpeedFast, custom); err == nil {
		t.Fatal("compatible resolve ignored the binding")
	}
}

func TestSpeedDenylist(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	clean, warnings := SanitizeChannelSpeedArgs(ChannelSpeedArgs{
		"custom": {model.SpeedFast: []string{"--effort", "high"}},
		"bad":    {model.SpeedFast: []string{"--sandbox", "danger-full-access"}},
		"tools":  {"fast": []string{"--tools", "bash"}},
		"skip":   {"Fast": []string{"--dangerously-skip-permissions"}},
		"bypass": {"fast": []string{"--dangerously-bypass-approvals-and-sandbox"}},
		"perm":   {"fast": []string{"--permission-mode=bypass"}},
		"mcp":    {"fast": []string{"--mcp-config", "x"}},
		"dis":    {"fast": []string{"--disallowedTools", "bash"}},
		"short":  {"fast": []string{"-s", "danger-full-access"}},
	})
	if got := clean["custom"][model.SpeedFast]; len(got) != 2 || got[0] != "--effort" {
		t.Fatalf("custom %+v", clean)
	}
	for _, name := range []string{"bad", "tools", "skip", "bypass", "perm", "mcp", "dis", "short"} {
		if _, ok := clean[name]; ok {
			t.Fatalf("loaded %s %+v", name, clean[name])
		}
	}
	if len(warnings) < 8 {
		t.Fatalf("warnings %v", warnings)
	}
}

func hasArgPair(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}
