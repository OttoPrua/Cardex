//go:build linux

package pty

import (
	"fmt"
	"os"
	"unsafe"
)

func grantUnlockPTY(master *os.File) error {
	// TIOCSPTLCK: unlock the slave (0). Value matches the Linux uapi ioctl.
	var unlock int
	return ioctl(master, 0x40045431, uintptr(unsafe.Pointer(&unlock)))
}

func ptySlaveName(master *os.File) (string, error) {
	// TIOCGPTN: slave index. Value matches the Linux uapi ioctl.
	var n uint32
	if err := ioctl(master, 0x80045430, uintptr(unsafe.Pointer(&n))); err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/pts/%d", n), nil
}
