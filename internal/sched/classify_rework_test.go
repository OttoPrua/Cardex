package sched

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/classify"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestClassifyRunnerSamplesKeepTier(t *testing.T) {
	answer := "TIER: T1\nREASON: complex"
	decoy := "TIER: T3\nREASON: trailing"
	samples := []struct {
		name   string
		runner model.RunnerName
		body   string
	}{
		{
			name:   "claude",
			runner: model.RunnerClaude,
			body:   `{"type":"result","result":"TIER: T1\nREASON: complex"}` + "\n" + decoy + "\n",
		},
		{
			name:   "codex",
			runner: model.RunnerCodex,
			body: "TIER: T3\nREASON: leading\n" +
				`{"type":"item.completed","item":{"type":"reasoning","text":"TIER: T3\nREASON: thought"}}` + "\n" +
				`{"type":"item.completed","item":{"type":"agent_message","text":"TIER: T1\nREASON: complex"}}` + "\n" +
				decoy + "\n",
		},
		{
			name:   "grok",
			runner: model.RunnerGrok,
			body: `{"type":"text","data":"TIER: T1\nREASON: complex"}` + "\n" +
				`{"type":"thought","data":"TIER: T3\nREASON: thought"}` + "\n" +
				`{"type":"plan","data":"TIER: T3\nREASON: plan"}` + "\n" +
				decoy + "\n",
		},
		{
			name:   "grok fragments",
			runner: model.RunnerGrok,
			body: `{"type":"text","data":"TIER: T"}` + "\n" +
				`{"type":"text","data":"1\nREASON: complex"}` + "\n" +
				decoy + "\n",
		},
		{
			name:   "cursor",
			runner: model.RunnerCursor,
			body:   `{"type":"result","result":"TIER: T1\nREASON: complex"}` + "\n" + decoy + "\n",
		},
		{
			name:   "kimi",
			runner: model.RunnerKimi,
			body:   `{"role":"assistant","content":"TIER: T1\nREASON: complex"}` + "\n" + decoy + "\n",
		},
		{
			name:   "agy",
			runner: model.RunnerAGY,
			body:   `{"status":"SUCCESS","response":"TIER: T1\nREASON: complex"}` + "\n" + decoy + "\n",
		},
		{
			name:   "opencode",
			runner: model.RunnerOpenCode,
			body:   `{"type":"text","part":{"text":"TIER: T1\nREASON: complex"}}` + "\n" + decoy + "\n",
		},
	}
	for _, sample := range samples {
		t.Run(sample.name, func(t *testing.T) {
			home := classifyCLIHome(t, sample.runner, "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' "+shellQuote(sample.body)+"\nexit 0\n")
			db := mustOpen(t, home)
			card := readyDevCard(t, db)
			if err := New(home).Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := mustCard(t, db, card.ID)
			if got.Tier != model.TierT1 {
				t.Fatalf("tier %s, want T1 from %s", got.Tier, answer)
			}
			if n := classifyErrors(t, db, card.ID); n != 0 {
				t.Fatalf("classify_error events %d", n)
			}
			attempts, err := db.ListAttempts(context.Background(), "cls-"+card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 1 {
				t.Fatalf("classify attempts %+v", attempts)
			}
			if attempts[0].Outcome == "" || attempts[0].Outcome == model.OutcomePassed {
				t.Fatalf("classifier attempt outcome %q", attempts[0].Outcome)
			}
		})
	}
}

