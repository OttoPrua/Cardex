//go:build linux

package host

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func osProcessStartID(pid int) (string, error) {
	if pid <= 1 {
		return "", errProcessNotFound
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.ENOENT) {
			return "", errProcessNotFound
		}
		return "", err
	}
	ticks, err := parseLinuxProcStatStartTime(data)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("linux:%d", ticks), nil
}
