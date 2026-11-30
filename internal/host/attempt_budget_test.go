package host_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestStrictAttemptFakeBudget(t *testing.T) {
	cases := []struct {
		name        string
		requests    []runner.BudgetFakeRequest
		knownSpent  int64
		unknown     int64
		cancelAfter string
		reason      string
	}{
		{"next request denied before send", []runner.BudgetFakeRequest{
			{Tokens: 4, File: "first.txt", Text: "preserve"},
			{Tokens: 4, File: "next.txt", Text: "never write"},
		}, 4, 0, "", "strict token budget blocked the next request before send"},
		{"unknown next ceiling", []runner.BudgetFakeRequest{
			{Tokens: 3, File: "first.txt", Text: "preserve"},
			{Tokens: 0, File: "next.txt", Text: "never write"},
		}, 3, 0, "", "strict token budget could not verify the next request bound"},
		{"unknown meter stops", []runner.BudgetFakeRequest{
			{Tokens: 2, File: "first.txt", Text: "preserve", Meter: "missing"},
			{Tokens: 1, File: "next.txt", Text: "never write"},
		}, 0, 6, "", "strict synthetic receipt unavailable"},
		{"malformed stream stops", []runner.BudgetFakeRequest{
			{Tokens: 2, File: "first.txt", Text: "preserve", Meter: "malformed"},
			{Tokens: 1, File: "next.txt", Text: "never write"},
		}, 0, 6, "", "strict synthetic receipt invalid"},
		{"conflicting meter stops", []runner.BudgetFakeRequest{
			{Tokens: 2, File: "first.txt", Text: "preserve", Meter: "mismatch"},
			{Tokens: 1, File: "next.txt", Text: "never write"},
		}, 0, 6, "", "strict synthetic receipt invalid"},
		{"exceptional group deadline", []runner.BudgetFakeRequest{
			{Tokens: 2, File: "first.txt", Text: "preserve"},
			{Tokens: 1, File: "next.txt", Text: "never write", Delay: "5s"},
		}, 0, 6, "500ms", "strict synthetic receipt unavailable"},
		{"final turn at ceiling still stops", []runner.BudgetFakeRequest{
			{Tokens: 6, File: "first.txt", Text: "preserve"},
		}, 6, 0, "", "strict non-cache token budget reached"},
		{"below ceiling positive control", []runner.BudgetFakeRequest{
			{Tokens: 2, File: "first.txt", Text: "preserve"},
			{Tokens: 3, File: "next.txt", Text: "successful"},
		}, 5, 0, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, work, db, attempt := seedStrictBudgetHost(t, model.RunnerFake, tc.requests, tc.cancelAfter)
			ctx := context.Background()
			mgr := &recordingManager{hash: "commit-marker"}
			if err := host.Run(host.WithWorkspace(ctx, mgr), home, attempt.ID); err != nil {
				t.Fatal(err)
			}
			got, events := loadAttempt(t, home, attempt.ID)
			card, err := db.GetCard(ctx, attempt.Card)
			if err != nil {
				t.Fatal(err)
			}
			report, err := db.StrictBudgetStatus(ctx, card.Objective)
			if err != nil || report.Spent != tc.knownSpent || report.InFlight != 0 || report.Unknown != tc.unknown ||
				report.Remaining != 8-tc.knownSpent-tc.unknown {
				t.Fatalf("budget report %+v; err %v", report, err)
			}
			b := got.Usage.BudgetUsage
			if b == nil || !b.Terminal || b.Source != runner.StrictBudgetFake {
				t.Fatalf("budget receipt %+v", b)
			}
			if tc.unknown == 0 && (b.Status != model.BudgetUsageKnown || b.NonCache == nil || *b.NonCache != tc.knownSpent) {
				t.Fatalf("known receipt %+v", b)
			}
			if tc.unknown != 0 && (b.Status != model.BudgetUsageUnknown || b.NonCache != nil) {
				t.Fatalf("unknown receipt %+v", b)
			}
			if got.PID <= 0 || got.Exit == nil || got.EndedAt.IsZero() {
				t.Fatalf("host did not write terminal facts: %+v", got)
			}
			if first, err := os.ReadFile(filepath.Join(work, "first.txt")); err != nil || string(first) != "preserve" {
				t.Fatalf("first operation not retained; bytes=%q, err=%v", first, err)
			}
			if tc.reason == "" {
				if mgr.calls != 1 || got.HeadCommit != mgr.hash || *got.Exit != 0 {
					t.Fatalf("strict success should continue to ordinary postprocessing: %+v, commit calls=%d", got, mgr.calls)
				}
				if gotNext, err := os.ReadFile(filepath.Join(work, "next.txt")); err != nil || string(gotNext) != "successful" {
					t.Fatalf("strict control did not execute second request: %q, %v", gotNext, err)
				}
				return
			}
			if *got.Exit == 0 || got.ErrorClass != model.ErrorBudgetLimited || got.Outcome != model.OutcomeBudgetLimited ||
				got.ErrorExcerpt != tc.reason || mgr.calls != 0 || got.HeadCommit != attempt.HeadCommit ||
				card.Status != model.CardNeedsInput || card.WaitReason != tc.reason {
				t.Fatalf("strict terminal path was not contained: attempt=%+v card=%+v commit calls=%d", got, card, mgr.calls)
			}
			if _, err := os.Stat(filepath.Join(work, "next.txt")); !os.IsNotExist(err) {
				t.Fatalf("blocked request wrote a file: %v", err)
			}
			log, err := os.ReadFile(filepath.Join(home, "attempts", attempt.ID, "output.log"))
			if err != nil || !strings.Contains(string(log), tc.reason) {
				t.Fatalf("strict log missing stop: %q, %v", log, err)
			}
			if tc.cancelAfter == "" {
				for _, line := range strings.Split(string(log), "\n") {
					if strings.HasPrefix(line, "strict_budget_admitted_request ") && strings.Contains(line, `"sequence":2}`) {
						t.Fatalf("another request was admitted after a strict runtime stop: %q", log)
					}
				}
			}
			if _, ok := eventType(events, model.EventStrictBudgetStopped); !ok {
				t.Fatal("strict stop was not fenced against normal disposition")
			}
			for _, evt := range events {
				if evt.Type == "workspace_commit" {
					t.Fatalf("ordinary commit event after strict budget stop: %+v", evt)
				}
			}
			// Running the same host again must not touch the worktree or
			// overwrite the first terminal receipt.
			if err := host.Run(host.WithWorkspace(ctx, mgr), home, attempt.ID); err != nil || mgr.calls != 0 {
				t.Fatalf("terminal duplicate became executable: %v, commits=%d", err, mgr.calls)
			}
		})
	}
}

