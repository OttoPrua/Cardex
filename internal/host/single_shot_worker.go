package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/store"
)

const singleShotWorkerArg = "__single-shot-worker"
const singleShotWorkerGate = "protected-spike-owner-v1"

// singleShotReceiptGrace is how long the host waits after the hard cutoff for
// the supervisor to reap the executor and write its authentic exit receipt.
// The executor is already due to stop at the cutoff. A stalled supervisor
// still cannot extend the run past this bound.
const singleShotReceiptGrace = 200 * time.Millisecond

type singleShotCommand struct {
	Gate           string
	Home, Attempt  string
	OwnerPID       int
	Path, Worktree string
	Args, Env      []string
	Limit          time.Duration
	HardCutoff     time.Time
}

type singleShotReport struct {
	Started, StartUnknown, GroupGone bool
	Exit                             *int
	Stop, Diagnostic                 string
	Elapsed                          time.Duration
	StopTick                         int64 // system-wide monotonic instant of the worker's stop decision
}

type singleShotAnswer struct {
	report singleShotReport
	err    error
	at     time.Time
}

func queuedSingleShotAnswer(received <-chan singleShotAnswer) (singleShotAnswer, bool) {
	select {
	case result := <-received:
		return result, true
	default:
		return singleShotAnswer{}, false
	}
}

