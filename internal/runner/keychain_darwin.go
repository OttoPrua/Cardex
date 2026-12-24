//go:build darwin

package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

var (
	keychainCommandContext = exec.CommandContext
	keychainCommandTimeout = 8 * time.Second
)

// darwinSecurity reads the user keychain through /usr/bin/security.
// It does not use sudo. Command output is never copied into errors: a failed
// security invocation can print the password on stderr.
type darwinSecurity struct{}

func newPlatformSecurity() SecurityRunner { return darwinSecurity{} }

func (darwinSecurity) Accounts(service string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keychainCommandTimeout)
	defer cancel()
	cmd := keychainCommandContext(ctx, "/usr/bin/security", "dump-keychain")
	cmd.Env = []string{"LC_ALL=C"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, keychainExecutionError(ctx, err, stderr.String())
	}
	return parseKeychainAccounts(stdout.String(), service), nil
}

func (darwinSecurity) Password(service, account string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), keychainCommandTimeout)
	defer cancel()
	cmd := keychainCommandContext(ctx, "/usr/bin/security", keychainPasswordArgs(service, account)...)
	cmd.Env = []string{"LC_ALL=C"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", keychainExecutionError(ctx, err, stderr.String())
	}
	value := strings.TrimRight(stdout.String(), "\r\n")
	if value == "" {
		return "", errKeychainNotFound
	}
	return value, nil
}

func keychainExecutionError(ctx context.Context, runErr error, stderr string) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(runErr, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errKeychainTimeout, context.DeadlineExceeded)
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) && exitErr.ExitCode() == 44 {
		return errKeychainNotFound
	}
	return keychainCommandError(stderr)
}
