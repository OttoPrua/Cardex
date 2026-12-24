//go:build linux

package roots

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestVolumeUsesFrsize(t *testing.T) {
	free, total, err := linuxVolumeSizes(unix.Statfs_t{
		Bsize:  1024,
		Frsize: 4096,
		Bavail: 3,
		Blocks: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if free != 3*4096 || total != 5*4096 {
		t.Fatalf("free=%d total=%d", free, total)
	}

	free, total, err = linuxVolumeSizes(unix.Statfs_t{Bsize: 1024, Bavail: 3, Blocks: 5})
	if err != nil || free != 3*1024 || total != 5*1024 {
		t.Fatalf("Bsize fallback free=%d total=%d err=%v", free, total, err)
	}
}
