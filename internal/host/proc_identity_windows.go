//go:build windows

package host

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/windows"
)

func osProcessStartID(pid int) (string, error) {
	if pid <= 1 {
		return "", errProcessNotFound
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return "", errProcessNotFound
		}
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return "", syscall.EPERM
		}
		return "", err
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", err
	}
	ticks := (uint64(creation.HighDateTime) << 32) | uint64(creation.LowDateTime)
	if ticks == 0 {
		return "", errors.New("windows GetProcessTimes returned zero creation time")
	}
	return fmt.Sprintf("windows:%d", ticks), nil
}
