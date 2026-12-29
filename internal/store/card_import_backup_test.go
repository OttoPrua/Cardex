package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCardImportPreviewRejectsSidecarLinks(t *testing.T) {
	for _, tc := range []struct {
		name, source, target string
		link                 func(string, string) error
	}{
		{"DB and WAL", "", "-wal", os.Link},
		{"DB and SHM", "", "-shm", os.Link},
		{"WAL and SHM", "-wal", "-shm", os.Link},
		{"symbolic WAL", ".other", "-wal", os.Symlink},
		{"symbolic SHM", ".other", "-shm", os.Symlink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			path := db.path
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"-wal", "-shm", ".other"} {
				if suffix == tc.target || (suffix == ".other" && suffix != tc.source) {
					continue
				}
				if err := os.WriteFile(path+suffix, make([]byte, 32768), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.link(path+tc.source, path+tc.target); err != nil {
				t.Skipf("cannot create test link: %v", err)
			}
			before := snapshotManifest(t, db.Home())
			err := ReadCardImportState(t.Context(), path, func(context.Context, *Store) error {
				t.Fatal("linked sidecar reached preview")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "card import preview unavailable: invalid SQLite WAL or SHM") {
				t.Fatalf("sidecar guard: %v", err)
			}
			if !reflect.DeepEqual(before, snapshotManifest(t, db.Home())) {
				t.Fatal("preview modified linked files")
			}
		})
	}
}

func TestCardImportPreviewLiveCheckpoint(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "first", RepoPath: "before"}); err != nil {
		t.Fatal(err)
	}
	err := ReadCardImportState(ctx, db.path, func(readCtx context.Context, view *Store) error {
		if _, err := view.GetProject(readCtx, "first"); err != nil {
			return err
		}
		if err := db.CreateProject(ctx, &model.Project{ID: "later", RepoPath: "after"}); err != nil {
			return err
		}
		var busy, frames, written int
		if err := db.db.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &written); err != nil {
			return err
		}
		if busy != 0 || written == 0 || written >= frames {
			t.Fatalf("expected a partial checkpoint, got busy=%d frames=%d written=%d", busy, frames, written)
		}
		if _, err := view.GetProject(readCtx, "later"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("preview did not keep its read snapshot: %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCardImportPreviewRejectsLiveDBReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows prevents renaming an open SQLite database file while a writer holds it open")
	}
	db := openDB(t)
	err := ReadCardImportState(t.Context(), db.path, func(context.Context, *Store) error {
		if err := os.Rename(db.path, db.path+".original"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db.path, []byte("replacement"), 0600); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	if err == nil || err.Error() != "card import preview unavailable: database changed during inspection" {
		t.Fatalf("replaced live DB: %v", err)
	}
}

func TestCardImportNodeObjectiveReadsOnlyTheOwner(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	node := model.DesignNode{ID: "n-own", Objective: "o1", Layer: model.LayerModule, Status: model.NodeFrozen}
	if err := db.CreateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}
	got, err := db.CardImportNodeObjective(ctx, "n-own")
	if err != nil || got != "o1" {
		t.Fatalf("objective %q err %v", got, err)
	}
	if _, err := db.CardImportNodeObjective(ctx, "n-missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing node: %v", err)
	}
	wide := model.DesignNode{ID: "n-wide", Objective: strings.Repeat("o", 129), Layer: model.LayerModule, Status: model.NodeFrozen}
	if err := db.CreateNode(ctx, &wide); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CardImportNodeObjective(ctx, "n-wide"); !errors.Is(err, ErrCardImportNodeObjective) {
		t.Fatalf("oversized objective: %v", err)
	}
	if _, err := db.GetNode(ctx, "n-missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("lookup created a node")
	}
}

func TestCardImportRefusesMutationWhenConfiguredBackupFails(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "cardex.db")
	db := openAt(t, path)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "not-a-directory"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"backups_dir":"not-a-directory"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	err := WriteCardImport(context.Background(), path, func(context.Context, *Store) error { called = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "backup before card import") || called {
		t.Fatalf("write=%t err=%v", called, err)
	}
}

func TestCardImportRejectsUnactivatedStateBeforeBackup(t *testing.T) {
	for _, fixture := range []struct{ name, statement, reason string }{
		{"bare v15", "DROP TABLE tier_semantics_activation", "valid tier activation"},
		{"wrong v15", "UPDATE tier_semantics_activation SET convention='wrong'", "valid tier activation"},
		{"legacy v14", "DELETE FROM schema_migrations WHERE version>=15", "requires schema"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			ctx := t.Context()
			db := openDB(t)
			path := db.path
			home := filepath.Dir(path)
			if _, err := db.db.Exec(fixture.statement); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"backups_dir":"snapshots"}`), 0600); err != nil {
				t.Fatal(err)
			}
			before := snapshotManifest(t, home)
			callback := func(context.Context, *Store) error { t.Fatal("unactivated batch reached callback"); return nil }
			if err := ReadCardImportState(ctx, path, callback); err == nil || !strings.Contains(err.Error(), fixture.reason) {
				t.Fatalf("preview accepted invalid state: %v", err)
			}
			if got := snapshotManifest(t, home); !reflect.DeepEqual(before, got) {
				t.Fatal("preview changed source")
			}
			if err := WriteCardImport(ctx, path, callback); err == nil || !strings.Contains(err.Error(), fixture.reason) {
				t.Fatalf("apply accepted invalid state: %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, "snapshots")); !os.IsNotExist(err) {
				t.Fatalf("unactivated import reached backup: %v", err)
			}
		})
	}
}
