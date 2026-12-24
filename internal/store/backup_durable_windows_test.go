package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsMissingBackupDestinationActionable(t *testing.T) {
	assertActionable := func(t *testing.T, err error, dir string) {
		t.Helper()
		if err == nil {
			t.Fatal("missing backup destination succeeded")
		}
		for _, want := range []string{dir, "does not exist", "mkdir", "backups_dir", "config.json"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error missing %q: %v", want, err)
			}
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing directory cause was not preserved: %v", err)
		}
	}

	t.Run("pre-upgrade", func(t *testing.T) {
		home, dbPath, _ := setupPR1Home(t, "")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.BackupBeforeUpgrade(context.Background(), "windows")
		assertActionable(t, err, filepath.Join(home, "backups"))
	})

	t.Run("tier-upgrade", func(t *testing.T) {
		home, dbPath, _ := setupPR1Home(t, "")
		db, err := Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if _, err := db.db.ExecContext(context.Background(), "DROP TRIGGER strict_attempt_update"); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		upgraded, err := OpenTierUpgrade(dbPath)
		if upgraded != nil {
			_ = upgraded.Close()
			t.Fatal("tier upgrade succeeded without a backup destination")
		}
		assertActionable(t, err, filepath.Join(home, "backups"))
	})
}

func TestWindowsBackupDirectoryMustBePrecreated(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing", "backup-dir")
	if err := prepareBackupDestination(dir); err == nil || !strings.Contains(err.Error(), "pre-create") {
		t.Fatalf("missing configured backup path: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created a directory without confirming durability: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := prepareBackupDestination(dir); err != nil {
		t.Fatal(err)
	}
}
