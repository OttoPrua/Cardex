//go:build windows

package loop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const (
	acceptanceWindowsHelperMode = "CARDEX_LOOP_ACCEPTANCE_WINDOWS_HELPER_MODE"
	acceptanceWindowsHelperDir  = "CARDEX_LOOP_ACCEPTANCE_WINDOWS_HELPER_DIR"
)

func TestKillAcceptanceCancelWithoutProcess(t *testing.T) {
	cmd := &exec.Cmd{}
	prepareAcceptanceCmdGroup(cmd)
	if cmd.Cancel == nil {
		t.Fatal("acceptance command has no cancel function")
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("cancel before start: %v", err)
	}
	if cmd.WaitDelay != 2*time.Second {
		t.Fatalf("WaitDelay = %s, want 2s", cmd.WaitDelay)
	}
}

func TestKillAcceptanceWindowsProcessTreeOnTimeout(t *testing.T) {
	work := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAcceptanceWindowsProcessHelper$")
	cmd.Env = append(os.Environ(),
		acceptanceWindowsHelperMode+"=parent",
		acceptanceWindowsHelperDir+"="+work,
	)
	prepareAcceptanceCmdGroup(cmd)
	start := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Cancel()
			_ = cmd.Wait()
		}
	}()

	parentPID, grandchildPID := waitForAcceptanceWindowsPIDs(t, filepath.Join(work, "grandchild.pid"), ctx)
	if parentPID != cmd.Process.Pid {
		t.Fatalf("helper parent PID = %d, command PID = %d", parentPID, cmd.Process.Pid)
	}
	parent := openLiveAcceptanceWindowsProcess(t, parentPID)
	defer windows.CloseHandle(parent)
	grandchild := openLiveAcceptanceWindowsProcess(t, grandchildPID)
	defer windows.CloseHandle(grandchild)

	for _, name := range []string{"parent.lock", "grandchild.lock"} {
		available, err := acceptanceWindowsFileAvailable(filepath.Join(work, name))
		if err != nil {
			t.Fatalf("probe %s before timeout: %v", name, err)
		}
		if available {
			t.Fatalf("%s is not held open before timeout", name)
		}
	}

	err := cmd.Wait()
	waited = true
	if err == nil {
		t.Fatal("acceptance command succeeded, want timeout termination")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("context error = %v, want deadline exceeded", ctx.Err())
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("acceptance command took %s to terminate", elapsed)
	}
	waitForAcceptanceWindowsProcessExit(t, parent, parentPID)
	waitForAcceptanceWindowsProcessExit(t, grandchild, grandchildPID)

	for _, name := range []string{"parent.lock", "grandchild.lock"} {
		path := filepath.Join(work, name)
		deadline := time.Now().Add(2 * time.Second)
		for {
			available, err := acceptanceWindowsFileAvailable(path)
			if err != nil {
				t.Fatalf("probe %s after timeout: %v", name, err)
			}
			if available {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s remains locked after process-tree termination", name)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

func TestAcceptanceWindowsProcessHelper(t *testing.T) {
	mode := os.Getenv(acceptanceWindowsHelperMode)
	if mode == "" {
		return
	}
	work := os.Getenv(acceptanceWindowsHelperDir)
	switch mode {
	case "parent":
		h := openAcceptanceWindowsFile(t, filepath.Join(work, "parent.lock"), windows.CREATE_ALWAYS)
		defer windows.CloseHandle(h)
		cmd := exec.Command(os.Args[0], "-test.run=^TestAcceptanceWindowsProcessHelper$")
		cmd.Env = append(os.Environ(), acceptanceWindowsHelperMode+"=grandchild")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	case "grandchild":
		h := openAcceptanceWindowsFile(t, filepath.Join(work, "grandchild.lock"), windows.CREATE_ALWAYS)
		defer windows.CloseHandle(h)
		receipt := fmt.Sprintf("%d %d\n", os.Getppid(), os.Getpid())
		if err := os.WriteFile(filepath.Join(work, "grandchild.pid"), []byte(receipt), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func waitForAcceptanceWindowsPIDs(t *testing.T, path string, ctx context.Context) (int, int) {
	t.Helper()
	for {
		raw, err := os.ReadFile(path)
		if err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) == 2 {
				parent, parentErr := strconv.Atoi(fields[0])
				grandchild, grandchildErr := strconv.Atoi(fields[1])
				if parentErr == nil && grandchildErr == nil && parent > 1 && grandchild > 1 {
					return parent, grandchild
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("wait for grandchild PID: %v", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func openLiveAcceptanceWindowsProcess(t *testing.T, pid int) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	status, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		windows.CloseHandle(h)
		t.Fatalf("query process %d: %v", pid, err)
	}
	if status != uint32(windows.WAIT_TIMEOUT) {
		windows.CloseHandle(h)
		t.Fatalf("process %d is not live before timeout: status=%d", pid, status)
	}
	return h
}

func waitForAcceptanceWindowsProcessExit(t *testing.T, h windows.Handle, pid int) {
	t.Helper()
	status, err := windows.WaitForSingleObject(h, 5000)
	if err != nil {
		t.Fatalf("wait for process %d: %v", pid, err)
	}
	if status != windows.WAIT_OBJECT_0 {
		t.Fatalf("process %d still live after timeout: status=%d", pid, status)
	}
}

func openAcceptanceWindowsFile(t *testing.T, path string, disposition uint32) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, disposition, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	return h
}

func acceptanceWindowsFileAvailable(path string) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err == nil {
		_ = windows.CloseHandle(h)
		return true, nil
	}
	if err == windows.ERROR_SHARING_VIOLATION {
		return false, nil
	}
	return false, err
}
