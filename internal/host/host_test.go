package host_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/sandbox"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestMain(m *testing.M) {
	if code, ok := host.RunSingleShotWorker(os.Args[1:]); ok {
		os.Exit(code)
	}
	if os.Getenv("CARDEX_HOST_REEXEC") == "1" {
		home := os.Getenv("CARDEX_REEXEC_HOME")
		id := os.Getenv("CARDEX_REEXEC_ATTEMPT")
		if err := host.Run(context.Background(), home, id); err != nil {
			fmt.Fprintf(os.Stderr, "host reexec: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type recordingManager struct {
	calls int
	msg   string
	hash  string
	err   error
}

func (m *recordingManager) Commit(_ context.Context, _, message string) (string, error) {
	m.calls++
	m.msg = message
	return m.hash, m.err
}

func (m *recordingManager) Create(context.Context, workspace.CreateRequest) (workspace.Worktree, error) {
	return workspace.Worktree{}, errors.New("not used")
}

func (m *recordingManager) Diff(context.Context, string, string) (workspace.Diff, error) {
	return workspace.Diff{}, errors.New("not used")
}

func (m *recordingManager) Remove(context.Context, string) error { return errors.New("not used") }

func (m *recordingManager) BlockPush(context.Context, string) error { return errors.New("not used") }

func seedAttempt(t *testing.T, hardTokens int64, build func(work string) any) (home, id, work string) {
	t.Helper()
	return seedPrepared(t, t.TempDir(), model.RunnerFake, "", hardTokens, build)
}

func seedPrepared(t *testing.T, home string, rn model.RunnerName, profile string, hardTokens int64, build func(work string) any) (string, string, string) {
	t.Helper()
	return seedPreparedCard(t, home, rn, profile, hardTokens, nil, build)
}

func seedPreparedCard(t *testing.T, home string, rn model.RunnerName, profile string, hardTokens int64, edit func(*model.Card), build func(work string) any) (string, string, string) {
	t.Helper()
	id := "a1"
	work := filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ch := model.Channel{
		ID: "ch1", Runner: rn, Health: model.HealthOK, Tier: model.TierT2,
		Family: "fake", Models: []string{"fake"}, EngineProfile: profile,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "c1", Kind: model.KindDev, Status: model.CardReady, Title: "t",
		Objective: "o", Node: "n", Budget: model.Budget{SoftTokens: 1, HardTokens: hardTokens},
	}
	if edit != nil {
		edit(&card)
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "attempts", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
		t.Fatal(err)
	}
	if build != nil {
		raw, err := json.Marshal(build(work))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "script.json"), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prompt := filepath.Join(home, "prompt.md")
	if err := os.WriteFile(prompt, []byte("prompt body\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: id, Card: "c1", Index: 0,
		Route:      model.Route{Channel: "ch1", Model: "fake"},
		Worktree:   work,
		PromptPath: prompt,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return home, id, work
}

func loadAttempt(t *testing.T, home, id string) (model.Attempt, []model.Event) {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	attempt, err := db.GetAttempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	events, err := db.ListEvents(ctx, "attempt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	return attempt, events
}

func eventData(t *testing.T, events []model.Event) string {
	t.Helper()
	var b strings.Builder
	for _, ev := range events {
		b.WriteString(ev.Type)
		b.WriteByte('\n')
		b.Write(ev.Data)
		b.WriteByte('\n')
	}
	return b.String()
}

func eventType(events []model.Event, kind string) (model.Event, bool) {
	for _, ev := range events {
		if ev.Type == kind {
			return ev, true
		}
	}
	return model.Event{}, false
}

func alive(pid int) bool {
	err := host.SignalProcess(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func TestRunCapturesBothStreamsUsageAndPrompt(t *testing.T) {
	payload := strings.Repeat("A", 140*1024) + "\nSTDOUT-MARKER-r2a\ntokens=42\n"
	home, id, _ := seedAttempt(t, 1, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"output": payload,
					"stderr": "STDERR-MARKER-r2a\n",
					"env":    map[string]string{"ANTHROPIC_AUTH_TOKEN": "SECRET-FAKE-TOKEN"},
				},
			},
		}
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"engines":{"kimi":{"base_url":"https://api.kimi.com/coding/","auth_value":"SECRET-ENGINE-VALUE"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := &recordingManager{hash: "deadbeef"}
	drives := runner.FakeDriveCount()
	if err := host.Run(host.WithWorkspace(context.Background(), mgr), home, id); err != nil {
		t.Fatal(err)
	}
	if runner.FakeDriveCount() != drives {
		t.Fatal("Drive ran without a PTY")
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	if !strings.Contains(log, payload) || !strings.Contains(log, "STDERR-MARKER-r2a") {
		t.Fatalf("log dropped a stream (%d bytes)", len(logb))
	}
	if !strings.Contains(log, "tty=0") {
		t.Fatalf("non-PTY child did not report tty=0: %s", log[:min(200, len(log))])
	}
	prompt := filepath.Join(home, "prompt.md")
	if !strings.Contains(log, "prompt="+prompt) {
		t.Fatalf("prompt path did not reach the child: %s", log[:min(300, len(log))])
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Exit == nil || *attempt.Exit != 0 {
		t.Fatalf("exit %#v", attempt.Exit)
	}
	if attempt.EndedAt.IsZero() || attempt.PID != os.Getpid() {
		t.Fatalf("ended %v pid %d", attempt.EndedAt, attempt.PID)
	}
	if attempt.Usage.Tokens != 42 || attempt.Usage.Source != "fake" || attempt.Usage.Confidence != 1 {
		t.Fatalf("usage %+v", attempt.Usage)
	}
	finish, ok := eventType(events, "host_finish")
	var audited struct {
		Usage runner.UsageReceipt `json:"usage_receipt"`
	}
	if !ok || json.Unmarshal(finish.Data, &audited) != nil || audited.Usage.Total == nil ||
		*audited.Usage.Total != 42 || audited.Usage.Input != nil || audited.Usage.ToolCalls != nil {
		t.Fatalf("invalid safe usage receipt: %s", finish.Data)
	}
	if attempt.Outcome != "" {
		t.Fatalf("outcome %q", attempt.Outcome)
	}
	if attempt.HeadCommit != "deadbeef" || mgr.calls != 1 || !strings.Contains(mgr.msg, "c1") || !strings.Contains(mgr.msg, id) {
		t.Fatalf("commit calls=%d msg=%q head=%q", mgr.calls, mgr.msg, attempt.HeadCommit)
	}
	start, ok := eventType(events, "host_start")
	if !ok || strings.Contains(string(start.Data), `"pty":true`) || strings.Contains(string(start.Data), `"drive":true`) {
		t.Fatalf("start event %#v", start)
	}
	row, err := json.Marshal(attempt)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SECRET-FAKE-TOKEN", "SECRET-ENGINE-VALUE"} {
		if strings.Contains(log, secret) || strings.Contains(eventData(t, events), secret) || strings.Contains(string(row), secret) {
			t.Fatalf("secret %s leaked", secret)
		}
	}
}

func TestRunPTYCallsDrive(t *testing.T) {
	home, id, _ := seedAttempt(t, 1, func(string) any {
		return map[string]any{
			"needs_pty": true,
			"attempts": map[string]any{
				"0": map[string]any{"output": "pty-marker\n"},
			},
		}
	})
	drives := runner.FakeDriveCount()
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	if runner.FakeDriveCount() != drives+1 {
		t.Fatalf("Drive count %d want %d", runner.FakeDriveCount(), drives+1)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	if !strings.Contains(log, "tty=1") || !strings.Contains(log, "pty-marker") {
		t.Fatalf("pty log %q", log)
	}
	_, events := loadAttempt(t, home, id)
	start, ok := eventType(events, "host_start")
	if !ok || !strings.Contains(string(start.Data), `"pty":true`) || !strings.Contains(string(start.Data), `"drive":true`) {
		t.Fatalf("start event %s", start.Data)
	}
}

func TestRunKillsProcessGroup(t *testing.T) {
	var home, id, work string
	home, id, work = seedAttempt(t, 1, func(work string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"sleep":             "30s",
					"grandchild_marker": filepath.Join(work, "late.txt"),
					"grandchild_after":  "15s",
					"output":            "should-not-finish\n",
				},
			},
		}
	})
	if err := os.WriteFile(filepath.Join(home, "attempts", id, "hard-duration"), []byte("400ms"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed > 8*time.Second {
		t.Fatalf("host waited %s", elapsed)
	}
	raw, err := os.ReadFile(filepath.Join(work, "grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatalf("grandchild %d still alive", pid)
	}
	if _, err := os.Stat(filepath.Join(work, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("grandchild marker: %v", err)
	}
	logb, _ := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if strings.Contains(string(logb), "should-not-finish") {
		t.Fatal("child ran to completion")
	}
	attempt, _ := loadAttempt(t, home, id)
	if attempt.Exit == nil || *attempt.Exit == 0 {
		t.Fatalf("exit %#v", attempt.Exit)
	}
	if attempt.Outcome != "" || attempt.EndedAt.IsZero() || attempt.ErrorClass != model.ErrorTimeout {
		t.Fatalf("attempt ended %v outcome %q class %q", attempt.EndedAt, attempt.Outcome, attempt.ErrorClass)
	}
	if !strings.Contains(attempt.ErrorExcerpt, "hard-limit timeout") {
		t.Fatalf("excerpt %q", attempt.ErrorExcerpt)
	}
}

func TestHardTokensDoNotArmTimer(t *testing.T) {
	home, id, _ := seedAttempt(t, 1, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{"sleep": "1500ms", "output": "slept\ntokens=3\n"},
			},
		}
	})
	// A one-millisecond global host key must not arm the timer. The name is
	// split so this file does not become a deadline source.
	decoy := []byte(`{"host":{"` + "hard_" + "duration" + `":"1ms"}}`)
	if err := os.WriteFile(filepath.Join(home, "config.json"), decoy, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, "attempts", id, "hard-duration")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("missing duration started the executor: %s", time.Since(start))
	}
	if _, err := os.Stat(filepath.Join(home, "attempts", id, "output.log")); !os.IsNotExist(err) {
		t.Fatalf("executor output: %v", err)
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Exit != nil || attempt.ErrorClass == model.ErrorTimeout || !strings.Contains(attempt.ErrorExcerpt, "missing") {
		t.Fatalf("attempt exit %#v class %q excerpt %q", attempt.Exit, attempt.ErrorClass, attempt.ErrorExcerpt)
	}
	if _, ok := eventType(events, "host_start"); ok {
		t.Fatal("host started without a duration")
	}
	ev, ok := eventType(events, "needs_review")
	if !ok || !strings.Contains(string(ev.Data), "missing") {
		t.Fatalf("review event %#v", ev)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	card, err := db.GetCard(context.Background(), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if card.Status != model.CardNeedsInput {
		t.Fatalf("card status %q", card.Status)
	}
}

type captureFailManager struct {
	*recordingManager
	head string
	err  error
}

func (m *captureFailManager) CommitCandidate(context.Context, string, string, string, string, string, bool) (string, error) {
	return m.head, m.err
}

func TestManagedCaptureFailureLeavesDispositionToHarvest(t *testing.T) {
	home := t.TempDir()
	home, id, work := seedPreparedCard(t, home, model.RunnerFake, "", 1, func(c *model.Card) { c.Sandbox = "off" }, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"output":    "{\"type\":\"error\",\"message\":\"quota exceeded\"}\n",
					"exit_code": 3,
				},
			},
		}
	})
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	firstDB := db
	t.Cleanup(func() { _ = firstDB.Close() })
	ctx := context.Background()
	proj := model.Project{ID: "p", RepoPath: work}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetCard(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardRunning
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(work, "untracked-capture.txt")
	if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr := &captureFailManager{recordingManager: &recordingManager{}, head: "should-not-stick", err: errors.New("untracked product file:\n\x1b[31m\u202eproduct.txt")}
	if err := host.Run(host.WithWorkspace(ctx, mgr), home, id); err != nil {
		t.Fatal(err)
	}
	if mgr.calls != 0 {
		t.Fatalf("managed failure fell through to Commit, calls=%d", mgr.calls)
	}
	body, err := os.ReadFile(kept)
	if err != nil || string(body) != "preserve\n" {
		t.Fatalf("checkout not preserved: %q %v", body, err)
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Outcome != "" || attempt.HeadCommit != "" || attempt.Exit == nil || *attempt.Exit != 3 || attempt.ErrorClass != model.ErrorQuotaHit {
		t.Fatalf("host pre-wrote disposition: %+v", attempt)
	}
	ev, ok := eventType(events, "workspace_commit")
	if !ok || !strings.Contains(string(ev.Data), "untracked product file:  [31m product.txt") || !strings.Contains(string(ev.Data), "quota_hit") || !strings.Contains(string(ev.Data), `"exit":3`) {
		t.Fatalf("commit event %s", ev.Data)
	}
	db, err = store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	secondDB := db
	t.Cleanup(func() { _ = secondDB.Close() })
	fresh, err := db.GetCard(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	questions, err := db.ListQuestions(ctx, "o")
	if err != nil || fresh.Status != model.CardRunning || len(questions) != 0 {
		t.Fatalf("host mutated the card: status=%s questions=%d err=%v", fresh.Status, len(questions), err)
	}
	if receipt, ok, err := host.ReadCaptureFailure(home, id, attempt.PromptPath); err != nil || ok {
		t.Fatalf("local capture receipt should be cleaned after DB commit: ok=%v err=%v receipt=%+v", ok, err, receipt)
	}
}

func TestManagedCaptureFailurePersistsAtomically(t *testing.T) {
	home := t.TempDir()
	home, id, work := seedPreparedCard(t, home, model.RunnerFake, "", 1, func(c *model.Card) { c.Sandbox = "off" }, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"output":    "ok\n",
					"exit_code": 0,
				},
			},
		}
	})
	dbPath := filepath.Join(home, "cardex.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	setupDB := db
	t.Cleanup(func() { _ = setupDB.Close() })
	ctx := context.Background()
	proj := model.Project{ID: "p", RepoPath: work}
	obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeAuto, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetCard(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardRunning
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TRIGGER fail_workspace_commit_insert
		BEFORE INSERT ON events
		WHEN NEW.event_type = 'workspace_commit'
		BEGIN
			SELECT RAISE(ABORT, 'injected workspace_commit write failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	mgr := &captureFailManager{recordingManager: &recordingManager{}, head: "should-not-stick", err: errors.New("untracked product file")}
	runErr := host.Run(host.WithWorkspace(ctx, mgr), home, id)
	if runErr == nil || !strings.Contains(runErr.Error(), "injected workspace_commit write failure") {
		t.Fatalf("host.Run error = %v, want injected workspace_commit write failure", runErr)
	}

	verifyDB, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = verifyDB.Close() })
	attempt, err := verifyDB.GetAttempt(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if attempt.Exit != nil || !attempt.EndedAt.IsZero() || attempt.HeadCommit != "" || attempt.Outcome != "" {
		t.Fatalf("attempt finish was not rolled back on workspace_commit write error: %+v", attempt)
	}
	harvestable, err := verifyDB.ListHarvestableAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range harvestable {
		if a.ID == id {
			t.Fatalf("rolled-back attempt appeared harvestable without workspace_commit receipt: %+v", a)
		}
	}
	events, err := verifyDB.ListEvents(ctx, "attempt:"+id)
	if err != nil {
		t.Fatal(err)
	}
	if ev, ok := eventType(events, "host_finish"); ok {
		t.Fatalf("host_finish was not rolled back: %+v", ev)
	}
	if ev, ok := eventType(events, "workspace_commit"); ok {
		t.Fatalf("unexpected workspace_commit event: %+v", ev)
	}
	receipt, ok, err := host.ReadCaptureFailure(home, id, attempt.PromptPath)
	if err != nil || !ok || receipt.Error != "untracked product file" || receipt.Exit == nil || *receipt.Exit != 0 {
		t.Fatalf("durable capture receipt missing after rollback: ok=%v err=%v receipt=%+v", ok, err, receipt)
	}
}

func TestReadCaptureFailureDistinguishesAbsentFromUnreadableAndMalformed(t *testing.T) {
	home := t.TempDir()
	const id = "a-receipt"
	dir := roots.AttemptDirFor(home, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if receipt, ok, err := host.ReadCaptureFailure(home, id, ""); err != nil || ok || receipt.Error != "" {
		t.Fatalf("absent receipt = (%+v, %v, %v), want (zero, false, nil)", receipt, ok, err)
	}
	path := filepath.Join(dir, "capture-failure.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := host.ReadCaptureFailure(home, id, ""); err == nil || ok {
		t.Fatalf("malformed receipt = (ok=%v, err=%v), want (false, non-nil)", ok, err)
	}
	if err := os.WriteFile(path, []byte(`{"error":"   "}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := host.ReadCaptureFailure(home, id, ""); err == nil || ok {
		t.Fatalf("empty-error receipt = (ok=%v, err=%v), want (false, non-nil)", ok, err)
	}
	if err := os.WriteFile(path, []byte(`{"error":"untracked file","exit":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	receipt, ok, err := host.ReadCaptureFailure(home, id, "")
	if err != nil || !ok || receipt.Error != "untracked file" || receipt.Exit == nil || *receipt.Exit != 3 {
		t.Fatalf("valid receipt = (%+v, %v, %v)", receipt, ok, err)
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		// Mode 000 does not prevent reads here. A directory exists but
		// cannot be read as a receipt file.
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	} else if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	var pathErr *os.PathError
	if _, ok, err := host.ReadCaptureFailure(home, id, ""); ok || !errors.As(err, &pathErr) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreadable receipt = (ok=%v, err=%v), want (false, read error)", ok, err)
	}
}

func TestManagedCaptureSuccessPreservesHeadAndExitOnEventInsertFailure(t *testing.T) {
	cases := []struct {
		name      string
		eventType string
		exitCode  int
	}{
		{name: "workspace_commit insert fails", eventType: "workspace_commit", exitCode: 0},
		{name: "host_finish insert fails", eventType: "host_finish", exitCode: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			home, id, work := seedPreparedCard(t, home, model.RunnerFake, "", 1, func(c *model.Card) { c.Sandbox = "off" }, func(string) any {
				return map[string]any{
					"attempts": map[string]any{
						"0": map[string]any{
							"output":    "ok\n",
							"exit_code": tc.exitCode,
						},
					},
				}
			})
			dbPath := filepath.Join(home, "cardex.db")
			db, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			setupDB := db
			t.Cleanup(func() { _ = setupDB.Close() })
			ctx := context.Background()
			proj := model.Project{ID: "p", RepoPath: work}
			obj := model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeAuto, FreezeMode: model.FreezeFast, Status: model.ObjectiveActive, IntegrationBranch: "main"}
			if err := db.CreateProject(ctx, &proj); err != nil {
				t.Fatal(err)
			}
			if err := db.CreateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			card, err := db.GetCard(ctx, "c1")
			if err != nil {
				t.Fatal(err)
			}
			card.Status = model.CardRunning
			if err := db.UpdateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			rawDB, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rawDB.Close() })
			if _, err := rawDB.ExecContext(ctx, fmt.Sprintf(`
				CREATE TRIGGER fail_event_insert
				BEFORE INSERT ON events
				WHEN NEW.event_type = '%s'
				BEGIN
					SELECT RAISE(ABORT, 'injected %s write failure');
				END;
			`, tc.eventType, tc.eventType)); err != nil {
				t.Fatal(err)
			}
			if err := rawDB.Close(); err != nil {
				t.Fatal(err)
			}

			const wantHead = "0123456789abcdef0123456789abcdef01234567"
			mgr := &captureFailManager{recordingManager: &recordingManager{}, head: wantHead, err: nil}
			if err := host.Run(host.WithWorkspace(ctx, mgr), home, id); err != nil {
				t.Fatalf("host.Run failed on non-fatal event insert error: %v", err)
			}

			verifyDB, err := store.Open(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = verifyDB.Close() })
			attempt, err := verifyDB.GetAttempt(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.HeadCommit != wantHead || attempt.Exit == nil || *attempt.Exit != tc.exitCode || attempt.EndedAt.IsZero() || attempt.Outcome != "" {
				t.Fatalf("captured attempt lost coordinates or exit: %+v", attempt)
			}
			if receipt, ok, err := host.ReadCaptureFailure(home, id, attempt.PromptPath); err != nil || ok {
				t.Fatalf("unexpected capture-failure receipt on capture success: ok=%v err=%v receipt=%+v", ok, err, receipt)
			}
		})
	}
}

func TestCommitFailureStillWritesBack(t *testing.T) {
	home, id, _ := seedAttempt(t, 9, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{"output": "ok\ntokens=8\n", "exit_code": 4},
			},
		}
	})
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Exit == nil || *attempt.Exit != 4 || attempt.EndedAt.IsZero() {
		t.Fatalf("exit %#v ended %v", attempt.Exit, attempt.EndedAt)
	}
	if attempt.Usage.Tokens != 8 || attempt.HeadCommit != "" || attempt.Outcome != "" {
		t.Fatalf("attempt %+v", attempt)
	}
	ev, ok := eventType(events, "workspace_commit")
	if !ok || !strings.Contains(string(ev.Data), "not implemented") {
		t.Fatalf("commit event %s", ev.Data)
	}
}

func TestReconcileLiveAndDead(t *testing.T) {
	home, _, _ := seedAttempt(t, 1, func(string) any {
		return map[string]any{"attempts": map[string]any{"0": map[string]any{"output": "x"}}}
	})
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	live := model.Attempt{
		ID: "live", Card: "c1", Route: model.Route{Channel: "ch1", Model: "fake"},
		PID: os.Getpid(), ErrorExcerpt: "keep", Worktree: filepath.Join(home, "work"),
	}
	if err := db.CreateAttempt(ctx, &live); err != nil {
		t.Fatal(err)
	}
	deadPID := 0
	for pid := 1_000_000; pid < 1_000_400; pid++ {
		if host.SignalProcess(pid, 0) == syscall.ESRCH {
			deadPID = pid
			break
		}
	}
	if deadPID == 0 {
		t.Fatal("no dead pid")
	}
	dead := model.Attempt{
		ID: "dead", Card: "c1", Route: model.Route{Channel: "ch1", Model: "fake"},
		PID: deadPID, Worktree: filepath.Join(home, "work"),
	}
	if err := db.CreateAttempt(ctx, &dead); err != nil {
		t.Fatal(err)
	}
	before, err := db.GetAttempt(ctx, "live")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Reconcile(ctx, home); err != nil {
		t.Fatal(err)
	}
	gotLive, err := db.GetAttempt(ctx, "live")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotLive, before) || !host.LiveHost(gotLive) {
		t.Fatalf("live attempt changed\n got %#v\nwant %#v", gotLive, before)
	}
	gotDead, err := db.GetAttempt(ctx, "dead")
	if err != nil {
		t.Fatal(err)
	}
	if host.LiveHost(gotDead) || gotDead.EndedAt.IsZero() || gotDead.PID != deadPID || gotDead.Outcome != "" {
		t.Fatalf("dead attempt %#v", gotDead)
	}
	if gotDead.ErrorExcerpt != "host process exited before recording a result" {
		t.Fatalf("excerpt %q", gotDead.ErrorExcerpt)
	}
	ended := gotDead.EndedAt
	time.Sleep(15 * time.Millisecond)
	if err := host.Reconcile(ctx, home); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetAttempt(ctx, "dead")
	if err != nil {
		t.Fatal(err)
	}
	if !again.EndedAt.Equal(ended) {
		t.Fatalf("second reconcile moved end time %s -> %s", ended, again.EndedAt)
	}
	events, err := db.ListEvents(ctx, "attempt:dead")
	if err != nil {
		t.Fatal(err)
	}
	lost := 0
	for _, ev := range events {
		if ev.Type == "host_lost" {
			lost++
		}
	}
	if lost != 1 {
		t.Fatalf("host_lost events %d", lost)
	}
	liveEvents, err := db.ListEvents(ctx, "attempt:live")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range liveEvents {
		if ev.Type == "host_lost" {
			t.Fatal("live host recorded host_lost")
		}
	}
}

func TestRunStripsLeftoverEngineEnv(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "claude")
	body := "#!/bin/sh\nprintf 'BASE=%s\\n' \"$ANTHROPIC_BASE_URL\"\nprintf 'AUTH=%s\\n' \"$ANTHROPIC_AUTH_TOKEN\"\nprintf 'KEY=%s\\n' \"$ANTHROPIC_API_KEY\"\nprintf 'OPUS=%s\\n' \"$ANTHROPIC_DEFAULT_OPUS_MODEL\"\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "leftover-token")
	t.Setenv("ANTHROPIC_BASE_URL", "https://leftover.example")
	t.Setenv("ANTHROPIC_DEFAULT_OPUS_MODEL", "leftover-opus")
	t.Setenv("KIMI_API_KEY", "secret-kimi-value")

	home, id, _ := seedPrepared(t, t.TempDir(), model.RunnerClaude, "kimi", 1, nil)
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	for _, needle := range []string{
		"BASE=https://api.kimi.com/coding/",
		"KEY=secret-kimi-value",
		"OPUS=k3",
		"AUTH=\n",
	} {
		if !strings.Contains(log, needle) {
			t.Fatalf("child env missing %q\n%s", needle, log)
		}
	}
	for _, leaked := range []string{"leftover-token", "leftover.example", "leftover-opus"} {
		if strings.Contains(log, leaked) {
			t.Fatalf("stripped key returned: %s\n%s", leaked, log)
		}
	}
}

