//go:build darwin

package pty

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

func grantUnlockPTY(master *os.File) error {
	if err := ioctl(master, uintptr(syscall.TIOCPTYGRANT), 0); err != nil {
		return err
	}
	return ioctl(master, uintptr(syscall.TIOCPTYUNLK), 0)
}

func ptySlaveName(master *os.File) (string, error) {
	var buf [128]byte
	if err := ioctl(master, uintptr(syscall.TIOCPTYGNAME), uintptr(unsafe.Pointer(&buf[0]))); err != nil {
		return "", err
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	name := strings.TrimSpace(string(buf[:n]))
	if !strings.HasPrefix(name, "/dev/") {
		name = "/dev/" + strings.TrimPrefix(name, "/")
	}
	return name, nil
}
