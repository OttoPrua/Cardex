package sched

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR1ServeStartupChecksConfigBeforeOpen(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"backups_dir": 42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := serveStartup(home); err == nil {
		t.Fatal("serveStartup accepted corrupt config.json")
	}
	if _, err := os.Stat(filepath.Join(home, "cardex.db")); !os.IsNotExist(err) {
		t.Fatalf("serveStartup opened/created database before checking config: %v", err)
	}
}

func TestPR1ServeBackupScheduleDue(t *testing.T) {
	home := t.TempDir()
	backups := filepath.Join(home, "backups")
	if err := os.MkdirAll(backups, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"backups_dir":"backups"}`), 0o600); err != nil {
		t.Fatal(err)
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

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stop := startBackupSchedule(context.Background(), home, func() time.Time { return now })
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(backups)
		if err == nil && len(entries) == 1 {
			stop()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()
	entries, err := os.ReadDir(backups)
	t.Fatalf("expected 1 periodic auto backup from serve schedule, got %v %v", entries, err)
}
