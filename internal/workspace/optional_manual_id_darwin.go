package workspace

import (
	"fmt"
	"os"

	"syscall"
)

func manualFileID(file *os.File) (string, bool) {
	var s syscall.Stat_t
	if syscall.Fstat(int(file.Fd()), &s) != nil || s.Ino == 0 || s.Birthtimespec.Sec == 0 && s.Birthtimespec.Nsec == 0 {
		return "", false
	}
	return manualDigest([]byte(fmt.Sprintf("darwin:%d:%d:%d:%d:%d", s.Dev, s.Ino, s.Birthtimespec.Sec, s.Birthtimespec.Nsec, s.Gen))), true
}
