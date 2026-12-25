package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

const procIdentitySleepEnv = "CARDEX_TEST_PROC_IDENTITY_SLEEP"

func TestProcIdentitySleepHelper(t *testing.T) {
	if os.Getenv(procIdentitySleepEnv) != "1" {
		return
	}
	time.Sleep(time.Hour)
}

type testSleeper struct {
	pid  int
	done <-chan struct{}
}

func startProcIdentitySleeper(t *testing.T) testSleeper {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcIdentitySleepHelper$")
	cmd.Env = append(os.Environ(), procIdentitySleepEnv+"=1")
	proc.NewGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleeper helper: %v", err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		if pid > 1 {
			_ = SignalGroup(pid, syscall.SIGKILL)
			_ = SignalProcess(pid, syscall.SIGKILL)
		}
		<-done
	})
	return testSleeper{pid: pid, done: done}
}

func seedProcIdentityAttempt(t *testing.T, id string, pid int, started time.Time) (string, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := model.Project{ID: "p1", RepoPath: filepath.Join(home, "repo")}
	if err := db.CreateProject(ctx, &p); err != nil {
		t.Fatal(err)
	}
	o := model.Objective{ID: "o1", Project: p.ID, Title: "o1", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	c := model.Card{ID: "c1", Objective: o.ID, Kind: model.KindDev, Status: model.CardRunning, Title: "c1"}
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{
		ID:        id,
		Card:      c.ID,
		Route:     model.Route{Channel: "ch1", Model: "fake"},
		PID:       pid,
		StartedAt: started,
		Worktree:  filepath.Join(home, "work"),
	}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	dir := roots.AttemptDir(home, a.ID, a.PromptPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return home, db, dir
}

func TestCaptureProcessIdentityNative(t *testing.T) {
	self1, err := captureProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatalf("capture self identity: %v", err)
	}
	self2, err := captureProcessIdentity(os.Getpid())
	if err != nil {
		t.Fatalf("capture self identity second call: %v", err)
	}
	if self1.PID != os.Getpid() || self1.StartID == "" || self1 != self2 {
		t.Fatalf("unstable self identity: %+v vs %+v", self1, self2)
	}

	child := startProcIdentitySleeper(t)
	childID, err := captureProcessIdentity(child.pid)
	if err != nil {
		t.Fatalf("capture child identity: %v", err)
	}
	if status, cur, err := verifyProcessIdentity(childID); err != nil || status != identityMatch || cur != childID.StartID {
		t.Fatalf("verify live child: status=%v cur=%q err=%v", status, cur, err)
	}

	_ = SignalGroup(child.pid, syscall.SIGKILL)
	_ = SignalProcess(child.pid, syscall.SIGKILL)
	<-child.done

	if status, _, err := verifyProcessIdentity(childID); err != nil || status != identityExited {
		t.Fatalf("verify exited child: status=%v err=%v", status, err)
	}
	if _, err := captureProcessIdentity(0); !errors.Is(err, errProcessNotFound) {
		t.Fatalf("pid 0: want errProcessNotFound, got %v", err)
	}
	if _, err := captureProcessIdentity(1); !errors.Is(err, errProcessNotFound) {
		t.Fatalf("pid 1: want errProcessNotFound, got %v", err)
	}
}

func TestParseLinuxProcStatStartTime(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    uint64
		wantErr bool
	}{
		{
			name:  "standard",
			input: "1234 (cardex) S 1 1234 1234 0 -1 4194304 100 0 0 0 10 5 0 0 20 0 4 0 987654321 1000 100\n",
			want:  987654321,
		},
		{
			name:  "comm with spaces and parens",
			input: "42 (my (weird) proc name) R 1 42 42 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 123456789012 0 0",
			want:  123456789012,
		},
		{
			name:    "missing paren",
			input:   "1234 cardex S 1 2 3",
			wantErr: true,
		},
		{
			name:    "too few fields",
			input:   "1234 (cardex) S 1 2 3 4 5",
			wantErr: true,
		},
		{
			name:    "non numeric starttime",
			input:   "1234 (cardex) S 1 1234 1234 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 notanumber 0 0",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseLinuxProcStatStartTime([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got %d", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProcessIdentityFilePersistenceAndPersistExecutorGroup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, executorIdentityName)

	if got, ok := loadRecordedIdentity(path, 1234); ok || got != nil {
		t.Fatalf("missing file: got (%+v, %v)", got, ok)
	}
	if err := os.WriteFile(path, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := loadRecordedIdentity(path, 1234); ok || got != nil {
		t.Fatalf("corrupt file: got (%+v, %v)", got, ok)
	}

	child := startProcIdentitySleeper(t)
	if err := persistExecutorGroup(dir, child.pid); err != nil {
		t.Fatalf("persistExecutorGroup: %v", err)
	}
	t.Cleanup(func() {
		_, rec := lookupTrackedExecutor(child.pid)
		forgetTrackedExecutor(child.pid, rec)
	})

	// executor.pgid must remain a plain integer for existing readers.
	rawPGID, err := os.ReadFile(filepath.Join(dir, executorGroupName))
	if err != nil {
		t.Fatal(err)
	}
	parsedPGID, err := strconv.Atoi(strings.TrimSpace(string(rawPGID)))
	if err != nil || parsedPGID != child.pid {
		t.Fatalf("executor.pgid = %q (err=%v), want %d", rawPGID, err, child.pid)
	}

	execRec, ok := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), child.pid)
	if !ok || execRec == nil || execRec.StartID == "" {
		t.Fatalf("executor.identity missing or empty: (%+v, %v)", execRec, ok)
	}
	if wrong, ok := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), child.pid+1); ok || wrong != nil {
		t.Fatalf("mismatched PID should not load: (%+v, %v)", wrong, ok)
	}

	hostRec, ok := loadRecordedIdentity(filepath.Join(dir, hostIdentityName), os.Getpid())
	if !ok || hostRec == nil || hostRec.StartID == "" {
		t.Fatalf("host.identity missing or empty: (%+v, %v)", hostRec, ok)
	}
}

func TestReconcileHostPIDRecycledReconcilesWithoutKill(t *testing.T) {
	unrelated := startProcIdentitySleeper(t)
	unrelatedPID := unrelated.pid
	home, db, dir := seedProcIdentityAttempt(t, "att-host-recycled", unrelatedPID, time.Now().UTC().Add(-time.Hour))

	// Record a different start identity for unrelatedPID to simulate PID reuse.
	if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), processIdentity{
		PID:     unrelatedPID,
		StartID: "simulated-previous-host:1",
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var killSignals []int
	prevKill := signalKill
	signalKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			mu.Lock()
			killSignals = append(killSignals, pid)
			mu.Unlock()
		}
		return prevKill(pid, sig)
	}
	t.Cleanup(func() { signalKill = prevKill })

	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatalf("ReconcileWithStore: %v", err)
	}

	mu.Lock()
	gotKills := append([]int(nil), killSignals...)
	mu.Unlock()
	if len(gotKills) != 0 {
		t.Fatalf("unexpected kill signals sent on recycled host PID: %v", gotKills)
	}
	if !processAlive(unrelatedPID) {
		t.Fatal("unrelated process holding recycled host PID was killed")
	}

	got, err := db.GetAttempt(context.Background(), "att-host-recycled")
	if err != nil {
		t.Fatal(err)
	}
	if LiveHost(got) || got.EndedAt.IsZero() {
		t.Fatalf("recycled host attempt was not reconciled as exited: %+v", got)
	}

	events, err := db.ListEvents(context.Background(), "attempt:att-host-recycled")
	if err != nil {
		t.Fatal(err)
	}
	var sawRecycled bool
	for _, ev := range events {
		if ev.Type != "host_lost" {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("unmarshal host_lost: %v", err)
		}
		if recycled, _ := payload["pid_recycled"].(bool); recycled {
			if diag, _ := payload["identity_diagnostic"].(string); strings.Contains(diag, "recycled") {
				sawRecycled = true
			}
		}
	}
	if !sawRecycled {
		t.Fatalf("expected host_lost with pid_recycled diagnostic, got events: %+v", events)
	}
}

