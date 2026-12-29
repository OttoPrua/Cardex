package sched

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestCaptureFailureDisposition(t *testing.T) {
	cases := []struct {
		name   string
		mode   model.ObjectiveMode
		status model.ObjectiveStatus
		review bool
		class  model.ErrorClass
		exit   int
	}{
		{name: "manual review quota", mode: model.ModeManual, status: model.ObjectiveActive, review: true, class: model.ErrorQuotaHit, exit: 3},
		{name: "auto review quota", mode: model.ModeAuto, status: model.ObjectiveActive, review: true, class: model.ErrorQuotaHit, exit: 3},
		{name: "paused review quota", mode: model.ModeAuto, status: model.ObjectivePaused, review: true, class: model.ErrorQuotaHit, exit: 3},
		{name: "clean dev", mode: model.ModeAuto, status: model.ObjectiveActive, exit: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertCaptureFailure(t, tc.mode, tc.status, tc.review, tc.class, tc.exit)
		})
	}
}

func assertCaptureFailure(t *testing.T, mode model.ObjectiveMode, status model.ObjectiveStatus, review bool, class model.ErrorClass, exitCode int) {
	t.Helper()
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	seedRoutes(t, db)
	row, err := db.GetObjective(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	row.Mode = mode
	row.Status = status
	if err := db.UpdateObjective(ctx, &row); err != nil {
		t.Fatal(err)
	}
	const parentID = "dev"
	if review {
		parent := devCard(obj, parentID)
		parent.Status = model.CardReviewing
		if err := db.CreateCard(ctx, &parent); err != nil {
			t.Fatal(err)
		}
	}
	card := devCard(obj, "c")
	if review {
		card.ID = "rv"
		card.Kind = model.KindReview
		card.Title = "review"
		card.Deps = []string{parentID}
	}
	card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
	exit := exitCode
	attempt := model.Attempt{
		ID: "a-c", Route: model.Route{Channel: "cha", Model: "model-a"},
		ErrorClass: class, Exit: &exit,
	}
	if class == model.ErrorQuotaHit {
		attempt.ErrorExcerpt = "quota exceeded"
	}
	output := ""
	if class == model.ErrorQuotaHit {
		output = "quota exceeded\n"
	}
	head := rev(t, repo, "HEAD")
	if exitCode == 0 {
		// A stale head on the attempt cannot override a failed capture receipt.
		attempt.HeadCommit = head
	}
	finishHarvest(t, db, home, repo, card, attempt, "", output, false, nil)
	kept := filepath.Join(repo, "untracked-capture.txt")
	if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"error":       "untracked file left in checkout: " + strings.Repeat("路", 160),
		"error_class": string(class),
		"exit":        exitCode,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:a-c", Type: "workspace_commit", Data: raw}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	launches := 0
	r.Launch = func(context.Context, string, string) (int, error) {
		launches++
		return 0, nil
	}
	if mode == model.ModeAuto && status == model.ObjectiveActive {
		r.Engine = func(ctx context.Context, id string) error {
			return loop.DevStep(ctx, id)
		}
	}
	if err := r.Tick(ctx); err != nil {
		events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
		t.Fatalf("tick: %v events=%s", err, tickErrorText(events))
	}
	if err := r.Tick(ctx); err != nil {
		events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
		t.Fatalf("second tick: %v events=%s", err, tickErrorText(events))
	}
	assertCaptured(t, db, home, repo, kept, head, review, class, launches)
}

func TestCaptureFailureDoesNotReopenTerminalCard(t *testing.T) {
	for _, status := range []model.CardStatus{model.CardDone, model.CardMerged, model.CardFailed} {
		t.Run(string(status), func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			seedRoutes(t, db)
			card := devCard(obj, "terminal")
			card.Status = status
			attempt := model.Attempt{ID: "a-terminal", Route: model.Route{Channel: "cha", Model: "model-a"}}
			finishHarvest(t, db, home, repo, card, attempt, "", "", false, nil)
			raw, err := json.Marshal(map[string]any{"error": "worktree already cleaned", "exit": 0})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:a-terminal", Type: "workspace_commit", Data: raw}); err != nil {
				t.Fatal(err)
			}

			r := New(home)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			if got := mustCard(t, db, card.ID); got.Status != status {
				t.Fatalf("terminal card reopened as %s", got.Status)
			}
			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, question := range questions {
				if question.Scope == card.ID && question.Answer == "" {
					t.Fatalf("terminal card gained question %+v", question)
				}
			}
			if got := mustAttempt(t, db, attempt.ID); got.Outcome != model.OutcomeViolation {
				t.Fatalf("terminal capture attempt %+v", got)
			}
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type == "dev_disposed" {
					disposed++
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count %d", disposed)
			}
		})
	}
}

