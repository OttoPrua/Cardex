package roots

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPR1LoadCheckedMissingConfig(t *testing.T) {
	home := t.TempDir()
	got, err := LoadChecked(home)
	if err != nil {
		t.Fatalf("missing config returned error: %v", err)
	}
	if got.BackupsDir != "" || got.CustomBackups || got.CustomScratch || got.CustomAttempts {
		t.Fatalf("unexpected layout for missing config: %+v", got)
	}
}

func TestPR1LoadCheckedCorruptConfig(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"empty", ""},
		{"whitespace", "   \n\t "},
		{"invalid_json", "{"},
		{"top_array", "[]"},
		{"top_null", "null"},
		{"top_number", "42"},
		{"backups_dir_number", `{"backups_dir": 1}`},
		{"backups_dir_null", `{"backups_dir": null}`},
		{"backups_dir_bool", `{"backups_dir": true}`},
		{"backups_dir_array", `{"backups_dir": ["bak"]}`},
		{"attempts_dir_number", `{"attempts_dir": 123}`},
		{"scratch_dir_object", `{"scratch_dir": {}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadChecked(home); err == nil {
				t.Fatalf("expected error for %s (%q)", tc.name, tc.body)
			}
		})
	}
}

func TestPR1LoadCheckedValidConfig(t *testing.T) {
	home := t.TempDir()
	body := `{"backups_dir": "bak", "attempts_dir": "att", "scratch_dir": "scr", "unknown_key": {"nested": true}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadChecked(home)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CustomBackups || got.BackupsDir != filepath.Join(got.Home, "bak") {
		t.Fatalf("unexpected backups_dir: %+v", got)
	}
	if !got.CustomAttempts || got.AttemptsDir != filepath.Join(got.Home, "att") {
		t.Fatalf("unexpected attempts_dir: %+v", got)
	}
	if !got.CustomScratch || got.ScratchDir != filepath.Join(got.Home, "scr") {
		t.Fatalf("unexpected scratch_dir: %+v", got)
	}
}