func TestReconcileExecutorPGIDRecycledRefusesKillAndReconciles(t *testing.T) {
	unrelated := startProcIdentitySleeper(t)
	unrelatedPID := unrelated.pid
	// PID 1 is treated as dead by processAlive (not probed or signaled).
	home, db, dir := seedProcIdentityAttempt(t, "att-exec-recycled", 1, time.Now().UTC().Add(-time.Hour))

	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := persistGroupFile(filepath.Join(dir, executorGroupName), unrelatedPID); err != nil {
		t.Fatal(err)
	}
	if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
		PID:     unrelatedPID,
		StartID: "simulated-previous-executor:1",
	}); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var killSignals []int
	prevKill := signalKill
	signalKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			mu.Lock()
			killSignals = append(killSignals, pid)
			mu.Unlock()
		}
		return prevKill(pid, sig)
	}
	t.Cleanup(func() { signalKill = prevKill })

	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatalf("ReconcileWithStore: %v", err)
	}

	mu.Lock()
	gotKills := append([]int(nil), killSignals...)
	mu.Unlock()
	if len(gotKills) != 0 {
		t.Fatalf("unexpected kill signals sent to recycled executor PGID: %v", gotKills)
	}
	if !processGroupAlive(unrelatedPID) {
		t.Fatal("unrelated process holding recycled executor PGID was killed")
	}

	got, err := db.GetAttempt(context.Background(), "att-exec-recycled")
	if err != nil {
		t.Fatal(err)
	}
	if LiveHost(got) || got.EndedAt.IsZero() {
		t.Fatalf("attempt with recycled executor PGID was not reconciled: %+v", got)
	}

	events, err := db.ListEvents(context.Background(), "attempt:att-exec-recycled")
	if err != nil {
		t.Fatal(err)
	}
	var sawRefused, sawLost bool
	for _, ev := range events {
		switch ev.Type {
		case "deadline_kill_refused":
			var payload map[string]any
			if err := json.Unmarshal(ev.Data, &payload); err != nil {
				t.Fatalf("unmarshal deadline_kill_refused: %v", err)
			}
			if reason, _ := payload["reason"].(string); reason == "pid_recycled" {
				sawRefused = true
			}
		case "host_lost":
			sawLost = true
		}
	}
	if !sawRefused || !sawLost {
		t.Fatalf("want deadline_kill_refused and host_lost events, got: %+v", events)
	}
}

