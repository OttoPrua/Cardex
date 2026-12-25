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
	release  func()
}

var (
	trackedExecutorsMu sync.Mutex
	trackedExecutors   = map[int]trackedExecutor{}
)

func trackExecutor(pgid int, dir string, id *processIdentity) {
	trackExecutorWithRelease(pgid, dir, id, nil)
}

func trackExecutorWithRelease(pgid int, dir string, id *processIdentity, release func()) {
	if pgid <= 1 {
		return
	}
	var copyID *processIdentity
	if id != nil {
		v := *id
		copyID = &v
	}
	trackedExecutorsMu.Lock()
	trackedExecutors[pgid] = trackedExecutor{dir: dir, identity: copyID, release: release}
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
	var release func()
	trackedExecutorsMu.Lock()
	if cur, ok := trackedExecutors[pgid]; ok {
		same := (cur.identity == nil && id == nil) ||
			(cur.identity != nil && id != nil && *cur.identity == *id)
		if same {
			release = cur.release
			delete(trackedExecutors, pgid)
		}
	}
	trackedExecutorsMu.Unlock()
	if release != nil {
		release()
	}
}

func persistExecutorGroup(attemptDir string, pgid int) error {
	// Capture and durably persist OS process start identities BEFORE
	// publishing executor.pgid (without altering executor.pgid's integer
	// format or SQLite schema v20). If capturing the new executor's identity
	// fails, abort without writing a bare executor.pgid so deadline/reconcile
	// never fall back to raw numeric PID signals for a new attempt.
	execID, err := captureProcessIdentity(pgid)
	if err != nil {
		return fmt.Errorf("capture executor process identity for pid %d: %w", pgid, err)
	}
	if err := persistHostIdentity(attemptDir, os.Getpid()); err != nil {
		return err
	}
	// Best effort on Windows: create an identity-scoped Job Object bound to
	// (pgid, StartID) BEFORE writing executor.identity so recovery and deadline
	// enforcement can independently verify and terminate this attempt's job
	// even if the leader PID is later recycled.
	var releaseJob func()
	if jobName, rel, jerr := joinGroupWithIdentity(execID); jerr == nil && jobName != "" {
		execID.JobName = jobName
		releaseJob = rel
	}
	if err := persistProcessIdentityFile(filepath.Join(attemptDir, executorIdentityName), execID); err != nil {
		if releaseJob != nil {
			releaseJob()
		}
		return err
	}
	if err := persistGroupFile(filepath.Join(attemptDir, executorGroupName), pgid); err != nil {
		if releaseJob != nil {
			releaseJob()
		}
		return err
	}
	trackExecutorWithRelease(pgid, attemptDir, &execID, releaseJob)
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
	finished := make(chan struct{})
	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() { close(done) })
		<-finished
	}
	go func() {
		defer close(finished)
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
		// armGroupWithIdentity only governs live executors launched by this
		// host, never legacy pre-CX-16 attempts on disk. Do not allow bare
		// PID fallback when start identity could not be captured.
		if res := killGroupVerified(pgid, expected, false); res.outcome != killCompleted {
			if onRefused != nil {
				onRefused(res.diagnostic)
			} else {
				recordDeadlineKillRefusal("", pgid, res.diagnostic)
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
		if rec.JobName != "" {
			jState, _ := queryOwnedJob(rec.JobName)
			switch jState {
			case ownedJobAlive, ownedJobUnverifiable, ownedJobNotApplicable:
				return true
			case ownedJobGone:
				status, _, _ := verifyProcessIdentity(rec)
				switch status {
				case identityMatch:
					return processAlive(pgid)
				case identityMismatch, identityExited:
					return false
				default:
					return true
				}
			}
		}
		status, _, _ := verifyProcessIdentity(rec)
		switch status {
		case identityMatch:
			if readProcessStartID != nil {
				return processGroupAlive(pgid) || processAlive(pgid)
			}
			// Exclude unreaped zombie leader so waitCopy finishes once all
			// live descendants exit while still keeping leader unreaped until
			// armGroup is disarmed.
			return osGroupHasLiveMember(pgid) || osProcessIsLiveNonZombie(pgid)
		case identityMismatch:
			// On Windows without an identity-bound job name, a legacy bare-PID
			// job object could still hold active descendants; do not report gone
			// if such a job is active or unverifiable.
			if jState, _ := queryLegacyBareJob(pgid); jState == ownedJobAlive || jState == ownedJobUnverifiable {
				return true
			}
			// PID was recycled to an unrelated process; the original group is gone.
			return false
		case identityExited:
			if jState, _ := queryLegacyBareJob(pgid); jState != ownedJobNotApplicable {
				return jState == ownedJobAlive || jState == ownedJobUnverifiable
			}
			// Group leader exited; keep waiting only while orphaned members
			// remain in the reserved process group.
			if !processGroupAlive(pgid) {
				return false
			}
			if reStatus, _, _ := verifyProcessIdentity(rec); reStatus == identityMismatch {
				return false
			}
			return true
		default:
			// identityUnverifiable (including EPERM or transient OS query error):
			// cannot confirm the original group exited, so keep treating it as
			// still active rather than prematurely reaping resources.
			return true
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

type killVerificationOutcome int

const (
	// killCompleted means the verified target was signaled or had already exited.
	killCompleted killVerificationOutcome = iota
	// killRefusedRecycled means PID was recycled to a different process;
	// no signal was sent and the original group is confirmed gone.
	killRefusedRecycled
	// killRefusedUnverifiable means identity was missing/invalid or could not
	// be verified (e.g. EPERM); no signal was sent and the original executor
	// cannot be assumed dead.
	killRefusedUnverifiable
)

type killVerificationResult struct {
	outcome    killVerificationOutcome
	reason     string
	diagnostic string
}

// beforeVerifiedGroupSignal is an optional test hook invoked after the initial
// process identity check and immediately before confirming group ownership /
// delivering a group termination signal.
var beforeVerifiedGroupSignal func(pid int)

// killGroupVerified terminates process group pid after binding the signal to a
// group whose ownership is confirmed (an identity-scoped Windows Job Object, a
// verified Linux pidfd, or a pre-signal kernel group snapshot on Darwin). If
// PID/PGID recycling occurs before the signal or group ownership cannot be
// confirmed, it refuses to send a bare PGID signal.
//
// Backward compatibility: legacy pre-CX-16 attempts (recorded == nil with
// allowLegacy == true) fall back to raw killGroup(pid) so in-flight attempts
// across an upgrade continue to reap safely. New attempts with missing,
// corrupt, or capture-failed identities pass allowLegacy == false and fail
// closed without signaling the bare PID.
func killGroupVerified(pid int, recorded *processIdentity, allowLegacy bool) killVerificationResult {
	if pid <= 1 {
		return killVerificationResult{outcome: killCompleted}
	}
	if recorded == nil || strings.TrimSpace(recorded.StartID) == "" {
		if allowLegacy {
			// Documented legacy fallback: genuinely pre-CX-16 attempt with no
			// recorded start identity file.
			killGroup(pid)
			return killVerificationResult{outcome: killCompleted}
		}
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "identity_missing",
			diagnostic: fmt.Sprintf("refused to kill pid %d: process start identity was not recorded", pid),
		}
	}
	if recorded.PID != 0 && recorded.PID != pid {
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "identity_invalid",
			diagnostic: fmt.Sprintf("refused to kill pid %d: recorded identity belongs to pid %d", pid, recorded.PID),
		}
	}
	rec := *recorded
	if rec.PID == 0 {
		rec.PID = pid
	}

	// Windows identity-scoped Job Object path: group liveness and termination
	// are bound directly to the attempt's unique Job Object name, completely
	// independent of numeric PID reuse.
	if rec.JobName != "" {
		jState, jErr := queryOwnedJob(rec.JobName)
		switch jState {
		case ownedJobNotApplicable:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "job_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: windows job %q cannot be verified on this OS", pid, rec.JobName),
			}
		case ownedJobUnverifiable:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "job_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: could not verify owned job %q (%v)", pid, rec.JobName, jErr),
			}
		case ownedJobAlive:
			handle, status, _, _ := bindVerifiedProcess(rec)
			if handle != nil {
				defer handle.Close()
			}
			tState, tErr := terminateOwnedJob(rec.JobName)
			if tState == ownedJobUnverifiable {
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "job_unverifiable",
					diagnostic: fmt.Sprintf("refused to kill pid %d: could not terminate owned job %q (%v)", pid, rec.JobName, tErr),
				}
			}
			if status == identityMatch && handle != nil {
				_, _ = handle.SignalVerified(syscall.SIGKILL)
			}
			return killVerificationResult{outcome: killCompleted}
		case ownedJobGone:
			handle, status, currentID, err := bindVerifiedProcess(rec)
			if handle != nil {
				defer handle.Close()
			}
			switch status {
			case identityMismatch:
				return killVerificationResult{
					outcome:    killRefusedRecycled,
					reason:     "pid_recycled",
					diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, currentID),
				}
			case identityExited:
				return killVerificationResult{outcome: killCompleted}
			case identityMatch:
				if handle != nil {
					if handled, _ := handle.SignalVerified(syscall.SIGKILL); handled {
						return killVerificationResult{outcome: killCompleted}
					}
				}
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "identity_unverifiable",
					diagnostic: fmt.Sprintf("refused to kill pid %d: verified process handle unavailable", pid),
				}
			default:
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "identity_unverifiable",
					diagnostic: fmt.Sprintf("refused to kill pid %d: could not verify start identity (%v)", pid, err),
				}
			}
		}
	}

	handle, status, currentID, err := bindVerifiedProcess(rec)
	if handle != nil {
		defer handle.Close()
	}

	// Windows without an identity-scoped JobName: never invoke bare taskkill
	// or bare-PID Local\cardex-exec-<pid>; only handle-bound leader termination
	// is allowed when no unverified legacy job object is active.
	if legacyJobState, legacyJobErr := queryLegacyBareJob(pid); legacyJobState != ownedJobNotApplicable {
		switch status {
		case identityMismatch:
			return killVerificationResult{
				outcome:    killRefusedRecycled,
				reason:     "pid_recycled",
				diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, currentID),
			}
		case identityExited:
			if legacyJobState == ownedJobGone {
				return killVerificationResult{outcome: killCompleted}
			}
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "job_ownership_unverified",
				diagnostic: fmt.Sprintf("refused to kill bare windows job for pid %d: leader exited and job ownership cannot be confirmed (%v)", pid, legacyJobErr),
			}
		case identityMatch:
			if legacyJobState == ownedJobAlive || legacyJobState == ownedJobUnverifiable {
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "job_ownership_unverified",
					diagnostic: fmt.Sprintf("refused to kill bare windows job for pid %d: job ownership cannot be confirmed (%v)", pid, legacyJobErr),
				}
			}
			if handle != nil {
				if handled, _ := handle.SignalVerified(syscall.SIGKILL); handled {
					return killVerificationResult{outcome: killCompleted}
				}
			}
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "identity_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: verified process handle unavailable", pid),
			}
		default:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "identity_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: could not verify start identity (%v)", pid, err),
			}
		}
	}

	switch status {
	case identityMatch:
		if beforeVerifiedGroupSignal != nil {
			beforeVerifiedGroupSignal(pid)
		}
		if handle != nil {
			gStatus, gCurID, gErr := handle.SignalGroupVerified(syscall.SIGKILL)
			switch gStatus {
			case groupKillSent:
				return killVerificationResult{outcome: killCompleted}
			case groupKillRecycled:
				return killVerificationResult{
					outcome:    killRefusedRecycled,
					reason:     "pid_recycled",
					diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, gCurID),
				}
			case groupKillUnverifiable:
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "group_ownership_unverified",
					diagnostic: fmt.Sprintf("refused to kill pgid %d: %v", pid, gErr),
				}
			}
		}
		cState, cCurID, cErr := confirmGroupForSignal(rec)
		switch cState {
		case groupConfirmRecycled:
			return killVerificationResult{
				outcome:    killRefusedRecycled,
				reason:     "pid_recycled",
				diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, cCurID),
			}
		case groupConfirmExited:
			return killVerificationResult{outcome: killCompleted}
		case groupConfirmOrphanUnverified:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "group_ownership_unverified",
				diagnostic: fmt.Sprintf("refused to kill bare pgid %d: leader exited before signal and group ownership cannot be confirmed", pid),
			}
		case groupConfirmUnverifiable:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "identity_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: could not confirm group ownership (%v)", pid, cErr),
			}
		case groupConfirmLeaderLeftGroup:
			// Leader is not leading process group pid; never send a group kill
			// to an unowned group. Signal only the verified leader instance.
			if handle != nil {
				if handled, _ := handle.SignalVerified(syscall.SIGKILL); handled {
					return killVerificationResult{outcome: killCompleted}
				}
			}
			if finalStatus, _, _ := verifyProcessIdentity(rec); finalStatus == identityMatch {
				_ = SignalProcess(pid, syscall.SIGKILL)
			}
			return killVerificationResult{outcome: killCompleted}
		case groupConfirmLeaderMatch:
			groupErr := SignalGroup(pid, syscall.SIGKILL)
			// Never blindly send a raw numeric SignalProcess(pid, SIGKILL) after
			// SignalGroup: the group leader may have exited during SignalGroup and
			// its numeric PID may already have been recycled to another process.
			postStatus, _, _ := verifyProcessIdentity(rec)
			if postStatus != identityMatch {
				return killVerificationResult{outcome: killCompleted}
			}
			if handle != nil {
				if handled, _ := handle.SignalVerified(syscall.SIGKILL); handled {
					return killVerificationResult{outcome: killCompleted}
				}
			}
			if groupErr != nil || !osLeaderInGroup(pid) {
				if finalStatus, _, _ := verifyProcessIdentity(rec); finalStatus == identityMatch {
					_ = SignalProcess(pid, syscall.SIGKILL)
				}
			}
			return killVerificationResult{outcome: killCompleted}
		default:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "identity_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: unexpected group confirmation state %d", pid, cState),
			}
		}
	case identityExited:
		if beforeVerifiedGroupSignal != nil {
			beforeVerifiedGroupSignal(pid)
		}
		if !processGroupAlive(pid) {
			return killVerificationResult{outcome: killCompleted}
		}
		reStatus, reCurID, reErr := verifyProcessIdentity(rec)
		switch reStatus {
		case identityMismatch:
			return killVerificationResult{
				outcome:    killRefusedRecycled,
				reason:     "pid_recycled",
				diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, reCurID),
			}
		case identityUnverifiable:
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "identity_unverifiable",
				diagnostic: fmt.Sprintf("refused to kill pid %d: could not verify start identity (%v)", pid, reErr),
			}
		}
		// Leader process no longer exists on Unix and there is no OS group
		// handle proving ownership of remaining processes in bare PGID pid.
		// Refuse to send a bare PGID SIGKILL that could hit a recycled group.
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "group_ownership_unverified",
			diagnostic: fmt.Sprintf("refused to kill bare pgid %d: leader exited and group ownership cannot be confirmed", pid),
		}
	case identityMismatch:
		return killVerificationResult{
			outcome:    killRefusedRecycled,
			reason:     "pid_recycled",
			diagnostic: fmt.Sprintf("refused to kill recycled pid %d: recorded start_id %q != current start_id %q", pid, rec.StartID, currentID),
		}
	default:
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "identity_unverifiable",
			diagnostic: fmt.Sprintf("refused to kill pid %d: could not verify start identity (%v)", pid, err),
		}
	}
}
