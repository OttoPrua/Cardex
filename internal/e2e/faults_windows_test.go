//go:build windows

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var openJobObjectW = windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenJobObjectW")

func init() {
	retainExecutorJobE2E = func(t testing.TB, item e2eStart) {
		t.Helper()
		// A live host can still be starting its executor. It publishes
		// executor.identity atomically before writing executor.pgid.
		deadline := time.Now().Add(20 * time.Second)
		for executorPGID(item.home, item.id) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for executor.pgid for %s", item.id)
			}
			select {
			case <-item.done:
				t.Fatalf("host exited before publishing executor.pgid for %s", item.id)
			case <-time.After(20 * time.Millisecond):
			}
		}
		const jobObjectQuery = 0x0004
		job, err := openExecutorJobE2E(item, jobObjectQuery)
		if err != nil {
			t.Fatalf("retain executor Job for %s: %v", item.id, err)
		}
		t.Cleanup(func() { _ = windows.CloseHandle(job) })
	}
	terminateExecutorJobE2E = func(item e2eStart) error {
		const jobObjectTerminate = 0x0008
		job, err := openExecutorJobE2E(item, jobObjectTerminate)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(job)
		return windows.TerminateJobObject(job, 1)
	}
}

func openExecutorJobE2E(item e2eStart, access uint32) (windows.Handle, error) {
	data, err := os.ReadFile(filepath.Join(item.home, "attempts", item.id, "executor.identity"))
	if err != nil {
		return 0, err
	}
	var rec struct {
		PID     int    `json:"pid"`
		StartID string `json:"start_id"`
		JobName string `json:"job_name"`
	}
	if err := json.Unmarshal(data, &rec); err != nil {
		return 0, err
	}
	// Never target a job named by a stale PID or an unrelated identity.
	ticks, ok := strings.CutPrefix(rec.StartID, "windows:")
	start, err := strconv.ParseUint(ticks, 10, 64)
	if !ok || err != nil || start == 0 || strconv.FormatUint(start, 10) != ticks ||
		rec.PID <= 1 || rec.PID != executorPGID(item.home, item.id) ||
		rec.JobName != fmt.Sprintf(`Local\cardex-exec-id-%d-windows-%d`, rec.PID, start) {
		return 0, fmt.Errorf("invalid executor Job identity for %s", item.id)
	}
	name, err := windows.UTF16PtrFromString(rec.JobName)
	if err != nil {
		return 0, err
	}
	handle, _, err := openJobObjectW.Call(uintptr(access), 0, uintptr(unsafe.Pointer(name)))
	if handle == 0 {
		return 0, fmt.Errorf("open executor Job %q: %w", rec.JobName, err)
	}
	return windows.Handle(handle), nil
}
