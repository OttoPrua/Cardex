package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR1BackupPreUpgradeCLI(t *testing.T) {
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"--home", home, "backup", "--pre-upgrade"}, &stdout, &stderr); code == 0 {
		t.Fatal("expected error for missing database")
	}

	dbPath := filepath.Join(home, "cardex.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(context.Background(), &model.Project{ID: "p1", RepoPath: "repo"}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Main([]string{"--home", home, "--json", "backup", "--pre-upgrade", "--reason", "release-1"}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup --pre-upgrade failed: %d %q", code, stderr.String())
	}
	var out struct {
		Path string `json:"path"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("bad json %q: %v", stdout.String(), err)
	}
	if out.Kind != "pre-upgrade" || !strings.HasPrefix(filepath.Base(out.Path), "pre-upgrade-release-1-") {
		t.Fatalf("unexpected output: %+v", out)
	}
	if _, err := os.Stat(out.Path); err != nil {
		t.Fatalf("snapshot missing: %v", err)
	}
}
