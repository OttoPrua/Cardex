package host_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
)

func idleAttempt(t *testing.T, value string, pty bool, step map[string]any) (string, string) {
	t.Helper()
	// The race runtime's default exit sleep would itself be a silent second.
	step["env"] = map[string]string{"GORACE": "atexit_sleep_ms=0"}
	home, id, _ := seedAttempt(t, 1, func(string) any {
		return map[string]any{"needs_pty": pty, "attempts": map[string]any{"0": step}}
	})
	t.Setenv("CARDEX_HOME", home)
	if value != "" {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"host":{"idle_timeout":`+value+`}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return home, id
}

func idleResult(t *testing.T, home, id, stop string) model.Attempt {
	t.Helper()
	a, events := loadAttempt(t, home, id)
	ev, ok := eventType(events, "host_finish")
	var data struct{ Stop string }
	if !ok || json.Unmarshal(ev.Data, &data) != nil || data.Stop != stop {
		t.Fatalf("want stop %q, finish %s, error %q", stop, ev.Data, a.ErrorExcerpt)
	}
	return a
}

func TestIdleTimeoutSilent(t *testing.T) {
	home, id := idleAttempt(t, `"250ms"`, false, map[string]any{"sleep": "20s"})
	start := time.Now()
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("elapsed %s", elapsed)
	}
	a := idleResult(t, home, id, "idle_timeout")
	if a.ErrorClass != model.ErrorTimeout || a.ErrorExcerpt != "idle timeout after 250ms with no output" {
		t.Fatalf("%q: %q", a.ErrorClass, a.ErrorExcerpt)
	}
	raw, err := os.ReadFile(filepath.Join(home, "attempts", id, "executor.pgid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 || alive(pid) {
		t.Fatalf("executor pid %q invalid or still alive", raw)
	}
}

func TestIdleTimeoutActivity(t *testing.T) {
	for _, pty := range []bool{false, true} {
		t.Run("pty="+strconv.FormatBool(pty), func(t *testing.T) {
			home, id := idleAttempt(t, `"900ms"`, pty, map[string]any{
				"sleep": "450ms", "output": "first", "tail_after": "500ms", "tail": "second", "hold": "450ms",
			})
			if err := host.Run(context.Background(), home, id); err != nil {
				t.Fatal(err)
			}
			a := idleResult(t, home, id, "")
			if a.Exit == nil || *a.Exit != 0 || a.ErrorClass == model.ErrorTimeout {
				t.Fatalf("exit %v: %q", a.Exit, a.ErrorExcerpt)
			}
		})
	}
}

func TestIdleTimeoutDisabled(t *testing.T) {
	for _, value := range []string{"", `""`, `"0"`, `"off"`, `"-1s"`, `"invalid"`, `123`} {
		t.Run("value="+value, func(t *testing.T) {
			home, id := idleAttempt(t, value, false, map[string]any{"sleep": "320ms"})
			if err := host.Run(context.Background(), home, id); err != nil {
				t.Fatal(err)
			}
			a := idleResult(t, home, id, "")
			if a.Exit == nil || *a.Exit != 0 || a.ErrorClass == model.ErrorTimeout {
				t.Fatalf("exit %v: %q", a.Exit, a.ErrorExcerpt)
			}
		})
	}
}

func runHostAsync(t *testing.T, ctx context.Context, cancel context.CancelFunc, home, id string) (<-chan struct{}, func() error) {
	t.Helper()
	var (
		mu     sync.Mutex
		runErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := host.Run(ctx, home, id)
		mu.Lock()
		runErr = err
		mu.Unlock()
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return done, func() error {
		<-done
		mu.Lock()
		defer mu.Unlock()
		return runErr
	}
}

func waitForOutputReady(t *testing.T, home, id string, done <-chan struct{}, waitErr func() error, timeout time.Duration) {
	t.Helper()
	logPath := filepath.Join(home, "attempts", id, "output.log")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(logPath); err == nil && strings.Contains(string(b), "ready") {
			return
		}
		select {
		case <-done:
			t.Fatalf("host.Run exited before output was ready: %v", waitErr())
		case <-time.After(10 * time.Millisecond):
		}
	}
	b, _ := os.ReadFile(logPath)
	t.Fatalf("timed out after %s waiting for ready output (got %q)", timeout, string(b))
}

func TestIdleTimeoutCancel(t *testing.T) {
	home, id := idleAttempt(t, `"10s"`, false, map[string]any{"output": "ready", "hold": "20s"})
	ctx, cancel := context.WithCancel(context.Background())
	done, waitErr := runHostAsync(t, ctx, cancel, home, id)
	waitForOutputReady(t, home, id, done, waitErr, 10*time.Second)
	cancel()
	if err := waitErr(); err != nil {
		t.Fatal(err)
	}
	a := idleResult(t, home, id, "canceled")
	if a.ErrorClass == model.ErrorTimeout || strings.Contains(a.ErrorExcerpt, "timeout") {
		t.Fatalf("cancel classified as timeout: %q", a.ErrorExcerpt)
	}
}

func TestIdleTimeoutHardLimitFirst(t *testing.T) {
	home, id := idleAttempt(t, `"5s"`, false, map[string]any{"sleep": "20s"})
	writeDuration(t, home, id, "350ms")
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	a := idleResult(t, home, id, "hard_limit_timeout")
	if a.ErrorClass != model.ErrorTimeout || !strings.Contains(a.ErrorExcerpt, "hard-limit timeout") {
		t.Fatalf("%q: %q", a.ErrorClass, a.ErrorExcerpt)
	}
}

func TestIdleTimeoutContextDeadlineVsCancel(t *testing.T) {
	t.Run("deadline_exceeded", func(t *testing.T) {
		home, id := idleAttempt(t, `"10s"`, false, map[string]any{"output": "ready", "hold": "20s"})
		ctx, cancel := context.WithCancelCause(context.Background())
		done, waitErr := runHostAsync(t, ctx, func() { cancel(nil) }, home, id)
		waitForOutputReady(t, home, id, done, waitErr, 10*time.Second)
		cancel(context.DeadlineExceeded)
		if err := waitErr(); err != nil {
			t.Fatal(err)
		}
		a := idleResult(t, home, id, "hard_limit_timeout")
		if a.ErrorClass != model.ErrorTimeout || !strings.Contains(a.ErrorExcerpt, "hard-limit timeout") {
			t.Fatalf("deadline classified as %q: %q", a.ErrorClass, a.ErrorExcerpt)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		home, id := idleAttempt(t, `"10s"`, false, map[string]any{"output": "ready", "hold": "20s"})
		ctx, cancel := context.WithCancel(context.Background())
		done, waitErr := runHostAsync(t, ctx, cancel, home, id)
		waitForOutputReady(t, home, id, done, waitErr, 10*time.Second)
		cancel()
		if err := waitErr(); err != nil {
			t.Fatal(err)
		}
		a := idleResult(t, home, id, "canceled")
		if a.ErrorClass == model.ErrorTimeout || strings.Contains(a.ErrorExcerpt, "timeout") {
			t.Fatalf("cancel classified as timeout: %q: %q", a.ErrorClass, a.ErrorExcerpt)
		}
	})
}
