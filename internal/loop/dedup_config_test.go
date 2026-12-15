package loop

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeduplicateAppendedTestDefaultsOff(t *testing.T) {
	if LoadConfig(t.TempDir()).DeduplicateAppendedTest {
		t.Fatal("missing config enabled dedup")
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
	if cfg := LoadConfig(home); cfg.DeduplicateAppendedTest || len(cfg.Warnings) != 0 {
		t.Fatalf("empty file %+v", cfg)
	}
	write(`{"loop":{"rework_limit":2},"scratch_dir":"scratch"}`)
	cfg := LoadConfig(home)
	if cfg.DeduplicateAppendedTest {
		t.Fatal("old config enabled dedup")
	}
	if text := strings.Join(cfg.Warnings, "\n"); strings.Contains(text, "unknown config key") {
		t.Fatalf("old config warned: %s", text)
	}
	if cfg.ReworkLimit != 2 {
		t.Fatalf("rework limit %d", cfg.ReworkLimit)
	}
	write(`{"deduplicate_appended_test":false}`)
	if LoadConfig(home).DeduplicateAppendedTest {
		t.Fatal("explicit false enabled dedup")
	}
	write(`{"deduplicate_appended_test":true}`)
	cfg = LoadConfig(home)
	if !cfg.DeduplicateAppendedTest {
		t.Fatal("explicit true did not enable dedup")
	}
	if text := strings.Join(cfg.Warnings, "\n"); strings.Contains(text, "unknown config key deduplicate_appended_test") {
		t.Fatalf("known key warned: %s", text)
	}
	write(`{"deduplicate_appended_test":"yes"}`)
	cfg = LoadConfig(home)
	if cfg.DeduplicateAppendedTest {
		t.Fatal("unparsable value enabled dedup")
	}
	if text := strings.Join(cfg.Warnings, "\n"); !strings.Contains(text, "deduplicate_appended_test unparsable") {
		t.Fatalf("warnings %s", text)
	}
}