func TestRunDeniesAttemptDirWrite(t *testing.T) {
	sandbox.SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS only")
	}
	home := homeOutsideTMP(t)
	var target string
	_, id, work := seedPrepared(t, home, model.RunnerFake, "", 1, func(string) any {
		target = filepath.Join(home, "attempts", "a1", "pwned")
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"outside_write": target,
					"write_files":   []map[string]string{{"path": "inside.txt", "content": "inside"}},
					"output":        "STDOUT-MARKER-r2a\n",
					"stderr":        "STDERR-MARKER-r2a\n",
				},
			},
		}
	})
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("attempt dir create: %v", err)
	}
	inside, err := os.ReadFile(filepath.Join(work, "inside.txt"))
	if err != nil || string(inside) != "inside" {
		t.Fatalf("worktree write %q %v", inside, err)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	if !strings.Contains(log, "STDOUT-MARKER-r2a") || !strings.Contains(log, "STDERR-MARKER-r2a") {
		t.Fatalf("streams missing: %s", log)
	}
	if !strings.Contains(strings.ToLower(log), "operation not permitted") {
		t.Fatalf("denial missing: %s", log)
	}
}

func homeOutsideTMP(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(denialBase(t), "cardex-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if !denialRoot(t, dir) {
		t.Fatalf("denial base %s is inside a default writable root", dir)
	}
	return dir
}

