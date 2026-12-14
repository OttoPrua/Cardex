//go:build !windows

package sched

import (
	"os"
	"syscall"
)

func tryNativeJobLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
