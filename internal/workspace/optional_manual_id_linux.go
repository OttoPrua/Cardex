package workspace

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func manualFileID(file *os.File) (string, bool) {
	var s unix.Statx_t
	const fields = unix.STATX_INO | unix.STATX_BTIME
	if unix.Statx(int(file.Fd()), "", unix.AT_EMPTY_PATH, fields, &s) != nil ||
		s.Mask&fields != fields || s.Ino == 0 || s.Btime.Sec == 0 && s.Btime.Nsec == 0 {
		return "", false
	}
	return manualDigest([]byte(fmt.Sprintf("linux:%d:%d:%d:%d:%d", s.Dev_major, s.Dev_minor, s.Ino, s.Btime.Sec, s.Btime.Nsec))), true
}
