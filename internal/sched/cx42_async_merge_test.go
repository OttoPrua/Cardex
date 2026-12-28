package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/merge"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// TestCX42MergeGateChild is the acceptance helper started by cx42GateCmd.
// It returns immediately unless this process was spawned with --cx42-gate.
func TestCX42MergeGateChild(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-2] != "--cx42-gate" {
		return
	}
	path := args[len(args)-1]
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strconv.Itoa(os.Getpid()) + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := os.Stat(path + ".release"); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timeout waiting for merge gate release")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func cx42GateCmd(t *testing.T, marker string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// exec replaces the acceptance shell with this test binary. `& wait $!`
	// is POSIX job control: Git for Windows sh often returns before a native
	// child exits, so the gate would not stay held on Windows.
	return "exec " + shellQuote(filepath.ToSlash(exe)) +
		" -test.run=" + shellQuote("^TestCX42MergeGateChild$") +
		" -- --cx42-gate " + shellQuote(filepath.ToSlash(marker))
}

func cx42WaitPID(t *testing.T, marker string) int {
	t.Helper()
	var pid int
	cx42Wait(t, "merge gate child "+filepath.Base(marker), func() bool {
		data, _ := os.ReadFile(marker)
		lines := strings.Fields(string(data))
		if len(lines) == 0 {
			return false
		}
		pid, _ = strconv.Atoi(lines[0])
		return pid > 1 && processAlive(pid)
	})
	return pid
}

func cx42ReleaseGate(t *testing.T, marker string) {
	t.Helper()
	writeResumeFile(t, filepath.Dir(marker), filepath.Base(marker)+".release", "ok")
}

func cx42InitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := prepareSeedRepo(dir); err != nil {
		t.Fatal(err)
	}
}

func cx42SeedMergeCard(t *testing.T, db *store.Store, repo, objID, cardID, file, body string, acceptance []string) {
	t.Helper()
	branch(t, repo, objID, cardID, file, body)
	card := model.Card{
		ID:         cardID,
		Objective:  objID,
		Kind:       model.KindDev,
		Title:      cardID,
		Tier:       model.TierT2,
		Status:     model.CardMergeQueued,
		Acceptance: acceptance,
	}
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
}

// cx42DrainBound sits above cx42PromptTick's 5s ceiling. Cancel and shutdown
// measurements include that tick, so a slower Windows tick must not look like
// a hung drain. The gate child itself waits two minutes, so a missed cancel
// still fails.
const cx42DrainBound = 15 * time.Second

func cx42PromptTick(t *testing.T, r *Runner) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("slow tick: %v", elapsed)
	}
}

