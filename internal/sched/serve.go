package sched

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/board"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

type serveLogKey struct{}

// WithLog attaches the writer that Serve uses for its listening and operational log lines.
func WithLog(ctx context.Context, w io.Writer) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, serveLogKey{}, w)
}

func serveWriter(ctx context.Context) io.Writer {
	if ctx == nil {
		return nil
	}
	w, _ := ctx.Value(serveLogKey{}).(io.Writer)
	return w
}

// Serve loops Tick until ctx is cancelled and serves board.Handler on addr.
// A host process started by Tick is not killed when ctx is cancelled.
func Serve(ctx context.Context, home, addr string) error {
	return serve(ctx, home, addr, time.Now, waitServeTick)
}

func serve(ctx context.Context, home, addr string, now func() time.Time, wait func(context.Context) bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	db, err := serveOpenStore(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %s\n", err)
		return err
	}
	// Close the shared store last, after Tick, in-flight HTTP, and workers stop.
	defer db.Close()

	wake := make(chan struct{}, 1)
	db.SetLifecycleWake(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(home, "serve-addr"), []byte(ln.Addr().String()+"\n"), 0o644); err != nil {
		ln.Close()
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The board is read-only and unauthenticated; bounded timeouts keep a slow
	// or idle client from pinning connections when it is exposed beyond loopback.
	srv := &http.Server{
		Handler:           board.HandlerWithStore(home, db),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	serverErr := make(chan error, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			cancel()
		}
	}()
	runner := New(home)
	runner.bindStore(db)
	runner.enableAsyncChecks(runCtx, 4, 2)
	stopBackup := startBackupScheduleWithStore(runCtx, home, db, now)
	stopJobs := startNativeSchedulesWithStore(runCtx, home, db)
	stopLifecycle := startLifecycleWorker(runCtx, db, wake)

	// Graceful shutdown order: stop Tick -> drain acceptance -> Shutdown HTTP (wait in-flight) ->
	// stop background workers (Backup / NativeSchedule / Lifecycle) -> db.Close().
	if w := serveWriter(ctx); w != nil {
		fmt.Fprintf(w, "serve listening %s\n", ln.Addr())
	}
	tickErr := serveTicks(runCtx, runner, now, wait, os.Stderr)
	cancel()
	runner.shutdownAsyncChecks()
	shut, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = srv.Shutdown(shut)
	shutCancel()
	<-serverDone
	stopBackup()
	stopJobs()
	stopLifecycle()

	select {
	case err := <-serverErr:
		if err != nil {
			reportServeError(ctx, "http_server", err)
			return err
		}
	default:
	}
	return tickErr
}

// nextBusyHeartbeat is the next in-tick heartbeat.
// It is the last send plus one interval, and never earlier than the tick start,
// so a tick that begins after a missed check does not wait another full period.
// A tick that starts exactly on that boundary is already due. Skipping it would
// leave a long tick with no progress heartbeat silent for two intervals.
// A boundary that was just recorded has a later due time, so it is not emitted again.
func nextBusyHeartbeat(tickStart, lastBeat time.Time, interval time.Duration) time.Time {
	due := lastBeat.Add(interval)
	if due.After(tickStart) {
		return due
	}
	return tickStart
}

// waitUntilBeat reports whether due has been reached. A wake means the tick
// clock or the tick itself changed and the caller must recompute the deadline.
// False means ctx is done.
func waitUntilBeat(ctx context.Context, due time.Time, now func() time.Time, wake, extra <-chan struct{}) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if !now().Before(due) {
			return true
		}
		delay := due.Sub(now())
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-wake:
			timer.Stop()
			return true
		case <-extra:
			timer.Stop()
			return true
		case <-timer.C:
			return true
		}
	}
}

