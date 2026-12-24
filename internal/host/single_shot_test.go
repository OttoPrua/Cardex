//go:build !windows

package host_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

type singleShotFixture struct {
	home, dir, work string
	db              *store.Store
	a               model.Attempt
	card            model.Card
}

func setupSingleShot(t *testing.T, limit time.Duration, script string) singleShotFixture {
	t.Helper()
	ctx := t.Context()
	home := t.TempDir()
	f := singleShotFixture{home: home, dir: filepath.Join(home, "attempts", "a1"), work: filepath.Join(home, "work")}
	for _, p := range []string{f.dir, f.work, filepath.Join(home, "bin")} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for p, body := range map[string]string{
		filepath.Join(home, "bin", "cursor-agent"): "#!/bin/sh\n" + script,
		filepath.Join(f.dir, "prompt.txt"):         "synthetic prompt\n",
		filepath.Join(f.dir, "hard-duration"):      limit.String(),
	} {
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(home, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	var err error
	f.db, err = store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Close() })
	project := model.Project{ID: "p", RepoPath: f.work, Sandbox: "off"}
	objective := model.Objective{ID: "o", Title: "test", Project: project.ID, Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	channel := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"spike-fixture-model"}}
	f.card = model.Card{ID: "c1", Objective: objective.ID, Kind: model.KindSpike, Title: "probe", Status: model.CardReady, Channel: channel.ID, Model: channel.Models[0], Acceptance: []string{"true"}}
	f.a = model.Attempt{ID: "a1", Card: f.card.ID, Route: model.Route{Channel: channel.ID, Model: f.card.Model}, Worktree: f.work, PromptPath: filepath.Join(f.dir, "prompt.txt")}
	for _, create := range []func() error{
		func() error { return f.db.CreateProject(ctx, &project) },
		func() error { return f.db.CreateObjective(ctx, &objective) },
		func() error { return f.db.CreateChannel(ctx, &channel) },
		func() error { return f.db.CreateSingleShotCard(ctx, &f.card, limit) },
		func() error {
			ok, err := f.db.ReserveSingleShot(ctx, f.card, f.a.ID, time.Now())
			if !ok && err == nil {
				t.Fatal("reservation refused")
			}
			return err
		},
		func() error { return f.db.CreateAttempt(ctx, &f.a) },
		func() error { f.card.Status = model.CardRunning; return f.db.UpdateCard(ctx, &f.card) },
		func() error {
			ok, err := f.db.IssueSingleShotLaunch(ctx, f.a, time.Now())
			if !ok && err == nil {
				t.Fatal("launch refused")
			}
			return err
		},
	} {
		if err := create(); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func truePath(t *testing.T) string {
	t.Helper()
	for _, path := range []string{"/usr/bin/true", "/bin/true"} {
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() {
			return path
		}
	}
	path, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func awaitSingleShotFile(t *testing.T, path string) {
	t.Helper()
	// Race-instrumented supervisor startup can exceed a couple of seconds when
	// the host suite is busy. Success still returns as soon as the file exists.
	end := time.Now().Add(15 * time.Second)
	for time.Now().Before(end) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("missing execution marker %s", filepath.Base(path))
}

// Under scheduling pressure the independent host deadline may win instead
// of the worker. Its exit is unavailable, never synthesized.
func validStoppedSingleShotReceipt(r model.SingleShotExit) bool {
	if r.Exit == nil {
		return r.StartUnknown && !r.Started && !r.GroupGone
	}
	return *r.Exit == 137 && r.Started && !r.StartUnknown && r.GroupGone
}

func singleShotExitLabel(r model.SingleShotExit) string {
	if r.Exit == nil {
		return "unreported"
	}
	return strconv.Itoa(*r.Exit)
}

func TestSingleShotHostDeadlineReapsGroup(t *testing.T) {
	// The budget has to outlast supervisor startup under -race, and the
	// background child has to outlast that budget so the deadline reaps it.
	const limit = 2 * time.Second
	f := setupSingleShot(t, limit, `
printf '%s\n' "$@" > requested-argv
(sleep 8; : > child-after-deadline) </dev/null >/dev/null 2>&1 &
printf '%s\n' "$!" > child-pid
wait
`)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, f.home, f.a.ID) }()
	awaitSingleShotFile(t, filepath.Join(f.work, "child-pid"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("protected host did not settle")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || exit.Stop != "deadline" || !validStoppedSingleShotReceipt(exit) || a.ErrorClass != model.ErrorTimeout {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "child-after-deadline")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("descendant ran after approved budget: %v", err)
	}
	argv, err := os.ReadFile(filepath.Join(f.work, "requested-argv"))
	if err != nil || !strings.Contains(string(argv), "--model\nspike-fixture-model\n") {
		t.Fatalf("requested route not passed through: %s %v", argv, err)
	}
	child, err := os.ReadFile(filepath.Join(f.work, "child-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(child)))
	if err != nil || alive(pid) {
		t.Fatalf("descendant %d remained alive: %v", pid, err)
	}
	t.Logf("requested cursor/spike-fixture-model; attempt=%s limit=%s elapsed=%s exit=%s class=%s child reaped", a.ID, limit, exit.Elapsed.Round(time.Millisecond), singleShotExitLabel(exit), a.ErrorClass)
}

func TestSingleShotHostAuthenticExitAndDuplicate(t *testing.T) {
	f := setupSingleShot(t, 2*time.Second, `
printf 'invoked\n' >> counted
printf '%s\n' '{"type":"result","is_error":false,"usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":3}}'
exit 23
`)
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || !exit.Started || exit.Stop != "" || exit.Exit == nil || *exit.Exit != 23 || a.Exit == nil || *a.Exit != 23 {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	raw, err := json.Marshal(exit.UsageReceipt)
	if err != nil || !strings.Contains(string(raw), `"cache_read":3`) || a.Usage.Tokens != 17 {
		t.Fatalf("usage=%+v evidence=%s err=%v", a.Usage, raw, err)
	}
	counter, err := os.ReadFile(filepath.Join(f.work, "counted"))
	if err != nil || string(counter) != "invoked\n" {
		t.Fatalf("spawn count: %q %v", counter, err)
	}
	out, err := os.ReadFile(filepath.Join(f.dir, "output.log"))
	if err != nil || !strings.Contains(string(out), "cacheReadTokens") {
		t.Fatalf("second host touched first host log: %q %v", out, err)
	}
}

func TestSingleShotHostMismatchStopsBeforeAnyChild(t *testing.T) {
	f := setupSingleShot(t, 15*time.Minute, ": > unexpected-spawn\n")
	if err := os.WriteFile(filepath.Join(f.dir, "hard-duration"), []byte("1h"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	ss, err := f.db.SingleShot(t.Context(), f.card.ID)
	a, _ := loadAttempt(t, f.home, f.a.ID)
	if err != nil || !ss.Stopped || ss.HostClaimed || a.Exit != nil || a.EndedAt.IsZero() {
		t.Fatalf("authorization=%+v attempt=%+v err=%v", ss, a, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "unexpected-spawn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unauthorized child: %v", err)
	}
}

func TestSingleShotHostContextCancellationAndConcurrentDuplicate(t *testing.T) {
	f := setupSingleShot(t, 5*time.Second, `
printf 'invoked\n' >> counted
: > ready-to-cancel
sleep 30
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, f.home, f.a.ID) }()
	awaitSingleShotFile(t, filepath.Join(f.work, "ready-to-cancel"))
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not stop host before its wall-clock limit")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || exit.Stop != "canceled" || !validStoppedSingleShotReceipt(exit) || a.ErrorClass == model.ErrorTimeout {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	counter, err := os.ReadFile(filepath.Join(f.work, "counted"))
	if err != nil || string(counter) != "invoked\n" {
		t.Fatalf("spawn count %q %v", counter, err)
	}
	t.Logf("requested cursor/spike-fixture-model; attempt=%s elapsed=%s exit=%s stop=%s actual spawns=1", a.ID, exit.Elapsed.Round(time.Millisecond), singleShotExitLabel(exit), exit.Stop)
}

func TestSingleShotHostObjectiveCancellation(t *testing.T) {
	f := setupSingleShot(t, 5*time.Second, ": > objective-cancel-ready\nsleep 30\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, f.home, f.a.ID) }()
	awaitSingleShotFile(t, filepath.Join(f.work, "objective-cancel-ready"))
	o, err := f.db.GetObjective(t.Context(), f.card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	o.Status = model.ObjectiveCanceled
	if err := f.db.UpdateObjective(t.Context(), &o); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("objective cancel did not stop host before its wall-clock limit")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || exit.Stop != "canceled" || !validStoppedSingleShotReceipt(exit) || a.ErrorClass == model.ErrorTimeout {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	t.Logf("objective canceled; attempt=%s elapsed=%s exit=%s stop=%s", a.ID, exit.Elapsed.Round(time.Millisecond), singleShotExitLabel(exit), exit.Stop)
}

func TestSingleShotHostNaturalExitAndExplicitRunnerFault(t *testing.T) {
	for _, tc := range []struct {
		name, output, stop string
	}{
		{name: "success", output: `{"type":"result","is_error":false,"result":"answer"}`},
		{name: "runner failure", output: `{"type":"result","is_error":true}`, stop: "runner_failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSingleShot(t, 2*time.Second, "printf '%s\\n' '"+tc.output+"'\nexit 0\n")
			if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
				t.Fatal(err)
			}
			a, _ := loadAttempt(t, f.home, f.a.ID)
			exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
			if err != nil || !exit.Started || exit.Stop != tc.stop || exit.Exit == nil || *exit.Exit != 0 || a.ErrorClass == model.ErrorTimeout {
				t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
			}
		})
	}
}

func TestSingleShotHostCannotAcceptStaleResult(t *testing.T) {
	f := setupSingleShot(t, 15*time.Minute, ": > unexpected-spawn\n")
	if err := os.WriteFile(filepath.Join(f.work, ".cardex-result.md"), []byte("old result"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || exit.Started || exit.Stop != "start_failed" || exit.Exit != nil ||
		a.ErrorClass != model.ErrorLaunchFailed || !strings.Contains(a.ErrorExcerpt, "already contains a result") {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "unexpected-spawn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unauthorized child: %v", err)
	}
}

func TestSingleShotHostNoSpawnBeforeDurableSupervisorGate(t *testing.T) {
	f := setupSingleShot(t, 2*time.Second, ": > unexpected-spawn\n")
	db, err := sql.Open("sqlite", filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER fail_supervisor_admission BEFORE INSERT ON events
		  WHEN NEW.event_type='single_shot_supervisor_admitted'
		  BEGIN SELECT RAISE(ABORT, 'synthetic gate fsync failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := host.Run(t.Context(), f.home, f.a.ID); err != nil {
		t.Fatal(err)
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || exit.Started || exit.Exit != nil || exit.Stop != "host_failure" || a.Exit != nil {
		t.Fatalf("attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "unexpected-spawn")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child started before durable gate: %v", err)
	}
}

func TestSingleShotHostRecoveryDoesNotSignalUnownedGroup(t *testing.T) {
	f := setupSingleShot(t, 2*time.Second, "exit 0\n")
	deadHost := exec.Command(truePath(t))
	if err := deadHost.Run(); err != nil {
		t.Fatal(err)
	}
	claimed, err := f.db.ClaimSingleShotHost(t.Context(), &f.a, deadHost.Process.Pid, time.Now().Add(-time.Minute))
	if err != nil || !claimed {
		t.Fatalf("claim=%t err=%v", claimed, err)
	}
	unrelated := exec.Command("/bin/sleep", "30")
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.SignalProcess(unrelated.Process.Pid, syscall.SIGKILL); _ = unrelated.Wait() }()
	if err := os.WriteFile(filepath.Join(f.dir, "executor.pgid"), []byte(strconv.Itoa(unrelated.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := host.Reconcile(t.Context(), f.home); err != nil {
		t.Fatal(err)
	}
	if !alive(unrelated.Process.Pid) {
		t.Fatal("recovery signaled unrelated live process")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	if a.Exit != nil || a.EndedAt.IsZero() || a.Outcome == model.OutcomePassed {
		t.Fatalf("lost host produced a trusted executor receipt: %+v", a)
	}
}

func TestSingleShotHostStalledSupervisorCannotExtendDeadline(t *testing.T) {
	// The race-instrumented supervisor opens SQLite and claims admission
	// inside the budget. Leave time for that startup before stopping it.
	const limit = 2 * time.Second
	f := setupSingleShot(t, limit, `
: > ready-to-stall
sleep 3
: > exit-zero-marker
exit 0
`)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, f.home, f.a.ID) }()
	awaitSingleShotFile(t, filepath.Join(f.work, "ready-to-stall"))
	wouldExit := time.Now().Add(3 * time.Second)
	pid := admittedSupervisorPID(t, f)
	if err := host.SignalProcess(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	settled := false
	defer func() {
		if !settled {
			_ = host.SignalProcess(pid, syscall.SIGCONT)
		}
	}()
	select {
	case err := <-done:
		settled = true
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("outer host watchdog did not settle stopped supervisor")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	exit, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || !exit.StartUnknown || exit.Elapsed < limit || exit.Elapsed > limit+250*time.Millisecond ||
		exit.Exit != nil || a.Exit != nil || exit.Stop != "deadline" || a.ErrorClass != model.ErrorTimeout {
		t.Fatalf("stopped supervisor did not produce an authentic deadline: attempt=%+v exit=%+v err=%v", a, exit, err)
	}
	time.Sleep(time.Until(wouldExit))
	if _, err := os.Stat(filepath.Join(f.work, "exit-zero-marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("executor outlived deadline while supervisor was stopped: %v", err)
	}
	t.Logf("attempt=%s actual exit=unobserved elapsed=%s limit=%s stop=%s; late marker absent", a.ID, exit.Elapsed.Round(time.Millisecond), limit, exit.Stop)
}

func admittedSupervisorPID(t *testing.T, f singleShotFixture) int {
	t.Helper()
	events, err := f.db.ListEvents(t.Context(), "attempt:"+f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "single_shot_supervisor_admitted" {
			continue
		}
		var admission struct {
			PID int `json:"supervisor_pid"`
		}
		if err := json.Unmarshal(event.Data, &admission); err != nil || admission.PID <= 1 {
			t.Fatalf("invalid supervisor admission: %q %v", event.Data, err)
		}
		return admission.PID
	}
	t.Fatal("executor started without a supervisor admission")
	return 0
}

func TestSingleShotHostSupervisorDeathReapsOwnedGroup(t *testing.T) {
	f := setupSingleShot(t, 5*time.Second, `
printf '%s\n' "$$" > executor-pid
(sleep 1; : > escaped-marker) </dev/null >/dev/null 2>&1 &
printf '%s\n' "$!" > worker-crash-ready
wait
`)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(ctx, f.home, f.a.ID) }()
	awaitSingleShotFile(t, filepath.Join(f.work, "worker-crash-ready"))
	readPID := func(name string) int {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(f.work, name))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil || pid <= 1 {
			t.Fatalf("invalid fixture pid %q: %v", data, err)
		}
		return pid
	}
	worker, executor, child := admittedSupervisorPID(t, f), readPID("executor-pid"), readPID("worker-crash-ready")
	for _, pid := range []int{executor, child} {
		pgid, err := syscall.Getpgid(pid)
		if err != nil || pgid != worker {
			t.Fatalf("fixture process %d not in supervisor's group %d: pgid=%d err=%v", pid, worker, pgid, err)
		}
	}
	if err := host.SignalProcess(worker, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("host did not settle after supervisor loss")
	}
	until := time.Now().Add(time.Second)
	for (alive(executor) || alive(child)) && time.Now().Before(until) {
		time.Sleep(5 * time.Millisecond)
	}
	if alive(executor) || alive(child) {
		t.Fatal("host left executor or same-group descendant running")
	}
	a, _ := loadAttempt(t, f.home, f.a.ID)
	got, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || got.Started || !got.StartUnknown || got.Exit != nil || got.Stop != "host_failure" || a.Exit != nil {
		t.Fatalf("supervisor exit was substituted for executor exit: attempt=%+v receipt=%+v err=%v", a, got, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "escaped-marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a same-group child executed after loss: %v", err)
	}
}

// The primary can exit zero and close stdio while an ordinary same-group
// descendant still runs. Do not mistake the group's pinned numeric leader
// (the moved worker PID) for the worker's current group.
func TestSingleShotHostSuccessfulLeaderStillReapsSilentChild(t *testing.T) {
	f := setupSingleShot(t, 2*time.Second, `
	(sleep 3; printf overdue > child-marker) </dev/null >/dev/null 2>&1 &
	echo "$!" > child-pid
	exit 0
	`)
	err := host.Run(t.Context(), f.home, f.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(f.work, "child-pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || alive(pid) {
		t.Fatalf("same-group child still alive: %d %v", pid, err)
	}
	if _, err := os.Stat(filepath.Join(f.work, "child-marker")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child ran past cutoff: %v", err)
	}
	receipt, err := f.db.SingleShotExit(t.Context(), f.a.ID)
	if err != nil || receipt.Stop != "deadline" || (receipt.Exit != nil && *receipt.Exit != 0) {
		t.Fatalf("leader exit cannot be treated as group success: %+v %v", receipt, err)
	}
}