// denialBase is a directory whose real path is outside os.TempDir(), /tmp, and /private/tmp.
// /var/tmp qualifies on macOS, where /tmp is /private/tmp and os.TempDir() is under /var/folders.
func denialBase(t *testing.T) string {
	t.Helper()
	base := ""
	for _, candidate := range []string{"/var/tmp", "/tmp"} {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		if !denialRoot(t, candidate) {
			continue
		}
		base = candidate
		break
	}
	if base == "" {
		t.Fatal("no directory outside the sandbox write list")
	}
	return base
}

func denialRoot(t *testing.T, path string) bool {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	tmpReal, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		tmpReal = os.TempDir()
	}
	sep := string(os.PathSeparator)
	if real == "/tmp" || real == "/private/tmp" || strings.HasPrefix(real, "/tmp"+sep) || strings.HasPrefix(real, "/private/tmp"+sep) {
		return false
	}
	if real == tmpReal || strings.HasPrefix(real, tmpReal+sep) || strings.HasPrefix(tmpReal, real+sep) {
		return false
	}
	return true
}

// Sandbox off still goes through commandFor. The child prints the environment
// a go test it starts would inherit.
func TestFakeExecutorDropsSchedEnvKeepsToolConfig(t *testing.T) {
	cursor := t.TempDir()
	kimiFromRunner := t.TempDir()
	execPath := t.TempDir()
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("CARDEX_SCHED_HOST", "1")
	t.Setenv("CARDEX_SCHED_ATTEMPT", "att-probe")
	t.Setenv("GIT_EXEC_PATH", execPath)
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("CURSOR_CONFIG_DIR", cursor)
	t.Setenv("KIMI_CODE_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerFake, "", 1, func(c *model.Card) {
		c.Sandbox = "off"
	}, func(string) any {
		return map[string]any{
			"attempts": map[string]any{
				"0": map[string]any{
					"echo_env": []string{
						"CARDEX_SCHED_HOST", "CARDEX_SCHED_ATTEMPT",
						"GIT_EXEC_PATH", "GIT_CONFIG_GLOBAL",
						"CURSOR_CONFIG_DIR", "KIMI_CODE_HOME",
						"PATH", "HOME", "TMPDIR",
					},
					"env": map[string]string{"KIMI_CODE_HOME": kimiFromRunner},
				},
			},
		}
	})
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	for _, key := range []string{"CARDEX_SCHED_HOST", "CARDEX_SCHED_ATTEMPT"} {
		if !strings.Contains(log, key+"=\n") {
			t.Fatalf("executor kept %s\n%s", key, log)
		}
	}
	for _, want := range []string{
		"GIT_EXEC_PATH=" + execPath + "\n",
		"GIT_CONFIG_GLOBAL=" + gitConfig + "\n",
		"CURSOR_CONFIG_DIR=" + cursor + "\n",
		"KIMI_CODE_HOME=" + kimiFromRunner + "\n",
		"HOME=" + os.Getenv("HOME") + "\n",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("executor missing %q\n%s", want, log)
		}
	}
	if !pathEchoKeeps(log, os.Getenv("PATH")) {
		t.Fatalf("executor dropped PATH\n%s", log)
	}
	if tmp := os.Getenv("TMPDIR"); tmp != "" && !strings.Contains(log, "TMPDIR="+tmp+"\n") {
		t.Fatalf("executor dropped TMPDIR\n%s", log)
	}
}

