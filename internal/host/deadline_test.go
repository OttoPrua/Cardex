package host

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitCopyAfterKillBoundsAlwaysAliveGroup(t *testing.T) {
	copied := make(chan struct{})
	close(copied)
	killed := make(chan struct{})
	close(killed)
	var polls atomic.Int32
	alive := func(int) bool {
		polls.Add(1)
		return true
	}
	stopped := false
	const bound = 50 * time.Millisecond
	started := time.Now()
	result := waitCopyBounded(copied, func() { stopped = true }, killed, 12345, bound, alive)
	elapsed := time.Since(started)
	if !result.unreapedGroup {
		t.Fatal("always-alive process group reported as gone")
	}
	if result.captureTimedOut {
		t.Fatal("closed capture channel reported a timeout")
	}
	if !stopped {
		t.Fatal("deadline was not disarmed")
	}
	if elapsed > time.Second {
		t.Fatalf("waitCopy returned after %s with bound %s", elapsed, bound)
	}
	if got := polls.Load(); got > 10 {
		t.Fatalf("process group polled %d times in %s; busy-spin detected", got, elapsed)
	}
}

func TestWaitCopyKillDuringGroupPollBoundsWait(t *testing.T) {
	copied := make(chan struct{})
	close(copied)
	killed := make(chan struct{})
	var polls atomic.Int32
	alive := func(int) bool {
		if polls.Add(1) == 2 {
			close(killed)
		}
		return true
	}
	stopped := false
	const bound = 50 * time.Millisecond
	started := time.Now()
	result := waitCopyBounded(copied, func() { stopped = true }, killed, 12345, bound, alive)
	elapsed := time.Since(started)
	if !result.unreapedGroup {
		t.Fatal("always-alive process group reported as gone")
	}
	if result.captureTimedOut {
		t.Fatal("closed capture channel reported a timeout")
	}
	if !stopped {
		t.Fatal("deadline was not disarmed")
	}
	if elapsed > time.Second {
		t.Fatalf("waitCopy returned after %s with bound %s", elapsed, bound)
	}
	if got := polls.Load(); got < 2 || got > 10 {
		t.Fatalf("process group polled %d times in %s; kill-during-poll branch not exercised or busy-spin detected", got, elapsed)
	}
}

func TestWaitCopyAfterKillBoundsStuckCapture(t *testing.T) {
	copied := make(chan struct{})
	killed := make(chan struct{})
	close(killed)
	stopped := false
	const bound = 50 * time.Millisecond
	var polls atomic.Int32
	started := time.Now()
	result := waitCopyBounded(copied, func() { stopped = true }, killed, 12345, bound, func(int) bool {
		polls.Add(1)
		return true
	})
	elapsed := time.Since(started)
	if !result.captureTimedOut {
		t.Fatal("stuck capture was not reported")
	}
	if !result.unreapedGroup {
		t.Fatal("always-alive process group reported as gone")
	}
	if !stopped {
		t.Fatal("deadline was not disarmed")
	}
	if elapsed > time.Second {
		t.Fatalf("waitCopy returned after %s with bound %s", elapsed, bound)
	}
	if got := polls.Load(); got > 2 {
		t.Fatalf("group waited again after the capture bound: %d polls", got)
	}
}

func TestIdleTimeoutWaitForStopContextDeadlineVsCancel(t *testing.T) {
	newIdle := func() *idleWatch {
		w := &idleWatch{timeout: 10 * time.Second}
		w.touch()
		return w
	}

	t.Run("context_with_timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopHardLimit {
			t.Fatalf("waitForStop(WithTimeout) = %v, want %v", got, stopHardLimit)
		}
	})

	t.Run("deadline_cause", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(20*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopHardLimit {
			t.Fatalf("waitForStop(WithCancelCause DeadlineExceeded) = %v, want %v", got, stopHardLimit)
		}
	})

	t.Run("already_expired", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopHardLimit {
			t.Fatalf("waitForStop(already expired) = %v, want %v", got, stopHardLimit)
		}
	})

	t.Run("context_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		timer := time.AfterFunc(20*time.Millisecond, cancel)
		defer timer.Stop()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopCanceled {
			t.Fatalf("waitForStop(WithCancel) = %v, want %v", got, stopCanceled)
		}
	})

	t.Run("non_deadline_cause", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		timer := time.AfterFunc(20*time.Millisecond, func() { cancel(errors.New("user stop")) })
		defer timer.Stop()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopCanceled {
			t.Fatalf("waitForStop(WithCancelCause non-deadline) = %v, want %v", got, stopCanceled)
		}
	})

	t.Run("already_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := waitForStop(ctx, make(chan struct{}), time.Time{}, newIdle())
		if got != stopCanceled {
			t.Fatalf("waitForStop(already canceled) = %v, want %v", got, stopCanceled)
		}
	})
}
