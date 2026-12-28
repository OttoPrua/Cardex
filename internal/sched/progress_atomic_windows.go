package sched

import (
	"errors"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

func progressPath(path string) (*uint16, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(p, `\\?\`):
	case strings.HasPrefix(p, `\\`):
		p = `\\?\UNC\` + p[2:]
	default:
		p = `\\?\` + p
	}
	return windows.UTF16PtrFromString(p)
}

func replaceProgress(src, dst string) error {
	from, err := progressPath(src)
	if err != nil {
		return err
	}
	to, err := progressPath(dst)
	if err != nil {
		return err
	}
	for i := 0; i < 10; i++ {
		if i > 0 {
			time.Sleep(time.Duration(min(5+5*i, 30)) * time.Millisecond)
		}
		err = windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			break
		}
	}
	return err
}
