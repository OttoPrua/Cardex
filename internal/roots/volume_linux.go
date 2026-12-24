//go:build linux

package roots

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func statVolume(path string) (VolumeInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return VolumeInfo{}, err
	}
	free, total, err := linuxVolumeSizes(st)
	if err != nil {
		return VolumeInfo{}, err
	}
	return VolumeInfo{
		Mount: linuxMount(path),
		Free:  free,
		Total: total,
	}, nil
}

func linuxVolumeSizes(st unix.Statfs_t) (free, total uint64, err error) {
	bsize := st.Bsize
	if st.Frsize > 0 {
		bsize = st.Frsize
	}
	if bsize < 0 {
		return 0, 0, os.ErrInvalid
	}
	size := uint64(bsize)
	return st.Bavail * size, st.Blocks * size, nil
}

func linuxMount(path string) string {
	abs, err := filepath.EvalSymlinks(path)
	if err != nil {
		abs = path
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	best := ""
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mnt := unescape.Replace(fields[4])
		if abs == mnt || strings.HasPrefix(abs, strings.TrimRight(mnt, "/")+"/") {
			if len(mnt) > len(best) {
				best = mnt
			}
		}
	}
	return best
}
