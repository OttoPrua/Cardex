package host

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/runner"
)

func writeCfg(t *testing.T, body string) fileConfig {
	t.Helper()
	home := t.TempDir()
	if body != "" {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return loadConfig(home)
}

func TestResolveGrokApproval(t *testing.T) {
	cfg := writeCfg(t, `{
	  "grok_approval": {
	    "channels": {
	      "grok": {"mode": "allowlist", "allow": ["Bash(export *)", "Bash(set *)"]},
	      "grok-bad": {"mode": "yolo"}
	    },
	    "objectives": {
	      "obj-moco": {"mode": "always", "deny": ["Bash(git push *)"]}
	    }
	  }
	}`)
	a, reason := resolveGrokApproval(cfg, "grok", "obj-other")
	if reason != "" || a.Mode != runner.GrokApprovalAllowlist || len(a.Allow) != 2 {
		t.Fatalf("channel entry: %+v %q", a, reason)
	}
	a, reason = resolveGrokApproval(cfg, "grok", "obj-moco")
	if reason != "" || a.Mode != runner.GrokApprovalAlways || len(a.Deny) != 1 {
		t.Fatalf("objective entry should win: %+v %q", a, reason)
	}
	a, reason = resolveGrokApproval(cfg, "grok-2", "")
	if reason != "" || a.Mode != "" || a.Allow != nil {
		t.Fatalf("unlisted channel keeps default: %+v %q", a, reason)
	}
	_, reason = resolveGrokApproval(cfg, "grok-bad", "")
	if !strings.Contains(reason, "channel grok-bad") || !strings.Contains(reason, "unknown mode") {
		t.Fatalf("invalid entry reason %q", reason)
	}
}

func TestResolveGrokApprovalDefaults(t *testing.T) {
	for name, body := range map[string]string{
		"no config":      "",
		"no section":     `{"engines": {}}`,
		"invalid config": `{"grok_approval": `,
	} {
		a, reason := resolveGrokApproval(writeCfg(t, body), "grok", "obj")
		if reason != "" || a.Mode != "" || len(a.Allow)+len(a.Deny) != 0 {
			t.Fatalf("%s: want default, got %+v %q", name, a, reason)
		}
	}
}
