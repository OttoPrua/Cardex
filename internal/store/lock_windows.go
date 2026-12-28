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
// directory is fixed for this Windows account and session: the profile
// AppData\Local\Temp taken from the process token, then the system Windows
// Temp directory, then ProgramData on that volume. Inherited LocalAppData,
// USERPROFILE, TMP, and TEMP are not consulted, because two processes in one
// session can otherwise open two lock files for the same home. The file name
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
	if lockInside(abs, lockPath) {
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

// configLockDir picks one directory shared by processes of this account and
// session. A candidate inside home is skipped, after resolving directory
// junctions on both sides. A missing candidate is still returned so the caller
// can fail without creating it and without switching processes onto different
// fallbacks.
func configLockDir(homeAbs string) (string, error) {
	for _, candidate := range configLockDirCandidates() {
		abs, ok := cleanLockCandidate(candidate)
		if !ok || lockInside(homeAbs, abs) {
			continue
		}
		return abs, nil
	}
	return "", fmt.Errorf("config lock: directory unavailable")
}

func cleanLockCandidate(path string) (string, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	abs = filepath.Clean(abs)
	if abs == "" || abs == "." {
		return "", false
	}
	return abs, true
}

// configLockDirCandidates returns lock directories that do not follow the
// calling process's inherited path environment. The profile path comes from
// the process token, and the later fallbacks come from the system Windows
// directory API.
func configLockDirCandidates() []string {
	var dirs []string
	if dir := profileLocalTemp(); dir != "" {
		dirs = append(dirs, dir)
	}
	windir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return dirs
	}
	windir = strings.TrimSpace(windir)
	if windir == "" {
		return dirs
	}
	dirs = append(dirs, filepath.Join(windir, "Temp"))
	if vol := filepath.VolumeName(windir); vol != "" {
		dirs = append(dirs, vol+`\`+"ProgramData")
	}
	return dirs
}

func profileLocalTemp() string {
	token, err := windows.OpenCurrentProcessToken()
	if err != nil {
		return ""
	}
	defer token.Close()
	profile, err := token.GetUserProfileDirectory()
	if err != nil {
		return ""
	}
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return ""
	}
	return filepath.Join(profile, "AppData", "Local", "Temp")
}

// lockInside reports whether child is home or a path under home.
// Comparison uses the literal paths and the paths after directory junctions
// and symlinks are resolved. EvalSymlinks does not follow a directory junction,
// so the final path of an opened handle is required as well.
func lockInside(home, child string) bool {
	homeResolved := resolveLockPath(home)
	childResolved := resolveLockPath(child)
	return pathWithin(home, child) ||
		pathWithin(homeResolved, childResolved) ||
		pathWithin(homeResolved, child) ||
		pathWithin(home, childResolved)
}

func resolveLockPath(path string) string {
	path = filepath.Clean(path)
	if path == "" {
		return ""
	}
	if resolved, ok := finalLockPath(path); ok {
		return resolved
	}
	parent := filepath.Dir(path)
	if parent != path {
		if resolved, ok := finalLockPath(parent); ok {
			return filepath.Clean(filepath.Join(resolved, filepath.Base(path)))
		}
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(real)
	}
	return path
}

// finalLockPath returns the normalized final path of an existing file or
// directory. Opening without FILE_FLAG_OPEN_REPARSE_POINT follows a directory
// junction, and GetFinalPathNameByHandle then reports the target.
func finalLockPath(path string) (string, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", false
	}
	// FILE_FLAG_BACKUP_SEMANTICS lets the open name a directory. Attribute
	// access is enough to resolve a junction; a zero access mask is the
	// fallback when that query is denied.
	h, err := openLockMeta(p)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	// Flag 0 is VOLUME_NAME_DOS|FILE_NAME_NORMALIZED.
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if err != nil || n == 0 {
			return "", false
		}
		if n < uint32(len(buf)) {
			resolved := normalizeVolumePath(windows.UTF16ToString(buf))
			if resolved == "" {
				return "", false
			}
			return resolved, true
		}
		if n > 32768 {
			return "", false
		}
		buf = make([]uint16, n+1)
	}
}

func openLockMeta(path *uint16) (windows.Handle, error) {
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(path, windows.FILE_READ_ATTRIBUTES, share,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err == nil {
		return h, nil
	}
	return windows.CreateFile(path, 0, share,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func normalizeVolumePath(path string) string {
	path = filepath.Clean(path)
	const extended = `\\?\`
	if strings.HasPrefix(path, extended) {
		rest := path[len(extended):]
		if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
			rest = `\\` + rest[4:]
		}
		path = filepath.Clean(rest)
	}
	return path
}

// pathWithin reports whether child is parent or a path under parent.
// Comparison is case-insensitive, matching Windows path identity.
func pathWithin(parent, child string) bool {
	parent = strings.ToLower(filepath.Clean(parent))
	child = strings.ToLower(filepath.Clean(child))
	if parent == "" || child == "" {
		return false
	}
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
