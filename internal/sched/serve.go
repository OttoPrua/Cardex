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
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			cancel()
		}
	}()
	runner := New(home)
	runner.bindStore(db)
	stopBackup := startBackupScheduleWithStore(runCtx, home, db, now)
	stopJobs := startNativeSchedulesWithStore(runCtx, home, db)
	stopLifecycle := startLifecycleWorker(runCtx, db, wake)

	// Graceful shutdown order: stop Tick -> Shutdown HTTP (wait in-flight) ->
	// stop background workers (Backup / NativeSchedule / Lifecycle) -> db.Close().
	if w := serveWriter(ctx); w != nil {
		fmt.Fprintf(w, "serve listening %s\n", ln.Addr())
	}
	tickErr := serveTicks(runCtx, runner, now, wait, os.Stderr)
	cancel()
	shut, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = srv.Shutdown(shut)
	shutCancel()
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
	var n uint64
	var failed, writeFailed, degraded bool
	var next, nextProgress time.Time
	var history tickHistory
	var busy bool
	var tickStart, lastBeat time.Time
	var mu sync.Mutex
	w := serveWriter(ctx)
	interval := serveHeartbeat
	if runner != nil && runner.heartbeatEvery > 0 {
		interval = runner.heartbeatEvery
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
		lastBeat = time.Now()
	}
	loopCtx, stopLoop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				mu.Lock()
				// Fast ticks finish before the interval, so they keep the
				// idle cadence. A tick that is still running emits the same
				// heartbeat line the watchdog already watches.
				if busy && !tickStart.IsZero() && time.Since(tickStart) >= interval && time.Since(lastBeat) >= interval {
					writeRecordLocked("heartbeat", " busy=1"+history.summary())
					next = now().Add(serveHeartbeat)
					lastBeat = time.Now()
				}
				mu.Unlock()
			}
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
		tickStart = time.Now()
		// Short ticks keep the normal idle cadence, even with active objectives.
		start := now()
		nextProgress = start.Add(serveAdvanceHeartbeat)
		reporter.mark, reporter.timing = start, tickTiming{}
		mu.Unlock()
		err := runner.Tick(ctx)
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
			lastBeat = time.Now()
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
