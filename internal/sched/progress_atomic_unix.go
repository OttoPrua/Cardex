//go:build !windows

package sched

import "os"

func replaceProgress(src, dst string) error { return os.Rename(src, dst) }
