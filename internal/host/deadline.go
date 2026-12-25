package host

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	attemptDurationName = "hard-duration"
	executorGroupName   = "executor.pgid"
)

// attemptDeadline reads this attempt's wall-clock limit.
// model.Budget has no duration field; the dispatcher writes the text file
// until that field exists. Token counts are not durations.
func attemptDeadline(attemptDir string) (time.Duration, string) {
	data, err := os.ReadFile(filepath.Join(attemptDir, attemptDurationName))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, "missing: budget hard duration is not on the attempt"
		}
		return 0, "unparseable: " + err.Error()
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return 0, "missing: budget hard duration is empty"
	}
	d, err := time.ParseDuration(text)
	if err != nil || d <= 0 {
		return 0, "unparseable: budget hard duration " + strconv.Quote(text)
	}
	return d, ""
}

type trackedExecutor struct {
	dir      string
	identity *processIdentity
}

var (
	trackedExecutorsMu sync.Mutex
	trackedExecutors   = map[int]trackedExecutor{}
)

func trackExecutor(pgid int, dir string, id *processIdentity) {
	if pgid <= 1 {
		return
	}
	var copyID *processIdentity
	if id != nil {
		v := *id
		copyID = &v
	}
	trackedExecutorsMu.Lock()
	trackedExecutors[pgid] = trackedExecutor{dir: dir, identity: copyID}
	trackedExecutorsMu.Unlock()
}

func lookupTrackedExecutor(pgid int) (string, *processIdentity) {
	if pgid <= 1 {
		return "", nil
	}
	trackedExecutorsMu.Lock()
	entry, ok := trackedExecutors[pgid]
	trackedExecutorsMu.Unlock()
	if !ok {
		return "", nil
	}
	var copyID *processIdentity
	if entry.identity != nil {
		v := *entry.identity
		copyID = &v
	}
	return entry.dir, copyID
}

func forgetTrackedExecutor(pgid int, id *processIdentity) {
	if pgid <= 1 {
		return
	}
	trackedExecutorsMu.Lock()
	if cur, ok := trackedExecutors[pgid]; ok {
		same := (cur.identity == nil && id == nil) ||
			(cur.identity != nil && id != nil && *cur.identity == *id)
		if same {
			delete(trackedExecutors, pgid)
		}
	}
	trackedExecutorsMu.Unlock()
}

func persistExecutorGroup(attemptDir string, pgid int) error {
	// Best effort: without a job, Windows falls back to the taskkill tree walk.
	_, _ = joinGroup(pgid)
	if err := persistGroupFile(filepath.Join(attemptDir, executorGroupName), pgid); err != nil {
		return err
	}
	// Persist OS process start identities alongside executor.pgid (without
	// altering executor.pgid's integer format or SQLite schema v20). If
	// capture fails because a short-lived executor already exited, skip the
	// identity file and allow the documented legacy fallback path.
	var execID *processIdentity
	if id, err := captureProcessIdentity(pgid); err == nil {
		if err := persistProcessIdentityFile(filepath.Join(attemptDir, executorIdentityName), id); err != nil {
			return err
		}
		execID = &id
	}
	if hostID, err := captureProcessIdentity(os.Getpid()); err == nil {
		if err := persistProcessIdentityFile(filepath.Join(attemptDir, hostIdentityName), hostID); err != nil {
			return err
		}
	}
	trackExecutor(pgid, attemptDir, execID)
	return nil
}

func persistGroupFile(path string, pgid int) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(strconv.Itoa(pgid) + "\n")
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if serr != nil {
		return serr
	}
	return cerr
}

func readGroupFile(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n <= 1 {
		return 0
	}
	return n
}