func TestCX42AsyncMergeDoesNotBlockDispatchOrOtherProject(t *testing.T) {
	home, db, repoA := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	repoB := filepath.Join(filepath.Dir(repoA), "repo-b")
	cx42InitRepo(t, repoA)
	cx42InitRepo(t, repoB)

	projA := model.Project{ID: "p-a", RepoPath: repoA, WorktreeRoot: filepath.Join(filepath.Dir(repoA), "wt-a"), TestCmd: "true"}
	projB := model.Project{ID: "p-b", RepoPath: repoB, WorktreeRoot: filepath.Join(filepath.Dir(repoB), "wt-b"), TestCmd: "true"}
	if err := db.CreateProject(ctx, &projA); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(ctx, &projB); err != nil {
		t.Fatal(err)
	}
	objA := model.Objective{ID: "o-a", Project: projA.ID, Title: "obj A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objB := model.Objective{ID: "o-b", Project: projB.ID, Title: "obj B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objA); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &objB); err != nil {
		t.Fatal(err)
	}

	beforeA := rev(t, repoA, "main")
	beforeB := rev(t, repoB, "main")

	gateA := filepath.Join(t.TempDir(), "gate-a")
	cx42SeedMergeCard(t, db, repoA, objA.ID, "c-a", "a.txt", "from-a\n", []string{cx42GateCmd(t, gateA)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 1, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	// First tick launches objective A's merge asynchronously and returns promptly.
	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	lockKeyA := merge.MergeLockKey(repoA, "main")
	if !r.async.InFlightMerge(lockKeyA) {
		t.Fatalf("expected %q in-flight", lockKeyA)
	}

	// Seed an open merge_intent on the SAME (repoA, main) branch to prove
	// ReconcilePendingSkipping does not block on objective A's held branch mutex.
	dummyCard := model.Card{ID: "c-intent", Objective: objA.ID, Kind: model.KindDev, Title: "intent", Tier: model.TierT2, Status: model.CardDone}
	if err := db.CreateCard(ctx, &dummyCard); err != nil {
		t.Fatal(err)
	}
	intentData, err := json.Marshal(map[string]string{
		"operation_id":     "mop-reconcile-skip-test",
		"card_id":          dummyCard.ID,
		"objective_id":     objA.ID,
		"repo":             repoA,
		"branch":           "main",
		"ref":              "refs/heads/main",
		"expected_old_sha": beforeA,
		"candidate_sha":    beforeA,
		"proposed_sha":     strings.Repeat("a", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + dummyCard.ID,
		Type:   "merge_intent",
		TS:     time.Now().UTC(),
		Data:   intentData,
	}); err != nil {
		t.Fatal(err)
	}

	// Second tick: ReconcilePending must skip lockKeyA without blocking, and
	// objective A must NOT be launched a second time.
	cx42PromptTick(t, r)
	if !r.async.InFlightMerge(lockKeyA) {
		t.Fatal("objective A should still be in-flight")
	}

	// Saturate harvest semaphore to prove merge semaphore is independent.
	harvestRelease := make(chan struct{})
	t.Cleanup(func() { close(harvestRelease) })
	if !r.async.SubmitHarvest("harvest:dummy", "x", "y", func(context.Context) { <-harvestRelease }) {
		t.Fatal("failed to occupy harvest slot")
	}

	// Now seed objective B's merge card AND ready dispatch card while A is still blocked.
	seedRoutes(t, db)
	cx42SeedMergeCard(t, db, repoB, objB.ID, "c-b-merge", "b.txt", "from-b\n", []string{"true"})
	readyB := model.Card{ID: "c-b-ready", Objective: objB.ID, Kind: model.KindDev, Title: "ready-b", Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &readyB); err != nil {
		t.Fatal(err)
	}
	var dispatched string
	r.Launch = func(ctx context.Context, _ string, attemptID string) (int, error) {
		a, err := db.GetAttempt(ctx, attemptID)
		if err != nil {
			return 0, err
		}
		dispatched = a.Card
		a.PID = os.Getpid()
		return a.PID, db.UpdateAttempt(ctx, &a)
	}

	cx42PromptTick(t, r)
	if dispatched != readyB.ID {
		t.Fatalf("dispatched = %q, want %q", dispatched, readyB.ID)
	}

	// Wait for objective B's merge to finish while objective A is STILL blocked!
	cx42Wait(t, "objective B merge", func() bool {
		c, err := db.GetCard(ctx, "c-b-merge")
		return err == nil && c.Status == model.CardMerged
	})
	if afterB := rev(t, repoB, "main"); afterB == beforeB {
		t.Fatalf("repoB main did not advance from %s", beforeB)
	}
	if !processAlive(pidA) || !r.async.InFlightMerge(lockKeyA) {
		t.Fatal("objective A exited before gate release")
	}

	// Release objective A's gate and verify clean completion + single execution.
	cx42ReleaseGate(t, gateA)
	cx42Wait(t, "objective A merge", func() bool {
		return !r.async.InFlightMerge(lockKeyA)
	})
	gotA, err := db.GetCard(ctx, "c-a")
	if err != nil || gotA.Status != model.CardMerged {
		t.Fatalf("card A status=%q err=%v", gotA.Status, err)
	}
	if afterA := rev(t, repoA, "main"); afterA == beforeA {
		t.Fatalf("repoA main did not advance from %s", beforeA)
	}
	if lines := markerLines(t, gateA); lines != 1 {
		t.Fatalf("objective A merge ran %d times, want 1", lines)
	}

	// Once lockKeyA is idle, next tick reconciles the previously skipped intent.
	cx42PromptTick(t, r)
	openIntents, err := db.ListOpenMergeIntents(ctx, dummyCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(openIntents) != 0 {
		t.Fatalf("skipped intent was not reconciled after merge finished: %d open", len(openIntents))
	}
}

func TestCX42AsyncMergeSameBranchSerializesAndCrossObjCancelSafe(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()
	cx42InitRepo(t, repo)

	proj := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "wt"), TestCmd: "true"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	objA := model.Objective{ID: "o-a", Project: proj.ID, Title: "obj A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objB := model.Objective{ID: "o-b", Project: proj.ID, Title: "obj B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objC := model.Objective{ID: "o-c", Project: proj.ID, Title: "obj C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objA, &objB, &objC} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	gateA := filepath.Join(t.TempDir(), "gate-a")
	gateB := filepath.Join(t.TempDir(), "gate-b")
	cx42SeedMergeCard(t, db, repo, objA.ID, "c-a", "a.txt", "from-a\n", []string{cx42GateCmd(t, gateA)})
	cx42SeedMergeCard(t, db, repo, objB.ID, "c-b", "b.txt", "from-b\n", []string{cx42GateCmd(t, gateB)})
	cx42SeedMergeCard(t, db, repo, objC.ID, "c-c", "c.txt", "from-c\n", []string{"true"})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	// maxMerge = 2 ensures serialization is enforced by canonical lockKey, not pool size.
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)

	// Another tick while o-a holds (repo, main): o-b and o-c must NOT start.
	cx42PromptTick(t, r)
	snap := r.async.SnapshotMergeJobs()
	if len(snap) != 1 || snap[0].objID != objA.ID {
		t.Fatalf("expected only %s in-flight on shared branch, got %+v", objA.ID, snap)
	}
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started while o-a held shared branch lock: err=%v", err)
	}
	if gotC, err := db.GetCard(ctx, "c-c"); err != nil || gotC.Status != model.CardMergeQueued {
		t.Fatalf("o-c did not wait for shared branch lock: status=%q err=%v", gotC.Status, err)
	}

	// Cancel idle objective B sharing the exact same (repo, main): MUST NOT cancel o-a!
	objB.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &objB); err != nil {
		t.Fatal(err)
	}
	cx42PromptTick(t, r)
	time.Sleep(100 * time.Millisecond)
	lockKey := merge.MergeLockKey(repo, "main")
	if !r.async.InFlightMerge(lockKey) || !processAlive(pidA) {
		t.Fatal("canceling other objective B canceled active objective A on same branch")
	}

	// Release o-a: o-a merges cleanly.
	cx42ReleaseGate(t, gateA)
	cx42Wait(t, "o-a finish", func() bool { return !r.async.InFlightMerge(lockKey) })
	if gotA, err := db.GetCard(ctx, "c-a"); err != nil || gotA.Status != model.CardMerged {
		t.Fatalf("c-a status=%q err=%v", gotA.Status, err)
	}

	// Next tick launches o-c on the now-free (repo, main) and merges it cleanly.
	cx42PromptTick(t, r)
	cx42Wait(t, "o-c finish", func() bool {
		c, err := db.GetCard(ctx, "c-c")
		return err == nil && c.Status == model.CardMerged
	})
	if markerLines(t, gateA) != 1 {
		t.Fatalf("o-a ran %d times", markerLines(t, gateA))
	}
}

func TestCX42AsyncMergeCancelKillsCheckAndShutdownDrains(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()
	cx42InitRepo(t, repo)

	proj := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "wt"), TestCmd: "true"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	objA := model.Objective{ID: "o-a", Project: proj.ID, Title: "obj A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objA); err != nil {
		t.Fatal(err)
	}
	before := rev(t, repo, "main")

	gateA := filepath.Join(t.TempDir(), "gate-a")
	cx42SeedMergeCard(t, db, repo, objA.ID, "c-a", "a.txt", "cancel-a\n", []string{cx42GateCmd(t, gateA)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	// Sub-case 1: Canceling the active objective kills the merge check promptly
	// and does NOT create a repair card.
	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	lockKey := merge.MergeLockKey(repo, "main")

	objA.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &objA); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	cx42PromptTick(t, r)
	cx42Wait(t, "objective cancel drain", func() bool {
		return !r.async.InFlightMerge(lockKey) && !processAlive(pidA)
	})
	if time.Since(start) > cx42DrainBound {
		t.Fatal("active objective cancel did not kill merge check promptly")
	}
	if gotA, err := db.GetCard(ctx, "c-a"); err != nil || gotA.Status != model.CardMergeQueued {
		t.Fatalf("canceled merge changed c-a status=%q err=%v", gotA.Status, err)
	}
	if _, err := db.GetCard(ctx, "rp-c-a"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("canceled merge created repair card: err=%v", err)
	}
	if after := rev(t, repo, "main"); after != before {
		t.Fatalf("main advanced on canceled objective: %s -> %s", before, after)
	}

	// Sub-case 2: runCtx shutdown cancels in-flight merge check and drains cleanly
	// before db.Close().
	objB := model.Objective{ID: "o-b", Project: proj.ID, Title: "obj B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objB); err != nil {
		t.Fatal(err)
	}
	gateB := filepath.Join(t.TempDir(), "gate-b")
	cx42SeedMergeCard(t, db, repo, objB.ID, "c-b", "b.txt", "shutdown-b\n", []string{cx42GateCmd(t, gateB)})

	cx42PromptTick(t, r)
	pidB := cx42WaitPID(t, gateB)

	shutStart := time.Now()
	cancel()
	r.shutdownAsyncChecks()
	if time.Since(shutStart) > cx42DrainBound {
		t.Fatal("shutdown did not cancel and drain merge promptly")
	}
	if len(r.async.SnapshotMergeJobs()) != 0 || r.async.SubmitMerge(lockKey, objB.ID, func(context.Context) {}) {
		t.Fatal("async coordinator still accepting merge jobs after shutdown")
	}
	cx42Wait(t, "shutdown child exit", func() bool { return !processAlive(pidB) })
	if gotB, err := db.GetCard(ctx, "c-b"); err != nil || gotB.Status != model.CardMergeQueued {
		t.Fatalf("shutdown merge changed c-b status=%q err=%v", gotB.Status, err)
	}
	if _, err := db.GetCard(ctx, "rp-c-b"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("shutdown merge created repair card: err=%v", err)
	}
	if after := rev(t, repo, "main"); after != before {
		t.Fatalf("main advanced on shutdown: %s -> %s", before, after)
	}
	tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickErrs) != 0 {
		t.Fatalf("canceled/shutdown merges recorded %d tick_error events, want 0", len(tickErrs))
	}
}

