package host

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	errExecutorJobUnconfirmed = errors.New("executor group ownership unconfirmed")
	attachExecutorJob         = joinGroupWithIdentity
	// Windows can retain proof of an empty Job before releasing its name.
	releaseDrainedJob func(dir string, id processIdentity)
)

const executorStartUnconfirmedName = "executor-start-unconfirmed"

// The launcher owns this executor record through abort or wait. Concurrent
// attempts can hold records for different instances of the same numeric PID.
func persistExecutorGroup(attemptDir string, pgid int) (trackedExecutor, error) {
	executor := trackedExecutor{dir: attemptDir}
	execID, err := captureProcessIdentity(pgid)
	if err != nil {
		return executor, fmt.Errorf("capture executor process identity for pid %d: %w", pgid, err)
	}
	executor.identity = &execID
	if err := persistHostIdentity(attemptDir, os.Getpid()); err != nil {
		return executor, err
	}

	// Keep the executor identity even when job attachment fails. Its
	// presence lets recovery hold resources after the root process exits.
	jobName, releaseJob, jobErr := attachExecutorJob(execID)
	execID.JobName = jobName
	execID.WindowsUptime = osWindowsUptime()
	executor.release = releaseJob
	if jobErr == nil {
		jobErr = executorJobIdentityError(execID)
	}
	if jobErr != nil {
		jobErr = fmt.Errorf("%w: attach executor %d to Windows job: %v", errExecutorJobUnconfirmed, pgid, jobErr)
	}
	if err := persistProcessIdentityFile(filepath.Join(attemptDir, executorIdentityName), execID); err != nil {
		return executor, errors.Join(jobErr, err)
	}
	// Publish the legacy integer file only after the identity is durable.
	return executor, errors.Join(jobErr, persistGroupFile(filepath.Join(attemptDir, executorGroupName), pgid))
}

func (e trackedExecutor) abortStart(process *os.Process, cause error) (groupUnconfirmed bool) {
	pid := process.Pid
	res := killGroupWithIdentity(pid, e.identity, false, true)
	if (res.outcome == killCompleted || res.outcome == killRefusedRecycled) &&
		waitGroupGoneVerified(pid, e.identity, postKillWaitBound) {
		e.releaseGroup(pid)
		return false
	}
	// The original process handle can stop the direct child even when the
	// process tree cannot be identified. It proves nothing about descendants.
	_ = stopDirectProcess(process)
	if res.diagnostic == "" {
		res.diagnostic = "executor group exit could not be confirmed"
	}
	diag := fmt.Sprintf("%v: %s", cause, res.diagnostic)
	// A failure before identity publication must not look like a never-started
	// executor after this host exits. A valid on-disk identity can still be
	// used by reconcile to establish group ownership.
	if err := os.WriteFile(filepath.Join(e.dir, executorStartUnconfirmedName), []byte(diag+"\n"), 0o644); err != nil {
		diag += fmt.Sprintf("; could not record unconfirmed executor start: %v", err)
	}
	recordDeadlineKillRefusal(e.dir, pid, diag)
	return true
}

func (e trackedExecutor) stopPTYGoal(pid int) {
	// Windows routes this through the recorded Job, which owns descendants
	// even after the ConPTY root exits. An unreaped Unix child pins the PGID.
	res := signalExecutorWithIdentity(pid, e.identity, false, true, syscall.SIGTERM)
	if res.outcome != killCompleted {
		recordDeadlineKillRefusal(e.dir, pid, res.diagnostic)
	}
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

type stopReason int32

const (
	stopNone stopReason = iota
	stopHardLimit
	stopIdleTimeout
	stopCanceled
)

type stopSignal struct{ reason atomic.Int32 }

// Load reports any forced stop for callers that only need liveness.
func (s *stopSignal) Load() bool         { return s.Reason() != stopNone }
func (s *stopSignal) Reason() stopReason { return stopReason(s.reason.Load()) }

type idleWatch struct {
	timeout      time.Duration
	lastActivity atomic.Int64 // monotonic nanoseconds since monotonicBase
}

var monotonicBase = time.Now()

func (w *idleWatch) touch() {
	now := int64(time.Since(monotonicBase))
	for {
		prev := w.lastActivity.Load()
		if now <= prev {
			return
		}
		if w.lastActivity.CompareAndSwap(prev, now) {
			return
		}
	}
}

func (w *idleWatch) deadline() time.Time {
	return monotonicBase.Add(time.Duration(w.lastActivity.Load()) + w.timeout)
}

type activityReader struct {
	io.Reader
	watch *idleWatch
}

func (r activityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.watch.touch()
	}
	return n, err
}

