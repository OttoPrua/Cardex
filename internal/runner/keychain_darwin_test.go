//go:build darwin

package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const keychainTestSecret = "keychain-test-secret-do-not-leak"

func TestKeychainNotFound(t *testing.T) {
	installFakeKeychainCommand(t, "not-found")

	for _, lookup := range keychainLookups() {
		t.Run(lookup.name, func(t *testing.T) {
			err := lookup.run()
			if !errors.Is(err, errKeychainNotFound) {
				t.Fatalf("error = %v, want keychain not found", err)
			}
			assertKeychainErrorSafe(t, err)
		})
	}
}

func TestKeychainTimeout(t *testing.T) {
	installFakeKeychainCommand(t, "timeout")

	for _, lookup := range keychainLookups() {
		t.Run(lookup.name, func(t *testing.T) {
			err := lookup.run()
			if !errors.Is(err, errKeychainTimeout) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want keychain timeout", err)
			}
			if errors.Is(err, errKeychainNotFound) {
				t.Fatalf("timeout was classified as not found: %v", err)
			}
			assertKeychainErrorSafe(t, err)
		})
	}
}

func TestKeychainUnavailable(t *testing.T) {
	for _, exitCode := range []string{"36", "51", "1"} {
		t.Run("exit-"+exitCode, func(t *testing.T) {
			installFakeKeychainCommand(t, "unavailable-"+exitCode)
			for _, lookup := range keychainLookups() {
				t.Run(lookup.name, func(t *testing.T) {
					err := lookup.run()
					if !errors.Is(err, errKeychainUnavailable) {
						t.Fatalf("error = %v, want keychain unavailable", err)
					}
					if errors.Is(err, errKeychainNotFound) {
						t.Fatalf("execution failure was classified as not found: %v", err)
					}
					assertKeychainErrorSafe(t, err)
				})
			}
		})
	}
}

type keychainLookup struct {
	name string
	run  func() error
}

func keychainLookups() []keychainLookup {
	return []keychainLookup{
		{name: "accounts", run: func() error {
			_, err := (darwinSecurity{}).Accounts(keychainTestSecret)
			return err
		}},
		{name: "password", run: func() error {
			_, err := (darwinSecurity{}).Password("service", keychainTestSecret)
			return err
		}},
	}
}

func installFakeKeychainCommand(t *testing.T, mode string) {
	t.Helper()
	previousCommand := keychainCommandContext
	previousTimeout := keychainCommandTimeout
	keychainCommandTimeout = 2 * time.Second
	keychainCommandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestKeychainCommandHelper$", "--", mode)
	}
	t.Cleanup(func() {
		keychainCommandContext = previousCommand
		keychainCommandTimeout = previousTimeout
	})
}

func assertKeychainErrorSafe(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	message := err.Error()
	for _, forbidden := range []string{keychainTestSecret, "security-helper-stderr", "dump-keychain", "find-generic-password"} {
		if strings.Contains(message, forbidden) {
			t.Fatalf("error contains forbidden text %q: %v", forbidden, err)
		}
	}
}

func TestKeychainCommandHelper(t *testing.T) {
	args := os.Args
	for len(args) > 0 && args[0] != "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return
	}
	if len(args) != 2 {
		os.Exit(98)
	}
	mode := args[1]
	_, _ = fmt.Fprint(os.Stderr, "security-helper-stderr: "+keychainTestSecret)
	switch mode {
	case "not-found":
		os.Exit(44)
	case "timeout":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	case "unavailable-36":
		os.Exit(36)
	case "unavailable-51":
		os.Exit(51)
	case "unavailable-1":
		os.Exit(1)
	default:
		os.Exit(99)
	}
}
