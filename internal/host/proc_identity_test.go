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
	"sync/atomic"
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
	proc *os.Process
	done <-chan struct{}
	once *sync.Once
}

func (s testSleeper) kill() {
	s.once.Do(func() {
		select {
		case <-s.done:
			// Already exited and reaped; never signal by numeric PID.
			return
		default:
		}
		if s.proc != nil {
			_ = stopDirectProcess(s.proc)
		}
		<-s.done
	})
}

func startProcIdentitySleeperCommand(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcIdentitySleepHelper$")
	cmd.Env = append(os.Environ(), procIdentitySleepEnv+"=1")
	proc.NewGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleeper helper: %v", err)
	}
	return cmd
}

func startProcIdentitySleeper(t *testing.T) testSleeper {
	t.Helper()
	cmd := startProcIdentitySleeperCommand(t)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	s := testSleeper{
		pid:  cmd.Process.Pid,
		proc: cmd.Process,
		done: done,
		once: &sync.Once{},
	}
	t.Cleanup(s.kill)
	return s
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

type attemptResourceMarkers struct {
	browserPGID   string
	browserMarker string
	scratchRecord string
	scratchMarker string
}

func seedAttemptResources(t *testing.T, home, attemptID, attemptDir string) attemptResourceMarkers {
	t.Helper()
	browserProfile := filepath.Join(attemptDir, browserDirName, "profile")
	if err := os.MkdirAll(browserProfile, 0o755); err != nil {
		t.Fatal(err)
	}
	browserMarker := filepath.Join(browserProfile, "keep.txt")
	if err := os.WriteFile(browserMarker, []byte("browser-live"), 0o644); err != nil {
		t.Fatal(err)
	}
	browserPGID := filepath.Join(attemptDir, browserGroupName)
	if err := os.WriteFile(browserPGID, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratchDir := filepath.Join(home, "cardex-"+attemptID+"-scratch")
	if err := os.MkdirAll(scratchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scratchMarker := filepath.Join(scratchDir, "keep.txt")
	if err := os.WriteFile(scratchMarker, []byte("scratch-live"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := recordRunScratch(attemptDir, scratchDir); err != nil {
		t.Fatal(err)
	}
	return attemptResourceMarkers{
		browserPGID:   browserPGID,
		browserMarker: browserMarker,
		scratchRecord: filepath.Join(attemptDir, scratchRecord),
		scratchMarker: scratchMarker,
	}
}

func assertResourcesPreserved(t *testing.T, m attemptResourceMarkers) {
	t.Helper()
	for name, p := range map[string]string{
		"browser.pgid":   m.browserPGID,
		"browser marker": m.browserMarker,
		"scratch record": m.scratchRecord,
		"scratch marker": m.scratchMarker,
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s (%s) to be preserved, got err: %v", name, p, err)
		}
	}
}

func assertResourcesCleaned(t *testing.T, m attemptResourceMarkers) {
	t.Helper()
	for name, p := range map[string]string{
		"browser.pgid":   m.browserPGID,
		"browser marker": m.browserMarker,
		"scratch record": m.scratchRecord,
		"scratch marker": m.scratchMarker,
	} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s (%s) to be cleaned up, stat err: %v", name, p, err)
		}
	}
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

	child.kill()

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

func TestParseLinuxProcStatStartTimeAndBootInstance(t *testing.T) {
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

	bootA, err := parseLinuxBootID([]byte("550e8400-e29b-41d4-a716-446655440000\n"))
	if err != nil || bootA != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("parseLinuxBootID bootA = (%q, %v)", bootA, err)
	}
	bootB, err := parseLinuxBootID([]byte("660e8400-e29b-41d4-a716-446655440001\n"))
	if err != nil || bootB != "660e8400-e29b-41d4-a716-446655440001" {
		t.Fatalf("parseLinuxBootID bootB = (%q, %v)", bootB, err)
	}
	if _, err := parseLinuxBootID([]byte("   \n")); err == nil {
		t.Fatal("expected error for empty boot_id")
	}
	if _, err := parseLinuxBootID([]byte("bad:boot\n")); err == nil {
		t.Fatal("expected error for boot_id with colon")
	}

	btime, err := parseLinuxProcStatBtime([]byte("cpu 1 2 3\nbtime 1766620000\nprocesses 42\n"))
	if err != nil || btime != 1766620000 {
		t.Fatalf("parseLinuxProcStatBtime = (%d, %v)", btime, err)
	}
	if _, err := parseLinuxProcStatBtime([]byte("cpu 1 2 3\n")); err == nil {
		t.Fatal("expected error for missing btime")
	}

	// Same PID and identical field-22 ticks across two Linux boots must NOT match.
	const sameTicks uint64 = 987654321
	idBootA, err := formatLinuxProcessStartID(bootA, sameTicks)
	if err != nil {
		t.Fatal(err)
	}
	idBootB, err := formatLinuxProcessStartID(bootB, sameTicks)
	if err != nil {
		t.Fatal(err)
	}
	if idBootA == idBootB {
		t.Fatalf("cross-boot Linux start IDs collided: %q == %q", idBootA, idBootB)
	}

	unrelated := startProcIdentitySleeper(t)
	prevRead := readProcessStartID
	readProcessStartID = func(pid int) (string, error) {
		if pid == unrelated.pid {
			return idBootB, nil
		}
		return "", errProcessNotFound
	}
	t.Cleanup(func() { readProcessStartID = prevRead })

	// Direct verifyProcessIdentity must report mismatch across boot instances.
	recordedPreReboot := processIdentity{PID: unrelated.pid, StartID: idBootA}
	status, cur, err := verifyProcessIdentity(recordedPreReboot)
	if err != nil || status != identityMismatch || cur != idBootB {
		t.Fatalf("cross-boot verifyProcessIdentity = (%v, %q, %v), want mismatch with %q", status, cur, err, idBootB)
	}

	// Reconcile with a pre-reboot Linux host identity must treat the post-reboot
	// process (same PID and same ticks, different boot_id) as recycled without killing it.
	home, db, dir := seedProcIdentityAttempt(t, "att-linux-cross-boot", unrelated.pid, time.Now().UTC().Add(-time.Hour))
	if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), recordedPreReboot); err != nil {
		t.Fatal(err)
	}
	var killCalls atomic.Int32
	prevKill := signalKill
	signalKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			killCalls.Add(1)
		}
		return prevKill(pid, sig)
	}
	t.Cleanup(func() { signalKill = prevKill })

	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatalf("ReconcileWithStore cross-boot: %v", err)
	}
	if killCalls.Load() != 0 {
		t.Fatalf("unexpected kill signals sent across Linux boot instances: %d", killCalls.Load())
	}
	if !processAlive(unrelated.pid) {
		t.Fatal("post-reboot process was killed")
	}
	got, err := db.GetAttempt(context.Background(), "att-linux-cross-boot")
	if err != nil {
		t.Fatal(err)
	}
	if LiveHost(got) || got.EndedAt.IsZero() {
		t.Fatalf("pre-reboot Linux attempt was not reconciled: %+v", got)
	}
}

