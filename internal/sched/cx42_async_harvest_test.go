package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

// Run as a child of the acceptance shell so the PID is native on Windows too.
func TestCX42GateChild(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-2] != "--cx42-gate" {
		return
	}
	path := args[len(args)-1]
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	cx42Wait(t, "gate release", func() bool {
		_, err := os.Stat(path + ".release")
		return err == nil
	})
}

func cx42Wait(t *testing.T, what string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func cx42Fixture(t *testing.T, async bool) (*resumeFixture, context.CancelFunc) {
	t.Helper()
	fx := newResumeFixture(t, nil, nil, true)
	t.Setenv("CARDEX_HOME", fx.home)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	card, err := fx.db.GetCard(ctx, fx.cardID)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	card.Acceptance = []string{shellQuote(filepath.ToSlash(exe)) + " -test.run='^TestCX42GateChild$' -- --cx42-gate " + shellQuote(filepath.ToSlash(fx.marker)) + " & wait $!"}
	if err := fx.db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if async {
		fx.r.bindStore(fx.db)
		fx.r.enableAsyncChecks(ctx, 1, 1)
		t.Cleanup(fx.r.shutdownAsyncChecks)
	}
	return fx, cancel
}

func cx42Tick(t *testing.T, fx *resumeFixture) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := fx.r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("slow tick: %v", elapsed)
	}
}

func cx42Child(t *testing.T, fx *resumeFixture) int {
	t.Helper()
	var pid int
	cx42Wait(t, "acceptance child", func() bool {
		data, _ := os.ReadFile(fx.marker)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
		return pid > 1 && processAlive(pid)
	})
	return pid
}

func TestCX42AsyncHarvestDoesNotBlockDispatchOrFastHarvest(t *testing.T) {
	fx, _ := cx42Fixture(t, true)
	ctx := context.Background()
	cx42Tick(t, fx)
	pid := cx42Child(t, fx)
	key := "harvest:" + fx.attemptID
	if !fx.r.async.InFlight(key) || fx.r.async.SubmitHarvest("overflow", "other", "o", func(context.Context) {}) {
		t.Fatal("expected a saturated harvest pool")
	}
	cx42Tick(t, fx)
	seedRoutes(t, fx.db)
	obj := model.Objective{ID: "other", Project: "p", Title: "other", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := fx.db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	fast := model.Card{ID: "fast", Objective: obj.ID, Kind: model.KindResearch, Title: "fast", Tier: model.TierT2, Status: model.CardRunning}
	if err := fx.db.CreateCard(ctx, &fast); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := prepareSeedRepo(repo); err != nil {
		t.Fatal(err)
	}
	writeResumeFile(t, repo, ".cardex-result.md", "## 结论\n缓存命中率为 45%，不采用。\n## 执行依据\n命令：go test ./cache\n输出：hit rate = 45% (100 samples)\n")
	exit := 0
	a := model.Attempt{ID: "a-fast", Card: fast.ID, Worktree: repo, BaseCommit: rev(t, repo, "HEAD"), StartedAt: time.Now().Add(-time.Minute), EndedAt: time.Now(), Exit: &exit}
	if err := fx.db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	ready := model.Card{ID: "ready", Objective: obj.ID, Kind: model.KindDev, Title: "ready", Tier: model.TierT2, Status: model.CardReady}
	if err := fx.db.CreateCard(ctx, &ready); err != nil {
		t.Fatal(err)
	}
	var launched string
	fx.r.Launch = func(ctx context.Context, _ string, id string) (int, error) {
		attempt, err := fx.db.GetAttempt(ctx, id)
		if err != nil {
			return 0, err
		}
		launched = attempt.Card
		attempt.PID = os.Getpid()
		return attempt.PID, fx.db.UpdateAttempt(ctx, &attempt)
	}
	cx42Tick(t, fx)
	got, err := fx.db.GetAttempt(ctx, a.ID)
	if err != nil || got.Outcome != model.OutcomePassed || launched != ready.ID {
		t.Fatalf("fast outcome=%q dispatch=%q err=%v", got.Outcome, launched, err)
	}
	if !processAlive(pid) || !fx.r.async.InFlight(key) {
		t.Fatal("slow child exited before release")
	}
	writeResumeFile(t, filepath.Dir(fx.marker), filepath.Base(fx.marker)+".release", "ok")
	cx42Wait(t, "delivery", func() bool { return !fx.r.async.InFlight(key) })
	if markerLines(t, fx.marker) != 1 {
		t.Fatal("duplicate acceptance")
	}
	fx.assertPassed(t)
}

func TestCX42AsyncHarvestCancelKillsProcessGroup(t *testing.T) {
	fx, _ := cx42Fixture(t, true)
	cx42Tick(t, fx)
	pid := cx42Child(t, fx)
	ctx := context.Background()
	card, err := fx.db.GetCard(ctx, fx.cardID)
	if err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardCanceled
	if err := fx.db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cx42Tick(t, fx)
	cx42Wait(t, "group cancellation", func() bool { return !fx.r.async.InFlight("harvest:"+fx.attemptID) && !processAlive(pid) })
	if time.Since(start) > 3*time.Second {
		t.Fatal("child was not canceled promptly")
	}
	cx42Tick(t, fx)
	a, err := fx.db.GetAttempt(ctx, fx.attemptID)
	if err != nil || a.Outcome == "" || a.Outcome == model.OutcomePassed || markerLines(t, fx.marker) != 1 {
		t.Fatalf("canceled attempt outcome=%q err=%v", a.Outcome, err)
	}
}

func TestCX42AsyncHarvestShutdownDrainsBeforeDBClose(t *testing.T) {
	fx, cancel := cx42Fixture(t, true)
	cx42Tick(t, fx)
	pid := cx42Child(t, fx)
	start := time.Now()
	cancel()
	fx.r.shutdownAsyncChecks()
	if time.Since(start) > 3*time.Second {
		t.Fatal("shutdown did not cancel acceptance promptly")
	}
	if len(fx.r.async.SnapshotHarvestJobs()) != 0 || fx.r.async.SubmitHarvest("late", "", "", func(context.Context) {}) {
		t.Fatal("coordinator did not shut down")
	}
	cx42Wait(t, "child exit", func() bool { return !processAlive(pid) })
	a, err := fx.db.GetAttempt(context.Background(), fx.attemptID)
	if err != nil || a.Outcome != "" {
		t.Fatalf("shutdown attempt outcome=%q err=%v", a.Outcome, err)
	}
}

func TestCX42StandaloneTickRemainsSynchronous(t *testing.T) {
	fx, _ := cx42Fixture(t, false)
	ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- fx.r.Tick(ctx) }()
	cx42Child(t, fx)
	select {
	case err := <-done:
		t.Fatalf("early tick return: %v", err)
	default:
	}
	writeResumeFile(t, filepath.Dir(fx.marker), filepath.Base(fx.marker)+".release", "ok")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	fx.assertPassed(t)
}

