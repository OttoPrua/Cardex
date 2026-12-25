package host

import (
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