func TestProcessIdentityFilePersistenceAndPersistExecutorGroup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, executorIdentityName)

	if got, state, _ := loadRecordedIdentity(path, 1234); state != identityFileMissing || got != nil {
		t.Fatalf("missing file: got (%+v, %v)", got, state)
	}
	if err := os.WriteFile(path, []byte("{corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, state, diag := loadRecordedIdentity(path, 1234); state != identityFileInvalid || got != nil || diag == "" {
		t.Fatalf("corrupt file: got (%+v, %v, %q), want identityFileInvalid", got, state, diag)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	// Capture failure for a new executor must fail BEFORE publishing executor.pgid.
	prevRead := readProcessStartID
	readProcessStartID = func(int) (string, error) { return "", errors.New("injected capture error") }
	_, err := persistExecutorGroup(dir, 54321)
	readProcessStartID = prevRead
	if err == nil {
		t.Fatal("persistExecutorGroup succeeded despite identity capture failure")
	}
	if _, statErr := os.Stat(filepath.Join(dir, executorGroupName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("executor.pgid was published despite identity capture failure (stat err=%v)", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, executorIdentityName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("executor.identity should not exist after capture failure (stat err=%v)", statErr)
	}

	child := startProcIdentitySleeper(t)
	hostPath := filepath.Join(dir, hostIdentityName)
	if err := persistHostIdentity(dir, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1_700_000_000, 0)
	if err := os.Chtimes(hostPath, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	executor, err := persistExecutorGroup(dir, child.pid)
	if err != nil {
		t.Fatalf("persistExecutorGroup: %v", err)
	}
	t.Cleanup(func() {
		child.kill()
		executor.release()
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

	execRec, state, _ := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), child.pid)
	if state != identityFileValid || execRec == nil || execRec.StartID == "" {
		t.Fatalf("executor.identity missing or invalid: (%+v, %v)", execRec, state)
	}
	if wrong, state, diag := loadRecordedIdentity(filepath.Join(dir, executorIdentityName), child.pid+1); state != identityFileInvalid || wrong != nil || !strings.Contains(diag, "pid mismatch") {
		t.Fatalf("mismatched PID should return identityFileInvalid: (%+v, %v, %q)", wrong, state, diag)
	}

	hostRec, state, _ := loadRecordedIdentity(hostPath, os.Getpid())
	if state != identityFileValid || hostRec == nil || hostRec.StartID == "" {
		t.Fatalf("host.identity missing or invalid: (%+v, %v)", hostRec, state)
	}
	if info, err := os.Stat(hostPath); err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("already-persisted host.identity was replaced: info=%v err=%v", info, err)
	}
}

func TestExecutorStartCaptureFailureHoldsResources(t *testing.T) {
	ctx := context.Background()
	const attemptID = "att-exec-start-unconfirmed"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC().Add(-time.Minute))
	markers := seedAttemptResources(t, home, attemptID, dir)
	if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	child := startProcIdentitySleeper(t)
	previousRead := readProcessStartID
	readProcessStartID = func(int) (string, error) { return "", syscall.EPERM }
	t.Cleanup(func() { readProcessStartID = previousRead })

	previousSignal := signalKill
	var signals int
	signalKill = func(pid int, sig syscall.Signal) error {
		if sig != 0 {
			signals++
			return syscall.EPERM
		}
		return previousSignal(pid, sig)
	}
	t.Cleanup(func() { signalKill = previousSignal })

	executor, err := persistExecutorGroup(dir, child.pid)
	if err == nil || !executor.abortStart(child.proc, err) {
		t.Fatalf("capture failure did not preserve group custody: %v", err)
	}
	select {
	case <-child.done:
	case <-time.After(3 * time.Second):
		t.Fatal("direct child was not stopped")
	}
	// Repeated scheduler passes must keep the attempt open and log one
	// event for this reason across passes.
	for i := 0; i < 3; i++ {
		if err := ReconcileWithStore(ctx, db, home); err != nil {
			t.Fatal(err)
		}
	}
	attempt, err := db.GetAttempt(ctx, attemptID)
	if err != nil || !LiveHost(attempt) || signals != 0 {
		t.Fatalf("lost custody or sent a numeric signal: attempt=%+v signals=%d err=%v", attempt, signals, err)
	}
	assertResourcesPreserved(t, markers)
	events, err := db.ListEventsLookup(ctx, store.EventLookup{Entity: "attempt:" + attemptID, Types: []string{"deadline_kill_refused"}})
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Data), "identity_missing") {
		t.Fatalf("want one identity_missing refusal: events=%+v err=%v", events, err)
	}
}