func superviseSingleShot(ctx context.Context, db *store.Store, home string, a model.Attempt, cmd *exec.Cmd, limit time.Duration) (singleShotReport, error) {
	var report singleShotReport
	exe, err := os.Executable()
	if err != nil {
		return report, err
	}
	controlR, controlW, err := os.Pipe()
	if err != nil {
		return report, err
	}
	defer controlR.Close()
	defer controlW.Close()
	reportR, reportW, err := os.Pipe()
	if err != nil {
		return report, err
	}
	defer reportR.Close()
	defer reportW.Close()

	worker := exec.Command(exe, singleShotWorkerArg)
	worker.Env = []string{} // never re-enter detached scheduler/host bootstrap
	worker.Stdin, worker.Stdout, worker.Stderr = cmd.Stdin, cmd.Stdout, cmd.Stderr
	proc.NewGroup(worker)
	group, closeGroup, err := startSingleShotWorker(worker, controlR, reportW)
	if err != nil {
		return report, err
	}
	defer closeGroup()
	_ = controlR.Close()
	_ = reportW.Close()
	// Loss of the host closes this unshared write descriptor. Explicit
	// cancellation has the same effect without killing the supervisor,
	// which must stay alive to stop the group and report its real status.
	type cancellationStamp struct {
		at   time.Time
		tick int64
	}
	var canceledAt atomic.Pointer[cancellationStamp]
	observeCancel := func() {
		now := cancellationStamp{at: time.Now(), tick: singleShotMonotonicTick()}
		canceledAt.CompareAndSwap(nil, &now)
		_ = controlW.Close()
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			observeCancel()
		case <-done:
		}
	}()
	pid := worker.Process.Pid
	if group == 0 {
		group = pid
	}
	finishWorker := func(kill bool) error {
		_ = controlW.Close()
		if kill {
			// Keep the unreaped Unix worker PID or the Windows Job handle.
			// Never signal a saved group ID.
			killSingleShotOwnedGroup(group)
		}
		// It may already have joined the host group after observing exit.
		// The direct process handle still names only this unreaped worker.
		_ = stopDirectSpikeWorker(worker.Process)
		return worker.Wait()
	}
	allowed, err := db.AdmitSingleShotSupervisor(ctx, a, pid, time.Now())
	if err != nil || !allowed {
		_ = finishWorker(true)
		if err == nil {
			err = errors.New("protected spike authorization changed before supervisor gate")
		}
		return report, err
	}
	gateAt := time.Now()
	cutoff := gateAt.Add(limit)
	payload := singleShotCommand{Gate: singleShotWorkerGate, Home: home, Attempt: a.ID, OwnerPID: os.Getpid(), Path: cmd.Path, Worktree: cmd.Dir, Args: cmd.Args, Env: cmd.Env, Limit: limit, HardCutoff: cutoff}
	received := make(chan singleShotAnswer, 1)
	go func() {
		if err := json.NewEncoder(controlW).Encode(payload); err != nil {
			received <- singleShotAnswer{err: err, at: time.Now()}
			return
		}
		var r singleShotReport
		err := json.NewDecoder(io.LimitReader(reportR, 16384)).Decode(&r)
		received <- singleShotAnswer{report: r, err: err, at: time.Now()}
	}()
	watchdog := time.NewTimer(time.Until(cutoff))
	defer watchdog.Stop()
	lost := func(stop, why string) (singleShotReport, error) {
		_ = finishWorker(true)
		// Without its authenticated Wait report we can't report a confirmed
		// start, an executor exit, or prove cleanup of its whole group.
		return singleShotReport{StartUnknown: true, Stop: stop, Elapsed: time.Since(gateAt), Diagnostic: why}, nil
	}
	cancellationPrecedes := func(resultAt time.Time) bool {
		stamp := canceledAt.Load()
		return stamp != nil && singleShotCancelPrecedes(&stamp.at, cutoff, resultAt)
	}
	hardStop := func() (singleShotReport, error) {
		if cancellationPrecedes(time.Time{}) {
			return lost(singleShotCanceled, "outer host canceled the group without an executor exit receipt")
		}
		return lost(singleShotDeadline, "outer host watchdog stopped the group without an executor exit receipt")
	}
	finishReport := func(result singleShotAnswer) (singleShotReport, error) {
		canceled := cancellationPrecedes(result.at)
		if result.err != nil {
			if canceled {
				return lost(singleShotCanceled, "outer host canceled the group without an executor exit receipt")
			}
			if !result.at.Before(cutoff) {
				return hardStop()
			}
			_ = finishWorker(true)
			return singleShotReport{StartUnknown: true}, fmt.Errorf("protected spike supervisor lost without an executor receipt: %w", result.err)
		}
		report := result.report
		if stamp := canceledAt.Load(); canceled && stamp != nil && singleShotCancelOverridesWorker(stamp.tick, report) {
			report.Stop = singleShotCanceled
		} else if report.Stop == "" && !result.at.Before(cutoff) {
			report.Stop = singleShotDeadline
		}
		_ = finishWorker(!report.GroupGone)
		return report, nil
	}
	// A ready select case is not evidence of event ordering. Before
	// *any* fallback to signaling, give an already queued receipt the
	// same timestamp arbitration even when cancellation/timer was picked.
	finishQueuedOrStop := func() (singleShotReport, error) {
		if result, ok := queuedSingleShotAnswer(received); ok {
			return finishReport(result)
		}
		return hardStop()
	}
	// The worker stops the executor at its own cutoff, slightly before the
	// host watchdog, then reaps the group and reports the real exit. On
	// Windows that reap can outlast the worker's small cutoff margin, so the
	// host must not kill the supervisor before the receipt arrives.
	finishAfterCutoff := func() (singleShotReport, error) {
		if result, ok := queuedSingleShotAnswer(received); ok {
			return finishReport(result)
		}
		timer := time.NewTimer(singleShotReceiptGrace)
		defer timer.Stop()
		select {
		case result := <-received:
			return finishReport(result)
		case <-timer.C:
			return finishQueuedOrStop()
		case <-ctx.Done():
			observeCancel()
			if result, ok := queuedSingleShotAnswer(received); ok {
				return finishReport(result)
			}
			return finishQueuedOrStop()
		}
	}
	select {
	case result := <-received:
		return finishReport(result)
	case <-watchdog.C:
		return finishAfterCutoff()
	case <-ctx.Done():
		observeCancel()
		if result, ok := queuedSingleShotAnswer(received); ok {
			return finishReport(result)
		}
		if !cancellationPrecedes(time.Time{}) {
			return finishQueuedOrStop()
		}
		// A live worker can acknowledge cancellation, but a stalled
		// worker cannot defer the earlier cancellation or the cutoff.
		timer := time.NewTimer(50 * time.Millisecond)
		defer timer.Stop()
		select {
		case result := <-received:
			return finishReport(result)
		case <-watchdog.C:
			return finishQueuedOrStop()
		case <-timer.C:
			return finishQueuedOrStop()
		}
	}

}

