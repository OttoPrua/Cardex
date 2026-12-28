package runner

import (
	"os"
	"path/filepath"
	"reflect"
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
		"custom":   {model.SpeedFast: []string{"--effort", "high"}},
		"bad":      {model.SpeedFast: []string{"--sandbox", "danger-full-access"}},
		"tools":    {"fast": []string{"--tools", "bash"}},
		"skip":     {"Fast": []string{"--dangerously-skip-permissions"}},
		"bypass":   {"fast": []string{"--dangerously-bypass-approvals-and-sandbox"}},
		"perm":     {"fast": []string{"--permission-mode=bypass"}},
		"mcp":      {"fast": []string{"--mcp-config", "x"}},
		"dis":      {"fast": []string{"--disallowedTools", "bash"}},
		"short":    {"fast": []string{"-s", "danger-full-access"}},
		"yolo":     {"fast": []string{"--yolo"}},
		"force":    {"fast": []string{"--force"}},
		"approve":  {"fast": []string{"--always-approve"}},
		"review":   {"fast": []string{"--auto-review"}},
		"skipperm": {"fast": []string{"--skip-permissions"}},
	})
	if got := clean["custom"][model.SpeedFast]; len(got) != 2 || got[0] != "--effort" {
		t.Fatalf("custom %+v", clean)
	}
	for _, name := range []string{"bad", "tools", "skip", "bypass", "perm", "mcp", "dis", "short", "yolo", "force", "approve", "review", "skipperm"} {
		if _, ok := clean[name]; ok {
			t.Fatalf("loaded %s %+v", name, clean[name])
		}
	}
	if len(warnings) < 8 {
		t.Fatalf("warnings %v", warnings)
	}
	clean, warnings = SanitizeChannelSpeedArgs(ChannelSpeedArgs{
		" zed": {model.SpeedFast: []string{"--first"}},
		"zed":  {model.SpeedFast: []string{"--second"}},
		"agy": {
			"Fast": []string{"--from-fast"},
			"fast": []string{"--from-lower"},
		},
		"b-blank": {model.SpeedFast: []string{"  "}},
		"a-blank": {model.SpeedFast: []string{"--effort", "   "}},
		"m-blank": {"  ": []string{"--effort"}},
	})
	again, warningsAgain := SanitizeChannelSpeedArgs(ChannelSpeedArgs{
		" zed": {model.SpeedFast: []string{"--first"}},
		"zed":  {model.SpeedFast: []string{"--second"}},
		"agy": {
			"Fast": []string{"--from-fast"},
			"fast": []string{"--from-lower"},
		},
		"b-blank": {model.SpeedFast: []string{"  "}},
		"a-blank": {model.SpeedFast: []string{"--effort", "   "}},
		"m-blank": {"  ": []string{"--effort"}},
	})
	if !reflect.DeepEqual(clean, again) || !reflect.DeepEqual(warnings, warningsAgain) {
		t.Fatalf("sanitize order drifted\n%+v %v\n%+v %v", clean, warnings, again, warningsAgain)
	}
	if got := clean["zed"][model.SpeedFast]; len(got) != 1 || got[0] != "--second" {
		t.Fatalf("channel collision %+v", clean["zed"])
	}
	if got := clean["agy"][model.SpeedFast]; len(got) != 1 || got[0] != "--from-lower" {
		t.Fatalf("speed collision %+v", clean["agy"])
	}
	if _, ok := clean["a-blank"]; ok {
		t.Fatalf("whitespace token kept %+v", clean["a-blank"])
	}
	if _, ok := clean["b-blank"]; ok {
		t.Fatalf("whitespace argv kept %+v", clean["b-blank"])
	}
	joined := strings.Join(warnings, "\n")
	if !strings.Contains(joined, "a-blank") || !strings.Contains(joined, "b-blank") || strings.Index(joined, "a-blank") > strings.Index(joined, "b-blank") {
		t.Fatalf("warning order %v", warnings)
	}
}

