package host_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSpeedHostConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	body := `{
	  "progress_events": true,
	  "channel_speed_args": {
	    "custom": {"fast": ["--effort", "high"]},
	    "bad": {"fast": ["--dangerously-bypass-approvals-and-sandbox"]},
	    "tools": {"fast": ["--tools=bash"]},
	    "mode": {"fast": ["--permission-mode", "bypass"]},
	    "mcp": {"fast": ["--mcp-config", "x"]},
	    "disallowed": {"fast": ["--disallowedTools", "bash"]}
	  }
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	args, warnings := host.LoadSpeedArgs(home)
	if got := args["custom"][model.SpeedFast]; len(got) != 2 || got[0] != "--effort" {
		t.Fatalf("args %+v", args)
	}
	for _, name := range []string{"bad", "tools", "mode", "mcp", "disallowed"} {
		if _, ok := args[name]; ok {
			t.Fatalf("loaded %s", name)
		}
	}
	text := strings.Join(warnings, "\n")
	for _, token := range []string{"--dangerously-bypass-approvals-and-sandbox", "--tools=bash", "--permission-mode", "--mcp-config", "--disallowedTools"} {
		if !strings.Contains(text, token) {
			t.Fatalf("warning missing %s in %s", token, text)
		}
	}
}
