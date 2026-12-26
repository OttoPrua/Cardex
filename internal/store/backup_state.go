package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// backupFingerprint is only an optimization. If SQLite cannot report a
// committed WAL boundary, take the normal verified backup. data_version
// alone cannot be compared across pooled connections or process restarts.
func (s *Store) backupFingerprint(ctx context.Context) (string, bool) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return "", false
	}
	defer conn.Close()
	var schema, pageSize int64
	if err := conn.QueryRowContext(ctx, "SELECT schema_version, page_size FROM pragma_schema_version, pragma_page_size").Scan(&schema, &pageSize); err != nil {
		return "", false
	}
	// PASSIVE reports the committed frame count even when a reader pins
	// older pages. The physical WAL length may include stale frames.
	var busy, frames, checkpointed int64
	if err := conn.QueryRowContext(ctx, "PRAGMA main.wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 || frames < 0 {
		return "", false
	}
	main, err := backupFileStamp(s.path)
	if err != nil {
		return "", false
	}
	var commit [24]byte
	if frames > 0 {
		// The last committed frame header includes the WAL generation
		// salts and rolling checksums, even on same-size WAL reuse.
		wal, err := openSnapshotFile(s.path+"-wal", false)
		if err != nil {
			return "", false
		}
		defer wal.Close()
		offset := 32 + (frames-1)*(pageSize+int64(len(commit)))
		if _, err := wal.ReadAt(commit[:], offset); err != nil || binary.BigEndian.Uint32(commit[4:8]) == 0 {
			return "", false
		}
	}
	return fmt.Sprintf("%s %d %d %x", main, schema, frames, commit), true
}

// Bind the cache to the exact published file in this directory. An older
// snapshot left after deletion of the latest one cannot authorize a skip.
func backupState(snapshot, source string) ([]byte, error) {
	stamp, err := backupFileStamp(snapshot)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(source + " " + stamp + " " + snapshot))
	return sum[:], nil
}

func matchesBackupState(path, snapshot, source string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != sha256.Size {
		return false
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	current, err := backupState(snapshot, source)
	return err == nil && bytes.Equal(saved, current)
}

func saveBackupState(path, snapshot, source string) error {
	state, err := backupState(snapshot, source)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(state)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
