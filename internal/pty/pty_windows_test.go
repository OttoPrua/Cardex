package pty_test

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/pty"
	"golang.org/x/sys/windows"
)

func TestWindowsDetachedChildCleanup(t *testing.T) {
	const helper = "CARDEX_TEST_CONPTY_DETACH"
	const detachedExit = 23
	if os.Getenv(helper) == "1" {
		// Leave the pseudo console while the process is still alive.
		ok, _, err := windows.NewLazySystemDLL("kernel32.dll").NewProc("FreeConsole").Call()
		if ok == 0 {
			t.Fatal(err)
		}
		os.Exit(detachedExit)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestWindowsDetachedChildCleanup$")
	cmd.Env = append(os.Environ(), helper+"=1")
	session, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Master.Close() })
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(io.Discard, session.Master)
	}()
	waited := make(chan error, 1)
	go func() { waited <- session.Wait() }()

	timeout := time.After(10 * time.Second)
	select {
	case err := <-waited:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != detachedExit {
			t.Fatalf("detached child exit = %v, want %d", err, detachedExit)
		}
	case <-timeout:
		t.Fatal("Wait blocked after child detached from ConPTY")
	}
	select {
	case <-drained:
	case <-timeout:
		t.Fatal("ConPTY master stayed open after detached child exited")
	}
}
