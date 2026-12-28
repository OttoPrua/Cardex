package sched

import (
	"context"
	"encoding/json"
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
	"github.com/OttoPrua/Cardex/internal/loop"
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
			wantStatus := tc.cardStatus
			if tc.objStatus == model.ObjectiveCanceled && (tc.cardStatus == model.CardRunning || tc.cardStatus == model.CardHarvesting) {
				wantStatus = model.CardReady
			}
			if gotCard.Status != wantStatus {
				t.Fatalf("card status = %s, want %s", gotCard.Status, wantStatus)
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
			if got, err := db.GetCard(ctx, card.ID); err != nil || got.Status != wantStatus {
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
	if got.Status != model.CardReady || got.Title != "after-title" || got.Body != "after-body" || len(got.Acceptance) != 1 || got.Acceptance[0] != "echo kept-acceptance" {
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
	if got.Status != model.CardReady {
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
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("resume harvest: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("resume ran acceptance: %v", err)
	}
	after, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != model.CardReady {
		t.Fatalf("resume card status = %s, want ready", after.Status)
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

func authorizeSingleShotAttempt(t *testing.T, db *store.Store, cardID string, attempt *model.Attempt, now time.Time) {
	t.Helper()
	ctx := context.Background()
	stored, err := db.GetCard(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ReserveSingleShot(ctx, stored, attempt.ID, now); err != nil || !ok {
		t.Fatalf("reserve single shot: ok=%v err=%v", ok, err)
	}
	attempt.Index = 0
	if err := db.CreateAttempt(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	stored, err = db.GetCard(ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	stored.Status = model.CardRunning
	if err := db.UpdateCard(ctx, &stored); err != nil {
		t.Fatal(err)
	}
}

func TestCX36BusyHeartbeatSkipsExactBoundary(t *testing.T) {
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	interval := time.Minute
	if got := nextBusyHeartbeat(start.Add(interval), start, interval); !got.Equal(start.Add(2 * interval)) {
		t.Fatalf("boundary heartbeat = %s, want %s", got, start.Add(2*interval))
	}
	late := start.Add(interval + time.Second)
	if got := nextBusyHeartbeat(late, start, interval); !got.Equal(late) {
		t.Fatalf("late tick heartbeat = %s, want %s", got, late)
	}
	if got := nextBusyHeartbeat(start.Add(time.Second), start, interval); !got.Equal(start.Add(interval)) {
		t.Fatalf("in-interval heartbeat = %s, want %s", got, start.Add(interval))
	}
}

func TestCX36ObjectiveCanceledRunningCardReturnsReady(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}

	sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
	claim := model.Claim{Path: "pkg/a.go"}
	card := model.Card{
		ID:         "c-cx36-ready",
		Objective:  objID,
		Kind:       model.KindDev,
		Title:      "before-title",
		Body:       "before-body",
		Tier:       model.TierT2,
		Status:     model.CardRunning,
		Acceptance: []string{"touch " + strconv.Quote(sentinel)},
		Claims:     []model.Claim{claim},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	sibling := model.Card{
		ID: "c-cx36-sibling", Objective: objID, Kind: model.KindDev, Title: "sibling",
		Tier: model.TierT2, Status: model.CardReady, Claims: []model.Claim{{Path: "pkg/a.go"}},
	}
	if err := db.CreateCard(ctx, &sibling); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID: "a-cx36-ready", Card: card.ID, Index: 0, Worktree: repo,
		BaseCommit: rev(t, repo, "HEAD"), Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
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
		fresh.Acceptance = []string{"echo kept-acceptance"}
		if err := db.UpdateCard(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatalf("harvest: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran: %v", err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardReady || got.Title != "after-title" || len(got.Acceptance) != 1 || got.Acceptance[0] != "echo kept-acceptance" {
		t.Fatalf("card after close: status=%s title=%q acceptance=%q", got.Status, got.Title, got.Acceptance)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome != model.OutcomeNoOutput {
		t.Fatalf("attempt: %+v %v", gotAtt, err)
	}
	if disposed := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); disposed != 1 {
		t.Fatalf("dev_disposed count = %d", disposed)
	}
	listed, err := db.ListDispatchCards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range listed {
		if item.ID == card.ID {
			t.Fatalf("canceled objective still dispatches %s (%s)", item.ID, item.Status)
		}
	}
	openCard, err := db.ObjectiveOpenAttemptCard(ctx, objID)
	if err != nil || openCard != "" {
		t.Fatalf("open attempt card = %q, %v", openCard, err)
	}
	switch got.Status {
	case model.CardRunning, model.CardHarvesting, model.CardMergeQueued:
		t.Fatalf("cascade would refuse status %s", got.Status)
	}

	blocking := got
	blocking.Status = model.CardRunning
	active := obj
	active.Status = model.ObjectiveActive
	sib := sibling
	if ok, err := r.allow(ctx, db, &sib, active, []model.Card{blocking}, false); err != nil || ok {
		t.Fatalf("running occupant should block the sibling claim: ok=%v err=%v", ok, err)
	}
	sib = sibling
	if ok, err := r.allow(ctx, db, &sib, active, nil, false); err != nil || !ok {
		t.Fatalf("ready card should leave the sibling claim free: ok=%v err=%v", ok, err)
	}

	if err := db.UpdateObjective(ctx, &active); err != nil {
		t.Fatal(err)
	}
	listed, err = db.ListDispatchCards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, item := range listed {
		if item.ID == card.ID && item.Status == model.CardReady {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("resumed objective did not offer the card: %+v", listed)
	}
	if _, err := r.dispatch(ctx, db); err != nil {
		t.Fatalf("resume dispatch: %v", err)
	}
	again, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || again.Outcome != model.OutcomeNoOutput {
		t.Fatalf("dispatch reopened the closed attempt: %+v %v", again, err)
	}
}

func TestCX36ObjectiveCancelReleasesOnlyActiveCards(t *testing.T) {
	cases := []struct {
		from model.CardStatus
		want model.CardStatus
	}{
		{from: model.CardHarvesting, want: model.CardReady},
		{from: model.CardPaused, want: model.CardPaused},
		{from: model.CardNeedsInput, want: model.CardNeedsInput},
		{from: model.CardDone, want: model.CardDone},
	}
	for _, tc := range cases {
		t.Run(string(tc.from), func(t *testing.T) {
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
			card := model.Card{
				ID: "c-" + string(tc.from), Objective: objID, Kind: model.KindDev, Title: "keep",
				Tier: model.TierT2, Status: tc.from,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			exitCode := 1
			now := time.Now().UTC().Add(-time.Minute)
			attempt := model.Attempt{
				ID: "a-" + string(tc.from), Card: card.ID, Worktree: repo,
				BaseCommit: rev(t, repo, "HEAD"), Exit: &exitCode, StartedAt: now, EndedAt: now,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			r := New(home)
			r.bindStore(db)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetCard(ctx, card.ID)
			if err != nil || got.Status != tc.want || got.Title != "keep" {
				t.Fatalf("card = %+v %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestCX36CanceledMissingWorktreeUsesSameClose(t *testing.T) {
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
	card := model.Card{
		ID: "c-missing", Objective: objID, Kind: model.KindDev, Title: "missing",
		Tier: model.TierT2, Status: model.CardRunning,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 1
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID: "a-missing", Card: card.ID, Worktree: filepath.Join(t.TempDir(), "gone"),
		Exit: &exitCode, StartedAt: now, EndedAt: now,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.bindStore(db)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardReady {
		t.Fatalf("card = %+v %v", got, err)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome != model.OutcomeNoOutput {
		t.Fatalf("attempt = %+v %v", gotAtt, err)
	}
	if disposed := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); disposed != 1 {
		t.Fatalf("dev_disposed count = %d", disposed)
	}
}

func TestCX36SingleShotObjectiveCanceledDisposes(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	sentinel := filepath.Join(t.TempDir(), "acceptance-ran")
	card := model.Card{
		ID: "c-shot", Objective: objID, Title: "shot", Kind: model.KindSpike, Status: model.CardReady,
		Channel: "cursor", Model: "workhorse", Tier: model.TierT2,
		Acceptance: []string{"touch " + strconv.Quote(sentinel)},
	}
	ch := model.Channel{
		ID: "cursor", Runner: model.RunnerCursor, Family: "cursor", SourceGroup: "cursor",
		Health: model.HealthOK, Models: []string{"workhorse"}, Tier: model.TierT2, Concurrency: 2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSingleShotCard(ctx, &card, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID: "a-shot", Card: card.ID, Worktree: repo, BaseCommit: rev(t, repo, "HEAD"),
		Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		Route: model.Route{Channel: ch.ID, Model: "workhorse"},
	}
	authorizeSingleShotAttempt(t, db, card.ID, &attempt, now)
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Status = model.ObjectiveCanceled
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.bindStore(db)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("acceptance ran: %v", err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardCanceled {
		t.Fatalf("card = %+v %v", got, err)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome == "" {
		t.Fatalf("attempt = %+v %v", gotAtt, err)
	}
	if n := eventCount(t, db, "attempt:"+attempt.ID, "single_shot_disposed"); n != 1 {
		t.Fatalf("single_shot_disposed count = %d", n)
	}
}

func TestCX36ReviveBeforeCloseLeavesAttemptAndPending(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	card := model.Card{
		ID: "c-revive", Objective: objID, Kind: model.KindDev, Title: "revive",
		Tier: model.TierT2, Status: model.CardCanceled,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID: "a-revive", Card: card.ID, Worktree: repo, BaseCommit: rev(t, repo, "HEAD"),
		Exit: &exitCode, StartedAt: now, EndedAt: now,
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
		fresh.Status = model.CardRunning
		if err := db.UpdateCard(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
	}
	closed, err := r.closeCanceledAttempt(ctx, db, &card, &attempt)
	if err != nil {
		t.Fatal(err)
	}
	if closed {
		t.Fatal("revived card was closed")
	}
	if attempt.Outcome != "" {
		t.Fatalf("synthetic outcome %q", attempt.Outcome)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome != "" {
		t.Fatalf("stored attempt = %+v %v", gotAtt, err)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("acceptance pending removed: %v", err)
	}
	if n := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); n != 0 {
		t.Fatalf("dev_disposed count = %d", n)
	}
}

func TestCX36SingleShotReviveKeepsSingleShotInput(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{\"acceptance\":{\"resume_pending\":true}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, objID := seedRepo(t, db, repo, "true")
	pendingPath := filepath.Join(roots.AttemptDir(home, "a-shot-revive", ""), harvest.AcceptancePendingName)
	acceptance := []string{"true"}
	card := model.Card{
		ID: "c-shot-revive", Objective: objID, Title: "shot", Kind: model.KindSpike, Status: model.CardReady,
		Channel: "cursor", Model: "workhorse", Tier: model.TierT2, Acceptance: acceptance,
	}
	ch := model.Channel{
		ID: "cursor", Runner: model.RunnerCursor, Family: "cursor", SourceGroup: "cursor",
		Health: model.HealthOK, Models: []string{"workhorse"}, Tier: model.TierT2, Concurrency: 2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSingleShotCard(ctx, &card, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	head := rev(t, repo, "HEAD")
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	attempt := model.Attempt{
		ID: "a-shot-revive", Card: card.ID, Worktree: repo, BaseCommit: head,
		Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		Route: model.Route{Channel: ch.ID, Model: "workhorse"},
	}
	authorizeSingleShotAttempt(t, db, card.ID, &attempt, now)
	pending := model.AcceptancePending{
		Version: model.AcceptancePendingVersion, AttemptID: attempt.ID, CardID: card.ID,
		Phase: model.AcceptancePendingPhase, State: model.AcceptancePendingState,
		BaseCommit: head, CandidateHead: head,
		AcceptanceDigest: model.AcceptanceContractDigest(acceptance),
		Reason:           model.AcceptancePendingReasonDeadline,
	}
	body, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if pendingPath != filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), harvest.AcceptancePendingName) {
		t.Fatalf("pending path changed: %s", pendingPath)
	}
	if err := os.MkdirAll(filepath.Dir(pendingPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingPath, append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := loop.NoteAcceptanceResume(ctx, db, loop.AcceptanceResumeNote{
		AttemptID: attempt.ID, CardID: card.ID, CandidateHead: head,
		AcceptanceDigest: pending.AcceptanceDigest, Outcome: string(model.OutcomePassed),
		Evidence: "cached-pass-marker", ResultText: "cached",
	}); err != nil {
		t.Fatal(err)
	}
	shot, shotErr := db.SingleShot(ctx, card.ID)
	freshCard, cardErr := db.GetCard(ctx, card.ID)
	objNow, objErr := db.GetObjective(ctx, objID)
	if shotErr != nil || cardErr != nil || objErr != nil || !shot.Enabled() || freshCard.Status != model.CardRunning || objNow.Status != model.ObjectiveActive {
		t.Fatalf("setup shot=%+v %v card=%s %v obj=%s %v", shot, shotErr, freshCard.Status, cardErr, objNow.Status, objErr)
	}

	r := New(home)
	r.bindStore(db)
	r.beforeAcceptanceGate = func() {
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		obj.Status = model.ObjectiveCanceled
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	}
	r.beforeCloseCanceled = func() {
		obj, err := db.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		obj.Status = model.ObjectiveActive
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	}
	r.Dispose = func(ctx context.Context, card *model.Card, res harvest.Result) error {
		if res.Evidence == "cached-pass-marker" || res.ResultText == "cached" {
			return fmt.Errorf("cached acceptance pass")
		}
		return nil
	}
	// A missing git dir makes Harvest fail before disposition. cachedAcceptancePass
	// would deliver the planted pass without reading the worktree.
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatal(err)
	}
	err = r.harvest(ctx, db)
	if err == nil || strings.Contains(err.Error(), "cached acceptance pass") {
		t.Fatalf("harvest: %v", err)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome != "" {
		t.Fatalf("attempt = %+v %v", gotAtt, err)
	}
}