func ctxStopReason(ctx context.Context) stopReason {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return stopHardLimit
	}
	return stopCanceled
}

// Only the watcher resets the timer. Output can move the idle deadline
// later, so a wakeup must check the most recent read before terminating.
func waitForStop(ctx context.Context, done <-chan struct{}, hard time.Time, idle *idleWatch) stopReason {
	var timer *time.Timer
	var wake <-chan time.Time
	for {
		if ctx.Err() != nil {
			return ctxStopReason(ctx)
		}
		now := time.Now()
		next, reason := hard, stopHardLimit
		if idle != nil {
			deadline := idle.deadline()
			if next.IsZero() || deadline.Before(next) {
				next, reason = deadline, stopIdleTimeout
			}
		}
		if !next.IsZero() {
			if !now.Before(next) {
				return reason
			}
			if timer == nil {
				timer = time.NewTimer(next.Sub(now))
				defer timer.Stop()
				wake = timer.C
			} else {
				timer.Reset(next.Sub(now))
			}
		}
		select {
		case <-done:
			return stopNone
		case <-ctx.Done():
			return ctxStopReason(ctx)
		case <-wake:
		}
	}
}

// armGroup starts the per-attempt deadline as soon as the executor exists.
// Stop cancels the timer without killing, and only after the process group
// is gone. The killed channel closes after the group has been signalled.
// Closing or redirecting the output pipe must not call stop.
func (e trackedExecutor) arm(ctx context.Context, pgid int, limit time.Duration, release func(), idle ...*idleWatch) (stop func(), killed <-chan struct{}, fired *stopSignal) {
	return armGroupWithIdentity(ctx, pgid, e.identity, limit, release, func(diag string) {
		recordDeadlineKillRefusal(e.dir, pgid, diag)
	}, idle...)
}