func waitServeTick(ctx context.Context) bool {
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func serveTicks(ctx context.Context, runner *Runner, now func() time.Time, wait func(context.Context) bool, diagnostics io.Writer) error {
	journal := serveJournal{home: runner.Home, maxSize: serveSegmentSize, maxFiles: serveSegments}
	var ledger progressLedger
	defer ledger.close()
	var n uint64
	var failed, writeFailed, degraded bool
	var next, nextProgress time.Time
	var history tickHistory
	var busy bool
	var tickStart, lastBeat time.Time
	var mu sync.Mutex
	w := serveWriter(ctx)
	interval := serveHeartbeat
	beatNow := time.Now
	var beatWake <-chan struct{}
	if runner != nil {
		if runner.heartbeatEvery > 0 {
			interval = runner.heartbeatEvery
		}
		if runner.heartbeatNow != nil {
			beatNow = runner.heartbeatNow
		}
		beatWake = runner.heartbeatWake
	}
	// Caller holds mu. Journal methods take their own lock.
	writeRecordLocked := func(event, fields string) {
		record := fmt.Sprintf("%s %s tick=%d%s\n", now().UTC().Format(time.RFC3339Nano), event, n, fields)
		if err := journal.append(record); err != nil {
			if !writeFailed {
				// Do not echo path names or caller-supplied strings.
				fmt.Fprintln(diagnostics, "serve-loop-v2: scheduler log write failed")
			}
			writeFailed = true
		} else {
			writeFailed = false
		}
		if w != nil {
			fmt.Fprintf(w, "serve loop %s", record)
		}
	}
	heartbeat := func(current time.Time) {
		mu.Lock()
		defer mu.Unlock()
		writeRecordLocked("heartbeat", history.summary())
		next = current.Add(serveHeartbeat)
		lastBeat = beatNow()
	}
	loopCtx, stopLoop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	resync := make(chan struct{}, 1)
	kick := func() {
		select {
		case resync <- struct{}{}:
		default:
		}
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			mu.Lock()
			armed := busy && !tickStart.IsZero()
			var due time.Time
			if armed {
				due = nextBusyHeartbeat(tickStart, lastBeat, interval)
			}
			mu.Unlock()
			if !armed {
				select {
				case <-loopCtx.Done():
					return
				case <-resync:
				}
				continue
			}
			// A tick that started after the last deadline is already due.
			// Waiting for the next global period would skip that whole tick.
			if !waitUntilBeat(loopCtx, due, beatNow, resync, beatWake) {
				return
			}
			mu.Lock()
			if busy && !tickStart.IsZero() {
				emitted := beatNow()
				due = nextBusyHeartbeat(tickStart, lastBeat, interval)
				if !emitted.Before(due) {
					lastBeat = emitted
					writeRecordLocked("heartbeat", " busy=1"+history.summary())
					// next is read against now(), including the idle heartbeat
					// after the tick. Stay on that clock, not the beat clock.
					next = now().Add(serveHeartbeat)
				}
			}
			mu.Unlock()
		}
	}()
	defer func() {
		stopLoop()
		wg.Wait()
		journal.close()
	}()
	heartbeat(now()) // tick 0, before the first sweep
	faults := make(serveFaultLimiter)
	reporter := &serveReporter{
		now: now,
		event: func(event string) {
			mu.Lock()
			defer mu.Unlock()
			writeRecordLocked(event, "")
		},
		progress: func() {
			if current := now(); !current.Before(nextProgress) {
				heartbeat(current)
				nextProgress = current.Add(serveAdvanceHeartbeat)
			}
		},
		fault: func(fault serveFault) {
			mu.Lock()
			defer mu.Unlock()
			// Suppression is about output, not health: an unchanged fault still
			// keeps the scheduler degraded on an otherwise quiet round.
			failed = true
			if faults.allow(now(), fault) {
				writeRecordLocked("error step="+fault.stage, "")
			}
			if !degraded {
				writeRecordLocked("transition state=degraded", "")
				degraded = true
			}
		},
	}
	ctx = context.WithValue(ctx, serveEventKey{}, reporter)
	for ctx.Err() == nil {
		mu.Lock()
		n++
		failed = false
		busy = true
		tickStart = beatNow()
		kick()
		// Short ticks keep the normal idle cadence, even with active objectives.
		start := now()
		nextProgress = start.Add(serveAdvanceHeartbeat)
		reporter.mark, reporter.timing = start, tickTiming{}
		mu.Unlock()
		err := runner.Tick(ctx)
		if ctx.Err() == nil {
			if syncErr := ledger.syncProgressLedger(ctx, runner.boundDB, runner.Home); syncErr != nil && ctx.Err() == nil {
				mu.Lock()
				// Temporary filenames can vary on every retry. Limit the entire
				// stage without logging paths or changing scheduler health.
				if faults.allow(now(), serveFault{stage: "progress_ledger"}) {
					writeRecordLocked("warning", " progress_ledger=sync_failed")
				}
				mu.Unlock()
			}
		}
		mu.Lock()
		busy = false
		stopped := ctx.Err() != nil
		elapsed := now().Sub(start)
		// Fast ticks can finish within one clock interval. Dropping those
		// zero-duration samples would bias the percentiles upward.
		if !stopped && elapsed >= 0 {
			reporter.timing[tickTotal] = elapsed
			history.add(reporter.timing)
			if elapsed >= serveSlowTick {
				writeRecordLocked("slow_tick", reporter.timing.breakdown())
			}
		}
		alreadyFailed := failed
		mu.Unlock()
		if stopped {
			break
		}
		if err != nil && !alreadyFailed {
			reportServeError(ctx, "tick", err)
		}
		mu.Lock()
		if !failed && degraded {
			writeRecordLocked("transition state=healthy", "")
			degraded = false
		}
		if current := now(); !current.Before(next) {
			writeRecordLocked("heartbeat", history.summary())
			next = current.Add(serveHeartbeat)
			lastBeat = beatNow()
		}
		mu.Unlock()
		if !wait(ctx) {
			break
		}
	}
	return nil
}

