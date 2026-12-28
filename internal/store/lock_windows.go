//go:build windows

package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// LockConfig serializes config.json and workflow writers across processes.
// The lock file is never inside home and is left in place on unlock. Its
// directory is the session-stable per-user temp (%LocalAppData%\Temp, else
// %USERPROFILE%\AppData\Local\Temp, then %SystemRoot%\Temp or %ProgramData%).
// os.TempDir is not used: GetTempPath follows TMP then TEMP, so two processes
// in one Windows session would otherwise lock different files. The file name
// is cardex-config-lock- plus the first 32 hex characters of
// sha256(strings.ToLower(filepath.Clean(absHome))). Each call opens its own
// handle and takes an exclusive LockFileEx byte so the lock is not owned by
// an OS thread and can be released from another goroutine.
// A missing home is returned unchanged. Any later lock-path failure is a
// "config lock" error and does not satisfy os.ErrNotExist, so a clear of an
// existing home is not reported as success when the lock file cannot be opened.
func LockConfig(home string) (func(), error) {
	if _, err := os.Stat(home); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return nil, configLockErr(err)
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	dir, err := configLockDir(abs)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, configLockErr(err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("config lock: %s is not a directory", dir)
	}
	lockPath := filepath.Join(dir, "cardex-config-lock-"+hex.EncodeToString(sum[:])[:32]+".lock")
	if pathWithin(abs, lockPath) {
		return nil, fmt.Errorf("config lock: %s is inside home", lockPath)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, configLockErr(err)
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol); err != nil {
		_ = f.Close()
		return nil, configLockErr(err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
			_ = f.Close()
		})
	}, nil
}

// configLockErr reports a lock-file failure without preserving os.ErrNotExist.
// SetActiveProfile treats that sentinel as a missing home and, on clear,
// returns success without editing config.json.
func configLockErr(err error) error {
	return fmt.Errorf("config lock: %s", err.Error())
}

// configLockDir picks one temp directory shared by processes that differ only
// in TMP or TEMP. A candidate inside home is skipped. A missing candidate is
// still returned so the caller can fail without creating it and without
// switching processes onto different fallbacks.
func configLockDir(homeAbs string) (string, error) {
	for _, candidate := range configLockDirCandidates() {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		abs = filepath.Clean(abs)
		check := abs
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			check = filepath.Clean(real)
		}
		if abs == "" || pathWithin(homeAbs, check) {
			continue
		}
		return abs, nil
	}
	return "", fmt.Errorf("config lock: directory unavailable")
}

func configLockDirCandidates() []string {
	var dirs []string
	if local := strings.TrimSpace(os.Getenv("LocalAppData")); local != "" {
		dirs = append(dirs, filepath.Join(local, "Temp"))
	} else if profile := strings.TrimSpace(os.Getenv("USERPROFILE")); profile != "" {
		dirs = append(dirs, filepath.Join(profile, "AppData", "Local", "Temp"))
	}
	if root := strings.TrimSpace(os.Getenv("SystemRoot")); root != "" {
		dirs = append(dirs, filepath.Join(root, "Temp"))
	}
	if data := strings.TrimSpace(os.Getenv("ProgramData")); data != "" {
		dirs = append(dirs, data)
	}
	return dirs
}

// pathWithin reports whether child is parent or a path under parent.
// Comparison is case-insensitive, matching Windows path identity.
func pathWithin(parent, child string) bool {
	parent = strings.ToLower(filepath.Clean(parent))
	child = strings.ToLower(filepath.Clean(child))
	if parent == child {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(parent, sep) {
		parent += sep
	}
	return strings.HasPrefix(child, parent)
}

func lockExclusive(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		_ = f.Close()
	}, nil
}

// lockSnapshotRead uses the same lock byte as Open, but never creates it or
// waits behind a writer. It is not a substitute for SQLite's journal locks.
func lockSnapshotRead(f *os.File) (func(), error) {
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol); err != nil {
		return nil, err
	}
	return func() { _ = windows.UnlockFileEx(h, 0, 1, 0, ol) }, nil
}

func openSnapshotFile(path string, _ bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		if err != nil {
			return nil, err
		}
		return nil, ErrSnapshotUnavailable
	}
	return os.NewFile(uintptr(h), path), nil
}