func processGroupAlive(pgid int) bool {
	if pgid <= 1 {
		return false
	}
	err := SignalGroup(pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// armGroup starts the per-attempt deadline as soon as the executor exists.
// Stop cancels the timer without killing, and only after the process group
// is gone. The killed channel closes after the group has been signalled.
// Closing or redirecting the output pipe must not call stop.
func armGroup(ctx context.Context, pgid int, limit time.Duration, release func()) (stop func(), killed <-chan struct{}, fired *atomic.Bool) {
	dir, recorded := lookupTrackedExecutor(pgid)
	if recorded == nil && pgid > 1 {
		if id, err := captureProcessIdentity(pgid); err == nil {
			recorded = &id
			trackExecutor(pgid, dir, recorded)
		}
	}
	return armGroupWithIdentity(ctx, pgid, recorded, limit, release, func(diag string) {
		recordDeadlineKillRefusal(dir, pgid, diag)
	})
}

func armGroupWithIdentity(ctx context.Context, pgid int, recorded *processIdentity, limit time.Duration, release func(), onRefused func(string)) (stop func(), killed <-chan struct{}, fired *atomic.Bool) {
	flag := &atomic.Bool{}
	noop := func() {}
	cancellable := ctx != nil && ctx.Done() != nil
	if pgid <= 1 || (limit <= 0 && !cancellable) {
		return noop, nil, flag
	}
	var expected *processIdentity
	if recorded != nil {
		v := *recorded
		expected = &v
	}
	ch := make(chan struct{})
	done := make(chan struct{})
	var stopOnce sync.Once
	stop = func() { stopOnce.Do(func() { close(done) }) }
	go func() {
		var timer <-chan time.Time
		if limit > 0 {
			t := time.NewTimer(limit)
			defer t.Stop()
			timer = t.C
		}
		select {
		case <-done:
			return
		case <-timer:
		case <-ctx.Done():
		}
		flag.Store(true)
		if killedOK, diag := killGroupVerified(pgid, expected); !killedOK {
			if onRefused != nil {
				onRefused(diag)
			} else {
				recordDeadlineKillRefusal("", pgid, diag)
			}
		}
		if release != nil {
			release()
		}
		close(ch)
	}()
	return stop, ch, flag
}

func recordDeadlineKillRefusal(attemptDir string, pgid int, diag string) {
	log.Printf("host: deadline kill refused for pgid %d: %s", pgid, diag)
	if strings.TrimSpace(attemptDir) == "" {
		return
	}
	f, err := os.OpenFile(filepath.Join(attemptDir, deadlineRefusedLogName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "%s pgid=%d %s\n", time.Now().UTC().Format(time.RFC3339Nano), pgid, diag)
	_ = f.Close()
}

const (
	postKillWaitBound = 3 * time.Second
	groupPollInterval = 10 * time.Millisecond
)

type waitCopyResult struct {
	captureTimedOut bool
	unreapedGroup   bool
}

// waitCopy drains the capture goroutine, then keeps the deadline armed until
// pgid is gone. A closed pipe is not the end of the process group. Once the
// group has been killed, both waits are bounded so a stuck descendant cannot
// hold the attempt forever.
func waitCopy(copied <-chan struct{}, stop func(), killed <-chan struct{}, pgid int) waitCopyResult {
	_, recorded := lookupTrackedExecutor(pgid)
	defer forgetTrackedExecutor(pgid, recorded)
	return waitCopyBounded(copied, stop, killed, pgid, postKillWaitBound, makeGroupAliveCheck(recorded))
}

func waitCopyBounded(copied <-chan struct{}, stop func(), killed <-chan struct{}, pgid int, bound time.Duration, alive func(int) bool) (result waitCopyResult) {
	if stop == nil {
		stop = func() {}
	}
	defer stop()
	var postKillDeadline time.Time
	if copied != nil {
		if killed == nil {
			<-copied
		} else {
			select {
			case <-copied:
			case <-killed:
				postKillDeadline = time.Now().Add(bound)
				if !waitClosed(copied, time.Until(postKillDeadline)) {
					result.captureTimedOut = true
				}
			}
		}
	}
	if pgid <= 1 {
		return result
	}
	groupBound := bound
	if !postKillDeadline.IsZero() {
		groupBound = time.Until(postKillDeadline)
	}
	select {
	case <-killed:
		result.unreapedGroup = !waitGroupGoneAlive(pgid, groupBound, alive)
		return result
	default:
	}
	ticker := time.NewTicker(groupPollInterval)
	defer ticker.Stop()
	for alive(pgid) {
		select {
		case <-killed:
			result.unreapedGroup = !waitGroupGoneAlive(pgid, bound, alive)
			return result
		case <-ticker.C:
		}
	}
	return result
}

func waitClosed(ch <-chan struct{}, bound time.Duration) bool {
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	}
}

// waitGroupGone reports whether pgid is gone before bound elapses.
func waitGroupGone(pgid int, bound time.Duration) bool {
	return waitGroupGoneAlive(pgid, bound, processGroupAlive)
}

func waitGroupGoneVerified(pgid int, recorded *processIdentity, bound time.Duration) bool {
	return waitGroupGoneAlive(pgid, bound, makeGroupAliveCheck(recorded))
}

func makeGroupAliveCheck(recorded *processIdentity) func(int) bool {
	if recorded == nil || strings.TrimSpace(recorded.StartID) == "" {
		// Documented legacy fallback: without a recorded start identity,
		// check raw process group liveness.
		return processGroupAlive
	}
	rec := *recorded
	return func(pgid int) bool {
		if pgid <= 1 {
			return false
		}
		if rec.PID != 0 && rec.PID != pgid {
			return false
		}
		status, _, err := verifyProcessIdentity(rec)
		switch status {
		case identityMatch:
			return processGroupAlive(pgid)
		case identityMismatch:
			// PID was recycled to an unrelated process; the original group is gone.
			return false
		case identityExited:
			// Group leader exited; keep waiting only while orphaned members
			// remain in the reserved process group or Windows job object.
			return processGroupAlive(pgid)
		default:
			if errors.Is(err, syscall.EPERM) || errors.Is(err, os.ErrPermission) {
				return false
			}
			return processGroupAlive(pgid)
		}
	}
}

func waitGroupGoneAlive(pgid int, bound time.Duration, alive func(int) bool) bool {
	if pgid <= 1 || !alive(pgid) {
		return true
	}
	timer := time.NewTimer(bound)
	defer timer.Stop()
	ticker := time.NewTicker(groupPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-timer.C:
			return !alive(pgid)
		case <-ticker.C:
			if !alive(pgid) {
				return true
			}
		}
	}
}

// deadlineReached reports that this attempt's own hard duration has elapsed
// since it started. A missing or unusable file has not elapsed.
func deadlineReached(dir string, started, now time.Time) bool {
	if started.IsZero() {
		return false
	}
	limit, reason := attemptDeadline(dir)
	if reason != "" || limit <= 0 {
		return false
	}
	return !now.Before(started.Add(limit))
}

func killGroup(pid int) {
	if pid <= 1 {
		return
	}
	_ = SignalGroup(pid, syscall.SIGKILL)
	_ = SignalProcess(pid, syscall.SIGKILL)
}

// killGroupVerified terminates process group pid after verifying its OS start
// identity when recorded != nil.
//
// Backward compatibility: legacy attempts without a recorded start identity
// (recorded == nil) fall back to raw killGroup(pid) so in-flight attempts
// across an upgrade continue to reap safely.
//
// When a start identity is recorded:
//   - identityMatch: target is confirmed to be the original process; kill it.
//   - identityExited: leader PID no longer exists (not recycled); signal only
//     the group/job when orphaned members remain.
//   - identityMismatch: a different process now holds pid (PID recycled);
//     refuse to signal and return a diagnostic.
//   - identityUnverifiable: fail closed, refuse to signal, and return a
//     diagnostic.
func killGroupVerified(pid int, recorded *processIdentity) (bool, string) {
	if pid <= 1 {
		return true, ""
	}
	if recorded == nil || strings.TrimSpace(recorded.StartID) == "" {
		// Documented legacy fallback: no recorded start identity.
		killGroup(pid)
		return true, ""
	}
	if recorded.PID != 0 && recorded.PID != pid {
		return false, fmt.Sprintf("refused to kill pid %d: recorded identity belongs to pid %d", pid, recorded.PID)
	}
	status, currentID, err := verifyProcessIdentity(*recorded)
	switch status {
	case identityMatch:
		killGroup(pid)
		return true, ""
	case identityExited:
		// Leader process no longer exists (so PID was not recycled to an
		// unrelated process). Signal only the group/job if orphaned members
		// remain.
		if processGroupAlive(pid) {
			_ = SignalGroup(pid, syscall.SIGKILL)
		}
		return true, ""
	case identityMismatch:
		return false, fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, recorded.StartID, currentID)
	default:
		return false, fmt.Sprintf("refused to kill pid %d: could not verify start identity (%v)", pid, err)
	}
}