func TestCX42StandaloneMergeTickRemainsSynchronous(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()
	cx42InitRepo(t, repo)

	proj := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "wt"), TestCmd: "true"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o-sync", Project: proj.ID, Title: "sync", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	before := rev(t, repo, "main")

	gate := filepath.Join(t.TempDir(), "gate-sync")
	cx42SeedMergeCard(t, db, repo, obj.ID, "c-sync", "sync.txt", "sync\n", []string{cx42GateCmd(t, gate)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	tickCtx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- r.Tick(tickCtx)
	}()

	cx42WaitPID(t, gate)
	select {
	case err := <-done:
		t.Fatalf("standalone Tick returned early before merge gate released: %v", err)
	default:
	}

	cx42ReleaseGate(t, gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, "c-sync")
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("standalone Tick did not merge synchronously: status=%q err=%v", got.Status, err)
	}
	if after := rev(t, repo, "main"); after == before {
		t.Fatalf("main did not advance in synchronous Tick: %s", before)
	}
}

func TestCX42AsyncMergeCancelActiveCardFreesBranchForNextCard(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()
	cx42InitRepo(t, repo)

	proj := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "wt"), TestCmd: "true"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o-active", Project: proj.ID, Title: "active", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	before := rev(t, repo, "main")

	gate1 := filepath.Join(t.TempDir(), "gate-c1")
	cx42SeedMergeCard(t, db, repo, obj.ID, "c-1", "one.txt", "one\n", []string{cx42GateCmd(t, gate1)})
	cx42SeedMergeCard(t, db, repo, obj.ID, "c-2", "two.txt", "two\n", []string{"true"})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	cx42PromptTick(t, r)
	pid1 := cx42WaitPID(t, gate1)
	lockKey := merge.MergeLockKey(repo, "main")

	// Cancel only the active merging card under an active objective.
	c1, err := db.GetCard(ctx, "c-1")
	if err != nil {
		t.Fatal(err)
	}
	c1.Status = model.CardCanceled
	if err := db.UpdateCard(ctx, &c1); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	cx42PromptTick(t, r)
	cx42Wait(t, "canceled active card drain", func() bool {
		return !r.async.InFlightMerge(lockKey) && !processAlive(pid1)
	})
	if time.Since(start) > cx42DrainBound {
		t.Fatal("canceling active card did not cancel slow merge check promptly")
	}
	if got1, err := db.GetCard(ctx, "c-1"); err != nil || got1.Status != model.CardCanceled {
		t.Fatalf("c-1 status=%q err=%v", got1.Status, err)
	}
	if _, err := db.GetCard(ctx, "rp-c-1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("canceled active card created repair card: err=%v", err)
	}
	if tickErrs, err := db.ListEventsByTypes(ctx, model.EventTickError); err != nil || len(tickErrs) != 0 {
		t.Fatalf("canceled active card recorded tick_error: n=%d err=%v", len(tickErrs), err)
	}

	// Next tick immediately advances the remaining queued card c-2 on the same branch.
	cx42PromptTick(t, r)
	cx42Wait(t, "c-2 merge after c-1 cancel", func() bool {
		c, err := db.GetCard(ctx, "c-2")
		return err == nil && c.Status == model.CardMerged
	})
	if after := rev(t, repo, "main"); after == before {
		t.Fatalf("main did not advance for c-2 after c-1 cancel: %s", before)
	}
}

