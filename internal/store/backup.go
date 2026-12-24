package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"modernc.org/sqlite"
)

const backupStagePrefix = ".cardex-backup-"

type backupPersistence struct {
	prepare func(string) error
	sync    func(string) error
	publish func(string, string) error
}

func systemBackupPersistence() backupPersistence {
	return backupPersistence{prepareBackupDestination, syncBackupFile, exposeDurableBackup}
}

// backup snapshots committed pages (including the WAL) and only publishes a
// complete, independently verified copy. During a migration the caller holds
// the SQLite write lock on a different connection.
func (s *Store) backup(ctx context.Context, dir string) error {
	return s.backupWith(ctx, dir, systemBackupPersistence())
}

func (s *Store) backupWith(ctx context.Context, dir string, io backupPersistence) error {
	_, err := s.createBackup(ctx, dir, autoBackupPrefix(backupDBKey(s.path)), time.Now().UTC(), io)
	return err
}

func (s *Store) createBackup(ctx context.Context, dir, prefix string, now time.Time, io backupPersistence) (string, error) {
	unlock, err := lockExclusive(backupLockPath(s.path))
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.createBackupLocked(ctx, dir, prefix, now, io)
}

func (s *Store) createBackupLocked(ctx context.Context, dir, prefix string, now time.Time, io backupPersistence) (string, error) {
	if err := io.prepare(dir); err != nil {
		return "", fmt.Errorf("prepare durable backup directory: %w", err)
	}
	dbKey := backupDBKey(s.path)
	stagePrefix := backupStagePrefix + dbKey + "-"
	stage, err := os.MkdirTemp(dir, stagePrefix)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	if err := sweepAbandonedBackupStages(dir, dbKey, filepath.Base(stage)); err != nil {
		return "", fmt.Errorf("sweep abandoned backup stages: %w", err)
	}
	path := filepath.Join(stage, filepath.Base(s.path))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := s.copyBackup(ctx, path); err != nil {
		return "", fmt.Errorf("online SQLite backup: %w", err)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	name := prefix + now.Format(autoBackupTimeLayout) + "-" +
		filepath.Base(stage)[len(stagePrefix):] + "-" + filepath.Base(s.path)
	dest := filepath.Join(dir, name)
	if err := publishBackupWith(ctx, path, dest, io); err != nil {
		return "", err
	}
	return dest, nil
}

func sweepAbandonedBackupStages(dir, dbKey, liveStage string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		owner := backupStageDBKey(name)
		if name == liveStage || len(name) <= len(backupStagePrefix) ||
			!strings.HasPrefix(name, backupStagePrefix) || strings.HasSuffix(name, ".db") ||
			(owner != "" && owner != dbKey) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func backupStageDBKey(name string) string {
	if !strings.HasPrefix(name, backupStagePrefix) {
		return ""
	}
	rest := name[len(backupStagePrefix):]
	if len(rest) < 9 || rest[8] != '-' {
		return ""
	}
	for i := 0; i < 8; i++ {
		if (rest[i] < '0' || rest[i] > '9') && (rest[i] < 'a' || rest[i] > 'f') {
			return ""
		}
	}
	return rest[:8]
}

func (s *Store) copyBackup(ctx context.Context, path string) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) (err error) {
		source, ok := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("SQLite driver does not support online backup")
		}
		b, err := source.NewBackup(sqliteURI(path))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, b.Finish()) }()
		more, err := b.Step(-1)
		if err != nil {
			return err
		}
		if more {
			return errors.New("SQLite reported an incomplete backup")
		}
		return ctx.Err()
	})
}

func syncBackupFile(path string) error {
	// FlushFileBuffers on Windows needs a writable file handle.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func publishBackupWith(ctx context.Context, staged, dest string, io backupPersistence) error {
	if err := checkBackupIntegrity(ctx, staged); err != nil {
		return fmt.Errorf("verify SQLite backup: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := io.sync(staged); err != nil {
		return fmt.Errorf("sync verified SQLite backup data: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := io.publish(staged, dest); err != nil {
		return fmt.Errorf("publish durable SQLite backup without overwrite: %w", err)
	}
	return nil
}

func checkBackupIntegrity(ctx context.Context, path string) error {
	// The copied header can retain WAL mode. The immutable read handles that
	// header without creating sidecars, and the private stage cannot change.
	db, err := sql.Open("sqlite", sqliteURI(path)+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		count++
		if result != "ok" || count > 1 {
			return errors.New("integrity_check did not return exactly one ok")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != 1 {
		return errors.New("integrity_check did not return exactly one ok")
	}
	return nil
}
