package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/roots"
)

const (
	autoBackupInterval   = time.Hour
	autoBackupKeep       = 10
	autoBackupTimeLayout = "20060102T150405.000000000Z"
)

type ownedAutoBackup struct {
	path string
	name string
	at   time.Time
}

// backupDBKey returns a stable 8-hex-character identifier for the canonical
// absolute database path so multiple homes sharing one backups_dir never
// throttle or rotate each other's snapshots.
func backupDBKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return hex.EncodeToString(sum[:4])
}

func autoBackupPrefix(dbKey string) string {
	return "auto-" + dbKey + "-"
}

func migrationBackupPrefix(fromSchema, toSchema int, reason string) string {
	switch reason {
	case "tier":
		return "pre-tier-"
	case "repair":
		return fmt.Sprintf("pre-v%d-to-v%d-repair-", fromSchema, toSchema)
	default:
		return fmt.Sprintf("pre-v%d-to-v%d-", fromSchema, toSchema)
	}
}

func upgradeBackupPrefix(reason string) string {
	if clean := sanitizeBackupReason(reason); clean != "" {
		return "pre-upgrade-" + clean + "-"
	}
	return "pre-upgrade-"
}

func sanitizeBackupReason(reason string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(reason)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == '-' || r == '_' || r == ' ' || r == '.' {
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func autoBackupRegexp(dbKey string) *regexp.Regexp {
	return regexp.MustCompile(`^auto-` + regexp.QuoteMeta(dbKey) + `-(\d{8}T\d{6}\.\d{9}Z)-[^-]+-cardex\.db$`)
}

// backupLockPath sits next to <abs>.lock, never inside backups_dir.
func backupLockPath(dbPath string) string {
	return dbPath + ".backup.lock"
}

// BackupIfDue checks under <abs>.backup.lock whether this database has an
// owned automatic backup within the last hour or a verified, unchanged
// snapshot from a previous check. When backups_dir is not set
// (opt-in contract, D-02) it returns (false, nil). Corrupt config.json fails
// closed. After publishing a new snapshot it rotates only owned non-future
// auto backups, keeping the latest 10.
func (s *Store) BackupIfDue(ctx context.Context, now time.Time) (bool, error) {
	layout, err := roots.LoadChecked(filepath.Dir(s.path))
	if err != nil {
		return false, fmt.Errorf("load config for backup: %w", err)
	}
	if layout.BackupsDir == "" {
		return false, nil
	}
	return s.backupIfDue(ctx, layout.BackupsDir, now, systemBackupPersistence())
}

// BackupBeforeUpgrade publishes a protected pre-upgrade snapshot that is never
// automatically rotated. If backups_dir is unset it falls back to
// <home>/backups, matching OpenTierUpgrade.
func (s *Store) BackupBeforeUpgrade(ctx context.Context, reason string) (string, error) {
	layout, err := roots.LoadChecked(filepath.Dir(s.path))
	if err != nil {
		return "", fmt.Errorf("load config for pre-upgrade backup: %w", err)
	}
	dir := layout.BackupsDir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(s.path), "backups")
	}
	unlock, err := lockExclusive(backupLockPath(s.path))
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.createBackupLocked(ctx, dir, upgradeBackupPrefix(reason), time.Now().UTC(), systemBackupPersistence())
}

func (s *Store) backupIfDue(ctx context.Context, dir string, now time.Time, io backupPersistence) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	unlock, err := lockExclusive(backupLockPath(s.path))
	if err != nil {
		return false, err
	}
	defer unlock()

	dbKey := backupDBKey(s.path)
	copies, err := listOwnedAutoBackups(dir, dbKey)
	if err != nil {
		return false, err
	}
	latest, future := latestNonFutureBackup(copies, now)
	if future > 0 {
		fmt.Fprintf(os.Stderr, "cardex backup: ignoring %d future-timestamp auto backup(s)\n", future)
	}
	rotate := func() {
		if err := rotateAutoBackups(copies, now, autoBackupKeep); err != nil {
			fmt.Fprintf(os.Stderr, "cardex backup: rotation warning: %v\n", err)
		}
	}
	if latest != nil && now.Sub(latest.at) < autoBackupInterval {
		if _, err := backupFileStamp(latest.path); err == nil {
			rotate()
			return false, nil
		}
	}

	// Sample before the online copy. A commit during verification or
	// publication must never be credited to an older snapshot.
	source, ok := s.backupFingerprint(ctx)
	statePath := s.path + ".backup.state"
	if ok && latest != nil && matchesBackupState(statePath, latest.path, source) {
		fmt.Fprintln(os.Stderr, "cardex backup: skipped automatic backup, database unchanged")
		rotate()
		return false, nil
	}
	dest, err := s.createBackupLocked(ctx, dir, autoBackupPrefix(dbKey), now, io)
	if err != nil {
		return false, err
	}
	if ok {
		if err := saveBackupState(statePath, dest, source); err != nil {
			fmt.Fprintf(os.Stderr, "cardex backup: cannot cache snapshot fingerprint: %v\n", err)
		}
	}
	copies = append(copies, ownedAutoBackup{path: dest, name: filepath.Base(dest), at: now})
	rotate()
	return true, nil
}

func listOwnedAutoBackups(dir, dbKey string) ([]ownedAutoBackup, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	re := autoBackupRegexp(dbKey)
	var out []ownedAutoBackup
	for _, entry := range entries {
		name := entry.Name()
		m := re.FindStringSubmatch(name)
		if len(m) != 2 {
			continue
		}
		at, err := time.Parse(autoBackupTimeLayout, m[1])
		if err != nil {
			continue
		}
		full := filepath.Join(dir, name)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, ownedAutoBackup{path: full, name: name, at: at.UTC()})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].at.Equal(out[j].at) {
			return out[i].at.Before(out[j].at)
		}
		return out[i].name < out[j].name
	})
	return out, nil
}

// latestNonFutureBackup returns the newest backup whose timestamp is <= now,
// and the count of backups whose timestamp is in the future relative to now.
func latestNonFutureBackup(copies []ownedAutoBackup, now time.Time) (*ownedAutoBackup, int) {
	var latest *ownedAutoBackup
	future := 0
	for i := range copies {
		c := &copies[i]
		if c.at.After(now) {
			future++
			continue
		}
		if latest == nil || c.at.After(latest.at) || (c.at.Equal(latest.at) && c.name > latest.name) {
			latest = c
		}
	}
	return latest, future
}

// rotateAutoBackups deletes only owned regular non-symlink auto backups with
// timestamp <= now when more than keep exist. Future-timestamp backups are
// always protected.
func rotateAutoBackups(copies []ownedAutoBackup, now time.Time, keep int) error {
	var eligible []ownedAutoBackup
	for _, c := range copies {
		if c.at.After(now) {
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) <= keep {
		return nil
	}
	sort.Slice(eligible, func(i, j int) bool {
		if !eligible[i].at.Equal(eligible[j].at) {
			return eligible[i].at.Before(eligible[j].at)
		}
		return eligible[i].name < eligible[j].name
	})
	var errs error
	for _, victim := range eligible[:len(eligible)-keep] {
		info, err := os.Lstat(victim.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			errs = errors.Join(errs, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(victim.path); err != nil && !os.IsNotExist(err) {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}