func TestReconcileMatchingIdentityKeepsLiveAndReapsExpiredExecutor(t *testing.T) {
	t.Run("matching host stays alive", func(t *testing.T) {
		liveHost := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-host-match", liveHost.pid, time.Now().UTC().Add(-time.Hour))
		hostID, err := captureProcessIdentity(liveHost.pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), hostID); err != nil {
			t.Fatal(err)
		}

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		got, err := db.GetAttempt(context.Background(), "att-host-match")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("live host with matching identity was wrongly reconciled: %+v", got)
		}
	})

	t.Run("matching executor respects deadline then reaps", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-exec-match", 1, time.Now().UTC().Add(-time.Minute))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		execID, err := captureProcessIdentity(execProc.pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), execID); err != nil {
			t.Fatal(err)
		}

		// Before deadline: matching executor must remain alive and attempt open.
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore before deadline: %v", err)
		}
		got, err := db.GetAttempt(context.Background(), "att-exec-match")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !processGroupAlive(execProc.pid) {
			t.Fatalf("matching executor killed before deadline: attempt=%+v alive=%v", got, processGroupAlive(execProc.pid))
		}

		// After deadline: matching executor must be killed and attempt reconciled.
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore after deadline: %v", err)
		}
		<-execProc.done
		if processGroupAlive(execProc.pid) {
			t.Fatal("matching executor still alive after deadline reap")
		}
		got, err = db.GetAttempt(context.Background(), "att-exec-match")
		if err != nil {
			t.Fatal(err)
		}
		if LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("attempt not reconciled after reaping matching executor: %+v", got)
		}
	})
}