func armGroupWithIdentity(ctx context.Context, pgid int, recorded *processIdentity, limit time.Duration, release func(), onRefused func(string), watches ...*idleWatch) (stop func(), killed <-chan struct{}, fired *stopSignal) {
	flag := &stopSignal{}
	if ctx == nil {
		ctx = context.Background()
	}
	start := time.Now()
	var hard time.Time
	if limit > 0 {
		hard = start.Add(limit)
	}
	var idle *idleWatch
	if len(watches) > 0 && watches[0] != nil && watches[0].timeout > 0 {
		idle = watches[0]
		idle.touch()
	}
	noop := func() {}
	if pgid <= 1 || (hard.IsZero() && idle == nil && ctx.Done() == nil) {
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
		reason := waitForStop(ctx, done, hard, idle)
		if reason == stopNone {
			return
		}
		flag.reason.Store(int32(reason))
		// armGroupWithIdentity only governs live executors launched by this
		// host, never legacy pre-CX-16 attempts on disk. Do not allow bare
		// PID fallback when start identity could not be captured.
		if res := killGroupWithIdentity(pgid, expected, false, true); res.outcome != killCompleted {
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
func (e trackedExecutor) waitCopy(copied <-chan struct{}, stop func(), killed <-chan struct{}, pgid int) waitCopyResult {
	result := waitCopyBounded(copied, stop, killed, pgid, postKillWaitBound, makeGroupAliveCheck(e.identity))
	e.releaseGroup(pgid)
	return result
}

// A Job can drain after the last poll times out. The locked check just
// before CloseHandle decides whether to publish proof and release it.
func (e trackedExecutor) releaseGroup(pgid int) {
	if releaseDrainedJob != nil && e.identity != nil && e.identity.JobName != "" && e.identity.PID == pgid {
		releaseDrainedJob(e.dir, *e.identity)
	} else if e.release != nil {
		e.release()
	}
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
		if rec.PID != pgid || executorJobIdentityError(rec) != nil {
			return true
		}
		if executorFromPreviousWindowsBoot(rec) {
			return false
		}
		if rec.JobName != "" {
			jState, _ := queryOwnedJob(rec.JobName)
			switch jState {
			case ownedJobGone:
				// Verified owned Job Object reported ActiveProcesses == 0; do
				// not re-query the numeric PID (avoids false EPERM liveliness
				// if the PID was recycled by a protected process).
				return false
			default:
				return true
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
			return false
		case identityExited:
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

// killGroupVerified is used by recovery, which does not own the child or
// control when the kernel releases its PID. Pre-CX-16 files retain the
// explicitly opted-in legacy numeric signaling path.
func killGroupVerified(pid int, recorded *processIdentity, allowLegacy bool) killVerificationResult {
	return killGroupWithIdentity(pid, recorded, allowLegacy, false)
}

// childUnreaped is reserved for the launching host. osWaitExecutor runs the
// drain and waits for the deadline goroutine to stop before reaping Unix
// children. Holding the child keeps its PID and same-numbered PGID reserved.
func killGroupWithIdentity(pid int, recorded *processIdentity, allowLegacy, childUnreaped bool) killVerificationResult {
	return signalExecutorWithIdentity(pid, recorded, allowLegacy, childUnreaped, syscall.SIGKILL)
}

func signalExecutorWithIdentity(pid int, recorded *processIdentity, allowLegacy, childUnreaped bool, sig syscall.Signal) killVerificationResult {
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
	rec := *recorded
	if rec.PID != pid {
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "identity_invalid",
			diagnostic: fmt.Sprintf("refused to kill pid %d: recorded identity belongs to pid %d", pid, rec.PID),
		}
	}
	if err := executorJobIdentityError(rec); err != nil {
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "job_ownership_unverified",
			diagnostic: fmt.Sprintf("refused to kill executor %d: %v", pid, err),
		}
	}
	if executorFromPreviousWindowsBoot(rec) {
		return killVerificationResult{outcome: killCompleted}
	}
	// A validated name derives from the recorded leader identity. The job
	// can still own live descendants after that leader's PID is recycled.
	if rec.JobName != "" {
		state, err := terminateOwnedJob(rec.JobName)
		if state == ownedJobGone {
			return killVerificationResult{outcome: killCompleted}
		}
		if errors.Is(err, errOwnedJobNameMissing) {
			_, diagnostic := inspectMissingOwnedJob(rec)
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "job_unverifiable",
				diagnostic: "refused to kill: " + diagnostic,
			}
		}
		return killVerificationResult{
			outcome:    killRefusedUnverifiable,
			reason:     "job_unverifiable",
			diagnostic: fmt.Sprintf("refused to kill executor %d: could not terminate owned job %q (%v)", pid, rec.JobName, err),
		}
	}

	var handle verifiedProcessHandle
	var status identityStatus
	var currentID string
	var err error
	if childUnreaped {
		status, currentID, err = verifyProcessIdentity(rec)
	} else {
		handle, status, currentID, err = bindVerifiedProcess(rec)
		if handle != nil {
			defer handle.Close()
		}
	}

	switch status {
	case identityMatch:
		if beforeVerifiedGroupSignal != nil {
			beforeVerifiedGroupSignal(pid)
		}
		if handle != nil {
			gStatus, gCurID, gErr := handle.SignalGroupVerified(sig)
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
		case groupConfirmLeaderLeftGroup, groupConfirmLeaderMatch:
			if !childUnreaped {
				return killVerificationResult{
					outcome:    killRefusedUnverifiable,
					reason:     "group_ownership_unverified",
					diagnostic: fmt.Sprintf("refused to kill recovered pgid %d: no instance-bound signal available", pid),
				}
			}
			// The launch contract reserves both IDs until Wait. Signal both
			// so descendants in the original group and a leader that moved
			// out of it are covered.
			groupErr := SignalGroup(pid, sig)
			var leaderErr error
			if sig == syscall.SIGKILL || cState == groupConfirmLeaderLeftGroup {
				leaderErr = SignalProcess(pid, sig)
			}
			if errors.Is(groupErr, syscall.ESRCH) {
				groupErr = nil
			}
			if errors.Is(leaderErr, syscall.ESRCH) {
				leaderErr = nil
			}
			signalErr := errors.Join(groupErr, leaderErr)
			if signalErr == nil {
				return killVerificationResult{outcome: killCompleted}
			}
			return killVerificationResult{
				outcome:    killRefusedUnverifiable,
				reason:     "group_ownership_unverified",
				diagnostic: fmt.Sprintf("could not signal pgid %d: %v", pid, signalErr),
			}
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