func TestStrictAttemptCancelsAndReapsActiveChild(t *testing.T) {
	home, work, db, a := seedStrictBudgetHost(t, model.RunnerFake, []runner.BudgetFakeRequest{
		{Tokens: 2, File: "first.txt", Text: "preserve"},
		{Tokens: 1, File: "late.txt", Text: "never write", Delay: "15s"},
	}, "20s")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr := &recordingManager{}
	done := make(chan error, 1)
	go func() { done <- host.Run(host.WithWorkspace(ctx, mgr), home, a.ID) }()
	log := filepath.Join(home, "attempts", a.ID, "output.log")
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		data, _ := os.ReadFile(log)
		if strings.Contains(string(data), `strict_budget_admitted_request {"bound":1,"sequence":2}`) {
			// The native watcher, not a testing substitution, notices the card
			// cancel even though the child is blocked in work for this request.
			c, err := db.GetCard(ctx, a.Card)
			if err != nil {
				t.Fatal(err)
			}
			c.Status = model.CardCanceled
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("strict host did not cancel/reap its active child")
			}
			got, _ := loadAttempt(t, home, a.ID)
			c, err = db.GetCard(ctx, a.Card)
			if err != nil || c.Status != model.CardCanceled || mgr.calls != 0 || got.Outcome != model.OutcomeBudgetLimited {
				t.Fatalf("cancel did not preserve authoritative card status or stop cleanly: %+v, %+v, %v", c, got, err)
			}
			if _, err := os.Stat(filepath.Join(work, "late.txt")); !os.IsNotExist(err) {
				t.Fatalf("canceled child outlived the stop: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("never observed second request admission")
}

func TestStrictAttemptNoUnsupportedExecutor(t *testing.T) {
	home, work, db, attempt := seedStrictBudgetHost(t, model.RunnerClaude, []runner.BudgetFakeRequest{{Tokens: 1, File: "never.txt"}}, "")
	mgr := &recordingManager{}
	ctx := context.Background()
	if err := host.Run(host.WithWorkspace(ctx, mgr), home, attempt.ID); err != nil {
		t.Fatal(err)
	}
	got, events := loadAttempt(t, home, attempt.ID)
	card, err := db.GetCard(ctx, attempt.Card)
	if err != nil || got.PID != 0 || got.Exit != nil || got.Outcome != model.OutcomeBudgetLimited || card.Status != model.CardNeedsInput || mgr.calls != 0 {
		t.Fatalf("unsupported runner was not stopped before exec: attempt=%+v, card=%+v, %v", got, card, err)
	}
	for _, evt := range events {
		if evt.Type == "host_start" || evt.Type == "executor_pgid" {
			t.Fatalf("unsupported route touched executor: %+v", evt)
		}
	}
	if _, err := os.Stat(filepath.Join(work, "never.txt")); !os.IsNotExist(err) {
		t.Fatalf("unsupported route touched product: %v", err)
	}
}

func seedStrictBudgetHost(t *testing.T, name model.RunnerName, requests []runner.BudgetFakeRequest, duration string) (string, string, *store.Store, model.Attempt) {
	t.Helper()
	home := t.TempDir()
	work := filepath.Join(home, "work")
	dir := filepath.Join(home, "attempts", "a1")
	for _, d := range []string{work, dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if duration == "" {
		duration = "5s"
	}
	if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte(duration), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"strict_budget_requests": requests})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "script.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	obj := model.Objective{ID: "o1", Project: "p1", Title: "test", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	ch := model.Channel{ID: "ch1", Runner: model.RunnerFake, Health: model.HealthOK, Tier: model.TierT2, Family: "fake", Models: []string{"fake"}}
	c := model.Card{ID: "c1", Kind: model.KindDev, Status: model.CardRunning, Title: "test", Objective: obj.ID, Node: "n1"}
	a := model.Attempt{ID: "a1", Card: c.ID, Route: model.Route{Channel: ch.ID, Model: "fake"}, Worktree: work}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfigureStrictAttemptBudget(ctx, obj.ID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 8}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	if err := db.WithWriteTx(ctx, func(tx context.Context) error {
		if err := db.ReserveStrictBudget(tx, c, a); err != nil {
			return err
		}
		return db.CreateAttempt(tx, &a)
	}); err != nil {
		t.Fatal(err)
	}
	if name != model.RunnerFake {
		ch.Runner = name
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	return home, work, db, a
}

func TestStrictAttemptReconcileLostHostNeverContinues(t *testing.T) {
	for _, alreadySettled := range []bool{false, true} {
		name := "unsettled host loss"
		if alreadySettled {
			name = "inconsistent settled reservation remains fenced"
		}
		t.Run(name, func(t *testing.T) {
			home, work, db, a := seedStrictBudgetHost(t, model.RunnerFake, []runner.BudgetFakeRequest{{Tokens: 2, File: "unused.txt"}}, "")
			ctx := context.Background()
			log := filepath.Join(home, "attempts", a.ID, "output.log")
			if err := os.WriteFile(log, []byte("tokens=2\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "partial.txt"), []byte("keep me"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := db.WithWriteTx(ctx, func(tx context.Context) error {
				if err := db.ClaimStrictBudgetPreparation(tx, a); err != nil {
					return err
				}
				a.PID = 1 // processAlive never probes or signals this PID.
				a.StartedAt = time.Now().UTC().Add(-time.Minute)
				if err := db.UpdateAttempt(tx, &a); err != nil {
					return err
				}
				if alreadySettled {
					amount := int64(2)
					return db.SettleStrictBudget(tx, a, &amount)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := host.Reconcile(ctx, home); err != nil {
				t.Fatal(err)
			}
			got, events := loadAttempt(t, home, a.ID)
			card, err := db.GetCard(ctx, a.Card)
			if err != nil || got.Outcome != model.OutcomeBudgetLimited || got.ErrorClass != model.ErrorBudgetLimited ||
				got.Exit == nil || *got.Exit == 0 || got.Usage.BudgetUsage == nil || got.Usage.BudgetUsage.NonCache != nil ||
				got.Usage.BudgetUsage.Status != model.BudgetUsageUnknown || card.Status != model.CardNeedsInput {
				t.Fatalf("lost host was not fenced: attempt=%+v card=%+v err=%v", got, card, err)
			}
			if _, ok := eventType(events, model.EventStrictBudgetStopped); !ok {
				t.Fatal("recovered stop was not fenced against normal disposition")
			}
			if _, ok := eventType(events, "host_lost"); !ok {
				t.Fatalf("lost host audit event missing: %+v", events)
			}
			report, err := db.StrictBudgetStatus(ctx, card.Objective)
			if err != nil || report.InFlight != 0 || (!alreadySettled && (report.Unknown != 6 || report.Spent != 0)) ||
				(alreadySettled && (report.Unknown != 0 || report.Spent != 2)) {
				t.Fatalf("reconcile changed reservation incorrectly: %+v, %v", report, err)
			}
			logData, err := os.ReadFile(log)
			if err != nil || string(logData) != "tokens=2\n" {
				t.Fatalf("lost host log not retained: %q, %v", logData, err)
			}
			workData, err := os.ReadFile(filepath.Join(work, "partial.txt"))
			if err != nil || string(workData) != "keep me" {
				t.Fatalf("lost host checkout not retained: %q, %v", workData, err)
			}
		})
	}
}
