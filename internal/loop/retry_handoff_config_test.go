package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRetryHandoffConfig(t *testing.T) {
	if len(LoadConfig(t.TempDir()).RetryHandoff.Directions) != 0 || LoadConfig("").RetryHandoff.Allows("runner-a", "runner-b") {
		t.Fatal("missing config enabled a direction")
	}
	home := t.TempDir()
	path := filepath.Join(home, "config.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(" \n")
	if cfg := LoadConfig(home); len(cfg.RetryHandoff.Directions) != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("empty file %+v", cfg.RetryHandoff)
	}
	write(`{"loop":{"rework_limit":2}}`)
	cfg := LoadConfig(home)
	if len(cfg.RetryHandoff.Directions) != 0 || cfg.ReworkLimit != 2 {
		t.Fatalf("old loop config %+v rework %d", cfg.RetryHandoff, cfg.ReworkLimit)
	}
	if text := strings.Join(cfg.Warnings, "\n"); strings.Contains(text, "retry_handoff") || strings.Contains(text, "unknown loop key") {
		t.Fatalf("old config warned: %s", text)
	}
	for _, body := range []string{
		`{"loop":{"retry_handoff":null}}`,
		`{"loop":{"retry_handoff":{}}}`,
		`{"loop":{"retry_handoff":{"directions":null}}}`,
		`{"loop":{"retry_handoff":{"directions":[]}}}`,
	} {
		write(body)
		cfg = LoadConfig(home)
		if len(cfg.RetryHandoff.Directions) != 0 || cfg.RetryHandoff.Allows("runner-a", "runner-b") {
			t.Fatalf("empty handoff config enabled a pair: %s", body)
		}
		if text := strings.Join(cfg.Warnings, "\n"); strings.Contains(text, "retry_handoff") {
			t.Fatalf("empty handoff warned: %s from %s", text, body)
		}
	}
	for _, body := range []string{
		`{"loop":{"retry_handoff":true}}`,
		`{"loop":{"retry_handoff":"on"}}`,
		`{"loop":{"retry_handoff":{"enabled":true}}}`,
		`{"loop":{"retry_handoff":{"directions":[{"from":"runner-a","to":"runner-b"},{"from":"","to":"runner-a"}]}}}`,
		`{"loop":{"retry_handoff":{"directions":[{"from":"runner-a","to":"runner b"}]}}}`,
	} {
		write(body)
		cfg = LoadConfig(home)
		if len(cfg.RetryHandoff.Directions) != 0 || cfg.RetryHandoff.Allows("runner-a", "runner-b") {
			t.Fatalf("invalid handoff enabled a pair: %s", body)
		}
		if text := strings.Join(cfg.Warnings, "\n"); !strings.Contains(text, "retry_handoff invalid") {
			t.Fatalf("warnings %q for %s", text, body)
		}
	}
	write(`{"loop":{"transport_retries":4,"retry_handoff":{"directions":[{"from":"runner-a","to":"runner-b"}]}}}`)
	cfg = LoadConfig(home)
	if cfg.TransportRetries != 4 || cfg.ReworkLimit != DefaultConfig().ReworkLimit {
		t.Fatalf("whitelist changed loop limits: retries %d rework %d", cfg.TransportRetries, cfg.ReworkLimit)
	}
	if !cfg.RetryHandoff.Allows("runner-a", "runner-b") || cfg.RetryHandoff.Allows("runner-b", "runner-a") || cfg.RetryHandoff.Allows("runner-a", "runner-a") {
		t.Fatalf("directions %+v", cfg.RetryHandoff.Directions)
	}
	if text := strings.Join(cfg.Warnings, "\n"); strings.Contains(text, "unknown loop key") || strings.Contains(text, "retry_handoff invalid") {
		t.Fatalf("valid whitelist warned: %s", text)
	}
}