// Once either host goroutine has observed cancellation, the outer hard
// timer must not discard that earlier cause. A truly earlier received
// terminal report still wins. All stamps here use the same monotonic clock.
func singleShotCancelPrecedes(canceledAt *time.Time, cutoff, terminalAt time.Time) bool {
	return canceledAt != nil && canceledAt.Before(cutoff) &&
		(terminalAt.IsZero() || !terminalAt.Before(*canceledAt))
}

// A real worker stop and an outer cancellation can both predate report
// receipt and the outer deadline. Prefer the earlier proven causal event,
// not which goroutine happened to deliver the final reap report first.
func singleShotCancelOverridesWorker(cancelTick int64, r singleShotReport) bool {
	if r.Stop == "" || r.Stop == singleShotCanceled {
		return true
	}
	if r.Stop == singleShotStartFailed {
		return false
	}
	return cancelTick > 0 && r.StopTick > 0 && cancelTick < r.StopTick
}

// RunSingleShotWorker is the private same-binary worker entry point. It has
// no credentials of its own and executes only one inherited payload with a
// matching durable admission for its actual parent and PID. Its report fd is never
// inherited by the executor.
func RunSingleShotWorker(args []string) (code int, handled bool) {
	if len(args) == 0 || args[0] != singleShotWorkerArg {
		return 0, false
	}
	if os.Getenv(proc.ManagedExecutorEnv) != "" {
		return 2, true
	}
	control, report, group, closeGroup, ok := singleShotWorkerHandles(args[1:])
	if !ok {
		return 2, true
	}
	defer closeGroup()
	defer control.Close()
	defer report.Close()
	for _, f := range []*os.File{control, report} {
		st, err := f.Stat()
		if err != nil || st.Mode()&os.ModeNamedPipe == 0 {
			return 2, true
		}
		if err := markSingleShotCloseOnExec(f); err != nil {
			return 2, true
		}
	}
	dec := json.NewDecoder(io.LimitReader(control, 64<<20))
	var req singleShotCommand
	if err := dec.Decode(&req); err != nil || req.Gate != singleShotWorkerGate ||
		req.Limit <= 0 || req.HardCutoff.IsZero() || !filepath.IsAbs(req.Home) || req.Attempt == "" ||
		req.OwnerPID != os.Getppid() || !filepath.IsAbs(req.Path) || !filepath.IsAbs(req.Worktree) || len(req.Args) == 0 {
		return 2, true
	}
	controlClosed := make(chan struct{})
	go func() {
		var b [1]byte
		_, _ = control.Read(b[:])
		close(controlClosed)
	}()
	parentGroup, err := singleShotParentGroup(req.OwnerPID)
	if err != nil {
		return 2, true
	}
	dbPath := filepath.Join(req.Home, "cardex.db")
	info, err := os.Lstat(dbPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return 2, true
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return 2, true
	}
	allowed, err := db.ClaimSingleShotSupervisor(context.Background(), req.Attempt, req.OwnerPID, os.Getpid(), req.Limit, time.Now())
	closeErr := db.Close()
	if err != nil || closeErr != nil || !allowed || os.Getppid() != req.OwnerPID {
		return 2, true
	}
	r := workerSingleShot(req, parentGroup, group, controlClosed)
	if err := json.NewEncoder(report).Encode(r); err != nil {
		return 2, true
	}
	return 0, true
}

