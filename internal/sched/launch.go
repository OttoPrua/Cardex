package sched

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func init() {
	// Internal host startup is only `host <attempt-id>` plus the marker
	// launchDetached sets. An inherited CARDEX_SCHED_ATTEMPT must not pull
	// version, card add, or any other ordinary CLI back into host.Run.
	id := attemptFromArgs(os.Args)
	if id == "" {
		return
	}
	if os.Getenv("CARDEX_SCHED_HOST") != "1" || os.Getenv(proc.ManagedExecutorEnv) == "1" || os.Getenv("CARDEX_SCHED_ATTEMPT") != id {
		// A Go test binary invoked with exact `host <attempt-id>` must never fall
		// through to testing.Main(), which would recursively re-run the test suite.
		if isTestBinary(os.Args[0]) {
			fmt.Fprintf(os.Stderr, "cardex: refusing test binary host launch without valid scheduler markers (attempt=%s)\n", id)
			os.Exit(2)
		}
		return
	}
	ctx := host.WithWorkspace(context.Background(), workspace.Git{})
	if err := host.Run(ctx, os.Getenv("CARDEX_HOME"), id); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func isTestBinary(arg0 string) bool {
	base := strings.ToLower(filepath.Base(arg0))
	return strings.HasSuffix(base, ".test") || strings.HasSuffix(base, ".test.exe")
}

// attemptFromArgs accepts only the argv launchDetached builds: the executable,
// then the command host, then one attempt id. A later host token, an extra
// argument, or a different command stays on the ordinary CLI path.
func attemptFromArgs(args []string) string {
	if len(args) != 3 || args[1] != "host" || args[2] == "" {
		return ""
	}
	return args[2]
}

// launchDetached starts the current executable as `host <attempt-id>` in a
// new process group. CARDEX_SCHED_HOST tells this package's init to call
// host.Run. The attempt argument must match the launcher marker.
func launchDetached(ctx context.Context, home, attemptID, dir string) (int, error) {
	pid, _, err := startDetached(ctx, home, attemptID, dir)
	return pid, err
}

// The local launcher exit is a polling hint, not execution evidence. Only
// the host can record its typed build block or claim/finish the actual attempt.
func startDetached(ctx context.Context, home, attemptID, dir string) (int, <-chan struct{}, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, nil, err
	}
	cmd := exec.Command(exe, "host", attemptID)
	ctx = runner.WithCompatibleCredentialEnv(ctx, home)
	cmd.Env = proc.HostLaunchEnv(proc.CompatibleChildEnv(ctx, os.Environ()), home, attemptID)
	proc.Detach(cmd)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, nil, err
	}
	logf, err := os.OpenFile(filepath.Join(dir, "launcher.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, nil, err
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		logf.Close()
		return 0, nil, err
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = logf.Close()
		close(exited)
	}()
	return cmd.Process.Pid, exited, nil
}

func waitPID(ctx context.Context, exited <-chan struct{}, dbAttempt func() (int, bool)) {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		if _, ok := dbAttempt(); ok {
			return
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-exited:
			timer.Stop()
			return
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
