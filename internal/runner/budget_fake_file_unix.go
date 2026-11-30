//go:build !windows

package runner

import (
	"os"
	"syscall"
)

func openBudgetFakeFixture(path string) (*os.File, error) {
	// The descriptor is nonblocking even if the final component raced to
	// a FIFO. A descriptor-bound regular-file check follows in the caller.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