func TestHostLostBeforeExecutorStartRecordsHostIdentityEarly(t *testing.T) {
	t.Run("standard run publishes host.identity before executor starts", func(t *testing.T) {
		ctx := context.Background()
		home := t.TempDir()
		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ch := model.Channel{
			ID: "ch-early", Runner: model.RunnerFake, Health: model.HealthOK,
			Tier: model.TierT2, Family: "fake", Models: []string{"fake"},
		}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		p := model.Project{ID: "p-early", RepoPath: filepath.Join(home, "repo")}
		if err := db.CreateProject(ctx, &p); err != nil {
			t.Fatal(err)
		}
		o := model.Objective{ID: "o-early", Project: p.ID, Title: "o-early", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive}
		if err := db.CreateObjective(ctx, &o); err != nil {
			t.Fatal(err)
		}
		c := model.Card{ID: "c-early", Objective: o.ID, Kind: model.KindDev, Status: model.CardRunning, Title: "c-early"}
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{
			ID:         "att-std-early",
			Card:       c.ID,
			Route:      model.Route{Channel: ch.ID, Model: "fake"},
			PromptPath: filepath.Join(home, "missing-prompt.md"),
			Worktree:   filepath.Join(home, "work"),
		}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		dir := roots.AttemptDir(home, a.ID, a.PromptPath)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1m\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Standard run claims the attempt (publishing attempt.PID at run.go:405)
		// and then fails in openPrompt before any executor process is spawned.
		_ = run(ctx, home, a.ID)

		got, err := db.GetAttempt(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PID != os.Getpid() {
			t.Fatalf("attempt.PID = %d, want %d", got.PID, os.Getpid())
		}
		rec, state, diag := loadRecordedIdentity(filepath.Join(dir, hostIdentityName), os.Getpid())
		if state != identityFileValid || rec == nil || rec.StartID == "" {
			t.Fatalf("host.identity not persisted at standard host claim: (%+v, %v, %q)", rec, state, diag)
		}
		if _, statErr := os.Stat(filepath.Join(dir, executorGroupName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("executor.pgid should not exist before executor starts: %v", statErr)
		}
	})

	t.Run("strictClaim publishes host.identity before executor starts", func(t *testing.T) {
		ctx := context.Background()
		home := t.TempDir()
		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		seedStrictHostObjective(t, db)
		card := model.Card{ID: "strict-early", Objective: "strict-objective", Kind: model.KindDev, Status: model.CardRunning, StrictDeps: true}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{
			ID: "att-strict-early", Card: card.ID,
			Worktree: filepath.Join(home, "fixture"),
			Branch:   "cardex/strict-objective/c/strict-early", BaseCommit: "synthetic",
		}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		dir := roots.AttemptDir(home, a.ID, a.PromptPath)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}

		allowed, err := strictLaunchGateWithHostDir(ctx, db, &a, strictClaim, dir)
		if err != nil || !allowed {
			t.Fatalf("strictLaunchGateWithHostDir = (%v, %v)", allowed, err)
		}
		if a.PID != os.Getpid() {
			t.Fatalf("attempt.PID = %d, want %d", a.PID, os.Getpid())
		}
		rec, state, diag := loadRecordedIdentity(filepath.Join(dir, hostIdentityName), os.Getpid())
		if state != identityFileValid || rec == nil || rec.StartID == "" {
			t.Fatalf("host.identity not persisted at strictClaim: (%+v, %v, %q)", rec, state, diag)
		}
		if _, statErr := os.Stat(filepath.Join(dir, executorGroupName)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("executor.pgid should not exist before executor starts: %v", statErr)
		}
	})

	t.Run("host lost before executor starts reconciles recycled host PID and cleans prep resources", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-host-lost-pre-exec", unrelated.pid, time.Now().UTC().Add(-time.Hour))
		// Host recorded host.identity at PID-publish time, prepared browser and
		// scratch, then crashed BEFORE spawning any executor (no executor.pgid).
		if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), processIdentity{
			PID:     unrelated.pid,
			StartID: "crashed-prep-host:1",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-host-lost-pre-exec", dir)

		var killSignals atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killSignals.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killSignals.Load() != 0 {
			t.Fatalf("unexpected kill signals sent to recycled host PID: %d", killSignals.Load())
		}
		if !processAlive(unrelated.pid) {
			t.Fatal("unrelated process holding recycled host PID was killed")
		}
		got, err := db.GetAttempt(context.Background(), "att-host-lost-pre-exec")
		if err != nil {
			t.Fatal(err)
		}
		if LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("pre-executor lost host attempt was not reconciled: %+v", got)
		}
		assertResourcesCleaned(t, markers)
	})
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