func TestCaptureFailurePreservesSuspectedQuotaDisposition(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	seedRoutes(t, db)
	card := devCard(obj, "suspected")
	ended := time.Now().UTC()
	exit := 3
	attempt := model.Attempt{
		ID: "a-suspected", Route: model.Route{Channel: "cha", Model: "model-a"},
		ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "session limit", Exit: &exit, EndedAt: ended,
	}
	finishHarvest(t, db, home, repo, card, attempt, "", "{\"type\":\"error\",\"message\":\"session limit\"}\n", false, nil)
	raw, err := json.Marshal(map[string]any{
		"error": "untracked file left in checkout", "error_class": model.ErrorQuotaHit, "exit": exit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:a-suspected", Type: "workspace_commit", Data: raw}); err != nil {
		t.Fatal(err)
	}
	ch, err := db.GetChannel(ctx, "cha")
	if err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(home, ch)
	cfg := loop.LoadConfig(home).SubscriptionRouting
	if err := quota.ObserveSuspectedExhaustion(home, pool, "model-a", "prior", ended.Add(-time.Minute), true, false, cfg.SuspectedFailures, cfg.SuspectedRecheck); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	states := quota.SuspectedExhaustions(home, pool)
	if len(states) != 1 || states[0].Model != "model-a" || states[0].Count != 2 || states[0].RecheckAt == nil {
		t.Fatalf("suspected exhaustion %+v", states)
	}
	assertUnknownResetQuotaBlock(t, db, "cha", 1)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	states = quota.SuspectedExhaustions(home, pool)
	if len(states) != 1 || states[0].Count != 2 {
		t.Fatalf("repeated harvest changed suspected exhaustion %+v", states)
	}
	assertUnknownResetQuotaBlock(t, db, "cha", 1)
}

func TestCaptureFailureCursorModelExhaustionAvoidsChannelQuotaBlock(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	ch := model.Channel{
		ID: "cursor", Runner: model.RunnerCursor, Family: "cursor-fam", SourceGroup: "cursor-fam",
		Models: []string{"limited", "auto"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := devCard(obj, "c-cursor")
	card.Acceptance = []string{"printf ran > acceptance-ran.txt"}

	const diagnostic = "ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto for more requests."
	dir := roots.AttemptDirFor(home, "a-cursor")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(promptPath, []byte("normal task"), 0o600); err != nil {
		t.Fatal(err)
	}

	ended := time.Now().UTC()
	exit := 3
	attempt := model.Attempt{
		ID: "a-cursor", Route: model.Route{Channel: ch.ID, Model: "limited"},
		PromptPath: promptPath, ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: diagnostic,
		Exit: &exit, EndedAt: ended,
	}
	finishHarvest(t, db, home, repo, card, attempt, "", diagnostic+"\n", false, nil)
	raw, err := json.Marshal(map[string]any{
		"error":       "untracked file left in checkout",
		"error_class": string(model.ErrorQuotaHit),
		"exit":        exit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:a-cursor", Type: "workspace_commit", Data: raw}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran on capture failure: %v", err)
	}
	if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
		t.Fatalf("card status = %s, want needs_input", got.Status)
	}
	if got := mustAttempt(t, db, attempt.ID); got.Outcome != model.OutcomeViolation || got.HeadCommit != "" {
		t.Fatalf("attempt = %+v", got)
	}

	pool := quota.PoolForChannel(home, ch)
	states := quota.SuspectedExhaustions(home, pool)
	if len(states) != 1 || states[0].Model != "limited" || states[0].RecheckAt == nil {
		t.Fatalf("cursor model exhaustion not recorded: %+v", states)
	}
	policy := r.poolPolicy(ctx, []model.Channel{ch})
	if !policy.PoolBlocked(ch.ID, "limited") || policy.PoolBlocked(ch.ID, "auto") {
		t.Fatalf("cursor pool policy should block only limited model")
	}

	assertUnknownResetQuotaBlock(t, db, ch.ID, 0)

	questions, err := db.ListQuestions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	open := 0
	text := ""
	for _, question := range questions {
		if question.Answer != "" || question.Scope != card.ID {
			continue
		}
		open++
		text = question.Text
	}
	if open != 1 ||
		!strings.Contains(text, "Candidate capture failed") ||
		!strings.Contains(text, "untracked file left in checkout") ||
		!strings.Contains(text, string(model.ErrorQuotaHit)) ||
		!strings.Contains(text, diagnostic) {
		t.Fatalf("questions = %+v", questions)
	}

	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	disposed := 0
	for _, event := range events {
		if event.Type == "dev_disposed" {
			disposed++
		}
	}
	if disposed != 1 {
		t.Fatalf("dev_disposed count = %d, want 1", disposed)
	}
}

func assertUnknownResetQuotaBlock(t *testing.T, db *store.Store, channel string, want int) {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "channel:"+channel)
	if err != nil {
		t.Fatal(err)
	}
	blocks := 0
	for _, event := range events {
		if event.Type != "quota_block" {
			continue
		}
		blocks++
		var payload struct {
			Reset      string `json:"reset"`
			RetryAfter string `json:"retry_after"`
			Source     string `json:"source"`
		}
		if err := json.Unmarshal(event.Data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Reset != "" || payload.RetryAfter == "" || payload.Source != "unknown_reset" {
			t.Fatalf("quota_block payload %s", event.Data)
		}
	}
	if blocks != want {
		t.Fatalf("quota_block count %d, want %d", blocks, want)
	}
}

func tickErrorText(events []model.Event) string {
	var b strings.Builder
	for _, event := range events {
		b.WriteString(event.Entity)
		b.WriteByte(' ')
		b.Write(event.Data)
		b.WriteByte('\n')
	}
	return b.String()
}

func assertCaptured(t *testing.T, db *store.Store, home, repo, kept, head string, review bool, class model.ErrorClass, launches int) {
	t.Helper()
	ctx := context.Background()
	if launches != 0 {
		t.Fatalf("capture failure launched %d attempts", launches)
	}
	if rev(t, repo, "HEAD") != head {
		t.Fatal("capture failure moved HEAD")
	}
	body, err := os.ReadFile(kept)
	if err != nil || string(body) != "preserve\n" {
		t.Fatalf("checkout not preserved: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran: %v", err)
	}
	cardID := "c"
	if review {
		cardID = "rv"
		parent := mustCard(t, db, "dev")
		if parent.Status != model.CardReviewing {
			t.Fatalf("parent %s", parent.Status)
		}
	}
	got := mustCard(t, db, cardID)
	if got.Status != model.CardNeedsInput {
		t.Fatalf("card %+v", got)
	}
	attempt := mustAttempt(t, db, "a-c")
	if attempt.Outcome != model.OutcomeViolation || attempt.HeadCommit != "" || attempt.ErrorClass != class {
		t.Fatalf("attempt %+v", attempt)
	}
	questions, err := db.ListQuestions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	open := 0
	text := ""
	for _, question := range questions {
		if question.Answer != "" || question.Scope != got.ID {
			continue
		}
		open++
		text = question.Text
	}
	if open != 1 || !strings.Contains(text, "Candidate capture failed") || !strings.Contains(text, "untracked file") {
		t.Fatalf("questions %+v", questions)
	}
	if class != "" && !strings.Contains(text, string(class)) {
		t.Fatalf("question omitted error class: %s", text)
	}
	events, err := db.ListEvents(ctx, "attempt:a-c")
	if err != nil {
		t.Fatal(err)
	}
	disposed := 0
	for _, event := range events {
		if event.Type == "dev_disposed" {
			disposed++
		}
	}
	if disposed != 1 {
		t.Fatalf("dev_disposed count %d", disposed)
	}
	if class == model.ErrorQuotaHit {
		ch, err := db.GetChannel(ctx, "cha")
		if err != nil {
			t.Fatal(err)
		}
		pool := quota.PoolForChannel(home, ch)
		if !quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "model-a") {
			t.Fatal("quota pool was not observed")
		}
	}
}

type captureFailWorkspace struct {
	head     string
	err      error
	onCommit func()
}

func (m *captureFailWorkspace) Commit(context.Context, string, string) (string, error) {
	return "", errors.New("unexpected fallback Commit")
}

func (m *captureFailWorkspace) CommitCandidate(context.Context, string, string, string, string, string, bool) (string, error) {
	if m.onCommit != nil {
		m.onCommit()
	}
	return m.head, m.err
}

func (m *captureFailWorkspace) Create(context.Context, workspace.CreateRequest) (workspace.Worktree, error) {
	return workspace.Worktree{}, errors.New("not used")
}

func (m *captureFailWorkspace) Diff(context.Context, string, string) (workspace.Diff, error) {
	return workspace.Diff{}, errors.New("not used")
}

func (m *captureFailWorkspace) Remove(context.Context, string) error { return errors.New("not used") }

func (m *captureFailWorkspace) BlockPush(context.Context, string) error {
	return errors.New("not used")
}

func findDeadPID(t *testing.T) int {
	t.Helper()
	for pid := 1_000_000; pid < 1_000_400; pid++ {
		if host.SignalProcess(pid, 0) == syscall.ESRCH {
			return pid
		}
	}
	t.Fatal("no dead pid available")
	return 0
}

func simulateDeadHost(t *testing.T, ctx context.Context, db *store.Store, home string, attempt model.Attempt) {
	t.Helper()
	attempt.PID = findDeadPID(t)
	if err := db.UpdateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"pid": attempt.PID, "start_id": "simulated-dead-host:1"})
	if err != nil {
		t.Fatal(err)
	}
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if err := os.WriteFile(filepath.Join(dir, "host.identity"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCaptureFailureCommitWriteRollbackReconcileAndHarvest(t *testing.T) {
	cases := []struct {
		name      string
		exitCode  int
		output    string
		wantClass model.ErrorClass
		wantNote  string
	}{
		{
			name:     "clean exit",
			exitCode: 0,
			output:   "ok\n",
		},
		{
			name:      "quota hit",
			exitCode:  3,
			output:    "{\"type\":\"error\",\"message\":\"error: quota exceeded\"}\n",
			wantClass: model.ErrorQuotaHit,
			wantNote:  "quota exceeded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			ch := model.Channel{
				ID: "ch-fake", Runner: model.RunnerFake, Family: "fake-fam", SourceGroup: "fake-fam",
				Models: []string{"fake"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
			}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			card := devCard(obj, "c-rollback")
			card.Status = model.CardRunning
			card.Sandbox = "off"
			card.Budget = model.Budget{SoftTokens: 1, HardTokens: 100}
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			const attemptID = "a-rollback"
			dir := roots.AttemptDirFor(home, attemptID)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
				t.Fatal(err)
			}
			scriptRaw, err := json.Marshal(map[string]any{
				"attempts": map[string]any{
					"0": map[string]any{
						"output":    tc.output,
						"exit_code": tc.exitCode,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "script.json"), scriptRaw, 0o644); err != nil {
				t.Fatal(err)
			}
			promptPath := filepath.Join(dir, "prompt.md")
			if err := os.WriteFile(promptPath, []byte("normal task\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			head := rev(t, repo, "HEAD")
			attempt := model.Attempt{
				ID: attemptID, Card: card.ID, Index: 0,
				Route:      model.Route{Channel: ch.ID, Model: "fake"},
				Worktree:   repo,
				BaseCommit: head,
				PromptPath: promptPath,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			dbPath := filepath.Join(home, "cardex.db")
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

			mgr := &captureFailWorkspace{head: "should-not-stick", err: errors.New("untracked product file")}
			runErr := host.Run(host.WithWorkspace(ctx, mgr), home, attemptID)
			if runErr == nil || !strings.Contains(runErr.Error(), "injected workspace_commit write failure") {
				t.Fatalf("host.Run error = %v, want injected workspace_commit write failure", runErr)
			}

			afterRun := mustAttempt(t, db, attemptID)
			if afterRun.Exit != nil || !afterRun.EndedAt.IsZero() || afterRun.HeadCommit != "" || afterRun.Outcome != "" {
				t.Fatalf("attempt finish was not rolled back: %+v", afterRun)
			}
			simulateDeadHost(t, ctx, db, home, afterRun)

			r := New(home)
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			r.Engine = func(ctx context.Context, id string) error {
				return loop.DevStep(ctx, id)
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("tick after host exit: %v events=%s", err, tickErrorText(events))
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("second tick: %v events=%s", err, tickErrorText(events))
			}

			if launches != 0 {
				t.Fatalf("capture failure launched %d attempts", launches)
			}
			if rev(t, repo, "HEAD") != head {
				t.Fatal("capture failure moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran after rolled-back capture failure: %v", err)
			}
			gotCard := mustCard(t, db, card.ID)
			if gotCard.Status != model.CardNeedsInput {
				t.Fatalf("card status = %s, want needs_input", gotCard.Status)
			}
			gotAttempt := mustAttempt(t, db, attemptID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.HeadCommit != "" ||
				gotAttempt.Exit == nil || *gotAttempt.Exit != tc.exitCode || gotAttempt.ErrorClass != tc.wantClass {
				t.Fatalf("attempt = %+v", gotAttempt)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attemptID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			lostCapture := false
			for _, event := range events {
				switch event.Type {
				case "dev_disposed":
					disposed++
				case "host_lost":
					if strings.Contains(string(event.Data), "untracked product file") {
						lostCapture = true
					}
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d, want 1", disposed)
			}
			if !lostCapture {
				t.Fatalf("host_lost omitted capture failure diagnostic: %+v", events)
			}

			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, question := range questions {
				if question.Answer != "" || question.Scope != card.ID {
					continue
				}
				open++
				text = question.Text
			}
			if open != 1 || !strings.Contains(text, "Candidate capture failed") || !strings.Contains(text, "untracked product file") {
				t.Fatalf("questions = %+v", questions)
			}
			if tc.wantClass != "" && !strings.Contains(text, string(tc.wantClass)) {
				t.Fatalf("question omitted error class: %s", text)
			}
			if tc.wantNote != "" && !strings.Contains(text, tc.wantNote) {
				t.Fatalf("question omitted executor error: %s", text)
			}
			if tc.wantNote == "" && strings.Contains(text, "Executor error:") {
				t.Fatalf("clean exit capture question had redundant executor error: %s", text)
			}
			if tc.wantClass == model.ErrorQuotaHit {
				pool := quota.PoolForChannel(home, ch)
				if !quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "fake") {
					t.Fatal("quota pool was not observed after rolled-back capture failure")
				}
				assertUnknownResetQuotaBlock(t, db, ch.ID, 1)
			}
		})
	}
}

func TestCaptureFailureDeletedChannelBetweenQuotaHitAndHarvest(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	seedRoutes(t, db)

	card := devCard(obj, "c-deleted-ch")
	card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
	exit := 3
	attempt := model.Attempt{
		ID: "a-deleted-ch", Route: model.Route{Channel: "cha", Model: "model-a"},
		ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "quota exceeded", Exit: &exit,
	}
	head := rev(t, repo, "HEAD")
	finishHarvest(t, db, home, repo, card, attempt, "", "quota exceeded\n", false, nil)
	kept := filepath.Join(repo, "untracked-capture.txt")
	if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"error":       "untracked file left in checkout",
		"error_class": string(model.ErrorQuotaHit),
		"exit":        exit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:a-deleted-ch", Type: "workspace_commit", Data: raw}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteChannel(ctx, "cha"); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("first harvest with deleted channel: %v", err)
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("second harvest with deleted channel: %v", err)
	}

	if rev(t, repo, "HEAD") != head {
		t.Fatal("capture failure moved HEAD")
	}
	if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
		t.Fatalf("checkout not preserved: %q %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran on capture failure: %v", err)
	}
	if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
		t.Fatalf("card status = %s, want needs_input", got.Status)
	}
	gotAttempt := mustAttempt(t, db, attempt.ID)
	if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.ErrorClass != model.ErrorQuotaHit || gotAttempt.HeadCommit != "" {
		t.Fatalf("attempt = %+v", gotAttempt)
	}
	questions, err := db.ListQuestions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	open := 0
	text := ""
	for _, question := range questions {
		if question.Answer != "" || question.Scope != card.ID {
			continue
		}
		open++
		text = question.Text
	}
	if open != 1 ||
		!strings.Contains(text, "Candidate capture failed") ||
		!strings.Contains(text, "untracked file left in checkout") ||
		!strings.Contains(text, string(model.ErrorQuotaHit)) ||
		!strings.Contains(text, "quota exceeded") {
		t.Fatalf("questions = %+v", questions)
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	disposed := 0
	for _, event := range events {
		if event.Type == "dev_disposed" {
			disposed++
		}
	}
	if disposed != 1 {
		t.Fatalf("dev_disposed count = %d, want 1", disposed)
	}
	assertUnknownResetQuotaBlock(t, db, "cha", 0)
}

func TestCaptureFailureUnreadableReceiptDefersUntilReadable(t *testing.T) {
	cases := []struct {
		name      string
		corrupt   func(t *testing.T, path string) (restore func())
		directEnd bool
	}{
		{
			name: "reconcile defers unreadable receipt permissions",
			corrupt: func(t *testing.T, path string) func() {
				if runtime.GOOS == "windows" {
					t.Skip("Windows chmod 000 does not deny read access")
				}
				if os.Geteuid() == 0 {
					t.Skip("chmod 0000 is readable as root")
				}
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
				return func() {
					if err := os.Chmod(path, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "reconcile defers malformed receipt",
			corrupt: func(t *testing.T, path string) func() {
				orig, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				return func() {
					if err := os.WriteFile(path, orig, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name:      "harvest defers unreadable receipt on ended attempt",
			directEnd: true,
			corrupt: func(t *testing.T, path string) func() {
				orig, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				return func() {
					if err := os.WriteFile(path, orig, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			ch := model.Channel{
				ID: "ch-fake", Runner: model.RunnerFake, Family: "fake-fam", SourceGroup: "fake-fam",
				Models: []string{"fake"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
			}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			card := devCard(obj, "c-unreadable")
			card.Status = model.CardRunning
			card.Sandbox = "off"
			card.Budget = model.Budget{SoftTokens: 1, HardTokens: 100}
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			const attemptID = "a-unreadable"
			dir := roots.AttemptDirFor(home, attemptID)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
				t.Fatal(err)
			}
			scriptRaw, err := json.Marshal(map[string]any{
				"attempts": map[string]any{
					"0": map[string]any{
						"output":    "ok\n",
						"exit_code": 0,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "script.json"), scriptRaw, 0o644); err != nil {
				t.Fatal(err)
			}
			promptPath := filepath.Join(dir, "prompt.md")
			if err := os.WriteFile(promptPath, []byte("normal task\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			head := rev(t, repo, "HEAD")
			attempt := model.Attempt{
				ID: attemptID, Card: card.ID, Index: 0,
				Route:      model.Route{Channel: ch.ID, Model: "fake"},
				Worktree:   repo,
				BaseCommit: head,
				PromptPath: promptPath,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			dbPath := filepath.Join(home, "cardex.db")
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

			mgr := &captureFailWorkspace{head: "should-not-stick", err: errors.New("untracked product file")}
			if runErr := host.Run(host.WithWorkspace(ctx, mgr), home, attemptID); runErr == nil || !strings.Contains(runErr.Error(), "injected workspace_commit write failure") {
				t.Fatalf("host.Run error = %v, want injected workspace_commit write failure", runErr)
			}

			afterRun := mustAttempt(t, db, attemptID)
			if tc.directEnd {
				exitZero := 0
				afterRun.Exit = &exitZero
				afterRun.EndedAt = time.Now().UTC()
				if err := db.UpdateAttempt(ctx, &afterRun); err != nil {
					t.Fatal(err)
				}
			} else {
				simulateDeadHost(t, ctx, db, home, afterRun)
			}

			receiptPath := filepath.Join(dir, "capture-failure.json")
			restore := tc.corrupt(t, receiptPath)

			r := New(home)
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			r.Engine = func(ctx context.Context, id string) error {
				return loop.DevStep(ctx, id)
			}

			if err := r.Tick(ctx); err == nil {
				t.Fatal("tick with unreadable capture receipt succeeded, want error")
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran while capture receipt was unreadable: %v", err)
			}
			if got := mustAttempt(t, db, attemptID); got.Outcome != "" {
				t.Fatalf("attempt finalized while receipt unreadable: %+v", got)
			}
			if !tc.directEnd {
				if got := mustAttempt(t, db, attemptID); !got.EndedAt.IsZero() || got.Exit != nil {
					t.Fatalf("reconcile ended attempt while receipt unreadable: %+v", got)
				}
			}
			if got := mustCard(t, db, card.ID); got.Status != model.CardRunning {
				t.Fatalf("card status changed while receipt unreadable: %s", got.Status)
			}
			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(questions) != 0 {
				t.Fatalf("questions created while receipt unreadable: %+v", questions)
			}

			restore()
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("recovery tick failed: %v events=%s", err, tickErrorText(events))
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("repeat recovery tick failed: %v events=%s", err, tickErrorText(events))
			}

			if launches != 0 {
				t.Fatalf("capture failure launched %d attempts", launches)
			}
			if rev(t, repo, "HEAD") != head {
				t.Fatal("capture failure moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran after capture receipt recovered: %v", err)
			}
			if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
				t.Fatalf("card status = %s, want needs_input", got.Status)
			}
			if got := mustAttempt(t, db, attemptID); got.Outcome != model.OutcomeViolation || got.HeadCommit != "" {
				t.Fatalf("attempt = %+v", got)
			}
			questions, err = db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, q := range questions {
				if q.Answer == "" && q.Scope == card.ID {
					open++
					text = q.Text
				}
			}
			if open != 1 || !strings.Contains(text, "Candidate capture failed") || !strings.Contains(text, "untracked product file") {
				t.Fatalf("questions = %+v", questions)
			}
			events, err := db.ListEvents(ctx, "attempt:"+attemptID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type == "dev_disposed" {
					disposed++
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d, want 1", disposed)
			}
		})
	}
}

func TestCaptureSuccessWithEventInsertFailurePreservesCandidateForReview(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	seedRoutes(t, db)
	ch := model.Channel{
		ID: "ch-fake", Runner: model.RunnerFake, Family: "fake-fam", SourceGroup: "fake-fam",
		Models: []string{"fake"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	baseHead := rev(t, repo, "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "candidate.txt"), []byte("change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 结论\n\ncandidate ready\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "candidate.txt", ".cardex-result.md")
	git(t, repo, "commit", "-m", "candidate commit")
	candidateHead := rev(t, repo, "HEAD")
	if candidateHead == baseHead {
		t.Fatal("candidate commit did not advance HEAD")
	}

	card := devCard(obj, "c-capture-ok")
	card.Status = model.CardRunning
	card.Sandbox = "off"
	card.Budget = model.Budget{SoftTokens: 1, HardTokens: 100}
	card.Acceptance = []string{"printf passed > acceptance-ran.txt"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	const attemptID = "a-capture-ok"
	dir := roots.AttemptDirFor(home, attemptID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
		t.Fatal(err)
	}
	scriptRaw, err := json.Marshal(map[string]any{
		"attempts": map[string]any{
			"0": map[string]any{
				"output":    "ok\n",
				"exit_code": 0,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "script.json"), scriptRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	promptPath := filepath.Join(dir, "prompt.md")
	if err := os.WriteFile(promptPath, []byte("normal task\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: attemptID, Card: card.ID, Index: 0,
		Route:      model.Route{Channel: ch.ID, Model: "fake"},
		Worktree:   repo,
		BaseCommit: baseHead,
		PromptPath: promptPath,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(home, "cardex.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `
		CREATE TRIGGER fail_host_events_insert
		BEFORE INSERT ON events
		WHEN NEW.event_type IN ('host_finish', 'workspace_commit')
		BEGIN
			SELECT RAISE(ABORT, 'injected host event write failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}

	mgr := &captureFailWorkspace{head: candidateHead, err: nil}
	if err := host.Run(host.WithWorkspace(ctx, mgr), home, attemptID); err != nil {
		t.Fatalf("host.Run failed after successful capture: %v", err)
	}

	afterRun := mustAttempt(t, db, attemptID)
	if afterRun.HeadCommit != candidateHead || afterRun.Exit == nil || *afterRun.Exit != 0 || afterRun.EndedAt.IsZero() {
		t.Fatalf("successful capture coordinates lost: %+v", afterRun)
	}

	r := New(home)
	r.Launch = func(context.Context, string, string) (int, error) {
		return 0, nil
	}
	r.Engine = func(ctx context.Context, id string) error {
		return loop.DevStep(ctx, id)
	}
	if err := r.Tick(ctx); err != nil {
		events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
		t.Fatalf("tick failed: %v events=%s", err, tickErrorText(events))
	}
	if err := r.Tick(ctx); err != nil {
		events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
		t.Fatalf("second tick failed: %v events=%s", err, tickErrorText(events))
	}

	gotAttempt := mustAttempt(t, db, attemptID)
	if gotAttempt.Outcome != model.OutcomePassed || gotAttempt.HeadCommit != candidateHead || gotAttempt.Exit == nil || *gotAttempt.Exit != 0 {
		t.Fatalf("harvested attempt = %+v, want passed with head=%s exit=0", gotAttempt, candidateHead)
	}
	if gotCard := mustCard(t, db, card.ID); gotCard.Status != model.CardReviewing {
		t.Fatalf("card status = %s, want reviewing", gotCard.Status)
	}
	cards, err := db.ListCards(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	for _, c := range cards {
		if c.Kind == model.KindReview {
			reviews++
		}
	}
	if reviews != 1 {
		t.Fatalf("review cards created = %d, want 1", reviews)
	}
}

func TestCaptureFailureQuotaHitAfterChannelRebindDoesNotBlockNewAccount(t *testing.T) {
	cases := []struct {
		name      string
		rebind    func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time)
		output    string
		excerpt   string
		expectSus bool
	}{
		{
			name:    "rebound account pool confirmed quota hit",
			output:  "quota exceeded\n",
			excerpt: "quota exceeded",
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				if err := quota.RevokeMappingConfirmation(home, *ch); err != nil {
					t.Fatal(err)
				}
				ch.SourceGroup = "acct-new"
				if err := db.UpdateChannel(ctx, ch); err != nil {
					t.Fatal(err)
				}
				if _, err := quota.SaveMappingConfirmation(home, *ch, "codex", now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "rebound account pool suspected quota hit",
			output:    "{\"type\":\"error\",\"message\":\"session limit\"}\n",
			excerpt:   "session limit",
			expectSus: true,
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				if err := quota.RevokeMappingConfirmation(home, *ch); err != nil {
					t.Fatal(err)
				}
				if _, err := quota.SaveMappingConfirmation(home, *ch, "codex", now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "rebound runner on same channel id",
			output:  "quota exceeded\n",
			excerpt: "quota exceeded",
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				ch.Runner = model.RunnerClaude
				if err := db.UpdateChannel(ctx, ch); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			now := time.Now().UTC()
			ch := model.Channel{
				ID: "ch-rebind", Runner: model.RunnerCodex, Family: "codex-fam", SourceGroup: "acct-old",
				Models: []string{"model-a"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
			}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
				t.Fatal(err)
			}
			oldPool := quota.PoolForChannel(home, ch)

			card := devCard(obj, "c-rebind")
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			exit := 3
			attempt := model.Attempt{
				ID:    "a-rebind",
				Route: model.Route{Channel: ch.ID, Model: "model-a"},
				RouteReason: model.RouteReason{
					Dispatch: &model.RouteDispatch{
						Runner:           ch.Runner,
						ExhaustionPoolID: oldPool.Identity(),
					},
				},
				ErrorClass:   model.ErrorQuotaHit,
				ErrorExcerpt: tc.excerpt,
				Exit:         &exit,
				EndedAt:      now.Add(2 * time.Minute),
			}
			head := rev(t, repo, "HEAD")
			finishHarvest(t, db, home, repo, card, attempt, "", tc.output, false, nil)
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]any{
				"error":       "untracked file left in checkout",
				"error_class": string(model.ErrorQuotaHit),
				"exit":        exit,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "workspace_commit", Data: raw}); err != nil {
				t.Fatal(err)
			}

			tc.rebind(t, ctx, home, db, &ch, now)
			newPool := quota.PoolForChannel(home, ch)
			if newPool.Identity() == oldPool.Identity() && ch.Runner == model.RunnerCodex {
				t.Fatalf("test setup did not change pool identity: %+v", newPool)
			}

			r := New(home)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("first harvest: %v", err)
			}
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("second harvest: %v", err)
			}

			if rev(t, repo, "HEAD") != head {
				t.Fatal("capture failure moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran on capture failure: %v", err)
			}
			if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
				t.Fatalf("card status = %s, want needs_input", got.Status)
			}
			gotAttempt := mustAttempt(t, db, attempt.ID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.ErrorClass != model.ErrorQuotaHit || gotAttempt.HeadCommit != "" {
				t.Fatalf("attempt = %+v", gotAttempt)
			}

			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, q := range questions {
				if q.Answer == "" && q.Scope == card.ID {
					open++
					text = q.Text
				}
			}
			if open != 1 ||
				!strings.Contains(text, "Candidate capture failed") ||
				!strings.Contains(text, "untracked file left in checkout") ||
				!strings.Contains(text, string(model.ErrorQuotaHit)) {
				t.Fatalf("questions = %+v", questions)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type == "dev_disposed" {
					disposed++
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d, want 1", disposed)
			}

			chEvents, err := db.ListEvents(ctx, "channel:"+ch.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range chEvents {
				if event.Type == "quota_block" {
					t.Fatalf("rebound channel received stale quota_block: %s", event.Data)
				}
			}
			if quota.ActiveExhaustion(home, newPool, time.Now()).Blocks(newPool, "model-a") {
				t.Fatalf("rebound channel pool %+v was blocked by old attempt", newPool)
			}
			if states := quota.SuspectedExhaustions(home, newPool); len(states) != 0 {
				t.Fatalf("rebound channel pool gained suspected exhaustion: %+v", states)
			}
			if policy := r.poolPolicy(ctx, []model.Channel{ch}); policy.PoolBlocked(ch.ID, "model-a") {
				t.Fatalf("pool policy blocked rebound channel %s", ch.ID)
			}
		})
	}
}

func TestCaptureFailureRecordedInSQLiteIgnoresUnreadableReceipt(t *testing.T) {
	cases := []struct {
		name      string
		eventType string
		payload   map[string]any
		corrupt   func(t *testing.T, path string)
	}{
		{
			name:      "workspace_commit with malformed local receipt",
			eventType: "workspace_commit",
			payload: map[string]any{
				"error":       "untracked file left in checkout",
				"error_class": string(model.ErrorQuotaHit),
				"exit":        3,
			},
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "workspace_commit with unreadable local receipt permissions",
			eventType: "workspace_commit",
			payload: map[string]any{
				"error":       "untracked file left in checkout",
				"error_class": string(model.ErrorQuotaHit),
				"exit":        3,
			},
			corrupt: func(t *testing.T, path string) {
				if os.Geteuid() == 0 {
					t.Skip("chmod 0000 is readable as root")
				}
				if err := os.WriteFile(path, []byte(`{"error":"stale"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
			},
		},
		{
			name:      "host_lost capture_error with malformed local receipt",
			eventType: "host_lost",
			payload: map[string]any{
				"capture_error":       "untracked file left in checkout",
				"capture_error_class": string(model.ErrorQuotaHit),
				"capture_exit":        3,
			},
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			seedRoutes(t, db)

			card := devCard(obj, "c-sqlite-receipt")
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			exit := 3
			attempt := model.Attempt{
				ID:           "a-sqlite-receipt",
				Route:        model.Route{Channel: "cha", Model: "model-a"},
				ErrorClass:   model.ErrorQuotaHit,
				ErrorExcerpt: "quota exceeded",
				Exit:         &exit,
			}
			head := rev(t, repo, "HEAD")
			finishHarvest(t, db, home, repo, card, attempt, "", "quota exceeded\n", false, nil)
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: tc.eventType, Data: raw}); err != nil {
				t.Fatal(err)
			}

			stored := mustAttempt(t, db, attempt.ID)
			dir := roots.AttemptDir(home, stored.ID, stored.PromptPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.corrupt(t, filepath.Join(dir, "capture-failure.json"))

			r := New(home)
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			r.Engine = func(ctx context.Context, id string) error {
				return loop.DevStep(ctx, id)
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("first tick failed: %v events=%s", err, tickErrorText(events))
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("second tick failed: %v events=%s", err, tickErrorText(events))
			}

			if launches != 0 {
				t.Fatalf("capture failure launched %d attempts", launches)
			}
			if rev(t, repo, "HEAD") != head {
				t.Fatal("capture failure moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran on capture failure: %v", err)
			}
			if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
				t.Fatalf("card status = %s, want needs_input", got.Status)
			}
			gotAttempt := mustAttempt(t, db, attempt.ID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.HeadCommit != "" || gotAttempt.ErrorClass != model.ErrorQuotaHit {
				t.Fatalf("attempt = %+v", gotAttempt)
			}

			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, q := range questions {
				if q.Answer == "" && q.Scope == card.ID {
					open++
					text = q.Text
				}
			}
			if open != 1 ||
				!strings.Contains(text, "Candidate capture failed") ||
				!strings.Contains(text, "untracked file left in checkout") ||
				!strings.Contains(text, string(model.ErrorQuotaHit)) {
				t.Fatalf("questions = %+v", questions)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type == "dev_disposed" {
					disposed++
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d, want 1", disposed)
			}

			ch, err := db.GetChannel(ctx, "cha")
			if err != nil {
				t.Fatal(err)
			}
			pool := quota.PoolForChannel(home, ch)
			if !quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "model-a") {
				t.Fatal("quota pool was not observed")
			}
			assertUnknownResetQuotaBlock(t, db, "cha", 1)
		})
	}
}

func TestCaptureFailureSubscriptionExhaustedAfterChannelRebindDoesNotBlockNewAccount(t *testing.T) {
	cases := []struct {
		name           string
		rebind         func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time)
		wantExhaustion bool
	}{
		{
			name: "rebound to new source group and confirmed mapping",
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				if err := quota.RevokeMappingConfirmation(home, *ch); err != nil {
					t.Fatal(err)
				}
				ch.SourceGroup = "acct-new"
				if err := db.UpdateChannel(ctx, ch); err != nil {
					t.Fatal(err)
				}
				if _, err := quota.SaveMappingConfirmation(home, *ch, "grok", now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "rebound to new confirmation on same source group",
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				if err := quota.RevokeMappingConfirmation(home, *ch); err != nil {
					t.Fatal(err)
				}
				if _, err := quota.SaveMappingConfirmation(home, *ch, "grok", now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "rebound to unconfirmed source group",
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
				if err := quota.RevokeMappingConfirmation(home, *ch); err != nil {
					t.Fatal(err)
				}
				ch.SourceGroup = "acct-new"
				if err := db.UpdateChannel(ctx, ch); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:           "same bound account still records exhaustion",
			wantExhaustion: true,
			rebind: func(t *testing.T, ctx context.Context, home string, db *store.Store, ch *model.Channel, now time.Time) {
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			now := time.Now().UTC()
			ch := model.Channel{
				ID: "grok-rebind", Runner: model.RunnerGrok, Family: "grok-fam", SourceGroup: "acct-old",
				Models: []string{"grok-1"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
			}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"schedules":[],"channel_billing":{"grok-rebind":"subscription"},"subscription_routing":{"redline_mode":"enforce"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := quota.SaveMappingConfirmation(home, ch, "grok", now); err != nil {
				t.Fatal(err)
			}
			oldPool := quota.PoolForChannel(home, ch)

			const excerpt = "API error (status 402 Payment Required): Grok Build usage balance exhausted"
			card := devCard(obj, "c-grok-rebind")
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			exit := 1
			attempt := model.Attempt{
				ID:    "a-grok-rebind",
				Route: model.Route{Channel: ch.ID, Model: "grok-1"},
				RouteReason: model.RouteReason{
					Dispatch: &model.RouteDispatch{
						Runner:           ch.Runner,
						ExhaustionPoolID: oldPool.Identity(),
					},
				},
				ErrorClass:   model.ErrorSubscriptionExhausted,
				ErrorExcerpt: excerpt,
				Exit:         &exit,
				EndedAt:      now.Add(2 * time.Minute),
			}
			head := rev(t, repo, "HEAD")
			finishHarvest(t, db, home, repo, card, attempt, "", excerpt+"\n", false, nil)
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]any{
				"error":       "untracked file left in checkout",
				"error_class": string(model.ErrorSubscriptionExhausted),
				"exit":        exit,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "workspace_commit", Data: raw}); err != nil {
				t.Fatal(err)
			}

			tc.rebind(t, ctx, home, db, &ch, now)
			newPool := quota.PoolForChannel(home, ch)
			if !tc.wantExhaustion && newPool.Identity() == oldPool.Identity() {
				t.Fatalf("test setup did not change pool identity: %+v", newPool)
			}

			r := New(home)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("first harvest: %v", err)
			}
			if err := r.harvest(ctx, db); err != nil {
				t.Fatalf("second harvest: %v", err)
			}

			if rev(t, repo, "HEAD") != head {
				t.Fatal("capture failure moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran on capture failure: %v", err)
			}
			if got := mustCard(t, db, card.ID); got.Status != model.CardNeedsInput {
				t.Fatalf("card status = %s, want needs_input", got.Status)
			}
			gotAttempt := mustAttempt(t, db, attempt.ID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.ErrorClass != model.ErrorSubscriptionExhausted || gotAttempt.HeadCommit != "" {
				t.Fatalf("attempt = %+v", gotAttempt)
			}

			questions, err := db.ListQuestions(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, q := range questions {
				if q.Answer == "" && q.Scope == card.ID {
					open++
					text = q.Text
				}
			}
			if open != 1 ||
				!strings.Contains(text, "Candidate capture failed") ||
				!strings.Contains(text, "untracked file left in checkout") ||
				!strings.Contains(text, string(model.ErrorSubscriptionExhausted)) {
				t.Fatalf("questions = %+v", questions)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type == "dev_disposed" {
					disposed++
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d, want 1", disposed)
			}

			active, _ := quota.GrokExhaustion(home, ch, quota.SubscriptionSignal{})
			if active != tc.wantExhaustion {
				t.Fatalf("GrokExhaustion active = %v, want %v", active, tc.wantExhaustion)
			}
			files, err := filepath.Glob(filepath.Join(home, "subscription-usage", "exhaustion-*.json"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantExhaustion && len(files) != 1 {
				t.Fatalf("exhaustion files = %v, want 1", files)
			}
			if !tc.wantExhaustion && len(files) != 0 {
				t.Fatalf("rebound channel wrote exhaustion files: %v", files)
			}
			poolBlocked := quota.ActiveExhaustion(home, newPool, time.Now()).Blocks(newPool, "grok-1")
			if poolBlocked != tc.wantExhaustion {
				t.Fatalf("ActiveExhaustion blocks = %v, want %v", poolBlocked, tc.wantExhaustion)
			}
			policy := r.poolPolicy(ctx, []model.Channel{ch})
			if policy.Exhausted[ch.ID] != tc.wantExhaustion {
				t.Fatalf("policy.Exhausted[%s] = %v, want %v", ch.ID, policy.Exhausted[ch.ID], tc.wantExhaustion)
			}
			if policy.PoolBlocked(ch.ID, "grok-1") != tc.wantExhaustion {
				t.Fatalf("policy.PoolBlocked(%s) = %v, want %v", ch.ID, policy.PoolBlocked(ch.ID, "grok-1"), tc.wantExhaustion)
			}
		})
	}
}

func TestCaptureFailureCreatesFreshQuestionWhenCustomQuestionOpen(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	seedRoutes(t, db)

	card := devCard(obj, "c-open-q")
	card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
	prior := model.Question{
		ID:        "q-prior-custom",
		Objective: obj,
		Scope:     card.ID,
		ScopeKind: "card",
		Kind:      model.QuestionCustom,
		Text:      "earlier unanswered custom question",
		Options:   []string{"approve", "reject"},
	}
	if err := db.CreateQuestion(ctx, &prior); err != nil {
		t.Fatal(err)
	}
	card.WaitQuestionID = prior.ID

	exit := 3
	attempt := model.Attempt{
		ID:           "a-open-q",
		Route:        model.Route{Channel: "cha", Model: "model-a"},
		ErrorClass:   model.ErrorQuotaHit,
		ErrorExcerpt: "quota exceeded",
		Exit:         &exit,
	}
	head := rev(t, repo, "HEAD")
	finishHarvest(t, db, home, repo, card, attempt, "", "quota exceeded\n", false, nil)
	kept := filepath.Join(repo, "untracked-capture.txt")
	if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"error":       "untracked file left in checkout",
		"error_class": string(model.ErrorQuotaHit),
		"exit":        exit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "workspace_commit", Data: raw}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("first harvest: %v", err)
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("second harvest: %v", err)
	}

	if rev(t, repo, "HEAD") != head {
		t.Fatal("capture failure moved HEAD")
	}
	if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran on capture failure: %v", err)
	}
	gotCard := mustCard(t, db, card.ID)
	if gotCard.Status != model.CardNeedsInput {
		t.Fatalf("card status = %s, want needs_input", gotCard.Status)
	}
	if gotCard.WaitQuestionID == "" || gotCard.WaitQuestionID == prior.ID {
		t.Fatalf("card WaitQuestionID = %q, want fresh question distinct from %q", gotCard.WaitQuestionID, prior.ID)
	}
	questions, err := db.ListQuestions(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	var open []model.Question
	var bound *model.Question
	for i := range questions {
		q := questions[i]
		if q.Scope == card.ID && q.Answer == "" {
			open = append(open, q)
			if q.ID == gotCard.WaitQuestionID {
				bound = &questions[i]
			}
		}
	}
	if len(open) != 2 {
		t.Fatalf("open questions for card = %d (%+v), want 2 (prior + capture failure)", len(open), open)
	}
	if bound == nil ||
		!strings.Contains(bound.Text, "Candidate capture failed") ||
		!strings.Contains(bound.Text, "untracked file left in checkout") ||
		!strings.Contains(bound.Text, string(model.ErrorQuotaHit)) {
		t.Fatalf("bound question = %+v, want capture failure diagnostic", bound)
	}
	events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	disposed := 0
	for _, ev := range events {
		if ev.Type == "dev_disposed" {
			disposed++
		}
	}
	if disposed != 1 {
		t.Fatalf("dev_disposed count = %d, want 1", disposed)
	}
}

func TestCaptureFailureUnwritableQuotaPoolStillOpensQuestionAndRetriesOnce(t *testing.T) {
	cases := []struct {
		name      string
		excerpt   string
		output    string
		suspected bool
	}{
		{
			name:    "confirmed quota exhaustion",
			excerpt: "quota exceeded",
			output:  "quota exceeded\n",
		},
		{
			name:      "suspected quota exhaustion",
			excerpt:   "session limit",
			output:    "{\"type\":\"error\",\"message\":\"session limit\"}\n",
			suspected: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			seedRoutes(t, db)

			card := devCard(obj, "c-pool-ro")
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			ended := time.Now().UTC()
			exit := 3
			attempt := model.Attempt{
				ID:           "a-pool-ro",
				Route:        model.Route{Channel: "cha", Model: "model-a"},
				ErrorClass:   model.ErrorQuotaHit,
				ErrorExcerpt: tc.excerpt,
				Exit:         &exit,
				EndedAt:      ended,
			}
			head := rev(t, repo, "HEAD")
			finishHarvest(t, db, home, repo, card, attempt, "", tc.output, false, nil)
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(map[string]any{
				"error":       "untracked file left in checkout",
				"error_class": string(model.ErrorQuotaHit),
				"exit":        exit,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "workspace_commit", Data: raw}); err != nil {
				t.Fatal(err)
			}

			ch, err := db.GetChannel(ctx, "cha")
			if err != nil {
				t.Fatal(err)
			}
			pool := quota.PoolForChannel(home, ch)
			if err := quota.ObserveRuntimeExhaustion(home, pool, "", ended.Add(-quota.ExhaustionRecheckCooldown), time.Time{}); err != nil {
				t.Fatal(err)
			}
			if claimed, _, err := quota.ClaimPoolProbe(home, pool, attempt.Route.Model, attempt.ID, ended); err != nil || !claimed {
				t.Fatalf("claim before capture: %v %v", claimed, err)
			}
			// Make quota pool storage unwritable across all users/platforms by
			// placing a regular file where subscription-usage/ must be created.
			usageRoot := filepath.Join(home, "subscription-usage")
			if err := os.Rename(usageRoot, usageRoot+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(usageRoot, []byte("unwritable\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			r := New(home)
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			r.Engine = func(ctx context.Context, id string) error {
				return loop.DevStep(ctx, id)
			}

			if err := r.Tick(ctx); err == nil {
				t.Fatal("tick with unwritable quota pool succeeded, want quota write error")
			}

			// Even while quota pool is unwritable, the card must leave running
			// state and expose the capture-failure question immediately.
			if launches != 0 || rev(t, repo, "HEAD") != head {
				t.Fatalf("unexpected launch=%d or moved HEAD", launches)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran on capture failure: %v", err)
			}
			gotCard := mustCard(t, db, card.ID)
			if gotCard.Status != model.CardNeedsInput || gotCard.WaitQuestionID == "" {
				t.Fatalf("card while pool unwritable = %+v, want needs_input with bound question", gotCard)
			}
			gotAttempt := mustAttempt(t, db, attempt.ID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.HeadCommit != "" {
				t.Fatalf("attempt while pool unwritable = %+v, want violation with empty head", gotAttempt)
			}
			questions, err := db.ListQuestions(ctx, obj)
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			for _, q := range questions {
				if q.Scope == card.ID && q.Answer == "" {
					open++
					if !strings.Contains(q.Text, "Candidate capture failed") || !strings.Contains(q.Text, "untracked file left in checkout") {
						t.Fatalf("unexpected question text: %q", q.Text)
					}
				}
			}
			if open != 1 {
				t.Fatalf("open question count while pool unwritable = %d, want 1", open)
			}

			// Repeating a tick while still unwritable stays idempotent.
			if err := r.Tick(ctx); err == nil {
				t.Fatal("second tick with unwritable quota pool succeeded, want quota write error")
			}

			// Restore quota pool writability and run recovery + repeat ticks.
			if err := os.Remove(usageRoot); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(usageRoot+".saved", usageRoot); err != nil {
				t.Fatal(err)
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("recovery tick failed: %v events=%s", err, tickErrorText(events))
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("repeat tick after recovery failed: %v events=%s", err, tickErrorText(events))
			}

			if quota.OwnsPoolProbe(home, pool, attempt.ID, ended) {
				t.Fatal("pending capture recovery left the probe leased")
			}
			if tc.suspected {
				states := quota.SuspectedExhaustions(home, pool)
				if len(states) != 1 || states[0].Model != "model-a" || states[0].Count != 1 {
					t.Fatalf("suspected exhaustion after recovery = %+v, want count=1", states)
				}
			} else {
				if !quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "model-a") {
					t.Fatal("confirmed quota pool exhaustion was not backfilled after recovery")
				}
			}
			assertUnknownResetQuotaBlock(t, db, "cha", 1)

			// Clearing the pool and ticking again proves the recovered attempt
			// is recorded at most once and never re-applied on later ticks.
			if err := quota.ClearExhaustionPool(home, pool, ended.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatalf("post-clear tick failed: %v", err)
			}
			if quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "model-a") {
				t.Fatal("pending capture quota was re-applied after already observed")
			}
			if states := quota.SuspectedExhaustions(home, pool); len(states) != 0 {
				t.Fatalf("suspected exhaustion re-applied after already observed: %+v", states)
			}

			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed, pendingEv, observedEv := 0, 0, 0
			for _, ev := range events {
				switch ev.Type {
				case "dev_disposed":
					disposed++
				case eventCaptureQuotaPending:
					pendingEv++
				case eventCaptureQuotaObserved:
					observedEv++
				}
			}
			if disposed != 1 || pendingEv != 1 || observedEv != 1 {
				t.Fatalf("event counts disposed=%d pending=%d observed=%d, want 1/1/1", disposed, pendingEv, observedEv)
			}
			questions, err = db.ListQuestions(ctx, obj)
			if err != nil {
				t.Fatal(err)
			}
			open = 0
			for _, q := range questions {
				if q.Scope == card.ID && q.Answer == "" {
					open++
				}
			}
			if open != 1 {
				t.Fatalf("open question count after recovery = %d, want 1", open)
			}
		})
	}
}

func TestCaptureFailureReceiptAndSQLiteWriteFailureSkipsAcceptanceOnLostHostRecovery(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("chmod 0555 attempt dir stays writable as root")
	}
	cases := []struct {
		name      string
		exitCode  int
		output    string
		wantClass model.ErrorClass
	}{
		{
			name:      "clean exit",
			exitCode:  0,
			output:    "ok\n",
			wantClass: "",
		},
		{
			name:      "quota hit exit",
			exitCode:  3,
			output:    "{\"type\":\"error\",\"message\":\"error: quota exceeded\"}\n",
			wantClass: model.ErrorQuotaHit,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, db, repo, obj := dispositionHome(t)
			t.Setenv("CARDEX_HOME", home)
			seedRoutes(t, db)
			ch := model.Channel{
				ID: "ch-fake", Runner: model.RunnerFake, Family: "fake-fam", SourceGroup: "fake-fam",
				Models: []string{"fake"}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
			}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			card := devCard(obj, "c-dual-fail")
			card.Status = model.CardRunning
			card.Sandbox = "off"
			card.Budget = model.Budget{SoftTokens: 1, HardTokens: 100}
			card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			const attemptID = "a-dual-fail"
			dir := roots.AttemptDirFor(home, attemptID)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			}
			if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("30s"), 0o644); err != nil {
				t.Fatal(err)
			}
			scriptRaw, err := json.Marshal(map[string]any{
				"attempts": map[string]any{
					"0": map[string]any{
						"output":    tc.output,
						"exit_code": tc.exitCode,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "script.json"), scriptRaw, 0o644); err != nil {
				t.Fatal(err)
			}
			promptPath := filepath.Join(dir, "prompt.md")
			if err := os.WriteFile(promptPath, []byte("normal task\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 结论\n\nmust not pass\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			head := rev(t, repo, "HEAD")
			attempt := model.Attempt{
				ID: attemptID, Card: card.ID, Index: 0,
				Route:      model.Route{Channel: ch.ID, Model: "fake"},
				Worktree:   repo,
				BaseCommit: head,
				PromptPath: promptPath,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(repo, "untracked-capture.txt")
			if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			dbPath := filepath.Join(home, "cardex.db")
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

			receipt := filepath.Join(dir, "capture-failure.json")
			blocker := filepath.Join(receipt, "block")
			mgr := &captureFailWorkspace{
				head: "should-not-stick",
				err:  errors.New("untracked product file"),
				onCommit: func() {
					// Block publication only after the executor has written its output.
					if runtime.GOOS == "windows" {
						if err := os.Mkdir(receipt, 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(blocker, nil, 0o600); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err := os.Chmod(dir, 0o555); err != nil {
						t.Errorf("chmod attempt dir read-only: %v", err)
					}
				},
			}
			runErr := host.Run(host.WithWorkspace(ctx, mgr), home, attemptID)
			if runErr == nil || !strings.Contains(runErr.Error(), "injected workspace_commit write failure") {
				t.Fatalf("host.Run error = %v, want workspace_commit failure", runErr)
			}
			if runtime.GOOS == "windows" {
				var rename *os.LinkError
				if !errors.As(runErr, &rename) || rename.Op != "rename" || rename.New != receipt {
					t.Fatalf("host.Run error = %v, want joined receipt rename failure", runErr)
				}
				// Recovery must see an absent receipt, not an unreadable directory.
				if err := os.Remove(blocker); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(receipt); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(runErr, os.ErrPermission) {
				t.Fatalf("host.Run error = %v, want joined receipt permission failure", runErr)
			}
			if _, ok, receiptErr := host.ReadCaptureFailure(home, attemptID, promptPath); receiptErr != nil || ok {
				t.Fatalf("expected absent local capture receipt after dual failure, got ok=%v err=%v", ok, receiptErr)
			}

			afterRun := mustAttempt(t, db, attemptID)
			if !afterRun.EndedAt.IsZero() || afterRun.Exit != nil || afterRun.HeadCommit != "" || afterRun.Outcome != "" {
				t.Fatalf("attempt finish did not roll back: %+v", afterRun)
			}
			simulateDeadHost(t, ctx, db, home, afterRun)

			r := New(home)
			launches := 0
			r.Launch = func(context.Context, string, string) (int, error) {
				launches++
				return 0, nil
			}
			r.Engine = func(ctx context.Context, id string) error {
				return loop.DevStep(ctx, id)
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("recovery tick failed: %v events=%s", err, tickErrorText(events))
			}
			if err := r.Tick(ctx); err != nil {
				events, _ := db.ListEventsByTypes(ctx, model.EventTickError)
				t.Fatalf("repeat tick failed: %v events=%s", err, tickErrorText(events))
			}

			if launches != 0 {
				t.Fatalf("lost-host recovery launched %d attempts", launches)
			}
			if rev(t, repo, "HEAD") != head {
				t.Fatal("lost-host recovery moved HEAD")
			}
			if body, err := os.ReadFile(kept); err != nil || string(body) != "preserve\n" {
				t.Fatalf("checkout not preserved: %q %v", body, err)
			}
			if _, err := os.Stat(filepath.Join(repo, "acceptance-ran.txt")); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran during lost-host recovery without capture receipt: %v", err)
			}
			gotCard := mustCard(t, db, card.ID)
			if gotCard.Status != model.CardNeedsInput || gotCard.WaitQuestionID == "" {
				t.Fatalf("card after lost-host recovery = %+v, want needs_input with bound question", gotCard)
			}
			gotAttempt := mustAttempt(t, db, attemptID)
			if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.HeadCommit != "" || gotAttempt.ErrorClass != tc.wantClass {
				t.Fatalf("attempt after lost-host recovery = %+v, want violation class=%q", gotAttempt, tc.wantClass)
			}
			questions, err := db.ListQuestions(ctx, obj)
			if err != nil {
				t.Fatal(err)
			}
			open := 0
			text := ""
			for _, q := range questions {
				if q.Scope == card.ID && q.Answer == "" {
					open++
					text = q.Text
				}
			}
			if open != 1 || !strings.Contains(text, "Candidate capture failed") {
				t.Fatalf("questions after lost-host recovery = %+v", questions)
			}
			events, err := db.ListEvents(ctx, "attempt:"+attemptID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			hasLost := false
			for _, ev := range events {
				switch ev.Type {
				case "dev_disposed":
					disposed++
				case "host_lost":
					hasLost = true
				}
			}
			if !hasLost || disposed != 1 {
				t.Fatalf("events hasLost=%v disposed=%d", hasLost, disposed)
			}
			if tc.wantClass == model.ErrorQuotaHit {
				pool := quota.PoolForChannel(home, ch)
				if !quota.ActiveExhaustion(home, pool, time.Now()).Blocks(pool, "fake") {
					t.Fatal("quota pool was not observed on lost-host recovery")
				}
			}
		})
	}
}

func TestCaptureFailureLostHostDetectsExcludedResultFile(t *testing.T) {
	ctx, home, db, repo, obj := dispositionHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	seedRoutes(t, db)

	card := devCard(obj, "research-lost")
	card.Kind = model.KindResearch
	card.Tier = model.TierT3
	card.Acceptance = []string{"printf ran > acceptance-ran.txt"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "a-research-lost", Card: card.ID, Route: model.Route{Channel: "cha", Model: "model-a"}}
	wt, err := (workspace.Git{}).Create(ctx, workspace.CreateRequest{
		RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "wt"),
		IntegrationBranch: "main", ObjectiveID: obj, CardID: card.ID, AttemptID: attempt.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, ".cardex-result.md"), []byte("## 结论\n复查完成。\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt.Worktree = wt.Path
	attempt.BaseCommit = wt.BaseCommit
	attempt.Exit = &exit
	attempt.StartedAt = time.Now().Add(-time.Minute).UTC()
	attempt.EndedAt = time.Now().UTC()
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "host_lost", Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("harvest lost-host result-only candidate: %v", err)
	}
	gotAttempt := mustAttempt(t, db, attempt.ID)
	if gotAttempt.Outcome != model.OutcomeViolation || gotAttempt.HeadCommit != "" {
		t.Fatalf("attempt = %+v, want capture violation", gotAttempt)
	}
	gotCard := mustCard(t, db, card.ID)
	if gotCard.Status != model.CardNeedsInput || gotCard.WaitQuestionID == "" {
		t.Fatalf("card = %+v, want needs_input with bound question", gotCard)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "acceptance-ran.txt")); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran for uncaptured result-only candidate: %v", err)
	}
}
