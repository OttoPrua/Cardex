package store

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func setupPR1Home(t *testing.T, backupsDir string) (string, string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	dbPath := filepath.Join(home, "cardex.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.CreateProject(context.Background(), &model.Project{ID: "p1", RepoPath: "repo"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if backupsDir != "" {
		cfg := fmt.Sprintf(`{"backups_dir":%q}`, backupsDir)
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(backupsDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return home, dbPath, backupsDir
}

// Exercise the hourly boundary and rotation with distinct committed states.
func writeBackupProject(t *testing.T, db *Store, hour int) {
	t.Helper()
	if err := db.CreateProject(t.Context(), &model.Project{ID: fmt.Sprintf("hour-%d", hour), RepoPath: "repo"}); err != nil {
		t.Fatal(err)
	}
}

func TestPR1BackupFiftyOwnerWrites(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	for i := 0; i < 50; i++ {
		db, err := OpenForWrite(dbPath)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		_ = db.Close()
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 auto backup for 50 writes, got %d: %v", len(entries), entries)
	}
	name := entries[0].Name()
	if !autoBackupRegexp(backupDBKey(dbPath)).MatchString(name) {
		t.Fatalf("unexpected auto backup filename: %q", name)
	}
	if _, err := os.Stat(backupLockPath(dbPath)); err != nil {
		t.Fatalf("expected backup lock next to db: %v", err)
	}
}

func TestPR1BackupExactHourlyBoundary(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	created, err := db.BackupIfDue(context.Background(), t0)
	if err != nil || !created {
		t.Fatalf("initial backup: created=%v err=%v", created, err)
	}
	writeBackupProject(t, db, 1)
	created, err = db.BackupIfDue(context.Background(), t0.Add(time.Hour-time.Second))
	if err != nil || created {
		t.Fatalf("59m59s backup should skip: created=%v err=%v", created, err)
	}
	created, err = db.BackupIfDue(context.Background(), t0.Add(time.Hour))
	if err != nil || !created {
		t.Fatalf("60m backup should create: created=%v err=%v", created, err)
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected 2 backups, got %v %v", entries, err)
	}
}

func TestPR1BackupKeepsLatestTen(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 15; i++ {
		writeBackupProject(t, db, i)
		created, err := db.BackupIfDue(context.Background(), t0.Add(time.Duration(i)*time.Hour))
		if err != nil || !created {
			t.Fatalf("hour %d: created=%v err=%v", i, created, err)
		}
	}
	copies, err := listOwnedAutoBackups(backupsDir, backupDBKey(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 10 {
		t.Fatalf("expected 10 retained auto backups, got %d", len(copies))
	}
	wantOldest := t0.Add(5 * time.Hour)
	wantNewest := t0.Add(14 * time.Hour)
	if !copies[0].at.Equal(wantOldest) || !copies[len(copies)-1].at.Equal(wantNewest) {
		t.Fatalf("retained range got [%v .. %v], want [%v .. %v]", copies[0].at, copies[len(copies)-1].at, wantOldest, wantNewest)
	}
}

func TestPR1BackupProtectsPreAndLegacy(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	dbKey := backupDBKey(dbPath)
	protectedNames := []string{
		"pre-v19-to-v20-20261201T000000.000000000Z-111-cardex.db",
		"pre-tier-20261201T000000.000000000Z-222-cardex.db",
		"pre-upgrade-20261201T000000.000000000Z-333-cardex.db",
		"manual-snapshot-cardex.db",
		"20261201T000000.000000000Z-444-cardex.db",
		"auto-deadbeef-20261201T000000.000000000Z-555-cardex.db",
		"auto-" + dbKey + "-notatimestamp-666-cardex.db",
	}
	for _, name := range protectedNames {
		if err := os.WriteFile(filepath.Join(backupsDir, name), []byte("protected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Also create a symlink matching the auto regex; must never be rotated or deleted.
	symTarget := filepath.Join(t.TempDir(), "target.db")
	if err := os.WriteFile(symTarget, []byte("target"), 0o600); err != nil {
		t.Fatal(err)
	}
	symName := "auto-" + dbKey + "-20261201T000000.000000000Z-777-cardex.db"
	_ = os.Symlink(symTarget, filepath.Join(backupsDir, symName))

	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 12; i++ {
		writeBackupProject(t, db, i)
		if _, err := db.BackupIfDue(context.Background(), t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range protectedNames {
		if got, err := os.ReadFile(filepath.Join(backupsDir, name)); err != nil || string(got) != "protected" {
			t.Fatalf("protected file %q altered or removed: %q %v", name, got, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(backupsDir, symName)); err != nil {
		t.Fatalf("symlink file should not have been deleted: %v", err)
	}
	copies, err := listOwnedAutoBackups(backupsDir, dbKey)
	if err != nil || len(copies) != 10 {
		t.Fatalf("expected 10 owned auto backups, got %d %v", len(copies), err)
	}
}

func TestPR1BackupSeparatesDatabaseOwners(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-backups")
	_, dbPathA, _ := setupPR1Home(t, shared)
	_, dbPathB, _ := setupPR1Home(t, shared)

	dbA, err := Open(dbPathA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbA.Close() })
	dbB, err := Open(dbPathB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbB.Close() })

	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 12; i++ {
		writeBackupProject(t, dbA, i)
		created, err := dbA.BackupIfDue(context.Background(), t0.Add(time.Duration(i)*time.Hour))
		if err != nil || !created {
			t.Fatalf("dbA hour %d: %v %v", i, created, err)
		}
	}
	created, err := dbB.BackupIfDue(context.Background(), t0.Add(11*time.Hour))
	if err != nil || !created {
		t.Fatalf("dbB should not be throttled by dbA: %v %v", created, err)
	}
	copiesA, err := listOwnedAutoBackups(shared, backupDBKey(dbPathA))
	if err != nil || len(copiesA) != 10 {
		t.Fatalf("dbA count: %d %v", len(copiesA), err)
	}
	copiesB, err := listOwnedAutoBackups(shared, backupDBKey(dbPathB))
	if err != nil || len(copiesB) != 1 {
		t.Fatalf("dbB count: %d %v", len(copiesB), err)
	}
}

func TestPR1BackupClockRollback(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	created, err := db.BackupIfDue(context.Background(), future)
	if err != nil || !created {
		t.Fatalf("seed future backup: %v %v", created, err)
	}
	// Now clock rolls back 2 hours: future backup is ignored for throttling and kept.
	created, err = db.BackupIfDue(context.Background(), now)
	if err != nil || !created {
		t.Fatalf("rollback backup should create new current-time snapshot: %v %v", created, err)
	}
	// Subsequent write at same rolled-back time is throttled by the newly created snapshot.
	created, err = db.BackupIfDue(context.Background(), now.Add(5*time.Minute))
	if err != nil || created {
		t.Fatalf("subsequent write after rollback should throttle: %v %v", created, err)
	}
	copies, err := listOwnedAutoBackups(backupsDir, backupDBKey(dbPath))
	if err != nil || len(copies) != 2 {
		t.Fatalf("expected future + current backups both kept, got %d %v", len(copies), err)
	}
}

func TestPR1BackupCorruptConfig(t *testing.T) {
	home, dbPath, _ := setupPR1Home(t, "")
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"backups_dir":123}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if db, err := OpenForWrite(dbPath); err == nil {
		_ = db.Close()
		t.Fatal("OpenForWrite accepted corrupt config")
	}
	err := WriteCardImport(context.Background(), dbPath, func(context.Context, *Store) error {
		t.Fatal("WriteCardImport ran callback on corrupt config")
		return nil
	})
	if err == nil {
		t.Fatal("WriteCardImport accepted corrupt config")
	}
}

func TestPR1BackupMissingConfigOptIn(t *testing.T) {
	home, dbPath, _ := setupPR1Home(t, "")
	db, err := OpenForWrite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	created, err := db.BackupIfDue(context.Background(), time.Now().UTC())
	if err != nil || created {
		t.Fatalf("opt-in home without backups_dir should not auto backup: created=%v err=%v", created, err)
	}
	if _, err := os.Stat(filepath.Join(home, "backups")); !os.IsNotExist(err) {
		t.Fatalf("auto backup unexpectedly created backups dir: %v", err)
	}
}

func TestPR1BackupSweepsAbandonedStages(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	abandonedDir := filepath.Join(backupsDir, backupStagePrefix+"crashed")
	if err := os.Mkdir(abandonedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(abandonedDir, "cardex.db"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	abandonedFile := filepath.Join(backupsDir, backupStagePrefix+"crashed-file")
	if err := os.WriteFile(abandonedFile, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	dbKey := backupDBKey(dbPath)
	otherKey := "deadbeef"
	if dbKey == otherKey {
		otherKey = "01234567"
	}
	otherLiveDir := filepath.Join(backupsDir, backupStagePrefix+otherKey+"-active")
	if err := os.Mkdir(otherLiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	protected := []string{
		"pre-tier-20261201T000000.000000000Z-222-cardex.db",
		"manual-snapshot-cardex.db",
		"unrelated.txt",
	}
	for _, name := range protected {
		if err := os.WriteFile(filepath.Join(backupsDir, name), []byte("protected"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ops := systemBackupPersistence()
	sync := ops.sync
	liveStageChecked := false
	ops.sync = func(staged string) error {
		info, err := os.Stat(filepath.Dir(staged))
		if err != nil || !info.IsDir() {
			t.Fatalf("live stage was swept during backup: %v", err)
		}
		for _, path := range []string{abandonedDir, abandonedFile} {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("abandoned stage survived sweep: %s: %v", path, err)
			}
		}
		if info, err := os.Stat(otherLiveDir); err != nil || !info.IsDir() {
			t.Fatalf("another database's live stage was swept: %v", err)
		}
		liveStageChecked = true
		return sync(staged)
	}
	dest, err := db.createBackup(context.Background(), backupsDir, "pre-upgrade-sweep-", time.Now().UTC(), ops)
	if err != nil {
		t.Fatal(err)
	}
	if !liveStageChecked {
		t.Fatal("backup did not reach the live-stage check")
	}
	if err := checkBackupIntegrity(context.Background(), dest); err != nil {
		t.Fatal(err)
	}
	for _, name := range protected {
		if got, err := os.ReadFile(filepath.Join(backupsDir, name)); err != nil || string(got) != "protected" {
			t.Fatalf("protected file %q altered or removed: %q %v", name, got, err)
		}
	}
	if info, err := os.Stat(otherLiveDir); err != nil || !info.IsDir() {
		t.Fatalf("another database's live stage did not survive backup: %v", err)
	}
	if err := os.Remove(otherLiveDir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), backupStagePrefix) {
			t.Fatalf("stage remains after backup: %s", entry.Name())
		}
	}
}

func TestPR1BackupCardImportUsesPolicy(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := OpenForWrite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := WriteCardImport(context.Background(), dbPath, func(context.Context, *Store) error { return nil }); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("CardImport should share 1h throttle window with OpenForWrite, got %v %v", entries, err)
	}
}

func TestPR1BackupBeforeUpgrade(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	path, err := db.BackupBeforeUpgrade(context.Background(), "v2.0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(path), "pre-upgrade-v2-0-") {
		t.Fatalf("unexpected pre-upgrade filename: %q", filepath.Base(path))
	}
	if err := checkBackupIntegrity(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	// Run 12 auto backups and ensure the pre-upgrade snapshot is preserved.
	t0 := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 12; i++ {
		writeBackupProject(t, db, i)
		if _, err := db.BackupIfDue(context.Background(), t0.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("pre-upgrade backup was removed: %v", err)
	}
	copies, err := listOwnedAutoBackups(backupsDir, backupDBKey(dbPath))
	if err != nil || len(copies) != 10 {
		t.Fatalf("expected 10 auto backups, got %d %v", len(copies), err)
	}
}

func TestPR1BackupRepairSameVersion(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	source, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.db.ExecContext(context.Background(), "DROP TRIGGER strict_attempt_update"); err != nil {
		_ = source.Close()
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	repaired, err := OpenForWrite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repaired.Close() })
	entries, err := os.ReadDir(backupsDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 repair snapshot, got %v %v", entries, err)
	}
	if !strings.HasPrefix(entries[0].Name(), "pre-v20-to-v20-repair-") {
		t.Fatalf("expected pre-v20-to-v20-repair- prefix, got %q", entries[0].Name())
	}
}

func TestPR1BackupCrossProcessLock(t *testing.T) {
	_, dbPath, backupsDir := setupPR1Home(t, filepath.Join(t.TempDir(), "backups"))
	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	now := time.Now().UTC()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			out, err := runBackupHelper(dbPath, now)
			if err != nil {
				errs <- fmt.Errorf("worker failed: %v: %s", err, out)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 backup across %d concurrent processes, got %d: %v", workers, len(entries), entries)
	}
}

func runBackupHelper(dbPath string, now time.Time) ([]byte, error) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestPR1BackupLockHelper$")
	cmd.Env = append(os.Environ(),
		"CARDEX_PR1_HELPER=1",
		"CARDEX_PR1_DB="+dbPath,
		"CARDEX_PR1_NOW="+now.UTC().Format(time.RFC3339Nano),
	)
	return cmd.CombinedOutput()
}

func TestPR1BackupLockHelper(t *testing.T) {
	if os.Getenv("CARDEX_PR1_HELPER") != "1" {
		return
	}
	dbPath := os.Getenv("CARDEX_PR1_DB")
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	now, err := time.Parse(time.RFC3339Nano, os.Getenv("CARDEX_PR1_NOW"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.BackupIfDue(context.Background(), now); err != nil {
		t.Fatal(err)
	}
}