func TestReconcilePreservesResourcesOnInvalidUnreadableOrFailedIdentity(t *testing.T) {
	t.Run("corrupt executor.identity refuses kill and preserves attempt and resources", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-corrupt-exec-id", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, executorIdentityName), []byte("{corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-corrupt-exec-id", dir)

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent on corrupt executor.identity: %d", killCalls.Load())
		}
		if !processGroupAlive(execProc.pid) {
			t.Fatal("executor killed despite corrupt executor.identity")
		}
		got, err := db.GetAttempt(context.Background(), "att-corrupt-exec-id")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite corrupt executor.identity: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("unreadable executor.identity refuses kill and preserves attempt and resources", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-unreadable-exec-id", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		// A directory at executor.identity cannot be read by os.ReadFile even as root.
		if err := os.Mkdir(filepath.Join(dir, executorIdentityName), 0o755); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-unreadable-exec-id", dir)

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent on unreadable executor.identity: %d", killCalls.Load())
		}
		got, err := db.GetAttempt(context.Background(), "att-unreadable-exec-id")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite unreadable executor.identity: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("PID-mismatched executor.identity does not fall back to legacy kill", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-pid-mismatch-exec-id", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
			PID:     execProc.pid + 1,
			StartID: "other-pid:1",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-pid-mismatch-exec-id", dir)

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent on PID-mismatched executor.identity: %d", killCalls.Load())
		}
		got, err := db.GetAttempt(context.Background(), "att-pid-mismatch-exec-id")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite PID-mismatched executor.identity: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("missing executor.identity on non-legacy attempt with host.identity does not fall back to bare kill", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-nonlegacy-missing-exec-id", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Presence of host.identity proves this attempt was created by CX-16+.
		if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), processIdentity{
			PID:     999999,
			StartID: "dead-host:1",
		}); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-nonlegacy-missing-exec-id", dir)

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent on non-legacy missing executor.identity: %d", killCalls.Load())
		}
		got, err := db.GetAttempt(context.Background(), "att-nonlegacy-missing-exec-id")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite missing executor.identity on non-legacy attempt: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("host identity query EPERM preserves attempt and resources", func(t *testing.T) {
		liveHost := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-host-eperm", liveHost.pid, time.Now().UTC().Add(-time.Hour))
		if err := persistProcessIdentityFile(filepath.Join(dir, hostIdentityName), processIdentity{
			PID:     liveHost.pid,
			StartID: "real-host:1",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-host-eperm", dir)

		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", syscall.EPERM }
		t.Cleanup(func() { readProcessStartID = prevRead })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		got, err := db.GetAttempt(context.Background(), "att-host-eperm")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite host identity EPERM: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("corrupt or unreadable host.identity preserves attempt and resources", func(t *testing.T) {
		liveHost := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-host-corrupt", liveHost.pid, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, hostIdentityName), []byte("{corrupt"), 0o644); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-host-corrupt", dir)

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		got, err := db.GetAttempt(context.Background(), "att-host-corrupt")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite corrupt host.identity: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("executor identity query EPERM preserves attempt and resources", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-exec-eperm", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
			PID:     execProc.pid,
			StartID: "real-exec:1",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-exec-eperm", dir)

		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", syscall.EPERM }
		t.Cleanup(func() { readProcessStartID = prevRead })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent on executor EPERM: %d", killCalls.Load())
		}
		got, err := db.GetAttempt(context.Background(), "att-exec-eperm")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled despite executor identity EPERM: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})

	t.Run("deadline kill refused due to EPERM during killGroupVerified preserves resources", func(t *testing.T) {
		execProc := startProcIdentitySleeper(t)
		home, db, dir := seedProcIdentityAttempt(t, "att-kill-eperm", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), execProc.pid); err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
			PID:     execProc.pid,
			StartID: "real-exec:1",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-kill-eperm", dir)

		// First query (executorGroupAlive) matches; second query (inside
		// killGroupVerified) fails with EPERM. Reconcile must keep the attempt
		// open and preserve browser + scratch instead of reaping them.
		var reads atomic.Int32
		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) {
			if reads.Add(1) == 1 {
				return "real-exec:1", nil
			}
			return "", syscall.EPERM
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(pid, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent when killGroupVerified hit EPERM: %d", killCalls.Load())
		}
		got, err := db.GetAttempt(context.Background(), "att-kill-eperm")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled after killGroupVerified refused with EPERM: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})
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
		executor, err := persistExecutorGroup(dir, execProc.pid)
		if err != nil {
			t.Fatal(err)
		}
		execID := executor.identity
		defer func() {
			execProc.kill()
			executor.release()
		}()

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

		// Recovery can terminate the executor when an instance-bound signal is available.
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore after deadline: %v", err)
		}
		if execID.JobName == "" {
			// Darwin and Linux without pidfd have no instance-bound
			// group signal in the recovery process.
			handle, state, _, err := bindVerifiedProcess(*execID)
			if handle != nil {
				handle.Close()
			} else if state == identityMatch && err == nil {
				got, err := db.GetAttempt(context.Background(), "att-exec-match")
				if err != nil || !LiveHost(got) || !processAlive(execProc.pid) {
					t.Fatalf("recovery without an OS handle released custody: attempt=%+v err=%v", got, err)
				}
				execProc.kill()
				if err := ReconcileWithStore(context.Background(), db, home); err != nil {
					t.Fatal(err)
				}
			}
		}
		select {
		case <-execProc.done:
		case <-time.After(3 * time.Second):
			t.Fatal("matching executor still alive after deadline")
		}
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

func TestReconcileExecutorIdentityBeforePGIDPublication(t *testing.T) {
	target := startProcIdentitySleeper(t)
	const attemptID = "att-unpublished-executor-pgid"
	home, db, dir := seedProcIdentityAttempt(t, attemptID, 1, time.Now().UTC())
	executor, err := persistExecutorGroup(dir, target.pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		target.kill()
		executor.release()
	}()
	if err := os.Remove(filepath.Join(dir, executorGroupName)); err != nil {
		t.Fatal(err)
	}
	markers := seedAttemptResources(t, home, attemptID, dir)

	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatal(err)
	}
	attempt, err := db.GetAttempt(context.Background(), attemptID)
	if err != nil || !LiveHost(attempt) || !processAlive(target.pid) {
		t.Fatalf("executor with unpublished pgid lost custody: attempt=%+v err=%v", attempt, err)
	}
	assertResourcesPreserved(t, markers)

	target.kill()
	if err := ReconcileWithStore(context.Background(), db, home); err != nil {
		t.Fatal(err)
	}
	attempt, err = db.GetAttempt(context.Background(), attemptID)
	if err != nil || attempt.EndedAt.IsZero() {
		t.Fatalf("exited executor was not settled: attempt=%+v err=%v", attempt, err)
	}
	assertResourcesCleaned(t, markers)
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
		target := startProcIdentitySleeperCommand(t)
		pid := target.Process.Pid
		defer func() {
			if target.ProcessState == nil {
				_ = stopDirectProcess(target.Process)
				_ = target.Wait()
			}
		}()
		executor, err := persistExecutorGroup(t.TempDir(), pid)
		if err != nil {
			t.Fatal(err)
		}

		stop, killed, fired := executor.arm(context.Background(), pid, 20*time.Millisecond, nil)
		defer stop()

		select {
		case <-killed:
		case <-time.After(3 * time.Second):
			t.Fatal("deadline did not fire")
		}
		if !fired.Load() {
			t.Fatal("deadline fired flag not set")
		}
		if err := target.Wait(); err == nil {
			t.Fatal("executor exited without deadline termination")
		}
		if !waitGroupGoneVerified(pid, executor.identity, 3*time.Second) {
			t.Fatal("matching executor group still alive after deadline")
		}
		executor.release()
	})

	t.Run("armGroup without identity refuses bare PID kill", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid

		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", errors.New("capture failed") }
		t.Cleanup(func() { readProcessStartID = prevRead })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		stop, killed, fired := (trackedExecutor{}).arm(context.Background(), pid, 20*time.Millisecond, nil)
		defer stop()

		select {
		case <-killed:
		case <-time.After(3 * time.Second):
			t.Fatal("deadline did not fire")
		}
		if !fired.Load() {
			t.Fatal("deadline fired flag not set")
		}
		if killCalls.Load() != 0 {
			t.Fatalf("armGroup sent %d kill signals despite identity capture failure", killCalls.Load())
		}
		if !processGroupAlive(pid) {
			t.Fatal("unrelated process killed after armGroup identity capture failure")
		}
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

		res := killGroupVerified(99999, &processIdentity{PID: 99999, StartID: "prev:1"}, false)
		if res.outcome != killRefusedUnverifiable {
			t.Fatalf("want killRefusedUnverifiable, got %+v", res)
		}
		if !strings.Contains(res.diagnostic, "could not verify start identity") {
			t.Fatalf("unexpected diagnostic: %q", res.diagnostic)
		}
		if calls != 0 {
			t.Fatalf("expected 0 signal calls, got %d", calls)
		}
	})

	t.Run("exited leader with live unverified bare group refuses bare PGID kill", func(t *testing.T) {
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

		res := killGroupVerified(99999, &processIdentity{PID: 99999, StartID: "prev:1"}, false)
		if res.outcome != killRefusedUnverifiable || res.reason != "group_ownership_unverified" {
			t.Fatalf("want killRefusedUnverifiable (group_ownership_unverified), got %+v", res)
		}
		if len(sigKills) != 0 {
			t.Fatalf("expected 0 termination signals to unverified bare PGID, got %v", sigKills)
		}
	})

	t.Run("exited leader with gone group completes without signals", func(t *testing.T) {
		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) { return "", errProcessNotFound }
		t.Cleanup(func() { readProcessStartID = prevRead })

		var sigKills []int
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig == 0 {
				return syscall.ESRCH
			}
			sigKills = append(sigKills, pid)
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		res := killGroupVerified(99999, &processIdentity{PID: 99999, StartID: "prev:1"}, false)
		if res.outcome != killCompleted || res.diagnostic != "" {
			t.Fatalf("want killCompleted diag='', got %+v", res)
		}
		if len(sigKills) != 0 {
			t.Fatalf("expected 0 termination signals when group is already gone, got %v", sigKills)
		}
	})

	t.Run("recovered group can recycle after final identity read", func(t *testing.T) {
		target := startProcIdentitySleeper(t)
		pid := target.pid
		checks := 0
		recycled := false
		prevRead := readProcessStartID
		readProcessStartID = func(int) (string, error) {
			checks++
			if recycled {
				return "recycled-new-owner:2", nil
			}
			if checks == 2 {
				// The last snapshot returned the old identity. Model reuse
				// before the caller could deliver a numeric signal.
				recycled = true
			}
			return "original-leader:1", nil
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		var signals []int
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				signals = append(signals, target)
			}
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		res := killGroupVerified(pid, &processIdentity{PID: pid, StartID: "original-leader:1"}, false)
		if !recycled || res.outcome != killRefusedUnverifiable || res.reason != "group_ownership_unverified" {
			t.Fatalf("want unbound recovery to refuse, checks=%d recycled=%v result=%+v", checks, recycled, res)
		}
		if len(signals) != 0 {
			t.Fatalf("recycled group received signals: %v", signals)
		}
		if !processAlive(pid) {
			t.Fatal("recycled group owner did not survive")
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

	t.Run("killGroupVerified legacy allowed vs disallowed when recorded is nil", func(t *testing.T) {
		var sigKills []int
		prevKill := signalKill
		signalKill = func(pid int, sig syscall.Signal) error {
			if sig != 0 {
				sigKills = append(sigKills, pid)
			}
			return nil
		}
		t.Cleanup(func() { signalKill = prevKill })

		// New attempt with missing identity (allowLegacy=false) must fail closed.
		res := killGroupVerified(88888, nil, false)
		if res.outcome != killRefusedUnverifiable || len(sigKills) != 0 {
			t.Fatalf("allowLegacy=false: got (%+v, signals=%v), want refusal with 0 signals", res, sigKills)
		}

		// True legacy attempt (allowLegacy=true) falls back to killGroup.
		res = killGroupVerified(88888, nil, true)
		if res.outcome != killCompleted || res.diagnostic != "" {
			t.Fatalf("allowLegacy=true: got %+v, want killCompleted", res)
		}
		if len(sigKills) != 2 || sigKills[0] != -88888 || sigKills[1] != 88888 {
			t.Fatalf("unexpected fallback signals: %v", sigKills)
		}
	})
}

func TestParseLinuxProcStatPgrpAndWindowsJobName(t *testing.T) {
	pgrp, err := parseLinuxProcStatPgrp([]byte("42 (my (weird) proc name) R 1 4242 4242 0 -1 0\n"))
	if err != nil || pgrp != 4242 {
		t.Fatalf("parseLinuxProcStatPgrp = (%d, %v), want (4242, nil)", pgrp, err)
	}
	if _, err := parseLinuxProcStatPgrp([]byte("42 (cardex) S 1")); err == nil {
		t.Fatal("expected error for truncated /proc stat pgrp")
	}
	st, err := parseLinuxProcStatState([]byte("42 (my (weird) proc name) Z 1 4242 4242 0 -1 0\n"))
	if err != nil || st != 'Z' {
		t.Fatalf("parseLinuxProcStatState = (%q, %v), want ('Z', nil)", st, err)
	}
	if _, err := parseLinuxProcStatState([]byte("42 (cardex)")); err == nil {
		t.Fatal("expected error for missing /proc stat state")
	}
	jobA := windowsExecutorJobName(processIdentity{PID: 5000, StartID: "windows:100"})
	jobB := windowsExecutorJobName(processIdentity{PID: 5000, StartID: "windows:200"})
	if jobA == "" || jobB == "" || jobA == jobB {
		t.Fatalf("windowsExecutorJobName must be non-empty and unique per start_id: %q vs %q", jobA, jobB)
	}
	if !strings.HasPrefix(jobA, `Local\cardex-exec-id-5000-`) {
		t.Fatalf("unexpected job name prefix: %q", jobA)
	}
}

func TestDeadlineGroupSignalRefusesRecyclingAfterInitialVerify(t *testing.T) {
	t.Run("leader matched then recycled before group signal sends zero kill signals", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		var recycled atomic.Bool

		prevRead := readProcessStartID
		readProcessStartID = func(q int) (string, error) {
			if q != pid {
				return "", errProcessNotFound
			}
			if recycled.Load() {
				return "recycled-unrelated:2", nil
			}
			return "original-leader:1", nil
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		prevHook := beforeVerifiedGroupSignal
		beforeVerifiedGroupSignal = func(target int) {
			if target == pid {
				recycled.Store(true)
			}
		}
		t.Cleanup(func() { beforeVerifiedGroupSignal = prevHook })

		var mu sync.Mutex
		var termSignals []int
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				mu.Lock()
				termSignals = append(termSignals, target)
				mu.Unlock()
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		res := killGroupVerified(pid, &processIdentity{PID: pid, StartID: "original-leader:1"}, false)
		if res.outcome != killRefusedRecycled || res.reason != "pid_recycled" {
			t.Fatalf("want killRefusedRecycled (pid_recycled), got %+v", res)
		}
		mu.Lock()
		gotSignals := append([]int(nil), termSignals...)
		mu.Unlock()
		if len(gotSignals) != 0 {
			t.Fatalf("unrelated process group received termination signals: %v", gotSignals)
		}
		if !processGroupAlive(pid) {
			t.Fatal("unrelated process group was killed after recycling before group signal")
		}
	})

	t.Run("leader exited then recycled before group signal sends zero kill signals", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		var recycled atomic.Bool

		prevRead := readProcessStartID
		readProcessStartID = func(q int) (string, error) {
			if q != pid {
				return "", errProcessNotFound
			}
			if recycled.Load() {
				return "recycled-unrelated:2", nil
			}
			return "", errProcessNotFound
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		prevHook := beforeVerifiedGroupSignal
		beforeVerifiedGroupSignal = func(target int) {
			if target == pid {
				recycled.Store(true)
			}
		}
		t.Cleanup(func() { beforeVerifiedGroupSignal = prevHook })

		var mu sync.Mutex
		var termSignals []int
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				mu.Lock()
				termSignals = append(termSignals, target)
				mu.Unlock()
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		res := killGroupVerified(pid, &processIdentity{PID: pid, StartID: "original-leader:1"}, false)
		if res.outcome != killRefusedRecycled || res.reason != "pid_recycled" {
			t.Fatalf("want killRefusedRecycled (pid_recycled), got %+v", res)
		}
		mu.Lock()
		gotSignals := append([]int(nil), termSignals...)
		mu.Unlock()
		if len(gotSignals) != 0 {
			t.Fatalf("unrelated process group received termination signals: %v", gotSignals)
		}
		if !processGroupAlive(pid) {
			t.Fatal("unrelated process group was killed after leader-exited recycling")
		}
	})

	t.Run("reconcile refuses group kill when recycling happens after initial verify", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		home, db, dir := seedProcIdentityAttempt(t, "att-recycled-before-group-sig", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), pid); err != nil {
			t.Fatal(err)
		}
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
			PID:     pid,
			StartID: "original-leader:1",
		}); err != nil {
			t.Fatal(err)
		}

		var recycled atomic.Bool
		prevRead := readProcessStartID
		readProcessStartID = func(q int) (string, error) {
			if q != pid {
				return "", errProcessNotFound
			}
			if recycled.Load() {
				return "recycled-unrelated:2", nil
			}
			return "original-leader:1", nil
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		prevHook := beforeVerifiedGroupSignal
		beforeVerifiedGroupSignal = func(target int) {
			if target == pid {
				recycled.Store(true)
			}
		}
		t.Cleanup(func() { beforeVerifiedGroupSignal = prevHook })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("expected 0 termination signals to recycled group, got %d", killCalls.Load())
		}
		if !processGroupAlive(pid) {
			t.Fatal("unrelated process group was killed during reconcile")
		}
		got, err := db.GetAttempt(context.Background(), "att-recycled-before-group-sig")
		if err != nil {
			t.Fatal(err)
		}
		if LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("attempt not reconciled after recycling refused group kill: %+v", got)
		}
	})
}

