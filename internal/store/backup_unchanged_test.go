package store

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func backupFixture(t *testing.T) (*Store, string, time.Time) {
	t.Helper()
	_, path, dir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, dir, time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
}

func requireAutoBackup(t *testing.T, db *Store, now time.Time, want bool) {
	t.Helper()
	if created, err := db.BackupIfDue(t.Context(), now); err != nil || created != want {
		t.Fatalf("backup at %v: created=%v, want %v, err=%v", now, created, want, err)
	}
}

func requireSnapshots(t *testing.T, dir string, want int) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != want {
		t.Fatalf("want %d snapshots, got %v, err=%v", want, entries, err)
	}
	var paths []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() || filepath.Ext(entry.Name()) != ".db" {
			t.Fatalf("unexpected backup entry %q", entry.Name())
		}
		paths = append(paths, filepath.Join(dir, entry.Name()))
	}
	return paths
}

func TestBackupUnchangedSkipsAndLogsAcrossProcesses(t *testing.T) {
	db, dir, now := backupFixture(t)
	requireAutoBackup(t, db, now, true)
	first := requireSnapshots(t, dir, 1)[0]
	out, err := runBackupHelper(db.path, now.Add(2*time.Hour))
	if err != nil || !bytes.Contains(out, []byte("skipped")) || !bytes.Contains(out, []byte("unchanged")) {
		t.Fatalf("missing unchanged backup log: %v %s", err, out)
	}
	if got := requireSnapshots(t, dir, 1)[0]; got != first {
		t.Fatalf("replaced unchanged snapshot %q with %q", first, got)
	}
}

func TestBackupUnchangedWithWALThenNewCommit(t *testing.T) {
	db, dir, now := backupFixture(t)
	writeBackupProject(t, db, 0)
	requireAutoBackup(t, db, now, true)
	requireAutoBackup(t, db, now.Add(2*time.Hour), false)
	requireSnapshots(t, dir, 1)
	// Keep a reader on the old version, so even the backup's passive
	// checkpoint cannot move the new row into the main file.
	reader, err := db.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Rollback() })
	var count int
	if err := reader.QueryRow("SELECT count(*) FROM projects").Scan(&count); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(db.path)
	if err != nil {
		t.Fatal(err)
	}
	writeBackupProject(t, db, 2)
	if wal, err := os.Stat(db.path + "-wal"); err != nil || wal.Size() <= 32 {
		t.Fatalf("expected committed WAL frames: %v %v", wal, err)
	}
	requireAutoBackup(t, db, now.Add(2*time.Hour+time.Minute), true)
	if after, err := os.ReadFile(db.path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("expected WAL-only commit, main file changed: %v", err)
	}
	latest := requireSnapshots(t, dir, 2)[1]
	if err := Inspect(latest, func(snapshot *Store) {
		if _, err := snapshot.GetProject(t.Context(), "hour-2"); err != nil {
			t.Fatalf("missing WAL row in snapshot: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	requireSnapshots(t, dir, 2)
}

func TestBackupCheckpointedWriteWithSameSizeAndModTime(t *testing.T) {
	db, dir, now := backupFixture(t)
	requireAutoBackup(t, db, now, true)
	before, err := os.Stat(db.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("UPDATE projects SET repo_path = 'next' WHERE id = 'p1'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(db.path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(db.path); err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("expected unchanged size and mtime: %v %v", after, err)
	}
	requireAutoBackup(t, db, now.Add(time.Hour), true)
	requireSnapshots(t, dir, 2)
}

func TestBackupMissingOrInvalidLastCopy(t *testing.T) {
	db, dir, now := backupFixture(t)
	requireAutoBackup(t, db, now, true)
	first := requireSnapshots(t, dir, 1)[0]
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	requireAutoBackup(t, db, now.Add(time.Hour), true)
	second := requireSnapshots(t, dir, 1)[0]
	if err := os.Truncate(second, 0); err != nil {
		t.Fatal(err)
	}
	// Even inside the throttle window, an empty file offers no protection.
	requireAutoBackup(t, db, now.Add(time.Hour+time.Minute), true)
	latest := requireSnapshots(t, dir, 2)[1]
	if err := os.Remove(latest); err != nil {
		t.Fatal(err)
	}
	requireAutoBackup(t, db, now.Add(3*time.Hour), true)
	if err := checkBackupIntegrity(t.Context(), requireSnapshots(t, dir, 2)[1]); err != nil {
		t.Fatal(err)
	}
}

func TestBackupCommitDuringPublishIsNotMarkedBackedUp(t *testing.T) {
	db, dir, now := backupFixture(t)
	ops := systemBackupPersistence()
	publish := ops.publish
	ops.publish = func(staged, dest string) error {
		writeBackupProject(t, db, 1)
		return publish(staged, dest)
	}
	if created, err := db.backupIfDue(t.Context(), dir, now, ops); err != nil || !created {
		t.Fatalf("first backup: created=%v err=%v", created, err)
	}
	requireAutoBackup(t, db, now.Add(time.Hour), true)
	requireSnapshots(t, dir, 2)
}

func TestBackupPreUpgradeAlwaysCopiesUnchanged(t *testing.T) {
	db, dir, now := backupFixture(t)
	requireAutoBackup(t, db, now, true)
	for i := 0; i < 2; i++ {
		path, err := db.BackupBeforeUpgrade(t.Context(), "release")
		if err != nil || !strings.HasPrefix(filepath.Base(path), "pre-upgrade-release-") {
			t.Fatalf("pre-upgrade backup %d: %q %v", i, path, err)
		}
	}
	requireAutoBackup(t, db, now.Add(time.Hour), false)
	requireSnapshots(t, dir, 3)
}
