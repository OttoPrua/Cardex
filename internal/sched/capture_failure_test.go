package sched

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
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
	finishHarvest(t, db, home, repo, card, attempt, "", output, false, nil)
	kept := filepath.Join(repo, "untracked-capture.txt")
	if err := os.WriteFile(kept, []byte("preserve\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"error":       "untracked file left in checkout",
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