func TestSpeedCustomExecutors(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	prompt := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(prompt, []byte("do the work"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := LaunchSpec{Speed: model.SpeedFast, SpeedArgs: []string{"--effort", "max"}, PromptPath: prompt, Model: "m", WorkDir: "/w"}
	agy, _, err := AGY{}.Build(spec)
	if err != nil || !printThenBody(agy, "do the work") || !speedBeforePrint(agy, "--effort", "max") {
		t.Fatalf("agy %q %v", agy, err)
	}
	cursor, _, err := Cursor{}.Build(spec)
	if err != nil || !promptAfter(cursor, "do the work", "--effort", "max") || !flagBeforePrompt(cursor, "--force", "do the work") {
		t.Fatalf("cursor %q %v", cursor, err)
	}
	opencode, _, err := OpenCode{}.Build(spec)
	if err != nil || !promptAfter(opencode, "do the work", "--effort", "max") {
		t.Fatalf("opencode %q %v", opencode, err)
	}
	kimi, _, err := Kimi{}.Build(spec)
	if err != nil || !hasArgPair(kimi, "--effort", "max") {
		t.Fatalf("kimi %q %v", kimi, err)
	}
	grok, _, err := Grok{}.Build(spec)
	if err != nil || !hasArgPair(grok, "--effort", "max") {
		t.Fatalf("grok %q %v", grok, err)
	}
	fake, _, err := Fake{}.Build(spec)
	if err != nil || !hasArgPair(fake, "--effort", "max") {
		t.Fatalf("fake %q %v", fake, err)
	}
	goal, _, err := (Cursor{GoalMode: true}).Build(spec)
	if err != nil || !hasArgPair(goal, "--effort", "max") || !containsArg(goal, "--force") {
		t.Fatalf("cursor goal %q %v", goal, err)
	}
	grokGoal, _, err := (Grok{GoalMode: true}).Build(spec)
	if err != nil || !hasArgPair(grokGoal, "--effort", "max") {
		t.Fatalf("grok goal %q %v", grokGoal, err)
	}
	for _, build := range []func(LaunchSpec) ([]string, []string, error){
		AGY{}.Build, Cursor{}.Build, OpenCode{}.Build, Kimi{}.Build, Grok{}.Build, Fake{}.Build,
	} {
		if _, _, err := build(LaunchSpec{Speed: model.SpeedFast, Model: "m", PromptPath: prompt, WorkDir: "/w"}); err == nil {
			t.Fatal("speed without argv was accepted")
		}
	}
	denied := spec
	denied.SpeedArgs = []string{"--yolo"}
	if _, _, err := (Cursor{}).Build(denied); err == nil || !strings.Contains(err.Error(), "--yolo") {
		t.Fatalf("cursor yolo %v", err)
	}
	denied.SpeedArgs = []string{"--auto-review"}
	if _, _, err := (Cursor{}).Build(denied); err == nil {
		t.Fatal("cursor auto-review accepted")
	}
	denied.SpeedArgs = []string{"--always-approve"}
	if _, _, err := (Grok{}).Build(denied); err == nil || !strings.Contains(err.Error(), "--always-approve") {
		t.Fatalf("grok always-approve %v", err)
	}
	denied.SpeedArgs = []string{"--skip-permissions"}
	if _, _, err := (Grok{}).Build(denied); err == nil {
		t.Fatal("grok skip-permissions accepted")
	}
	denied.SpeedArgs = []string{"--force"}
	if _, _, err := (Cursor{}).Build(denied); err == nil {
		t.Fatal("cursor force override accepted")
	}
}

func printThenBody(args []string, body string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--print" {
			return args[i+1] == body
		}
	}
	return false
}

func speedBeforePrint(args []string, flag, value string) bool {
	printAt := -1
	for i := range args {
		if args[i] == "--print" {
			printAt = i
			break
		}
	}
	if printAt < 0 {
		return false
	}
	return hasArgPair(args[:printAt], flag, value)
}

func promptAfter(args []string, prompt, flag, value string) bool {
	if len(args) == 0 || args[len(args)-1] != prompt {
		return false
	}
	return hasArgPair(args[:len(args)-1], flag, value)
}

func flagBeforePrompt(args []string, flag, prompt string) bool {
	if len(args) < 2 || args[len(args)-1] != prompt {
		return false
	}
	return args[len(args)-2] == flag
}

func containsArg(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}

func hasArgPair(args []string, a, b string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == a && args[i+1] == b {
			return true
		}
	}
	return false
}