// pathEchoKeeps reports that an echo_env PATH line still contains the
// process PATH. The go test shim is prepended in front of it.
func pathEchoKeeps(log, path string) bool {
	if path == "" {
		return false
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "PATH=") && strings.Contains(line, path) {
			return true
		}
	}
	return false
}

func TestEngineChildDropsSchedEnvKeepsClaudeConfig(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "claude")
	body := "#!/bin/sh\nprintf 'SCHED=%s\\n' \"$CARDEX_SCHED_HOST\"\nprintf 'ATTEMPT=%s\\n' \"$CARDEX_SCHED_ATTEMPT\"\nprintf 'GIT=%s\\n' \"$GIT_CONFIG_GLOBAL\"\nprintf 'CLAUDE=%s\\n' \"$CLAUDE_CONFIG_DIR\"\nprintf 'BASE=%s\\n' \"$ANTHROPIC_BASE_URL\"\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeDir := t.TempDir()
	gitConfig := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CARDEX_SCHED_HOST", "1")
	t.Setenv("CARDEX_SCHED_ATTEMPT", "att-engine")
	t.Setenv("GIT_CONFIG_GLOBAL", gitConfig)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("KIMI_API_KEY", "secret-kimi-value")

	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerClaude, "kimi", 1, func(c *model.Card) {
		c.Sandbox = "off"
	}, nil)
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	for _, want := range []string{
		"SCHED=\n",
		"ATTEMPT=\n",
		"GIT=" + gitConfig + "\n",
		"CLAUDE=" + claudeDir + "\n",
		"BASE=https://api.kimi.com/coding/\n",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("child env missing %q\n%s", want, log)
		}
	}
}