func TestMissingOwnedJobDoesNotProveExecutorTreeExited(t *testing.T) {
	id := processIdentity{PID: 12345, StartID: "windows:100"}
	id.JobName = windowsExecutorJobName(id)
	prevQuery, prevTerminate, prevRead := queryOwnedJobHook, terminateOwnedJobHook, readProcessStartID
	missing := func(string) (ownedJobState, error) {
		return ownedJobUnverifiable, errOwnedJobNameMissing
	}
	queryOwnedJobHook, terminateOwnedJobHook = missing, missing
	t.Cleanup(func() {
		queryOwnedJobHook, terminateOwnedJobHook, readProcessStartID = prevQuery, prevTerminate, prevRead
	})
	for _, tc := range []struct {
		name    string
		startID string
		err     error
		want    executorGroupState
	}{
		{name: "matching", startID: id.StartID, want: executorAlive},
		{name: "recycled", startID: "windows:200", want: executorUnverifiable},
		{name: "exited", err: errProcessNotFound, want: executorUnverifiable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readProcessStartID = func(int) (string, error) { return tc.startID, tc.err }
			state, _, _, legacy := executorGroupLiveness("", id.PID, &id, identityFileValid, "")
			if state != tc.want || legacy {
				t.Fatalf("liveness state=%v, legacy=%v; want %v, false", state, legacy, tc.want)
			}
			res := killGroupVerified(id.PID, &id, false)
			if res.outcome != killRefusedUnverifiable || res.reason != "job_unverifiable" {
				t.Fatalf("unexpected deadline result: %+v", res)
			}
			if !makeGroupAliveCheck(&id)(id.PID) {
				t.Fatal("group wait treated missing job name as confirmed exit")
			}
		})
	}
}

