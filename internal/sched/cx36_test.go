package sched

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCX36CanceledCardSkipsHarvest(t *testing.T) {
	cases := []struct {
		name       string
		cardStatus model.CardStatus
		objStatus  model.ObjectiveStatus
	}{
		{name: "card canceled", cardStatus: model.CardCanceled, objStatus: model.ObjectiveActive},
		{name: "objective canceled", cardStatus: model.CardRunning, objStatus: model.ObjectiveCanceled},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			t.Setenv("CARDEX_HOME", home)
			t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
			_, objID := seedRepo(t, db, repo, "true")
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			obj.Status = tc.objStatus
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}

			sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
			card := model.Card{
				ID:         "c-cx36",
				Objective:  objID,
				Kind:       model.KindDev,
				Title:      "cx36",
				Tier:       model.TierT2,
				Status:     tc.cardStatus,
				Acceptance: []string{"touch " + strconv.Quote(sentinel)},
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			exitCode := 0
			now := time.Now().UTC().Add(-time.Minute)
			attempt := model.Attempt{
				ID:         "a-cx36",
				Card:       card.ID,
				Index:      0,
				Worktree:   repo,
				BaseCommit: rev(t, repo, "HEAD"),
				Exit:       &exitCode,
				StartedAt:  now,
				EndedAt:    now.Add(time.Second),
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			pendingPath := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), harvest.AcceptancePendingName)
			if err := os.MkdirAll(filepath.Dir(pendingPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pendingPath, []byte("{}\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			r := New(home)
			r.bindStore(db)
			if err := r.Tick(ctx); err != nil {
				t.Fatalf("tick: %v", err)
			}
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("acceptance ran: %v", err)
			}
			if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
				t.Fatalf("acceptance pending still present: %v", err)
			}
			gotCard, err := db.GetCard(ctx, card.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotCard.Status != model.CardCanceled {
				t.Fatalf("card status = %s, want %s", gotCard.Status, model.CardCanceled)
			}
			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if gotAtt.Outcome == "" || gotAtt.EndedAt.IsZero() {
				t.Fatalf("attempt not closed: %+v", gotAtt)
			}
			if disposed := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); disposed != 1 {
				t.Fatalf("dev_disposed count = %d", disposed)
			}
			pending, err := db.ListHarvestableAttempts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) != 0 {
				t.Fatalf("harvestable attempts after close: %+v", pending)
			}

			if err := r.Tick(ctx); err != nil {
				t.Fatalf("second tick: %v", err)
			}
			if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
				t.Fatalf("second tick ran acceptance: %v", err)
			}
			again, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			if again.Outcome != gotAtt.Outcome || again.EndedAt != gotAtt.EndedAt {
				t.Fatalf("second tick changed attempt: %+v", again)
			}
			if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != model.CardCanceled {
				t.Fatalf("second tick card: %+v %v", got, err)
			}
			if disposed := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); disposed != 1 {
				t.Fatalf("second tick dev_disposed count = %d", disposed)
			}
		})
	}
}

func TestCX36HeartbeatDuringSlowTick(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	writeEmptySchedules(t, home)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	obj := model.Objective{
		ID: "o-cx36", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive,
	}
	if err := db.CreateObjective(context.Background(), &obj); err != nil {
		t.Fatal(err)
	}
	runner := New(home)
	runner.bindStore(db)
	runner.heartbeatEvery = 25 * time.Millisecond

	entered := make(chan struct{})
	hold := make(chan struct{})
	runner.Engine = func(ctx context.Context, id string) error {
		close(entered)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ctx.Done():
						return
					case <-ticker.C:
						reportServeEvent(ctx, "transition state=cx36")
					}
				}
			}()
		}
		defer func() {
			close(stop)
			wg.Wait()
		}()
		timer := time.NewTimer(120 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out lockedBuf
	done := make(chan error, 1)
	go func() {
		done <- serveTicks(WithLog(ctx, &out), runner, time.Now, func(context.Context) bool { return false }, io.Discard)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("slow tick did not start")
	}
	deadline := time.Now().Add(2 * time.Second)
	var body string
	for {
		body = out.String()
		if strings.Count(body, "heartbeat tick=1 busy=1") >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("heartbeats while tick blocked: %q", body)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(body, "serve loop ") || !strings.Contains(body, " heartbeat tick=0") {
		t.Fatalf("watchdog heartbeat line missing: %q", body)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveTicks did not return after cancel")
	}
}