func workerSingleShot(req singleShotCommand, parentGroup, group int, controlClosed <-chan struct{}) singleShotReport {
	cmd := &exec.Cmd{
		Path: req.Path, Args: req.Args, Dir: req.Worktree,
		Env:   append(proc.ExecutorEnv(req.Env), proc.ManagedExecutorEnv+"=1"),
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	}
	// Unix inherits the worker-led group; Windows binds a dedicated Job at creation.
	if group == 0 {
		group = os.Getpid()
	}
	r := singleShotReport{}
	markStop := func(cause string) {
		if r.Stop == "" {
			r.Stop = cause
			r.StopTick = singleShotMonotonicTick()
		}
	}
	select {
	case <-controlClosed:
		markStop(singleShotCanceled)
		r.GroupGone = true // no process was started
		return r
	default:
	}
	start := time.Now()
	// The host independently enforces an unextended monotonic cutoff
	// from gate release. Leave a small bounded margin for the ordinary
	// worker to reap its child and write an authentic exit receipt.
	remaining := min(req.Limit, req.HardCutoff.Sub(start.Round(0)))
	remaining -= min(20*time.Millisecond, req.Limit/10)
	if remaining <= 0 {
		markStop(singleShotDeadline)
		r.GroupGone = true
		return r
	}
	cutoff := start.Add(remaining)
	canStart := func() string {
		select {
		case <-controlClosed:
			if time.Now().Before(cutoff) {
				return singleShotCanceled
			}
		default:
		}
		if !time.Now().Before(cutoff) {
			return singleShotDeadline
		}
		return ""
	}
	waitForExit, stop, err := startSingleShotExecutor(cmd, group, canStart)
	if waitForExit == nil {
		if stop == "" {
			stop = singleShotStartFailed
		}
		markStop(stop)
		if err != nil {
			r.Diagnostic = err.Error()
		}
		r.GroupGone = singleShotNoStartClean(group)
		return r
	}
	r.Started = true
	timer := time.NewTimer(time.Until(cutoff))
	defer timer.Stop()
	wait := make(chan singleShotExitResult, 1)
	go func() { wait <- waitForExit() }()

	var exitDone bool
	record := func(v singleShotExitResult) {
		exitDone = true
		wait = nil
		r.Exit = v.exit
		if v.err != nil {
			r.Diagnostic = v.err.Error()
		}
	}
	leftGroup := false
	leave := func() bool {
		if leftGroup {
			return true
		}
		if err := leaveSingleShotGroup(req.OwnerPID, parentGroup); err != nil {
			// A vanished owner means there's no receipt recipient. Stop
			// the group, including this supervisor, while its ID is ours.
			killSingleShotOwnGroup()
			markStop(singleShotHostFailure)
			r.Diagnostic = err.Error()
			return false
		}
		leftGroup = true
		return true
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		now := time.Now()
		select {
		case <-controlClosed:
			if now.Before(cutoff) {
				markStop(singleShotCanceled)
			}
		default:
		}
		if r.Stop == "" && !now.Before(cutoff) {
			markStop(singleShotDeadline)
		}
		if exitDone && !leave() {
			return r
		}
		if exitDone && !singleShotOwnedGroupAlive(group) {
			r.GroupGone, r.Elapsed = true, now.Sub(start)
			if r.Stop == "" && r.Diagnostic != "" {
				markStop(singleShotHostFailure)
			}
			return r
		}
		if r.Stop != "" {
			break
		}
		select {
		case v := <-wait:
			record(v)
		case <-controlClosed:
			if time.Now().Before(cutoff) {
				markStop(singleShotCanceled)
			}
		case <-timer.C:
			markStop(singleShotDeadline)
		case <-tick.C:
		}
		if r.Stop != "" {
			break
		}
	}
	if !leave() {
		return r
	}
	// The Unix worker PID or Windows Job handle still pins the group.
	killSingleShotOwnedGroup(group)
	// Keep report bounded even if a platform fails to reap; lack of proof
	// must not permit acceptance.
	settle := time.NewTimer(3 * time.Second)
	defer settle.Stop()
	for {
		if exitDone && !singleShotOwnedGroupAlive(group) {
			r.GroupGone = true
			break
		}
		select {
		case v := <-wait:
			record(v)
		case <-tick.C:
		case <-settle.C:
			r.Diagnostic = "protected spike executor group could not be reaped"
			r.Elapsed = time.Since(start)
			return r
		}
	}
	r.Elapsed = time.Since(start)
	return r
}

type singleShotExitResult struct {
	exit *int
	err  error
}
