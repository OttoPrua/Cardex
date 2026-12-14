package loop

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// CARDEX_LOOP_DB_REAL_OPEN=1 makes loop fixtures migrate an empty database
// on every open. An empty value is the default: copy one closed, already
// migrated template into a private file and open that copy.
// Production store.Open never reads this variable.
//
// The template file is mode 0444. Its directory stays owner-writable so
// rm -rf can delete it, and TestMain removes it after the package finishes.
// Migration tests do not use this helper: tier-upgrade coverage opens the
// database through store.OpenTierUpgrade.
const loopDBRealOpenEnv = "CARDEX_LOOP_DB_REAL_OPEN"

var (
	loopDBMu        sync.Mutex
	loopDBTemplate  string
	loopFixtureDirs []string
)

// loopScratchPrefixes are template directories this package creates under
// os.TempDir. TestMain removes the ones it created. Names that were already
// there belong to another process and are left alone.
//
// Repositories stay on real git init. That step is a fraction of a second
// for the whole package, so there is no git template directory to clean.
var loopScratchPrefixes = []string{"cardex-loop-db-"}

func openFixtureDB(t *testing.T, path string) *store.Store {
	t.Helper()
	if os.Getenv(loopDBRealOpenEnv) != "1" {
		if err := copyMigratedDB(path); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func copyMigratedDB(dst string) error {
	src, err := migratedDBTemplate()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".copy"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if syncErr != nil {
		_ = os.Remove(tmp)
		return syncErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func migratedDBTemplate() (string, error) {
	loopDBMu.Lock()
	defer loopDBMu.Unlock()
	if loopDBTemplate != "" {
		return loopDBTemplate, nil
	}
	dir, err := os.MkdirTemp("", "cardex-loop-db-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "template.db")
	db, err := store.Open(path)
	if err != nil {
		_ = removeLoopFixtureDir(dir)
		return "", err
	}
	if err := db.Close(); err != nil {
		_ = removeLoopFixtureDir(dir)
		return "", err
	}
	if err := checkpointDB(path); err != nil {
		_ = removeLoopFixtureDir(dir)
		return "", err
	}
	// The lock file is created by store.Open and is not a database page.
	// Leaving it behind is harmless for readers, but the template directory
	// should only contain the closed database.
	for _, sidecar := range []string{path + "-wal", path + "-shm", path + ".lock"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			_ = removeLoopFixtureDir(dir)
			return "", err
		}
	}
	// Read-only file so a fixture cannot rewrite the shared bytes. The
	// directory stays owner-writable: mode 0555 makes rm -rf and a scratch
	// cleaner fail with Permission denied. TestMain still deletes this
	// directory after the package finishes.
	if err := os.Chmod(path, 0o444); err != nil {
		_ = removeLoopFixtureDir(dir)
		return "", err
	}
	loopDBTemplate = path
	loopFixtureDirs = append(loopFixtureDirs, dir)
	return path, nil
}

func checkpointDB(path string) error {
	u := url.URL{Path: filepath.ToSlash(path)}
	raw, err := sql.Open("sqlite", "file:"+u.EscapedPath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	raw.SetMaxOpenConns(1)
	var busy, logN, checkpointed int
	scanErr := raw.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logN, &checkpointed)
	closeErr := raw.Close()
	if scanErr != nil {
		return scanErr
	}
	if closeErr != nil {
		return closeErr
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint left %d busy pages", busy)
	}
	return nil
}

func TestLoopDBFixturesAreIndependent(t *testing.T) {
	t.Run("copied template", func(t *testing.T) {
		if os.Getenv(loopDBRealOpenEnv) == "1" {
			t.Fatal("CARDEX_LOOP_DB_REAL_OPEN leaked into the template subtest")
		}
		assertDBFixturesIsolated(t, true)
	})
	t.Run("real open", func(t *testing.T) {
		t.Setenv(loopDBRealOpenEnv, "1")
		assertDBFixturesIsolated(t, false)
	})
}

func assertDBFixturesIsolated(t *testing.T, template bool) {
	t.Helper()
	ctx := context.Background()
	leftPath := filepath.Join(t.TempDir(), "cardex.db")
	rightPath := filepath.Join(t.TempDir(), "cardex.db")
	left := openFixtureDB(t, leftPath)
	right := openFixtureDB(t, rightPath)
	t.Cleanup(func() {
		_ = left.Close()
		_ = right.Close()
	})
	for _, db := range []*store.Store{left, right} {
		version, err := db.SchemaVersion(ctx)
		if err != nil || version != store.TierConventionSchema {
			t.Fatalf("schema %d %v", version, err)
		}
		projects, err := db.ListProjects(ctx)
		if err != nil || len(projects) != 0 {
			t.Fatalf("projects %+v %v", projects, err)
		}
	}
	if err := left.CreateProject(ctx, &model.Project{ID: "left", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := right.CreateProject(ctx, &model.Project{ID: "right", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	leftProjects, err := left.ListProjects(ctx)
	if err != nil || len(leftProjects) != 1 || leftProjects[0].ID != "left" {
		t.Fatalf("left projects %+v %v", leftProjects, err)
	}
	rightProjects, err := right.ListProjects(ctx)
	if err != nil || len(rightProjects) != 1 || rightProjects[0].ID != "right" {
		t.Fatalf("right projects %+v %v", rightProjects, err)
	}
	leftInfo, err := os.Stat(leftPath)
	if err != nil {
		t.Fatal(err)
	}
	rightInfo, err := os.Stat(rightPath)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(leftInfo, rightInfo) {
		t.Fatal("fixtures share a database file")
	}
	if !template {
		return
	}
	src, err := migratedDBTemplate()
	if err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcInfo, leftInfo) || os.SameFile(srcInfo, rightInfo) {
		t.Fatal("fixture shares the template file")
	}
	for _, sidecar := range []string{src + "-wal", src + "-shm", src + ".lock"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("template sidecar %s: %v", sidecar, err)
		}
	}
	dirInfo, err := os.Stat(filepath.Dir(src))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && dirInfo.Mode().Perm()&0o200 == 0 {
		t.Fatalf("template directory mode %o is not owner-writable", dirInfo.Mode().Perm())
	}
	freshPath := filepath.Join(t.TempDir(), "cardex.db")
	fresh := openFixtureDB(t, freshPath)
	t.Cleanup(func() { _ = fresh.Close() })
	projects, err := fresh.ListProjects(ctx)
	if err != nil || len(projects) != 0 {
		t.Fatalf("template gained rows %+v %v", projects, err)
	}
}

func loopScratchNames() (map[string]struct{}, error) {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return nil, err
	}
	names := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		for _, prefix := range loopScratchPrefixes {
			if strings.HasPrefix(name, prefix) {
				names[name] = struct{}{}
				break
			}
		}
	}
	return names, nil
}

func loopScratchLeaks(before map[string]struct{}) ([]string, error) {
	after, err := loopScratchNames()
	if err != nil {
		return nil, err
	}
	var leaks []string
	for name := range after {
		if _, ok := before[name]; ok {
			continue
		}
		leaks = append(leaks, name)
	}
	sort.Strings(leaks)
	return leaks, nil
}

func cleanupLoopFixtures() error {
	loopDBMu.Lock()
	dirs := append([]string(nil), loopFixtureDirs...)
	loopFixtureDirs = nil
	loopDBTemplate = ""
	loopDBMu.Unlock()
	var first error
	for _, dir := range dirs {
		if err := removeLoopFixtureDir(dir); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func finishLoopFixtures(before map[string]struct{}) error {
	var msgs []string
	if err := cleanupLoopFixtures(); err != nil {
		msgs = append(msgs, err.Error())
	}
	leaks, err := loopScratchLeaks(before)
	if err != nil {
		msgs = append(msgs, err.Error())
	} else if len(leaks) > 0 {
		msgs = append(msgs, "left in "+os.TempDir()+": "+strings.Join(leaks, ", "))
	}
	if len(msgs) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(msgs, "; "))
}

// removeLoopFixtureDir restores owner write permission and deletes dir.
// A directory left at mode 0555 cannot be removed by rm -rf or, on some
// trees, by a single RemoveAll of a read-only child. Callers that freeze a
// template use this after the package is done.
func removeLoopFixtureDir(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := chmodTreeWritable(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func chmodTreeWritable(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if err := os.Chmod(root, info.Mode().Perm()|0o700); err != nil {
		return err
	}
	if !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := chmodTreeWritable(filepath.Join(root, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func TestRemoveLoopFixtureDirUnlocksFrozenTree(t *testing.T) {
	dir, err := os.MkdirTemp("", "cardex-loop-db-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o755)
		_ = chmodTreeWritable(dir)
		_ = os.RemoveAll(dir)
	})
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "template.db")
	if err := os.WriteFile(file, []byte("db"), 0o644); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(nested, "template.db.lock")
	if err := os.WriteFile(lock, []byte("l"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nested, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := removeLoopFixtureDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("frozen template directory still present: %v", err)
	}
}

func TestMigratedDBTemplateIsRemovableWithoutChmod(t *testing.T) {
	db := openFixtureDB(t, filepath.Join(t.TempDir(), "cardex.db"))
	t.Cleanup(func() { _ = db.Close() })
	src, err := migratedDBTemplate()
	if err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(filepath.Dir(src))
	if err != nil {
		t.Fatal(err)
	}
	replica, err := os.MkdirTemp("", "cardex-loop-db-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeLoopFixtureDir(replica) })
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(replica, filepath.Base(src))
	if err := os.WriteFile(dst, data, srcInfo.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(replica, dirInfo.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(replica); err != nil {
		t.Fatalf("os.RemoveAll on a template-shaped directory: %v", err)
	}
}