func TestDeadlineVerificationRefusesRecycledAndPermitsMatching(t *testing.T) {
	t.Run("recycled PID refused with diagnostic", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		dir := t.TempDir()

		var mu sync.Mutex
		var killSignals []int
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				mu.Lock()
				killSignals = append(killSignals, target)
				mu.Unlock()
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		var refusedDiag string
		recorded := &processIdentity{PID: pid, StartID: "stale-executor:1"}
		stop, killed, fired := armGroupWithIdentity(context.Background(), pid, recorded, 20*time.Millisecond, nil, func(diag string) {
			refusedDiag = diag
			recordDeadlineKillRefusal(dir, pid, diag)
		})
		defer stop()

		select {
		case <-killed:
		case <-time.After(3 * time.Second):
			t.Fatal("deadline did not fire")
		}
		if !fired.Load() {
			t.Fatal("deadline fired flag not set")
		}
		if !strings.Contains(refusedDiag, "recycled") {
			t.Fatalf("expected recycled diagnostic, got %q", refusedDiag)
		}
		logBytes, err := os.ReadFile(filepath.Join(dir, deadlineRefusedLogName))
		if err != nil || !strings.Contains(string(logBytes), "recycled") {
			t.Fatalf("deadline refusal log = %q, err = %v", string(logBytes), err)
		}

		mu.Lock()
		gotKills := append([]int(nil), killSignals...)
		mu.Unlock()
		if len(gotKills) != 0 {
			t.Fatalf("unexpected kill signals sent on recycled PID: %v", gotKills)
		}
		if !processGroupAlive(pid) {
			t.Fatal("unrelated process holding recycled PID was killed by deadline")
		}
	})

	t.Run("matching PID killed on deadline", func(t *testing.T) {
		target := startProcIdentitySleeper(t)
		pid := target.pid

		stop, killed, fired := armGroup(context.Background(), pid, 20*time.Millisecond, nil)
		defer stop()

		select {
		case <-killed:
		case <-time.After(3 * time.Second):
			t.Fatal("deadline did not fire")
		}
		if !fired.Load() {
			t.Fatal("deadline fired flag not set")
		}
		<-target.done
		if !waitGroupGone(pid, 3*time.Second) {
			t.Fatal("matching executor group still alive after deadline")
		}
		_, rec := lookupTrackedExecutor(pid)
		forgetTrackedExecutor(pid, rec)
	})

	t.Run("unverifiable identity fails closed", func(t *testing.T) {
		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", syscall.EPERM }
		t.Cleanup(func() { readProcessStartID = prevRead })

		var calls int
		prevKill := signalKill
		signalKill = func(int, syscall.Signal) error {
			calls++
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		killed, diag := killGroupVerified(99999, &processIdentity{PID: 99999, StartID: "prev:1"})
		if killed {
			t.Fatal("expected unverifiable identity to refuse kill")
		}
		if !strings.Contains(diag, "could not verify start identity") {
			t.Fatalf("unexpected diagnostic: %q", diag)
		}
		if calls != 0 {
			t.Fatalf("expected 0 signal calls, got %d", calls)
		}
	})

	t.Run("exited leader with live orphan group signals group only", func(t *testing.T) {
		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", errProcessNotFound }
		t.Cleanup(func() { readProcessStartID = prevRead })

		var sigKills []int
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig == 0 && pid == -99999 {
				return nil
			}
			if sig != 0 {
				sigKills = append(sigKills, pid)
			}
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		killed, diag := killGroupVerified(99999, &processIdentity{PID: 99999, StartID: "prev:1"})
		if !killed || diag != "" {
			t.Fatalf("want killed=true diag='', got killed=%v diag=%q", killed, diag)
		}
		if len(sigKills) != 1 || sigKills[0] != -99999 {
			t.Fatalf("want single group SIGKILL to -99999, got %v", sigKills)
		}
	})
}

func TestLegacyAttemptWithoutIdentityFallback(t *testing.T) {
	t.Run("legacy live host without host.identity stays alive", func(t *testing.T) {
		liveHost := startProcIdentitySleeper(t)
		home, db, _ := seedProcIdentityAttempt(t, "att-legacy-host", liveHost.pid, time.Now().UTC().Add(-time.Hour))

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		got, err := db.GetAttempt(context.Background(), "att-legacy-host")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("legacy live host reconciled prematurely: %+v", got)
		}
	})

	t.Run("legacy executor without executor.identity falls back cleanly", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-legacy-exec", 1, time.Now().UTC().Add(-time.Minute))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}

		// Before deadline: stays alive.
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore before deadline: %v", err)
		}
		if !processGroupAlive(execProc.pid) {
			t.Fatal("legacy executor killed before deadline")
		}

		// After deadline: falls back to raw killGroup and reconciles.
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore after deadline: %v", err)
		}
		<-execProc.done
		if processGroupAlive(execProc.pid) {
			t.Fatal("legacy executor still alive after deadline reap")
		}
		got, err := db.GetAttempt(context.Background(), "att-legacy-exec")
		if err != nil {
			t.Fatal(err)
		}
		if LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("legacy attempt not reconciled: %+v", got)
		}
	})

	t.Run("killGroupVerified nil recorded falls back to killGroup", func(t *testing.T) {
		var sigKills []int
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				sigKills = append(sigKills, pid)
			}
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		killed, diag := killGroupVerified(88888, nil)
		if !killed || diag != "" {
			t.Fatalf("got (%v, %q), want (true, '')", killed, diag)
		}
		if len(sigKills) != 2 || sigKills[0] != -88888 || sigKills[1] != 88888 {
			t.Fatalf("unexpected fallback signals: %v", sigKills)
		}
	})
}