// serveStartup checks config.json before opening the database so corrupt
// configuration cannot bypass backup protection during migration.
func serveStartup(home string) error {
	db, err := serveOpenStore(home)
	if err != nil {
		return err
	}
	return db.Close()
}

func serveOpenStore(home string) (*store.Store, error) {
	if _, err := roots.LoadChecked(home); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	return db, nil
}

func startLifecycleWorker(ctx context.Context, db *store.Store, wake <-chan struct{}) func() {
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = notify.RunLifecycleWorker(runCtx, db, wake)
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

const serveBackupCheckInterval = 10 * time.Minute

func startBackupSchedule(ctx context.Context, home string, now func() time.Time) func() {
	return startBackupScheduleWithStore(ctx, home, nil, now)
}

func startBackupScheduleWithStore(ctx context.Context, home string, shared *store.Store, now func() time.Time) func() {
	if now == nil {
		now = time.Now
	}
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runBackupCheck := func() {
			db := shared
			owned := false
			if db == nil {
				var err error
				db, err = store.Open(filepath.Join(home, "cardex.db"))
				if err != nil {
					logBackupDegraded(runCtx, err)
					return
				}
				owned = true
			}
			_, err := db.BackupIfDue(runCtx, now())
			if owned {
				_ = db.Close()
			}
			if err != nil && runCtx.Err() == nil {
				logBackupDegraded(runCtx, err)
			}
		}
		runBackupCheck()
		ticker := time.NewTicker(serveBackupCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				runBackupCheck()
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

func logBackupDegraded(ctx context.Context, err error) {
	line := fmt.Sprintf("serve backup state=degraded err=%v\n", err)
	if w := serveWriter(ctx); w != nil {
		fmt.Fprint(w, line)
	} else {
		fmt.Fprint(os.Stderr, line)
	}
}