func TestCX42AsyncMergeBlockedPrefixDoesNotStarveLaterObjectives(t *testing.T) {
	seedBlocked := func(t *testing.T, ctx context.Context, db *store.Store, repo, objID, prefix, mode string) {
		t.Helper()
		cardID := "c-" + prefix
		switch mode {
		case "dep_held":
			dep := model.Card{
				ID:        "c-" + prefix + "-dep",
				Objective: objID,
				Kind:      model.KindDev,
				Title:     "unfinished dep",
				Tier:      model.TierT2,
				Status:    model.CardReady,
			}
			if err := db.CreateCard(ctx, &dep); err != nil {
				t.Fatal(err)
			}
			branch(t, repo, objID, cardID, prefix+".txt", prefix+"\n")
			card := model.Card{
				ID:         cardID,
				Objective:  objID,
				Kind:       model.KindDev,
				Title:      cardID,
				Tier:       model.TierT2,
				Status:     model.CardMergeQueued,
				Deps:       []string{dep.ID},
				Acceptance: []string{"true"},
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
		case "merge_backoff":
			cx42SeedMergeCard(t, db, repo, objID, cardID, prefix+".txt", prefix+"\n", []string{"true"})
			payload, err := json.Marshal(map[string]any{
				"fingerprint": "persistent error",
				"detail":      "persistent error",
				"count":       1,
				"until":       time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{
				Entity: "card:" + cardID,
				Type:   "merge_isolate",
				TS:     time.Now().UTC(),
				Data:   payload,
			}); err != nil {
				t.Fatal(err)
			}
		case "isolated_pending_card_question", "isolated_pending_budget_question":
			branch(t, repo, objID, cardID, prefix+".txt", prefix+"\n")
			card := model.Card{
				ID:         cardID,
				Objective:  objID,
				Kind:       model.KindDev,
				Title:      cardID,
				Tier:       model.TierT2,
				Status:     model.CardNeedsInput,
				WaitReason: store.PersistentMergeWaitReason,
				Acceptance: []string{"true"},
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			isoQ := model.Question{
				Objective: objID,
				Scope:     cardID,
				ScopeKind: "card",
				Kind:      model.QuestionCustom,
				Text:      "persistent merge error",
				Options:   []string{"approve", "reject"},
				Answer:    "approve",
			}
			if err := db.CreateQuestion(ctx, &isoQ); err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(map[string]any{
				"fingerprint": "persistent error",
				"detail":      "persistent error",
				"count":       3,
				"until":       time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano),
				"question_id": isoQ.ID,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{
				Entity: "card:" + cardID,
				Type:   "merge_isolate",
				TS:     time.Now().UTC(),
				Data:   payload,
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "isolated_pending_card_question" {
				blocker := model.Question{
					Objective: objID,
					Scope:     cardID,
					ScopeKind: "card",
					Kind:      model.QuestionCustom,
					Text:      "other unresolved card question",
				}
				if err := db.CreateQuestion(ctx, &blocker); err != nil {
					t.Fatal(err)
				}
			} else {
				blocker := model.Question{
					Objective: objID,
					Scope:     objID,
					ScopeKind: "objective",
					Kind:      model.QuestionBudget,
					Text:      "unresolved budget question",
				}
				if err := db.CreateQuestion(ctx, &blocker); err != nil {
					t.Fatal(err)
				}
			}
		default:
			t.Fatalf("unknown mode %q", mode)
		}
	}

	modes := []string{
		"dep_held",
		"merge_backoff",
		"isolated_pending_card_question",
		"isolated_pending_budget_question",
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			home, db, repoAB := newHome(t)
			t.Setenv("CARDEX_HOME", home)
			ctx := context.Background()

			baseDir := filepath.Dir(repoAB)
			repoA2 := filepath.Join(baseDir, "repo-a2")
			repoC := filepath.Join(baseDir, "repo-c")
			cx42InitRepo(t, repoAB)
			cx42InitRepo(t, repoA2)
			cx42InitRepo(t, repoC)

			projAB := model.Project{ID: "p-ab", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-ab"), TestCmd: "true"}
			projA2 := model.Project{ID: "p-a2", RepoPath: repoA2, WorktreeRoot: filepath.Join(baseDir, "wt-a2"), TestCmd: "true"}
			projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
			for _, p := range []*model.Project{&projAB, &projA2, &projC} {
				if err := db.CreateProject(ctx, p); err != nil {
					t.Fatal(err)
				}
			}
			// Lexicographic ORDER BY id puts o-a and o-a2 ahead of o-b (same branch
			// as o-a) and o-c (cross-project). With maxMerge=2, if o-a and o-a2
			// falsely reported pending work they would hold (repoAB, main) and
			// exhaust all 2 merge slots on every tick, starving both o-b and o-c.
			objA := model.Objective{ID: "o-a", Project: projAB.ID, Title: "blocked A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
			objA2 := model.Objective{ID: "o-a2", Project: projA2.ID, Title: "blocked A2", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
			objB := model.Objective{ID: "o-b", Project: projAB.ID, Title: "runnable B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
			objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "runnable C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
			for _, o := range []*model.Objective{&objA, &objA2, &objB, &objC} {
				if err := db.CreateObjective(ctx, o); err != nil {
					t.Fatal(err)
				}
			}

			beforeAB := rev(t, repoAB, "main")
			beforeC := rev(t, repoC, "main")

			seedBlocked(t, ctx, db, repoAB, objA.ID, "a", mode)
			seedBlocked(t, ctx, db, repoA2, objA2.ID, "a2", mode)
			cx42SeedMergeCard(t, db, repoAB, objB.ID, "c-b", "b.txt", "from-b\n", []string{"true"})
			cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "from-c\n", []string{"true"})

			r := New(home)
			r.Engine = func(context.Context, string) error { return nil }
			r.bindStore(db)
			runCtx, cancel := context.WithCancel(ctx)
			t.Cleanup(cancel)
			r.enableAsyncChecks(runCtx, 2, 2)
			t.Cleanup(r.shutdownAsyncChecks)

			svc := r.mergeService(db)
			for _, id := range []string{objA.ID, objA2.ID} {
				pending, err := svc.HasPendingWork(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if pending {
					t.Fatalf("HasPendingWork(%s) = true for %s, want false", id, mode)
				}
			}

			// A single tick must skip o-a and o-a2 and immediately merge both o-b and o-c.
			cx42PromptTick(t, r)
			cx42Wait(t, "o-b and o-c merge", func() bool {
				cb, errB := db.GetCard(ctx, "c-b")
				cc, errC := db.GetCard(ctx, "c-c")
				return errB == nil && errC == nil && cb.Status == model.CardMerged && cc.Status == model.CardMerged
			})
			if afterAB := rev(t, repoAB, "main"); afterAB == beforeAB {
				t.Fatalf("repoAB main did not advance for o-b: %s", beforeAB)
			}
			if afterC := rev(t, repoC, "main"); afterC == beforeC {
				t.Fatalf("repoC main did not advance for o-c: %s", beforeC)
			}
			gotA, err := db.GetCard(ctx, "c-a")
			if err != nil {
				t.Fatal(err)
			}
			if gotA.Status == model.CardMerged {
				t.Fatalf("blocked card c-a unexpectedly merged in mode %s", mode)
			}
		})
	}
}

func TestCX42AsyncMergeRecordsThrottledTickError(t *testing.T) {
	home, db, _ := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	// Empty RepoPath causes mergeOne to return a deterministic non-canceled
	// error without mutating card status or entering backoff.
	proj := model.Project{ID: "p-bad", RepoPath: "", TestCmd: "true"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{
		ID:                "o-err",
		Project:           proj.ID,
		Title:             "merge error",
		Mode:              model.ModeManual,
		FreezeMode:        model.FreezeFast,
		Status:            model.ObjectiveActive,
		IntegrationBranch: "main",
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID:         "c-err",
		Objective:  obj.ID,
		Kind:       model.KindDev,
		Title:      "c-err",
		Tier:       model.TierT2,
		Status:     model.CardMergeQueued,
		Acceptance: []string{"true"},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.Now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advanceNow := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	lockKey := mergeObjectiveLockKey(ctx, db, obj)
	runMergeTick := func() {
		t.Helper()
		cx42PromptTick(t, r)
		cx42Wait(t, "async merge failure", func() bool {
			return !r.async.InFlightMerge(lockKey)
		})
	}

	runMergeTick()
	events, err := db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 tick_error event, got %d", len(events))
	}
	if events[0].Entity != "objective:"+obj.ID {
		t.Fatalf("entity = %q, want %q", events[0].Entity, "objective:"+obj.ID)
	}
	var payload map[string]string
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["step"] != "merge" || payload["objective"] != obj.ID || !strings.Contains(payload["error"], "no repo or integration branch") {
		t.Fatalf("unexpected tick_error payload: %v", payload)
	}

	// Within tickErrorWindow, repeated failures must be throttled.
	advanceNow(tickErrorWindow - time.Second)
	runMergeTick()
	events, err = db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected throttled tick_error count 1, got %d", len(events))
	}

	// Once tickErrorWindow elapses, a new tick_error is recorded.
	advanceNow(2 * time.Second)
	runMergeTick()
	events, err = db.ListEventsByTypes(ctx, model.EventTickError)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 tick_error events after window, got %d", len(events))
	}

	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("failed merge card status=%q err=%v", got.Status, err)
	}
}

func TestCX42AsyncMergeFastFailPrefixDoesNotStarveLaterObjectives(t *testing.T) {
	t.Run("two_fast_fail_prefixes", func(t *testing.T) {
		home, db, repoA := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		ctx := context.Background()

		baseDir := filepath.Dir(repoA)
		repoB := filepath.Join(baseDir, "repo-b")
		repoC := filepath.Join(baseDir, "repo-c")
		cx42InitRepo(t, repoA)
		cx42InitRepo(t, repoB)
		cx42InitRepo(t, repoC)

		projA := model.Project{ID: "p-a", RepoPath: repoA, WorktreeRoot: filepath.Join(baseDir, "wt-a"), TestCmd: "true"}
		projB := model.Project{ID: "p-b", RepoPath: repoB, WorktreeRoot: filepath.Join(baseDir, "wt-b"), TestCmd: "true"}
		projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
		for _, p := range []*model.Project{&projA, &projB, &projC} {
			if err := db.CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		// o-a and o-b sort ahead of o-c in ListMergeObjectives (ORDER BY id) and
		// fail fast without entering backoff because their integration branches do
		// not exist, while HasPendingWork stays true on every tick.
		objA := model.Objective{ID: "o-a", Project: projA.ID, Title: "fast-fail A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-a"}
		objB := model.Objective{ID: "o-b", Project: projB.ID, Title: "fast-fail B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-b"}
		objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "healthy C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
		for _, o := range []*model.Objective{&objA, &objB, &objC} {
			if err := db.CreateObjective(ctx, o); err != nil {
				t.Fatal(err)
			}
		}

		beforeC := rev(t, repoC, "main")
		cx42SeedMergeCard(t, db, repoA, objA.ID, "c-a", "a.txt", "a\n", []string{"true"})
		cx42SeedMergeCard(t, db, repoB, objB.ID, "c-b", "b.txt", "b\n", []string{"true"})
		cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "c\n", []string{"true"})

		r := New(home)
		r.Engine = func(context.Context, string) error { return nil }
		r.bindStore(db)
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		r.enableAsyncChecks(runCtx, 2, 2)
		t.Cleanup(r.shutdownAsyncChecks)

		svc := r.mergeService(db)
		for _, id := range []string{objA.ID, objB.ID} {
			pending, err := svc.HasPendingWork(ctx, id)
			if err != nil || !pending {
				t.Fatalf("HasPendingWork(%s) = (%v, %v), want (true, nil)", id, pending, err)
			}
		}

		lockKeyA := mergeObjectiveLockKey(ctx, db, objA)
		lockKeyB := mergeObjectiveLockKey(ctx, db, objB)

		// Tick 1 submits o-a and o-b (filling maxMerge=2) and advances mergeCursor
		// past them so Tick 2 starts at o-c instead of letting o-a and o-b starve it.
		cx42PromptTick(t, r)
		cx42Wait(t, "o-a and o-b fast-fail finish", func() bool {
			return !r.async.InFlightMerge(lockKeyA) && !r.async.InFlightMerge(lockKeyB)
		})

		cx42PromptTick(t, r)
		cx42Wait(t, "o-c merge after two fast-fail prefixes", func() bool {
			c, err := db.GetCard(ctx, "c-c")
			return err == nil && c.Status == model.CardMerged
		})
		if afterC := rev(t, repoC, "main"); afterC == beforeC {
			t.Fatalf("repoC main did not advance from %s", beforeC)
		}
		for _, id := range []string{"c-a", "c-b"} {
			got, err := db.GetCard(ctx, id)
			if err != nil || got.Status != model.CardMergeQueued {
				t.Fatalf("fast-fail card %s status=%q err=%v", id, got.Status, err)
			}
		}
	})

	t.Run("slow_plus_fast_fail_prefix", func(t *testing.T) {
		home, db, repoA := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		ctx := context.Background()

		baseDir := filepath.Dir(repoA)
		repoB := filepath.Join(baseDir, "repo-b")
		repoC := filepath.Join(baseDir, "repo-c")
		cx42InitRepo(t, repoA)
		cx42InitRepo(t, repoB)
		cx42InitRepo(t, repoC)

		projA := model.Project{ID: "p-a", RepoPath: repoA, WorktreeRoot: filepath.Join(baseDir, "wt-a"), TestCmd: "true"}
		projB := model.Project{ID: "p-b", RepoPath: repoB, WorktreeRoot: filepath.Join(baseDir, "wt-b"), TestCmd: "true"}
		projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
		for _, p := range []*model.Project{&projA, &projB, &projC} {
			if err := db.CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		objA := model.Objective{ID: "o-a", Project: projA.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
		objB := model.Objective{ID: "o-b", Project: projB.ID, Title: "fast-fail B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-b"}
		objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "healthy C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
		for _, o := range []*model.Objective{&objA, &objB, &objC} {
			if err := db.CreateObjective(ctx, o); err != nil {
				t.Fatal(err)
			}
		}

		beforeA := rev(t, repoA, "main")
		beforeC := rev(t, repoC, "main")
		gateA := filepath.Join(t.TempDir(), "gate-a")
		cx42SeedMergeCard(t, db, repoA, objA.ID, "c-a", "a.txt", "a\n", []string{cx42GateCmd(t, gateA)})
		cx42SeedMergeCard(t, db, repoB, objB.ID, "c-b", "b.txt", "b\n", []string{"true"})
		cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "c\n", []string{"true"})

		r := New(home)
		r.Engine = func(context.Context, string) error { return nil }
		r.bindStore(db)
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		r.enableAsyncChecks(runCtx, 2, 2)
		t.Cleanup(r.shutdownAsyncChecks)

		lockKeyA := mergeObjectiveLockKey(ctx, db, objA)
		lockKeyB := mergeObjectiveLockKey(ctx, db, objB)

		// Tick 1 occupies slot 1 with slow o-a and slot 2 with fast-fail o-b.
		cx42PromptTick(t, r)
		pidA := cx42WaitPID(t, gateA)
		cx42Wait(t, "o-b fast-fail finish", func() bool {
			return !r.async.InFlightMerge(lockKeyB)
		})

		// While o-a still holds slot 1, Tick 2 must rotate past o-b and merge o-c.
		cx42PromptTick(t, r)
		cx42Wait(t, "o-c merge while o-a blocked", func() bool {
			c, err := db.GetCard(ctx, "c-c")
			return err == nil && c.Status == model.CardMerged
		})
		if !processAlive(pidA) || !r.async.InFlightMerge(lockKeyA) {
			t.Fatal("o-a exited before gate release")
		}
		if afterC := rev(t, repoC, "main"); afterC == beforeC {
			t.Fatalf("repoC main did not advance from %s", beforeC)
		}

		cx42ReleaseGate(t, gateA)
		cx42Wait(t, "o-a finish", func() bool {
			return !r.async.InFlightMerge(lockKeyA)
		})
		if afterA := rev(t, repoA, "main"); afterA == beforeA {
			t.Fatalf("repoA main did not advance from %s", beforeA)
		}
	})

	t.Run("shared_branch_fast_fail_plus_other_fast_fail", func(t *testing.T) {
		home, db, repoAB := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		ctx := context.Background()

		baseDir := filepath.Dir(repoAB)
		repoC := filepath.Join(baseDir, "repo-c")
		cx42InitRepo(t, repoAB)
		cx42InitRepo(t, repoC)

		// A regular file as ScratchDir causes o-a to fail deterministically in
		// PrepareAttemptScratch without backoff while sharing (repoAB, main) with o-b.
		scratchBlocker := filepath.Join(baseDir, "scratch-blocker")
		if err := os.WriteFile(scratchBlocker, []byte("not-a-dir"), 0o644); err != nil {
			t.Fatal(err)
		}

		projA := model.Project{ID: "p-a", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-a"), ScratchDir: scratchBlocker, TestCmd: "true"}
		projB := model.Project{ID: "p-b", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-b"), TestCmd: "true"}
		projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
		for _, p := range []*model.Project{&projA, &projB, &projC} {
			if err := db.CreateProject(ctx, p); err != nil {
				t.Fatal(err)
			}
		}

		objA := model.Objective{ID: "o-a", Project: projA.ID, Title: "fast-fail A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
		objB := model.Objective{ID: "o-b", Project: projB.ID, Title: "healthy B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
		objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "fast-fail C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-c"}
		for _, o := range []*model.Objective{&objA, &objB, &objC} {
			if err := db.CreateObjective(ctx, o); err != nil {
				t.Fatal(err)
			}
		}

		beforeAB := rev(t, repoAB, "main")
		cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a", "a.txt", "a\n", []string{"true"})
		cx42SeedMergeCard(t, db, repoAB, objB.ID, "c-b", "b.txt", "b\n", []string{"true"})
		cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "c\n", []string{"true"})

		r := New(home)
		r.Engine = func(context.Context, string) error { return nil }
		r.bindStore(db)
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		r.enableAsyncChecks(runCtx, 2, 2)
		t.Cleanup(r.shutdownAsyncChecks)

		lockKeyAB := mergeObjectiveLockKey(ctx, db, objA)
		lockKeyC := mergeObjectiveLockKey(ctx, db, objC)
		if lockKeyAB != mergeObjectiveLockKey(ctx, db, objB) {
			t.Fatalf("expected o-a and o-b to share lockKey %q", lockKeyAB)
		}

		// Tick 1 submits o-a on (repoAB, main), records o-b as the branch waiter,
		// and submits o-c on slot 2. Tick 2 must give the freed branch to o-b.
		cx42PromptTick(t, r)
		cx42Wait(t, "o-a and o-c fast-fail finish", func() bool {
			return !r.async.InFlightMerge(lockKeyAB) && !r.async.InFlightMerge(lockKeyC)
		})

		cx42PromptTick(t, r)
		cx42Wait(t, "o-b merge on shared branch", func() bool {
			c, err := db.GetCard(ctx, "c-b")
			return err == nil && c.Status == model.CardMerged
		})
		if afterAB := rev(t, repoAB, "main"); afterAB == beforeAB {
			t.Fatalf("repoAB main did not advance from %s", beforeAB)
		}
		for _, id := range []string{"c-a", "c-c"} {
			got, err := db.GetCard(ctx, id)
			if err != nil || got.Status != model.CardMergeQueued {
				t.Fatalf("fast-fail card %s status=%q err=%v", id, got.Status, err)
			}
		}
	})
}

func cx42AssertMergeCursor(t *testing.T, db *store.Store, r *Runner, objID string) {
	t.Helper()
	objs, err := db.ListMergeObjectives(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := -1
	ids := make([]string, len(objs))
	for i, obj := range objs {
		ids[i] = obj.ID
		if obj.ID == objID {
			want = i
		}
	}
	if want < 0 {
		t.Fatalf("%s is not in the merge list %v", objID, ids)
	}
	if r.mergeCursor != want {
		t.Fatalf("mergeCursor=%d list=%v, want index %d (%s)", r.mergeCursor, ids, want, objID)
	}
}

func cx42AssertBranchWait(t *testing.T, r *Runner, lockKey, objID string) {
	t.Helper()
	got := r.mergeBranchWait[lockKey]
	if got != objID {
		t.Fatalf("mergeBranchWait[%s]=%q, want %s", lockKey, got, objID)
	}
}

func cx42MergeInFlight(r *Runner, objID string) bool {
	for _, job := range r.async.SnapshotMergeJobs() {
		if job.objID == objID {
			return true
		}
	}
	return false
}

func TestCX42AsyncMergeSharedBranchSkipFreezesCursor(t *testing.T) {
	home, db, repoAB := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	baseDir := filepath.Dir(repoAB)
	repoC := filepath.Join(baseDir, "repo-c")
	cx42InitRepo(t, repoAB)
	cx42InitRepo(t, repoC)

	projAB := model.Project{ID: "p-ab", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-ab"), TestCmd: "true"}
	projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
	for _, p := range []*model.Project{&projAB, &projC} {
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	// ListMergeObjectives orders by id: o-a, o-b share (repoAB, main); o-c is
	// created only after the first tick has parked mergeCursor on o-b.
	objA := model.Objective{ID: "o-a", Project: projAB.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objB := model.Objective{ID: "o-b", Project: projAB.ID, Title: "queued B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objA, &objB} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	gateA := filepath.Join(t.TempDir(), "gate-a")
	gateA2 := filepath.Join(t.TempDir(), "gate-a2")
	gateB := filepath.Join(t.TempDir(), "gate-b")
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a1", "a1.txt", "from-a1\n", []string{cx42GateCmd(t, gateA)})
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a2", "a2.txt", "from-a2\n", []string{cx42GateCmd(t, gateA2)})
	cx42SeedMergeCard(t, db, repoAB, objB.ID, "c-b", "b.txt", "from-b\n", []string{cx42GateCmd(t, gateB)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	lockAB := mergeObjectiveLockKey(ctx, db, objA)
	if lockAB != mergeObjectiveLockKey(ctx, db, objB) {
		t.Fatalf("o-a and o-b do not share a lock key: %q", lockAB)
	}

	// Tick 1 submits only o-a, which advances the cursor onto o-b.
	// Skipping o-b records the branch waiter and leaves that cursor.
	// o-c does not exist yet.
	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	if !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a merge was not in flight")
	}
	cx42AssertMergeCursor(t, db, r, objB.ID)
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started on tick 1: err=%v", err)
	}

	objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "other C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objC); err != nil {
		t.Fatal(err)
	}
	beforeC := rev(t, repoC, "main")
	cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "from-c\n", []string{"true"})
	lockC := mergeObjectiveLockKey(ctx, db, objC)

	// Tick 2 visits o-b first and records it as the branch waiter. Submitting
	// o-c must still rotate the global cursor (back to o-a). Pinning it on
	// o-b would hand every later free slot to the next objective after o-b.
	cx42PromptTick(t, r)
	cx42AssertMergeCursor(t, db, r, objA.ID)
	cx42AssertBranchWait(t, r, lockAB, objB.ID)
	if !processAlive(pidA) || !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a finished before its gate was released")
	}
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started while o-a held the shared branch: err=%v", err)
	}
	cx42Wait(t, "o-c merge while o-a blocked", func() bool {
		if r.async.InFlightMerge(lockC) {
			return false
		}
		c, err := db.GetCard(ctx, "c-c")
		return err == nil && c.Status == model.CardMerged
	})
	if afterC := rev(t, repoC, "main"); afterC == beforeC {
		t.Fatalf("repoC main did not advance from %s", beforeC)
	}
	cx42AssertMergeCursor(t, db, r, objA.ID)
	cx42AssertBranchWait(t, r, lockAB, objB.ID)

	cx42ReleaseGate(t, gateA)
	cx42Wait(t, "o-a first card finish", func() bool { return !r.async.InFlightMerge(lockAB) })
	gotA1, err := db.GetCard(ctx, "c-a1")
	if err != nil || gotA1.Status != model.CardMerged {
		t.Fatalf("c-a1 status=%q err=%v", gotA1.Status, err)
	}
	gotA2, err := db.GetCard(ctx, "c-a2")
	if err != nil || gotA2.Status != model.CardMergeQueued {
		t.Fatalf("c-a2 status=%q err=%v, want still queued", gotA2.Status, err)
	}
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started before the tick after o-a finished: err=%v", err)
	}
	if _, err := os.Stat(gateA2); !os.IsNotExist(err) {
		t.Fatalf("c-a2 started before o-b: err=%v", err)
	}

	// o-a still has c-a2 queued. The shared branch belongs to o-b because
	// the waiter map outranks other objectives on that lock.
	cx42PromptTick(t, r)
	if !cx42MergeInFlight(r, objB.ID) || cx42MergeInFlight(r, objA.ID) {
		t.Fatalf("shared branch slot went to o-a (cursor=%d), want o-b", r.mergeCursor)
	}
	cx42WaitPID(t, gateB)
	gotA2, err = db.GetCard(ctx, "c-a2")
	if err != nil || gotA2.Status != model.CardMergeQueued {
		t.Fatalf("c-a2 was merged ahead of o-b: status=%q err=%v", gotA2.Status, err)
	}
	if _, err := os.Stat(gateA2); !os.IsNotExist(err) {
		t.Fatalf("c-a2 acceptance started while o-b held the branch: err=%v", err)
	}
	cx42ReleaseGate(t, gateB)
	cx42Wait(t, "o-b finish", func() bool { return !r.async.InFlightMerge(lockAB) })
	gotB, err := db.GetCard(ctx, "c-b")
	if err != nil || gotB.Status != model.CardMerged {
		t.Fatalf("c-b status=%q err=%v", gotB.Status, err)
	}
}

func TestCX42AsyncMergeSharedBranchWaitDoesNotStarveIndependent(t *testing.T) {
	home, db, repoAB := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	baseDir := filepath.Dir(repoAB)
	repoC := filepath.Join(baseDir, "repo-c")
	repoD := filepath.Join(baseDir, "repo-d")
	cx42InitRepo(t, repoAB)
	cx42InitRepo(t, repoC)
	cx42InitRepo(t, repoD)

	projAB := model.Project{ID: "p-ab", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-ab"), TestCmd: "true"}
	projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
	projD := model.Project{ID: "p-d", RepoPath: repoD, WorktreeRoot: filepath.Join(baseDir, "wt-d"), TestCmd: "true"}
	for _, p := range []*model.Project{&projAB, &projC, &projD} {
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	// List order is o-a, o-b, o-c, o-d. o-a and o-b share (repoAB, main).
	// o-c fast-fails on every tick and stays runnable, so a cursor pinned on
	// o-b would give o-c the only free slot and starve o-d. maxMerge is 2.
	objA := model.Objective{ID: "o-a", Project: projAB.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objB := model.Objective{ID: "o-b", Project: projAB.ID, Title: "queued B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "fast-fail C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-c"}
	objD := model.Objective{ID: "o-d", Project: projD.ID, Title: "healthy D", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objA, &objB, &objC, &objD} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}

	gateA := filepath.Join(t.TempDir(), "gate-a")
	gateA2 := filepath.Join(t.TempDir(), "gate-a2")
	gateB := filepath.Join(t.TempDir(), "gate-b")
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a1", "a1.txt", "from-a1\n", []string{cx42GateCmd(t, gateA)})
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a2", "a2.txt", "from-a2\n", []string{cx42GateCmd(t, gateA2)})
	cx42SeedMergeCard(t, db, repoAB, objB.ID, "c-b", "b.txt", "from-b\n", []string{cx42GateCmd(t, gateB)})
	cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "c\n", []string{"true"})
	beforeD := rev(t, repoD, "main")
	cx42SeedMergeCard(t, db, repoD, objD.ID, "c-d", "d.txt", "from-d\n", []string{"true"})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	lockAB := mergeObjectiveLockKey(ctx, db, objA)
	if lockAB != mergeObjectiveLockKey(ctx, db, objB) {
		t.Fatalf("o-a and o-b do not share a lock key: %q", lockAB)
	}
	lockC := mergeObjectiveLockKey(ctx, db, objC)

	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	if !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a merge was not in flight")
	}
	cx42AssertBranchWait(t, r, lockAB, objB.ID)

	merged := false
	for i := 0; i < 3 && !merged; i++ {
		if i > 0 {
			cx42PromptTick(t, r)
		}
		if !processAlive(pidA) || !r.async.InFlightMerge(lockAB) {
			t.Fatal("o-a finished before its gate was released")
		}
		cx42Wait(t, "o-c fast-fail idle", func() bool { return !r.async.InFlightMerge(lockC) })
		if cx42MergeInFlight(r, objD.ID) {
			cx42Wait(t, "o-d finish", func() bool { return !cx42MergeInFlight(r, objD.ID) })
		}
		got, err := db.GetCard(ctx, "c-d")
		merged = err == nil && got.Status == model.CardMerged
	}
	if !merged {
		t.Fatal("o-d was starved while o-a held the shared branch and o-c kept failing")
	}
	if !processAlive(pidA) || !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-d merge waited until o-a finished")
	}
	if afterD := rev(t, repoD, "main"); afterD == beforeD {
		t.Fatalf("repoD main did not advance from %s", beforeD)
	}
	gotC, err := db.GetCard(ctx, "c-c")
	if err != nil || gotC.Status != model.CardMergeQueued {
		t.Fatalf("fast-fail card c-c status=%q err=%v", gotC.Status, err)
	}
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started while o-a held the shared branch: err=%v", err)
	}
	if _, err := os.Stat(gateA2); !os.IsNotExist(err) {
		t.Fatalf("c-a2 started while o-a held the shared branch: err=%v", err)
	}
	cx42AssertBranchWait(t, r, lockAB, objB.ID)

	cx42ReleaseGate(t, gateA)
	cx42Wait(t, "o-a first card finish", func() bool { return !r.async.InFlightMerge(lockAB) })
	gotA2, err := db.GetCard(ctx, "c-a2")
	if err != nil || gotA2.Status != model.CardMergeQueued {
		t.Fatalf("c-a2 status=%q err=%v, want still queued", gotA2.Status, err)
	}
	cx42PromptTick(t, r)
	if !cx42MergeInFlight(r, objB.ID) || cx42MergeInFlight(r, objA.ID) {
		t.Fatalf("shared branch slot went to o-a (cursor=%d), want o-b", r.mergeCursor)
	}
	cx42WaitPID(t, gateB)
	gotA2, err = db.GetCard(ctx, "c-a2")
	if err != nil || gotA2.Status != model.CardMergeQueued {
		t.Fatalf("c-a2 was merged ahead of o-b: status=%q err=%v", gotA2.Status, err)
	}
	if _, err := os.Stat(gateA2); !os.IsNotExist(err) {
		t.Fatalf("c-a2 acceptance started while o-b held the branch: err=%v", err)
	}
}

func TestCX42AsyncMergeInFlightOwnerDoesNotStarveIndependent(t *testing.T) {
	home, db, repoA := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	baseDir := filepath.Dir(repoA)
	repoB := filepath.Join(baseDir, "repo-b")
	repoC := filepath.Join(baseDir, "repo-c")
	cx42InitRepo(t, repoA)
	cx42InitRepo(t, repoB)
	cx42InitRepo(t, repoC)

	projA := model.Project{ID: "p-a", RepoPath: repoA, WorktreeRoot: filepath.Join(baseDir, "wt-a"), TestCmd: "true"}
	projB := model.Project{ID: "p-b", RepoPath: repoB, WorktreeRoot: filepath.Join(baseDir, "wt-b"), TestCmd: "true"}
	projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
	for _, p := range []*model.Project{&projA, &projB, &projC} {
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	// o-a starts alone so the only legal cursor is o-a while its merge runs.
	objA := model.Objective{ID: "o-a", Project: projA.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objA); err != nil {
		t.Fatal(err)
	}
	gateA := filepath.Join(t.TempDir(), "gate-a")
	cx42SeedMergeCard(t, db, repoA, objA.ID, "c-a", "a.txt", "a\n", []string{cx42GateCmd(t, gateA)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	lockKeyA := mergeObjectiveLockKey(ctx, db, objA)
	if !r.async.InFlightMerge(lockKeyA) {
		t.Fatal("o-a merge was not in flight")
	}
	cx42AssertMergeCursor(t, db, r, objA.ID)

	// Independent branches: o-b fails fast and stays runnable; o-c can merge.
	objB := model.Objective{ID: "o-b", Project: projB.ID, Title: "fast-fail B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "missing-b"}
	objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "healthy C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objB, &objC} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	beforeC := rev(t, repoC, "main")
	cx42SeedMergeCard(t, db, repoB, objB.ID, "c-b", "b.txt", "b\n", []string{"true"})
	cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "c\n", []string{"true"})
	lockKeyB := mergeObjectiveLockKey(ctx, db, objB)

	// maxMerge=2 and o-a holds one slot. Visiting o-a must not pin the cursor
	// on itself, or o-b takes the remaining slot on every later tick.
	cx42PromptTick(t, r)
	if !processAlive(pidA) || !r.async.InFlightMerge(lockKeyA) {
		t.Fatal("o-a finished before its gate was released")
	}
	// o-b can fail before Tick returns. A finished o-c is not "not yet
	// submitted": only a still-queued c-c means the cursor should sit on o-c.
	if !cx42MergeInFlight(r, objC.ID) {
		got, err := db.GetCard(ctx, "c-c")
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.CardMerged {
			cx42AssertMergeCursor(t, db, r, objC.ID)
			cx42Wait(t, "o-b fast-fail finish", func() bool { return !r.async.InFlightMerge(lockKeyB) })
			cx42PromptTick(t, r)
		}
	}
	cx42Wait(t, "o-c merge while o-a blocked", func() bool {
		c, err := db.GetCard(ctx, "c-c")
		return err == nil && c.Status == model.CardMerged
	})
	if !processAlive(pidA) || !r.async.InFlightMerge(lockKeyA) {
		t.Fatal("o-c merge waited until o-a finished")
	}
	if afterC := rev(t, repoC, "main"); afterC == beforeC {
		t.Fatalf("repoC main did not advance from %s", beforeC)
	}
	gotB, err := db.GetCard(ctx, "c-b")
	if err != nil || gotB.Status != model.CardMergeQueued {
		t.Fatalf("fast-fail card c-b status=%q err=%v", gotB.Status, err)
	}
}

func TestCX42AsyncMergeLateSharedBranchPinsCursor(t *testing.T) {
	home, db, repoAB := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	baseDir := filepath.Dir(repoAB)
	repoC := filepath.Join(baseDir, "repo-c")
	cx42InitRepo(t, repoAB)
	cx42InitRepo(t, repoC)

	projAB := model.Project{ID: "p-ab", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-ab"), TestCmd: "true"}
	projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
	for _, p := range []*model.Project{&projAB, &projC} {
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	objA := model.Objective{ID: "o-a", Project: projAB.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objA); err != nil {
		t.Fatal(err)
	}
	gateA := filepath.Join(t.TempDir(), "gate-a")
	gateA2 := filepath.Join(t.TempDir(), "gate-a2")
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a1", "a1.txt", "from-a1\n", []string{cx42GateCmd(t, gateA)})
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a2", "a2.txt", "from-a2\n", []string{cx42GateCmd(t, gateA2)})

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	// Alone, n=1, so a successful submit wraps mergeCursor back onto o-a.
	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	lockAB := mergeObjectiveLockKey(ctx, db, objA)
	if !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a merge was not in flight")
	}
	cx42AssertMergeCursor(t, db, r, objA.ID)

	objB := model.Objective{ID: "o-b", Project: projAB.ID, Title: "queued B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "other C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objB, &objC} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	if mergeObjectiveLockKey(ctx, db, objB) != lockAB {
		t.Fatal("o-b does not share o-a's branch lock")
	}
	gateB := filepath.Join(t.TempDir(), "gate-b")
	cx42SeedMergeCard(t, db, repoAB, objB.ID, "c-b", "b.txt", "from-b\n", []string{cx42GateCmd(t, gateB)})
	beforeC := rev(t, repoC, "main")
	cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "from-c\n", []string{"true"})

	// Cursor was still on o-a. o-b is recorded as the branch waiter, and
	// submitting o-c wraps the cursor back to o-a instead of pinning o-b.
	cx42PromptTick(t, r)
	cx42AssertMergeCursor(t, db, r, objA.ID)
	cx42AssertBranchWait(t, r, lockAB, objB.ID)
	if !processAlive(pidA) || !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a finished before its gate was released")
	}
	if _, err := os.Stat(gateB); !os.IsNotExist(err) {
		t.Fatalf("o-b started while o-a held the shared branch: err=%v", err)
	}
	cx42Wait(t, "o-c merge while o-a blocked", func() bool {
		c, err := db.GetCard(ctx, "c-c")
		return err == nil && c.Status == model.CardMerged
	})
	if afterC := rev(t, repoC, "main"); afterC == beforeC {
		t.Fatalf("repoC main did not advance from %s", beforeC)
	}
	cx42AssertMergeCursor(t, db, r, objA.ID)
	cx42AssertBranchWait(t, r, lockAB, objB.ID)

	cx42ReleaseGate(t, gateA)
	cx42Wait(t, "o-a first card finish", func() bool { return !r.async.InFlightMerge(lockAB) })
	gotA2, err := db.GetCard(ctx, "c-a2")
	if err != nil || gotA2.Status != model.CardMergeQueued {
		t.Fatalf("c-a2 status=%q err=%v, want still queued", gotA2.Status, err)
	}
	cx42PromptTick(t, r)
	if !cx42MergeInFlight(r, objB.ID) || cx42MergeInFlight(r, objA.ID) {
		t.Fatalf("shared branch slot went to o-a (cursor=%d), want o-b", r.mergeCursor)
	}
	cx42WaitPID(t, gateB)
	if _, err := os.Stat(gateA2); !os.IsNotExist(err) {
		t.Fatalf("c-a2 acceptance started while o-b held the branch: err=%v", err)
	}
}

func TestCX42AsyncMergeIdleSharedBranchDoesNotFreezeCursor(t *testing.T) {
	home, db, repoAB := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	ctx := context.Background()

	baseDir := filepath.Dir(repoAB)
	repoC := filepath.Join(baseDir, "repo-c")
	cx42InitRepo(t, repoAB)
	cx42InitRepo(t, repoC)

	projAB := model.Project{ID: "p-ab", RepoPath: repoAB, WorktreeRoot: filepath.Join(baseDir, "wt-ab"), TestCmd: "true"}
	projC := model.Project{ID: "p-c", RepoPath: repoC, WorktreeRoot: filepath.Join(baseDir, "wt-c"), TestCmd: "true"}
	for _, p := range []*model.Project{&projAB, &projC} {
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	objA := model.Objective{ID: "o-a", Project: projAB.ID, Title: "slow A", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	objB := model.Objective{ID: "o-b", Project: projAB.ID, Title: "idle B", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	for _, o := range []*model.Objective{&objA, &objB} {
		if err := db.CreateObjective(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	gateA := filepath.Join(t.TempDir(), "gate-a")
	cx42SeedMergeCard(t, db, repoAB, objA.ID, "c-a", "a.txt", "from-a\n", []string{cx42GateCmd(t, gateA)})
	dep := model.Card{ID: "c-b-dep", Objective: objB.ID, Kind: model.KindDev, Title: "unfinished dep", Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &dep); err != nil {
		t.Fatal(err)
	}
	branch(t, repoAB, objB.ID, "c-b", "b.txt", "from-b\n")
	held := model.Card{
		ID: "c-b", Objective: objB.ID, Kind: model.KindDev, Title: "c-b", Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{dep.ID}, Acceptance: []string{"true"},
	}
	if err := db.CreateCard(ctx, &held); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	r.Engine = func(context.Context, string) error { return nil }
	r.bindStore(db)
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	r.enableAsyncChecks(runCtx, 2, 2)
	t.Cleanup(r.shutdownAsyncChecks)

	svc := r.mergeService(db)
	pending, err := svc.HasPendingWork(ctx, objB.ID)
	if err != nil || pending {
		t.Fatalf("HasPendingWork(o-b) = (%v, %v), want (false, nil)", pending, err)
	}
	lockAB := mergeObjectiveLockKey(ctx, db, objA)
	if lockAB != mergeObjectiveLockKey(ctx, db, objB) {
		t.Fatal("o-b does not share o-a's branch lock")
	}

	cx42PromptTick(t, r)
	pidA := cx42WaitPID(t, gateA)
	if !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a merge was not in flight")
	}
	// Submitting o-a advances onto o-b. o-b has no pending work, so it must
	// not count as a skipped runnable target.
	cx42AssertMergeCursor(t, db, r, objB.ID)

	objC := model.Objective{ID: "o-c", Project: projC.ID, Title: "other C", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateObjective(ctx, &objC); err != nil {
		t.Fatal(err)
	}
	beforeC := rev(t, repoC, "main")
	cx42SeedMergeCard(t, db, repoC, objC.ID, "c-c", "c.txt", "from-c\n", []string{"true"})

	cx42PromptTick(t, r)
	if !processAlive(pidA) || !r.async.InFlightMerge(lockAB) {
		t.Fatal("o-a finished before its gate was released")
	}
	// o-c was submitted with nothing deferred, so the cursor wraps to o-a.
	// Pinning on o-b would have left it there.
	cx42AssertMergeCursor(t, db, r, objA.ID)
	cx42Wait(t, "o-c merge while o-a blocked", func() bool {
		c, err := db.GetCard(ctx, "c-c")
		return err == nil && c.Status == model.CardMerged
	})
	if afterC := rev(t, repoC, "main"); afterC == beforeC {
		t.Fatalf("repoC main did not advance from %s", beforeC)
	}
	gotB, err := db.GetCard(ctx, "c-b")
	if err != nil || gotB.Status != model.CardMergeQueued {
		t.Fatalf("idle c-b status=%q err=%v", gotB.Status, err)
	}
}