func TestCX42AsyncHarvestRecordsThrottledTickError(t *testing.T) {
	fx, _ := cx42Fixture(t, true)
	ctx := context.Background()
	writeResumeFile(t, filepath.Dir(fx.marker), filepath.Base(fx.marker)+".release", "ok")

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	fx.r.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var calls atomic.Int32
	fx.r.Dispose = func(context.Context, *model.Card, harvest.Result) error {
		calls.Add(1)
		return errors.New("dispose boom")
	}

	key := "harvest:" + fx.attemptID
	runAttempt := func(wantCalls int32) {
		t.Helper()
		cx42Tick(t, fx)
		cx42Wait(t, "async harvest failure", func() bool {
			return calls.Load() >= wantCalls && !fx.r.async.InFlight(key)
		})
	}

	runAttempt(1)
	events, err := fx.db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 tick_error event, got %d", len(events))
	}
	if events[0].Entity != "card:"+fx.cardID {
		t.Fatalf("entity = %q, want %q", events[0].Entity, "card:"+fx.cardID)
	}
	var payload map[string]string
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["step"] != "harvest" || payload["card"] != fx.cardID || !strings.Contains(payload["error"], "dispose boom") {
		t.Fatalf("unexpected tick_error payload: %v", payload)
	}

	// Within tickErrorWindow, repeated failures must be throttled.
	advanceNow(tickErrorWindow - time.Second)
	runAttempt(2)
	events, err = fx.db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected throttled tick_error count 1, got %d", len(events))
	}

	// Once tickErrorWindow elapses, a new tick_error is recorded.
	advanceNow(2 * time.Second)
	runAttempt(3)
	events, err = fx.db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 tick_error events after window, got %d", len(events))
	}

	a, err := fx.db.GetAttempt(ctx, fx.attemptID)
	if err != nil || a.Outcome != "" {
		t.Fatalf("failed dispose attempt outcome=%q err=%v", a.Outcome, err)
	}
}
