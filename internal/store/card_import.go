package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

// ReadCardImportState reads a checkpointed DB or one committed WAL snapshot
// without taking the CardeX writer lock or migrating the home. SQLite may
// update reader marks in an existing WAL index.
func ReadCardImportState(ctx context.Context, path string, read func(context.Context, *Store) error) error {
	path, before, err := importDB(path)
	if err != nil {
		return err
	}
	live, err := liveCardImportWAL(path, before)
	if err != nil {
		return err
	}
	options := "?mode=ro&immutable=1"
	if live {
		options = "?mode=ro&_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", sqliteURI(path)+options+"&_pragma=query_only(1)&_pragma=temp_store(2)&_pragma=trusted_schema(0)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path, singleShotProjection: true}
	err = s.WithTx(ctx, func(ctx context.Context) error {
		if live {
			var mode string
			if err := s.q(ctx).QueryRowContext(ctx, "PRAGMA main.journal_mode").Scan(&mode); err != nil {
				return fmt.Errorf("card import preview unavailable: check journal mode: %w", err)
			}
			if !strings.EqualFold(mode, "wal") {
				return errors.New("card import preview unavailable: database is not in WAL mode")
			}
		}
		if err := s.checkImportSchema(ctx); err != nil {
			return err
		}
		return read(ctx, s)
	})
	// A passive checkpoint can change the live DB's size and mtime without
	// invalidating the read transaction. Neither path permits replacement.
	if !live {
		if guardErr := requireCheckpointedImportDB(path); guardErr != nil {
			return guardErr
		}
	}
	after, statErr := os.Lstat(path)
	if statErr != nil || !os.SameFile(before, after) ||
		(!live && (before.Size() != after.Size() || before.ModTime() != after.ModTime())) {
		return errors.New("card import preview unavailable: database changed during inspection")
	}
	return err
}

// WriteCardImport validates and writes the batch on one existing DB
// connection. BEGIN IMMEDIATE serializes validation with concurrent writers.
// Unlike the normal Open, this path does not create a database, migrate the
// schema, switch journal modes, or create a lock file. An operator-configured
// backup is completed and verified before the write transaction starts.
func WriteCardImport(ctx context.Context, path string, write func(context.Context, *Store) error) error {
	path, _, err := importDB(path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", sqliteURI(path)+"?mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path, singleShotProjection: true}
	layout, err := roots.LoadChecked(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("load config before card import: %w", err)
	}
	if backupDir := layout.BackupsDir; backupDir != "" {
		if err := s.checkImportSchema(ctx); err != nil {
			return err
		}
		if _, err := s.backupIfDue(ctx, backupDir, time.Now().UTC(), systemBackupPersistence()); err != nil {
			return fmt.Errorf("backup before card import: %w", err)
		}
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		if err := s.checkImportSchema(ctx); err != nil {
			return err
		}
		return write(ctx, s)
	})
}

func importDB(path string) (string, os.FileInfo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", nil, err
	}
	if err := refuseCardexHome(abs); err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return "", nil, fmt.Errorf("cardex.db not found: %s", abs)
	}
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New("card import requires a regular cardex.db file")
	}
	return abs, info, nil
}

func liveCardImportWAL(path string, db os.FileInfo) (bool, error) {
	if _, err := os.Lstat(path + "-journal"); err == nil {
		return false, errors.New("card import preview unavailable: SQLite rollback journal is present")
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("card import preview unavailable: %w", err)
	}
	wal, err := os.Lstat(path + "-wal")
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("card import preview unavailable: %w", err)
	}
	shm, err := os.Lstat(path + "-shm")
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("card import preview unavailable: %w", err)
	}
	if wal == nil && shm == nil {
		return false, nil
	}
	if wal == nil || shm == nil {
		return false, errors.New("card import preview unavailable: SQLite WAL and SHM must both be present")
	}
	// Require at least one SQLite WAL-index page before opening the reader.
	if !wal.Mode().IsRegular() || !shm.Mode().IsRegular() || shm.Size() < 32768 ||
		os.SameFile(db, wal) || os.SameFile(db, shm) || os.SameFile(wal, shm) {
		return false, errors.New("card import preview unavailable: invalid SQLite WAL or SHM file")
	}
	// SQLite can open a stray nonempty WAL and report "wal" even for a
	// rollback database. Check the main file's write/read format versions
	// before SQLite has a chance to initialize the stray SHM.
	file, info, err := openRegularSnapshotFile(path, false)
	if err != nil {
		return false, errors.New("card import preview unavailable: cannot open database header")
	}
	defer file.Close()
	if !os.SameFile(db, info) {
		return false, errors.New("card import preview unavailable: database changed during inspection")
	}
	header, err := snapshotHeader(file)
	if err != nil || header[18] != 2 || header[19] != 2 {
		return false, errors.New("card import preview unavailable: database is not in WAL mode")
	}
	return true, nil
}

func requireCheckpointedImportDB(path string) error {
	for _, sidecar := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(path + sidecar); err == nil {
			return fmt.Errorf("card import preview unavailable: SQLite sidecar %s is present; use a safely checkpointed home and retry", sidecar)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Store) checkImportSchema(ctx context.Context) error {
	var version int
	if err := s.q(ctx).QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return fmt.Errorf("card import requires an initialized database: %w", err)
	}
	if version != latestSchema {
		return fmt.Errorf("card import requires schema %d; found %d (this command does not migrate databases)", latestSchema, version)
	}
	active, err := s.TierConventionActive(ctx)
	if err != nil {
		return fmt.Errorf("cannot validate card import tier activation: %w", err)
	}
	if !active {
		return errors.New("card import requires a valid tier activation receipt")
	}
	return nil
}

// ErrCardImportNodeObjective means the design node exists, but its objective
// id is not a bounded value this command can compare or report.
var ErrCardImportNodeObjective = errors.New("design node objective is malformed or too large")

// CardImportNodeObjective reads only the objective id of a design node.
// A missing node is sql.ErrNoRows. An objective id longer than 128 bytes is
// ErrCardImportNodeObjective and is not returned. The node document and its
// open questions are not loaded, and this lookup does not create a node.
func (s *Store) CardImportNodeObjective(ctx context.Context, id string) (string, error) {
	const maxObjective = 128
	var objective sql.NullString
	err := s.q(ctx).QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(objective_id AS BLOB)) <= ? THEN objective_id END FROM design_nodes WHERE id=?`, maxObjective, id).Scan(&objective)
	if err != nil {
		return "", err
	}
	if !objective.Valid {
		return "", ErrCardImportNodeObjective
	}
	return objective.String, nil
}

// CardImportDependencies loads only the bounded dependency field, not the
// stored body or claims. Do not include malformed stored data in diagnostics.
func (s *Store) CardImportDependencies(ctx context.Context, id string) ([]string, error) {
	const maxEncodedDeps = 128 << 10
	var raw sql.NullString
	var strict bool
	if err := s.q(ctx).QueryRowContext(ctx, `SELECT CASE WHEN length(CAST(deps AS BLOB)) <= ? THEN deps END, strict_deps FROM cards WHERE id=?`, maxEncodedDeps, id).Scan(&raw, &strict); err != nil {
		return nil, err
	}
	var deps []string
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &deps) != nil {
		return nil, errors.New("stored dependency data is malformed or too large")
	}
	card := model.Card{Deps: deps, StrictDeps: strict}
	readStrictDependencies(&card)
	return card.Deps, nil
}
