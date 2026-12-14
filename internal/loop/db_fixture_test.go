package loop

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// CARDEX_LOOP_DB_REAL_OPEN=1 makes loop fixtures migrate an empty database
// on every open. An empty value is the default: copy one closed, already
// migrated template into a private file and open that copy.
// Production store.Open never reads this variable.
const loopDBRealOpenEnv = "CARDEX_LOOP_DB_REAL_OPEN"

var (
	loopDBMu       sync.Mutex
	loopDBTemplate string
)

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
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := db.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := checkpointDB(path); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(sidecar); err != nil && !os.IsNotExist(err) {
			_ = os.RemoveAll(dir)
			return "", err
		}
	}
	if err := os.Chmod(path, 0o444); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		_ = os.Chmod(path, 0o644)
		_ = os.RemoveAll(dir)
		return "", err
	}
	loopDBTemplate = path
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
	for _, sidecar := range []string{src + "-wal", src + "-shm"} {
		if _, err := os.Stat(sidecar); !os.IsNotExist(err) {
			t.Fatalf("template sidecar %s: %v", sidecar, err)
		}
	}
	freshPath := filepath.Join(t.TempDir(), "cardex.db")
	fresh := openFixtureDB(t, freshPath)
	t.Cleanup(func() { _ = fresh.Close() })
	projects, err := fresh.ListProjects(ctx)
	if err != nil || len(projects) != 0 {
		t.Fatalf("template gained rows %+v %v", projects, err)
	}
}