func TestReconcileWindowsRecycledLeaderWithActiveJobPreservesResources(t *testing.T) {
	t.Run("owned Windows job active with recycled leader PID preserves resources before deadline then terminates only owned job", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		home, db, dir := seedProcIdentityAttempt(t, "att-win-recycled-job-live", 1, time.Now().UTC().Add(-time.Minute))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("2h\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), pid); err != nil {
			t.Fatal(err)
		}
		execID := processIdentity{
			PID:     pid,
			StartID: "windows:100",
		}
		execID.JobName = windowsExecutorJobName(execID)
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), execID); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-win-recycled-job-live", dir)

		// Leader PID is now held by a completely unrelated Windows process,
		// while the original identity-scoped Job Object still has active children.
		prevRead := readProcessStartID
		readProcessStartID = func(q int) (string, error) {
			if q == pid {
				return "windows:200", nil
			}
			return "", errProcessNotFound
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		var jobActive atomic.Bool
		jobActive.Store(true)
		var terminatedJobs []string
		var mu sync.Mutex

		prevQueryJob := queryOwnedJobHook
		queryOwnedJobHook = func(name string) (ownedJobState, error) {
			if name != execID.JobName {
				return ownedJobGone, nil
			}
			if jobActive.Load() {
				return ownedJobAlive, nil
			}
			return ownedJobGone, nil
		}
		t.Cleanup(func() { queryOwnedJobHook = prevQueryJob })

		prevTermJob := terminateOwnedJobHook
		terminateOwnedJobHook = func(name string) (ownedJobState, error) {
			mu.Lock()
			terminatedJobs = append(terminatedJobs, name)
			mu.Unlock()
			if name == execID.JobName {
				jobActive.Store(false)
			}
			return ownedJobGone, nil
		}
		t.Cleanup(func() { terminateOwnedJobHook = prevTermJob })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		// Before deadline: reconcile MUST preserve attempt and running resources
		// because the original Job Object still has active child processes.
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore before deadline: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected raw PID/PGID signals before deadline: %d", killCalls.Load())
		}
		mu.Lock()
		preTerm := append([]string(nil), terminatedJobs...)
		mu.Unlock()
		if len(preTerm) != 0 {
			t.Fatalf("owned job terminated before deadline: %v", preTerm)
		}
		got, err := db.GetAttempt(context.Background(), "att-win-recycled-job-live")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled while original Windows Job Object still had active children: %+v", got)
		}
		assertResourcesPreserved(t, markers)

		// After deadline: reconcile terminates ONLY the owned Job Object (never
		// signaling the recycled PID), waits for the owned job to drain, and then
		// cleans up resources and settles the attempt.
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore after deadline: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("recycled leader PID received %d raw kill signals instead of job-only termination", killCalls.Load())
		}
		if !processAlive(pid) {
			t.Fatal("unrelated process holding recycled leader PID was killed")
		}
		mu.Lock()
		postTerm := append([]string(nil), terminatedJobs...)
		mu.Unlock()
		if len(postTerm) != 1 || postTerm[0] != execID.JobName {
			t.Fatalf("expected single termination of owned job %q, got %v", execID.JobName, postTerm)
		}
		got, err = db.GetAttempt(context.Background(), "att-win-recycled-job-live")
		if err != nil {
			t.Fatal(err)
		}
		if LiveHost(got) || got.EndedAt.IsZero() {
			t.Fatalf("attempt not reconciled after owned Windows Job Object exited: %+v", got)
		}
		assertResourcesCleaned(t, markers)
	})

	t.Run("unverified legacy Windows job active with recycled leader PID refuses kill and preserves resources", func(t *testing.T) {
		unrelated := startProcIdentitySleeper(t)
		pid := unrelated.pid
		home, db, dir := seedProcIdentityAttempt(t, "att-win-recycled-legacy-job", 1, time.Now().UTC().Add(-time.Hour))
		if err := os.WriteFile(filepath.Join(dir, attemptDurationName), []byte("1ms\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := persistGroupFile(filepath.Join(dir, executorGroupName), pid); err != nil {
			t.Fatal(err)
		}
		// No JobName recorded: ownership of bare-PID job cannot be verified.
		if err := persistProcessIdentityFile(filepath.Join(dir, executorIdentityName), processIdentity{
			PID:     pid,
			StartID: "windows:100",
		}); err != nil {
			t.Fatal(err)
		}
		markers := seedAttemptResources(t, home, "att-win-recycled-legacy-job", dir)

		prevRead := readProcessStartID
		readProcessStartID = func(q int) (string, error) {
			if q == pid {
				return "windows:200", nil
			}
			return "", errProcessNotFound
		}
		t.Cleanup(func() { readProcessStartID = prevRead })

		var killCalls atomic.Int32
		prevKill := signalKill
		signalKill = func(target int, sig syscall.Signal) error {
			if sig != 0 {
				killCalls.Add(1)
			}
			return prevKill(target, sig)
		}
		t.Cleanup(func() { signalKill = prevKill })

		if err := ReconcileWithStore(context.Background(), db, home); err != nil {
			t.Fatalf("ReconcileWithStore: %v", err)
		}
		if killCalls.Load() != 0 {
			t.Fatalf("unexpected kill signals sent to unverified bare Windows job: %d", killCalls.Load())
		}
		if !processAlive(pid) {
			t.Fatal("unrelated process holding recycled PID was killed")
		}
		got, err := db.GetAttempt(context.Background(), "att-win-recycled-legacy-job")
		if err != nil {
			t.Fatal(err)
		}
		if !LiveHost(got) || !got.EndedAt.IsZero() {
			t.Fatalf("attempt settled while unverified legacy Windows job was active: %+v", got)
		}
		assertResourcesPreserved(t, markers)
	})
}

