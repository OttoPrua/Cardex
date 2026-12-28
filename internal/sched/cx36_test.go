package sched

import (
	"context"
	"fmt"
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
			if gotCard.Status != tc.cardStatus {
				t.Fatalf("card status = %s, want %s", gotCard.Status, tc.cardStatus)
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
			if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != tc.cardStatus {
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

func TestCX36CloseCanceledKeepsConcurrentCardEdits(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}

	sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
	card := model.Card{
		ID:         "c-cx36-edit",
		Objective:  objID,
		Kind:       model.KindDev,
		Title:      "before-title",
		Body:       "before-body",
		Tier:       model.TierT2,
		Status:     model.CardRunning,
		Acceptance: []string{"touch " + strconv.Quote(sentinel)},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID:         "a-cx36-edit",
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
	r.beforeCloseCanceled = func() {
		fresh, err := db.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		fresh.Title = "after-title"
		fresh.Body = "after-body"
		fresh.Acceptance = []string{"echo kept-acceptance"}
		if err := db.UpdateCard(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran: %v", err)
	}
	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Fatalf("acceptance pending still present: %v", err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardRunning || got.Title != "after-title" || got.Body != "after-body" || len(got.Acceptance) != 1 || got.Acceptance[0] != "echo kept-acceptance" {
		t.Fatalf("card after close: status=%s title=%q body=%q acceptance=%q", got.Status, got.Title, got.Body, got.Acceptance)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome == "" || gotAtt.EndedAt.IsZero() {
		t.Fatalf("attempt not closed: %+v", gotAtt)
	}
}

func TestCX36CancelAfterReadSkipsAcceptance(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")

	sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
	card := model.Card{
		ID:         "c-cx36-late",
		Objective:  objID,
		Kind:       model.KindDev,
		Title:      "late cancel",
		Tier:       model.TierT2,
		Status:     model.CardRunning,
		Acceptance: []string{"touch " + strconv.Quote(sentinel)},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID:         "a-cx36-late",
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
	r.beforeAcceptanceGate = func() {
		fresh, err := db.GetCard(ctx, card.ID)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.Status == model.CardCanceled {
			t.Fatal("card was canceled before the acceptance gate")
		}
		fresh.Status = model.CardCanceled
		if err := db.UpdateCard(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
	}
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
		t.Fatalf("card status = %s, want canceled", gotCard.Status)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome == "" || gotAtt.EndedAt.IsZero() {
		t.Fatalf("attempt not closed: %+v", gotAtt)
	}
}

func TestCX36ObjectiveCancelWithoutCascadeKeepsCard(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}

	sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
	card := model.Card{
		ID:         "c-cx36-nocascade",
		Objective:  objID,
		Kind:       model.KindDev,
		Title:      "child",
		Tier:       model.TierT2,
		Status:     model.CardRunning,
		Acceptance: []string{"touch " + strconv.Quote(sentinel)},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID:         "a-cx36-nocascade",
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

	r := New(home)
	r.bindStore(db)
	if err := r.Tick(ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran: %v", err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardRunning {
		t.Fatalf("cancel wrote card status %s", got.Status)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotAtt.Outcome == "" {
		t.Fatal("attempt still open")
	}

	resumed, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	resumed.Status = model.ObjectiveActive
	if err := db.UpdateObjective(ctx, &resumed); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatalf("resume tick: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("resume ran acceptance: %v", err)
	}
	after, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != model.CardRunning {
		t.Fatalf("resume card status = %s, want running", after.Status)
	}
}

// A slow tick that starts after the previous heartbeat deadline must beat at
// the tick start, then once per interval, instead of waiting out a full extra period.
func TestCX36SlowTickHeartbeatFollowsLastBeat(t *testing.T) {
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
		ID: "o-cx36-phase", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive,
	}
	if err := db.CreateObjective(context.Background(), &obj); err != nil {
		t.Fatal(err)
	}

	interval := time.Minute
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	clock := newJumpClock(start)
	runner := New(home)
	runner.bindStore(db)
	runner.heartbeatEvery = interval
	runner.heartbeatNow = clock.Now
	runner.heartbeatWake = clock.wake

	started := make(chan struct{})
	release := make(chan struct{})
	var phase int
	var tickAt time.Time
	runner.Engine = func(ctx context.Context, id string) error {
		phase++
		if phase == 1 {
			return nil
		}
		close(started)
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
						reportServeEvent(ctx, "transition state=cx36-phase")
					}
				}
			}()
		}
		defer func() {
			close(stop)
			wg.Wait()
		}()
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out lockedBuf
	done := make(chan error, 1)
	go func() {
		done <- serveTicks(WithLog(ctx, &out), runner, clock.Now, func(context.Context) bool {
			if phase == 1 {
				tickAt = start.Add(interval + time.Second)
				clock.Set(tickAt)
				return true
			}
			return false
		}, io.Discard)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow tick did not start")
	}
	waitBusy := func(n int) []time.Time {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			stamps := busyHeartbeatTimes(out.String(), 2)
			if len(stamps) >= n {
				return stamps
			}
			if time.Now().After(deadline) {
				t.Fatalf("busy heartbeats=%d want %d: %q", len(stamps), n, out.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := waitBusy(1)
	if !first[0].Equal(tickAt) {
		t.Fatalf("first busy heartbeat %s, tick start %s (extra period)", first[0], tickAt)
	}
	select {
	case err := <-done:
		t.Fatalf("serveTicks returned during slow tick: %v", err)
	default:
	}
	clock.Set(tickAt.Add(interval))
	second := waitBusy(2)
	if gap := second[1].Sub(second[0]); gap != interval {
		t.Fatalf("heartbeat gap = %s, want %s; log %q", gap, interval, out.String())
	}
	clock.Set(tickAt.Add(2 * interval))
	third := waitBusy(3)
	if gap := third[2].Sub(third[1]); gap != interval {
		t.Fatalf("following heartbeat gap = %s, want %s; log %q", gap, interval, out.String())
	}
	select {
	case err := <-done:
		t.Fatalf("serveTicks returned before release: %v", err)
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveTicks did not return")
	}
}

func busyHeartbeatTimes(body string, tick int) []time.Time {
	needle := fmt.Sprintf("heartbeat tick=%d busy=1", tick)
	var out []time.Time
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, needle) {
			continue
		}
		rest := strings.TrimPrefix(line, "serve loop ")
		stamp, _, _ := strings.Cut(rest, " ")
		ts, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			continue
		}
		out = append(out, ts)
	}
	return out
}

type jumpClock struct {
	mu   sync.Mutex
	at   time.Time
	wake chan struct{}
}

func newJumpClock(at time.Time) *jumpClock {
	return &jumpClock{at: at, wake: make(chan struct{}, 1)}
}

func (c *jumpClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *jumpClock) Set(at time.Time) {
	c.mu.Lock()
	c.at = at
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}