// The fake claude process keeps GIT_CONFIG_GLOBAL, so git config --global
// still reads it. go test started by that process must not see serve's tool
// homes, sched flags, or GIT_*.
func TestFakeClaudeGitConfigAndIsolatedGoTest(t *testing.T) {
	mod := t.TempDir()
	if err := os.WriteFile(filepath.Join(mod, "go.mod"), []byte("module isolatedprobe\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package isolatedprobe

import (
	"os"
	"testing"
)

func TestNoServeEnv(t *testing.T) {
	for _, key := range []string{
		"CARDEX_SCHED_HOST", "CARDEX_SCHED_ATTEMPT",
		"CURSOR_CONFIG_DIR", "KIMI_CODE_HOME", "CLAUDE_CONFIG_DIR",
		"GIT_EXEC_PATH", "GIT_TEMPLATE_DIR", "GIT_CONFIG_GLOBAL",
	} {
		if v := os.Getenv(key); v != "" {
			t.Errorf("leaked %s=%s", key, v)
		}
	}
	if os.Getenv("PATH") == "" || os.Getenv("HOME") == "" {
		t.Error("PATH or HOME missing")
	}
}
`
	if err := os.WriteFile(filepath.Join(mod, "probe_test.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte("[cardex]\n\tprobe = marker-ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "claude")
	body := "#!/bin/sh\nmarker=$(git config --global --get cardex.probe) || { echo git-config-failed >&2; exit 1; }\nprintf 'MARKER=%s\\n' \"$marker\"\ncd " + shellQuote(mod) + " || exit 1\nexec go test -count=1 -mod=mod .\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CARDEX_SCHED_HOST", "1")
	t.Setenv("CARDEX_SCHED_ATTEMPT", "att-probe")
	t.Setenv("CURSOR_CONFIG_DIR", t.TempDir())
	t.Setenv("KIMI_CODE_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_EXEC_PATH", t.TempDir())
	t.Setenv("GIT_TEMPLATE_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)

	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerClaude, "", 1, func(c *model.Card) {
		c.Sandbox = "off"
	}, nil)
	if err := os.WriteFile(filepath.Join(home, "attempts", id, "hard-duration"), []byte("3m"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	logb, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := string(logb)
	if !strings.Contains(log, "MARKER=marker-ok\n") {
		t.Fatalf("git config did not see GIT_CONFIG_GLOBAL\n%s", log)
	}
	if !strings.Contains(log, "ok  \tisolatedprobe") && !strings.Contains(log, "ok\tisolatedprobe") {
		t.Fatalf("go test did not pass\n%s", log)
	}
	attempt, _ := loadAttempt(t, home, id)
	if attempt.Exit == nil || *attempt.Exit != 0 {
		t.Fatalf("exit %v\n%s", attempt.Exit, log)
	}
}

func TestHostFinishRecordsCodexUsageReceiptAndKeepsAttemptUsage(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "codex")
	body := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":120,\"cached_input_tokens\":80,\"output_tokens\":10}}'\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerCodex, "", 1, func(c *model.Card) {
		c.Sandbox = "off"
	}, nil)
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Usage.Tokens != 130 || attempt.Usage.Source != "codex" || attempt.Usage.Confidence != 1 {
		t.Fatalf("attempt.Usage changed: %+v", attempt.Usage)
	}
	finish, ok := eventType(events, "host_finish")
	if !ok {
		t.Fatal("missing host_finish event")
	}
	var payload struct {
		Usage runner.UsageReceipt `json:"usage_receipt"`
	}
	if err := json.Unmarshal(finish.Data, &payload); err != nil {
		t.Fatalf("unmarshal host_finish: %v", err)
	}
	r := payload.Usage
	if r.Version != runner.UsageReceiptVersion || r.Source != "codex" ||
		r.InputSemantics != runner.InputSemanticsIncludesCacheRead ||
		r.Coverage != runner.UsageCoverageComplete || !r.Terminal || r.Disagreement {
		t.Fatalf("unexpected receipt metadata: %+v", r)
	}
	if r.Total == nil || *r.Total != 130 || r.Input == nil || *r.Input != 120 ||
		r.CacheRead == nil || *r.CacheRead != 80 || r.Output == nil || *r.Output != 10 ||
		r.CacheWrite != nil || r.ToolCalls != nil || r.ProviderTurns == nil || *r.ProviderTurns != 1 {
		t.Fatalf("unexpected receipt breakdown: %+v", r)
	}
}

func TestHostFinishMarksUnknownSemanticsForInheritedEndpointEnv(t *testing.T) {
	binDir := t.TempDir()
	stub := filepath.Join(binDir, "claude")
	body := "#!/bin/sh\ncat >/dev/null\n[ \"$ANTHROPIC_BASE_URL\" = 'https://fixture.invalid' ] || exit 7\nprintf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"usage\":{\"input_tokens\":100,\"output_tokens\":10,\"cache_read_input_tokens\":80}}'\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ANTHROPIC_BASE_URL", "https://fixture.invalid")

	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerClaude, "", 1, func(c *model.Card) {
		c.Sandbox = "off"
	}, nil)
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	attempt, events := loadAttempt(t, home, id)
	if attempt.Exit == nil || *attempt.Exit != 0 {
		t.Fatalf("exit=%v", attempt.Exit)
	}
	if attempt.Usage.Tokens != 190 || attempt.Usage.Source != "claude_result" || attempt.Usage.Confidence != 1 {
		t.Fatalf("attempt.Usage changed: %+v", attempt.Usage)
	}
	finish, ok := eventType(events, "host_finish")
	if !ok {
		t.Fatal("missing host_finish event")
	}
	var payload struct {
		Usage runner.UsageReceipt `json:"usage_receipt"`
	}
	if err := json.Unmarshal(finish.Data, &payload); err != nil {
		t.Fatalf("unmarshal host_finish: %v", err)
	}
	r := payload.Usage
	if r.InputSemantics != runner.InputSemanticsUnknown {
		t.Fatalf("inherited non-default endpoint must keep input_semantics unknown, got %+v", r)
	}
}