func TestSingleShotInterruptedBetweenClaimAndHostIdentityWrite(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	attemptDir := filepath.Join(home, "attempts", "att-ss-interrupt")
	workDir := filepath.Join(home, "work")
	for _, p := range []string{attemptDir, workDir} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	promptPath := filepath.Join(attemptDir, "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("protected spike prompt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const limit = 2 * time.Second
	if err := os.WriteFile(filepath.Join(attemptDir, attemptDurationName), []byte(limit.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	project := model.Project{ID: "p-ss", RepoPath: workDir, Sandbox: "off"}
	objective := model.Objective{ID: "o-ss", Title: "ss", Project: project.ID, Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	channel := model.Channel{ID: "cursor-ss", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"spike-model"}}
	card := model.Card{ID: "c-ss", Objective: objective.ID, Kind: model.KindSpike, Title: "ss", Status: model.CardReady, Channel: channel.ID, Model: channel.Models[0], Acceptance: []string{"true"}}
	attempt := model.Attempt{ID: "att-ss-interrupt", Card: card.ID, Route: model.Route{Channel: channel.ID, Model: card.Model}, Worktree: workDir, PromptPath: promptPath}

	for _, step := range []func() error{
		func() error { return db.CreateProject(ctx, &project) },
		func() error { return db.CreateObjective(ctx, &objective) },
		func() error { return db.CreateChannel(ctx, &channel) },
		func() error { return db.CreateSingleShotCard(ctx, &card, limit) },
		func() error {
			ok, err := db.ReserveSingleShot(ctx, card, attempt.ID, time.Now())
			if !ok && err == nil {
				t.Fatal("ReserveSingleShot refused")
			}
			return err
		},
		func() error { return db.CreateAttempt(ctx, &attempt) },
		func() error { card.Status = model.CardRunning; return db.UpdateCard(ctx, &card) },
		func() error {
			ok, err := db.IssueSingleShotLaunch(ctx, attempt, time.Now())
			if !ok && err == nil {
				t.Fatal("IssueSingleShotLaunch refused")
			}
			return err
		},
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}

	// Interrupt run() immediately after ClaimSingleShotHost commits attempt.PID
	// and BEFORE canonical host.identity is written (simulating abrupt crash).
	errSimulatedCrash := errors.New("simulated crash between ClaimSingleShotHost and host.identity write")
	prevFinalizeHook := beforeSingleShotHostIdentityFinalize
	beforeSingleShotHostIdentityFinalize = func(dir string, claimedAttempt model.Attempt) error {
		if claimedAttempt.PID != os.Getpid() {
			t.Fatalf("expected committed host PID %d in hook, got %d", os.Getpid(), claimedAttempt.PID)
		}
		return errSimulatedCrash
	}
	t.Cleanup(func() { beforeSingleShotHostIdentityFinalize = prevFinalizeHook })

	if err := run(ctx, home, attempt.ID); !errors.Is(err, errSimulatedCrash) {
		t.Fatalf("run() = %v, want %v", err, errSimulatedCrash)
	}
	beforeSingleShotHostIdentityFinalize = prevFinalizeHook

	// Confirm ClaimSingleShotHost committed attempt.PID, canonical host.identity
	// was NOT yet written, and the staged PID-scoped identity IS durable on disk.
	got, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !LiveHost(got) || got.PID != os.Getpid() {
		t.Fatalf("expected live claimed single-shot attempt with PID %d, got %+v", os.Getpid(), got)
	}
	if _, statErr := os.Stat(filepath.Join(attemptDir, hostIdentityName)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canonical host.identity should not exist after simulated interruption (stat err=%v)", statErr)
	}
	stagedPath := stagedHostIdentityPath(attemptDir, os.Getpid())
	stagedRec, stagedState, stagedDiag := loadRecordedIdentity(stagedPath, os.Getpid())
	if stagedState != identityFileValid || stagedRec == nil || stagedRec.StartID == "" {
		t.Fatalf("staged host identity missing or invalid: (%+v, %v, %q)", stagedRec, stagedState, stagedDiag)
	}

	// Simulate PID reuse: attempt.PID is alive at the OS level (os.Getpid()),
	// but its current OS start identity belongs to a different process.
	prevRead := readProcessStartID
	readProcessStartID = func(q int) (string, error) {
		if q == got.PID {
			return "recycled-unrelated-host:999", nil
		}
		return "", errProcessNotFound
	}
	t.Cleanup(func() { readProcessStartID = prevRead })

	var killCalls atomic.Int32
	prevKill := signalKill
	signalKill = func(target int, sig syscall.Signal) error {
		if sig != 0 {
			killCalls.Add(1)
		}
		return prevKill(target, sig)
	}
	t.Cleanup(func() { signalKill = prevKill })

	if err := ReconcileWithStore(ctx, db, home); err != nil {
		t.Fatalf("ReconcileWithStore: %v", err)
	}
	if killCalls.Load() != 0 {
		t.Fatalf("unexpected kill signals sent during single-shot recovery: %d", killCalls.Load())
	}

	// Recovery MUST NOT treat the attempt as alive using bare PID liveness.
	reconciled, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if LiveHost(reconciled) || reconciled.EndedAt.IsZero() {
		t.Fatalf("recovery wrongly treated interrupted single-shot host as alive by bare PID: %+v", reconciled)
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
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
			sawRecycled = true
		}
	}
	if !sawRecycled {
		t.Fatalf("expected host_lost with pid_recycled=true, got events: %+v", events)
	}
}
