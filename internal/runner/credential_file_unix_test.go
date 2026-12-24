//go:build linux || darwin

package runner

import (
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCredentialExecuteOnlyAncestorDiagnostic(t *testing.T) {
	err := credentialPathOpenError(false, unix.EACCES)
	if err == nil || !strings.Contains(err.Error(), "ancestor") || !strings.Contains(err.Error(), "0711") {
		t.Fatalf("execute-only ancestor error = %v", err)
	}
}