func TestClassifyAttemptIsNotHarvestedAsPassed(t *testing.T) {
	answer := "TIER: T1\nREASON: complex"
	home := classifyCLIHome(t, model.RunnerClaude, "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' "+shellQuote(`{"type":"result","result":"TIER: T1\nREASON: complex"}`)+"\nexit 0\n")
	db := mustOpen(t, home)
	card := readyDevCard(t, db)
	if err := New(home).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mustCard(t, db, card.ID).Tier != model.TierT1 {
		t.Fatalf("tier %s, want T1 from %s", mustCard(t, db, card.ID).Tier, answer)
	}
	attempts, err := db.ListAttempts(context.Background(), "cls-"+card.ID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("classify attempts %+v %v", attempts, err)
	}
	// The call stores no_output itself. Clearing it is the window harvest
	// must still recognize as the classification attempt.
	attempts[0].Outcome = ""
	if err := db.UpdateAttempt(context.Background(), &attempts[0]); err != nil {
		t.Fatal(err)
	}
	if err := New(home).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetAttempt(context.Background(), attempts[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome == "" || got.Outcome == model.OutcomePassed {
		t.Fatalf("classifier attempt outcome %q", got.Outcome)
	}
	cards, err := db.ListCards(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range cards {
		if item.Kind == model.KindReview {
			t.Fatalf("classifier attempt entered review: %+v", item)
		}
	}
}

func TestClassifyNonzeroExitUsesKindDefault(t *testing.T) {
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' " + shellQuote(`{"type":"result","result":"TIER: T3\nREASON: complex"}`) + "\nexit 1\n"
	home := classifyCLIHome(t, model.RunnerClaude, script)
	db := mustOpen(t, home)
	card := readyDevCard(t, db)
	if err := New(home).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := mustCard(t, db, card.ID)
	if got.Tier != model.DefaultTier(model.KindDev) {
		t.Fatalf("tier %s, want kind default", got.Tier)
	}
	if n := classifyErrors(t, db, card.ID); n == 0 {
		t.Fatal("missing classify_error")
	}
}

func TestClassifyTimeoutProductionConstant(t *testing.T) {
	if classify.ClassifyTimeout != 30*time.Second {
		t.Fatalf("ClassifyTimeout = %s, want 30s", classify.ClassifyTimeout)
	}
}

func TestClassifyTimeoutThenNextTick(t *testing.T) {
	if classify.ClassifyTimeout != 30*time.Second {
		t.Fatalf("ClassifyTimeout = %s, want 30s", classify.ClassifyTimeout)
	}
	// The sleep outlasts both the short test deadline and the production 30s
	// timeout, so a still-running child is what the deadline stops. The test
	// does not wait for either interval: the injected call cancels once the
	// executor has written a tier.
	script := `#!/bin/sh
prompt=$(cat)
case "$prompt" in
  *"Classify this Cardex card"*)
    printf '%s\n' '{"type":"result","result":"TIER: T3\nREASON: complex"}'
    /bin/sleep 45
    ;;
esac
exit 0
`
	home := classifyCLIHome(t, model.RunnerClaude, script)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runner := New(home)
	production := runner.Classify
	runner.Classify = cancelClassifyAfterAnswer(production, home)
	errCh := make(chan error, 1)
	current := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	go func() {
		errCh <- serveTicks(WithLog(ctx, io.Discard), runner, func() time.Time { return current }, func(waitCtx context.Context) bool {
			current = current.Add(time.Minute)
			return waitServeTick(waitCtx)
		}, os.Stderr)
	}()
	deadline := time.Now().Add(35 * time.Second)
	for {
		raw, _ := readServeLog(home)
		if strings.Count(string(raw), " heartbeat ") >= 2 {
			cancel()
			break
		}
		select {
		case err := <-errCh:
			cancel()
			t.Fatalf("serve exited before two ticks: %v\n%s", err, raw)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("timed out waiting for two ticks\n%s", raw)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	db := mustOpen(t, home)
	got := mustCard(t, db, "c")
	if got.Tier != model.DefaultTier(model.KindDev) {
		t.Fatalf("tier %s, want kind default after timeout", got.Tier)
	}
	if n := classifyErrors(t, db, "c"); n == 0 {
		t.Fatal("missing classify_error after timeout")
	}
	attempts, err := db.ListAttempts(context.Background(), "cls-c")
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 {
		t.Fatalf("classify attempts %+v", attempts)
	}
	item := attempts[0]
	if item.Exit == nil || item.EndedAt.IsZero() || item.Outcome == "" {
		t.Fatalf("classify attempt was not persisted: exit %v ended %v outcome %q", item.Exit, item.EndedAt, item.Outcome)
	}
	if item.Outcome == model.OutcomePassed {
		t.Fatal("classify attempt was harvested as passed")
	}
	if item.ErrorClass != model.ErrorTimeout {
		t.Fatalf("classify error class %q, want timeout", item.ErrorClass)
	}
	if item.StartedAt.IsZero() || item.EndedAt.Sub(item.StartedAt) >= 25*time.Second {
		t.Fatalf("classify attempt took %s, want the short test deadline", item.EndedAt.Sub(item.StartedAt))
	}
	if stop := classifyHostStop(t, db, item.ID); stop != "hard_limit_timeout" {
		t.Fatalf("classify host stop %q, want hard_limit_timeout", stop)
	}
	assertClassifierGroupGone(t, home, item.ID)
	out, err := os.ReadFile(filepath.Join(roots.AttemptDirFor(home, item.ID), "output.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "TIER: T3") {
		t.Fatalf("timed-out classifier output %q, want the discarded T3 result", out)
	}
}

// cancelClassifyAfterAnswer wraps the production classifier so this test can
// trip the same host cancellation as classify.ClassifyTimeout without waiting
// out that 30s deadline. The parent context still carries the production
// deadline; the child fires when the executor has written a tier, or after
// twelve seconds.
func cancelClassifyAfterAnswer(production classify.Call, home string) classify.Call {
	return func(ctx context.Context, channelID, prompt string) (string, error) {
		timeoutCtx, stopTimeout := context.WithTimeout(ctx, 12*time.Second)
		defer stopTimeout()
		callCtx, stopCause := context.WithCancelCause(timeoutCtx)
		defer stopCause(nil)
		go stopClassifyOnceAnswered(callCtx, func() { stopCause(context.DeadlineExceeded) }, home)
		return production(callCtx, channelID, prompt)
	}
}

func stopClassifyOnceAnswered(ctx context.Context, stop context.CancelFunc, home string) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	pattern := filepath.Join(roots.Load(home).AttemptsDir, "*", "output.log")
	for {
		if classifyOutputHasTier(pattern) {
			stop()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func classifyOutputHasTier(pattern string) bool {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return false
	}
	for _, name := range matches {
		body, err := os.ReadFile(name)
		if err == nil && strings.Contains(string(body), "TIER: T3") {
			return true
		}
	}
	return false
}

func classifyHostStop(t *testing.T, db *store.Store, attemptID string) string {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "attempt:"+attemptID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != "host_finish" {
			continue
		}
		var body struct {
			Stop string `json:"stop"`
		}
		if err := json.Unmarshal(event.Data, &body); err != nil {
			t.Fatalf("host_finish: %v", err)
		}
		return body.Stop
	}
	return ""
}

func assertClassifierGroupGone(t *testing.T, home, attemptID string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(roots.AttemptDirFor(home, attemptID), "executor.pgid"))
	if err != nil {
		t.Fatalf("executor pgid: %v", err)
	}
	pgid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pgid <= 1 {
		t.Fatalf("executor pgid %q", raw)
	}
	err = host.SignalGroup(pgid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		t.Fatalf("classifier process group %d still running", pgid)
	}
}

func classifyCLIHome(t *testing.T, runner model.RunnerName, script string) string {
	t.Helper()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	bin := t.TempDir()
	path := filepath.Join(bin, classifyExecutable(runner))
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	ch := model.Channel{
		ID: "classifier", Runner: runner, Family: "classifier",
		Health: model.HealthOK, Concurrency: 1, Models: []string{"m"},
	}
	ctx := context.Background()
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "c", Objective: objID, Kind: model.KindDev, Title: "c",
		Status: model.CardReady, Body: "needs a tier",
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return home
}

func readyDevCard(t *testing.T, db *store.Store) model.Card {
	t.Helper()
	card, err := db.GetCard(context.Background(), "c")
	if err != nil {
		t.Fatal(err)
	}
	return card
}

func classifyExecutable(runner model.RunnerName) string {
	if runner == model.RunnerCursor {
		return "cursor-agent"
	}
	return string(runner)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func mustOpen(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
