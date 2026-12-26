package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func backupFileStamp(path string) (string, error) {
	f, err := openSnapshotFile(path, false)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", os.ErrInvalid
	}
	// FILE_BASIC_INFO has four 64-bit times followed by attributes and
	// padding. Keep creation, last write and change time, excluding access.
	var basic [40]byte
	if err := windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileBasicInfo, &basic[0], uint32(len(basic))); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %x %x", info.Size(), basic[:8], basic[16:32]), nil
}

func prepareBackupDestination(path string) error {
	// No directory creation on Windows: we cannot validate an already
	// visible directory created by another process as durable. Require a
	// pre-existing configured backup path rather than accepting mkdir races.
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("backup directory %q does not exist; pre-create it on Windows with mkdir %q or configure backups_dir in config.json to an existing directory: %w", path, path, err)
		}
		return fmt.Errorf("inspect the configured backup directory on Windows: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("backup destination is not a directory: %s", path)
	}
	return nil
}

func exposeDurableBackup(staged, dest string) error {
	source, err := moveBackupPath(staged)
	if err != nil {
		return err
	}
	target, err := moveBackupPath(dest)
	if err != nil {
		return err
	}
	// MOVEFILE_WRITE_THROUGH requests an on-disk move for this file. Stage and destination are on the same volume. Do not pass
	// COPY_ALLOWED or REPLACE_EXISTING.
	// https://learn.microsoft.com/windows/win32/api/winbase/nf-winbase-movefileexw
	return windows.MoveFileEx(source, target, windows.MOVEFILE_WRITE_THROUGH)
}

func moveBackupPath(path string) (*uint16, error) {
	full, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	// Use Win32's extended path prefix so nested backup locations work
	// without depending on the process's MAX_PATH manifest or settings.
	switch {
	case strings.HasPrefix(full, `\\?\`):
	case strings.HasPrefix(full, `\\`):
		full = `\\?\UNC\` + strings.TrimPrefix(full, `\\`)
	default:
		full = `\\?\` + full
	}
	return windows.UTF16PtrFromString(full)
}
