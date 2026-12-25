//go:build windows

package proc

import (
	"context"
	"strings"
	"testing"
)

func TestShellMissingShRefusesCmdFallback(t *testing.T) {
	for _, name := range []string{"CARDEX_SH", "PATH", "ProgramFiles", "ProgramW6432", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		t.Setenv(name, "")
	}
	shMu.Lock()
	previousPath, previousStartPath := shPath, startPath
	shPath, startPath = "", ""
	shMu.Unlock()
	t.Cleanup(func() {
		shMu.Lock()
		shPath, startPath = previousPath, previousStartPath
		shMu.Unlock()
	})

	cmd := Shell(context.Background(), "printf '%s\n' \"$HOME\"")
	err := cmd.Run()
	if err == nil {
		t.Fatal("POSIX shell command ran without sh")
	}
	for _, want := range []string{"sh", "cmd /C", "CARDEX_SH", "Git for Windows"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("diagnostic %q does not contain %q", err, want)
		}
	}
	if strings.EqualFold(cmd.Path, "cmd") {
		t.Fatalf("missing sh silently selected %q", cmd.Path)
	}
}
