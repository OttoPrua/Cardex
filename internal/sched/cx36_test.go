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

func TestCX36BusyHeartbeatRecordsExactBoundary(t *testing.T) {
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	interval := time.Minute
	// The boundary itself is due. A long tick with no progress heartbeat must
	// record it then, instead of waiting out a second full interval.
	if got := nextBusyHeartbeat(start.Add(interval), start, interval); !got.Equal(start.Add(interval)) {
		t.Fatalf("boundary heartbeat = %s, want %s", got, start.Add(interval))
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
	var launched []string
	r.Launch = func(_ context.Context, _, id string) (int, error) {
		launched = append(launched, id)
		return 41, nil
	}
	if _, err := r.dispatch(ctx, db); err != nil {
		t.Fatalf("resume dispatch: %v", err)
	}
	if len(launched) != 1 || launched[0] == attempt.ID {
		t.Fatalf("launched attempts = %v, want 1 fresh attempt != %s", launched, attempt.ID)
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

func TestCX36OldAttemptLeavesNewerClaim(t *testing.T) {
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
	claim := model.Claim{Path: "pkg/held.go"}
	card := model.Card{
		ID: "c-held", Objective: objID, Kind: model.KindDev, Title: "held",
		Tier: model.TierT2, Status: model.CardRunning, Claims: []model.Claim{claim},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	sibling := model.Card{
		ID: "c-sibling", Objective: objID, Kind: model.KindDev, Title: "sibling",
		Tier: model.TierT2, Status: model.CardReady, Claims: []model.Claim{{Path: "pkg/held.go"}},
	}
	if err := db.CreateCard(ctx, &sibling); err != nil {
		t.Fatal(err)
	}
	exitCode := 1
	oldAt := time.Now().UTC().Add(-2 * time.Minute)
	old := model.Attempt{
		ID: "a-old", Card: card.ID, Index: 0, Worktree: repo,
		Exit: &exitCode, StartedAt: oldAt, EndedAt: oldAt.Add(time.Second),
	}
	if err := db.CreateAttempt(ctx, &old); err != nil {
		t.Fatal(err)
	}
	newer := model.Attempt{
		ID: "a-new", Card: card.ID, Index: 1, Worktree: repo,
		PID: 424242, StartedAt: oldAt.Add(time.Minute),
	}
	if err := db.CreateAttempt(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.bindStore(db)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardRunning || len(got.Claims) != 1 || got.Claims[0].Path != "pkg/held.go" {
		t.Fatalf("card while newer attempt runs: %+v", got)
	}
	gotOld, err := db.GetAttempt(ctx, old.ID)
	if err != nil || gotOld.Outcome == "" {
		t.Fatalf("old attempt = %+v %v", gotOld, err)
	}
	gotNew, err := db.GetAttempt(ctx, newer.ID)
	if err != nil || gotNew.Outcome != "" || !gotNew.EndedAt.IsZero() {
		t.Fatalf("newer attempt = %+v %v", gotNew, err)
	}
	active := obj
	active.Status = model.ObjectiveActive
	sib := sibling
	occupy := []model.Card{}
	if got.Status == model.CardRunning || got.Status == model.CardHarvesting {
		occupy = append(occupy, got)
	}
	if ok, err := r.allow(ctx, db, &sib, active, occupy, false); err != nil || ok {
		t.Fatalf("file claim released while newer attempt runs: ok=%v err=%v", ok, err)
	}

	gotNew.EndedAt = time.Now().UTC()
	gotNew.Exit = &exitCode
	gotNew.PID = 0
	if err := db.UpdateAttempt(ctx, &gotNew); err != nil {
		t.Fatal(err)
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	released, err := db.GetCard(ctx, card.ID)
	if err != nil || released.Status != model.CardReady {
		t.Fatalf("card after newer attempt ended: %+v %v", released, err)
	}
	sib = sibling
	if ok, err := r.allow(ctx, db, &sib, active, nil, false); err != nil || !ok {
		t.Fatalf("claim still held after newer attempt ended: ok=%v err=%v", ok, err)
	}
}

func TestCX36CanceledNormalizeReleasesLinkedSource(t *testing.T) {
	t.Run("accurate design link", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		sourceAttempt := "a-source"
		normID := "c-norm"
		source := model.Card{
			ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
			Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:" + normID,
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		origin := model.Attempt{
			ID: sourceAttempt, Card: source.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
		}
		if err := db.CreateAttempt(ctx, &origin); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: normID, Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		plan, err := json.Marshal(map[string]string{
			"source_card": source.ID, "source_attempt": sourceAttempt, "normalize": normID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "attempt:" + sourceAttempt, Type: loop.NormalizePlannedEvent, Data: plan,
		}); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-norm", Card: norm.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.bindStore(db)
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.CardNeedsInput || !strings.HasPrefix(got.WaitReason, "normalization_failed") {
			t.Fatalf("source = %+v", got)
		}
		if n := eventCount(t, db, "attempt:"+sourceAttempt, "normalize_blocked"); n != 1 {
			t.Fatalf("normalize_blocked count = %d", n)
		}
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := eventCount(t, db, "attempt:"+sourceAttempt, "normalize_blocked"); n != 1 {
			t.Fatalf("second harvest normalize_blocked count = %d", n)
		}
		again, err := db.GetCard(ctx, source.ID)
		if err != nil || again.Status != model.CardNeedsInput || again.WaitReason != got.WaitReason {
			t.Fatalf("second harvest source = %+v %v", again, err)
		}
	})

	t.Run("newer source attempt is not the link", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		normID := "c-norm"
		source := model.Card{
			ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
			Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:" + normID,
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		origin := model.Attempt{
			ID: "a-old-source", Card: source.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
		}
		if err := db.CreateAttempt(ctx, &origin); err != nil {
			t.Fatal(err)
		}
		newer := model.Attempt{
			ID: "a-new-source", Card: source.ID, Index: 1, Worktree: repo,
			Exit: &exitCode, StartedAt: now.Add(time.Second), EndedAt: now.Add(time.Second),
			Outcome: model.OutcomePassed,
		}
		if err := db.CreateAttempt(ctx, &newer); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: normID, Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		plan, err := json.Marshal(map[string]string{
			"source_card": source.ID, "source_attempt": origin.ID, "normalize": normID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "attempt:" + origin.ID, Type: loop.NormalizePlannedEvent, Data: plan,
		}); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-norm", Card: norm.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.bindStore(db)
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, source.ID)
		if err != nil || got.Status != model.CardWaiting || got.WaitReason != source.WaitReason {
			t.Fatalf("unlinked source changed: %+v %v", got, err)
		}
		if n := eventCount(t, db, "attempt:"+origin.ID, "normalize_blocked"); n != 0 {
			t.Fatalf("normalize_blocked count = %d", n)
		}
	})

	t.Run("dev source waiting on this normalizer", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		normID := "c-norm"
		source := model.Card{
			ID: "c-dev", Objective: objID, Kind: model.KindDev, Title: "dev",
			Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:" + normID,
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		other := model.Card{
			ID: "c-other", Objective: objID, Kind: model.KindDev, Title: "other",
			Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:someone-else",
		}
		if err := db.CreateCard(ctx, &other); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: normID, Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		attempt := model.Attempt{
			ID: "a-norm", Card: norm.ID, Index: 0, Worktree: repo,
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
		got, err := db.GetCard(ctx, source.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != "" {
			t.Fatalf("dev source = %+v %v", got, err)
		}
		kept, err := db.GetCard(ctx, other.ID)
		if err != nil || kept.Status != model.CardWaiting || kept.WaitReason != other.WaitReason {
			t.Fatalf("other source = %+v %v", kept, err)
		}
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		again, err := db.GetCard(ctx, source.ID)
		if err != nil || again.Status != model.CardNeedsInput {
			t.Fatalf("second harvest source = %+v %v", again, err)
		}
	})
}

func TestCX36CanceledCloseKeepsUnavailableClass(t *testing.T) {
	cases := []struct {
		class   model.ErrorClass
		outcome model.Outcome
	}{
		{class: model.ErrorLaunchFailed, outcome: model.OutcomeLaunchFailed},
		{class: model.ErrorSubscriptionExhausted, outcome: model.OutcomeSubscriptionExhausted},
	}
	for _, tc := range cases {
		t.Run(string(tc.class), func(t *testing.T) {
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
				ID: "c-" + string(tc.class), Objective: objID, Kind: model.KindDev, Title: "class",
				Tier: model.TierT2, Status: model.CardRunning,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			exitCode := 1
			now := time.Now().UTC().Add(-time.Minute)
			attempt := model.Attempt{
				ID: "a-" + string(tc.class), Card: card.ID, Worktree: repo,
				Exit: &exitCode, StartedAt: now, EndedAt: now, ErrorClass: tc.class,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			r := New(home)
			r.bindStore(db)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil || got.Outcome != tc.outcome || got.ErrorClass != tc.class {
				t.Fatalf("attempt = %+v %v", got, err)
			}
			events, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
			if err != nil {
				t.Fatal(err)
			}
			disposed := 0
			for _, event := range events {
				if event.Type != "dev_disposed" {
					continue
				}
				disposed++
				var body map[string]string
				if err := json.Unmarshal(event.Data, &body); err != nil || body["outcome"] != string(tc.outcome) {
					t.Fatalf("disposal event = %s %v", event.Data, err)
				}
			}
			if disposed != 1 {
				t.Fatalf("dev_disposed count = %d", disposed)
			}
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			if n := eventCount(t, db, "attempt:"+attempt.ID, "dev_disposed"); n != 1 {
				t.Fatalf("second harvest dev_disposed count = %d", n)
			}
		})
	}
}

func TestCX36ExactBoundaryLongTickRecordsHeartbeat(t *testing.T) {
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
		ID: "o-boundary", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive,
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
	runner.Engine = func(ctx context.Context, id string) error {
		phase++
		if phase == 1 {
			return nil
		}
		close(started)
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
	boundary := start.Add(interval)
	go func() {
		done <- serveTicks(WithLog(ctx, &out), runner, clock.Now, func(context.Context) bool {
			if phase == 1 {
				clock.Set(boundary)
				return true
			}
			return false
		}, io.Discard)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("long tick did not start")
	}
	deadline := time.Now().Add(3 * time.Second)
	var stamps []time.Time
	for {
		stamps = busyHeartbeatTimes(out.String(), 2)
		if len(stamps) >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("boundary heartbeat missing: %q", out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !stamps[0].Equal(boundary) {
		t.Fatalf("busy heartbeat %s, want %s; log %q", stamps[0], boundary, out.String())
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

func TestCX36ObjectiveCanceledNormalizeKeepsSourceWaiting(t *testing.T) {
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
	now := time.Now().UTC().Add(-time.Minute)
	exitCode := 1
	dev := model.Card{
		ID: "c-dev-src", Objective: objID, Kind: model.KindDev, Title: "dev source",
		Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:c-norm-dev",
	}
	designAttemptID := "a-design-src"
	design := model.Card{
		ID: "c-design-src", Objective: objID, Kind: model.KindDesign, Title: "design source",
		Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:c-norm-design",
	}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &design); err != nil {
		t.Fatal(err)
	}
	origin := model.Attempt{
		ID: designAttemptID, Card: design.ID, Index: 0, Worktree: repo,
		Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
	}
	if err := db.CreateAttempt(ctx, &origin); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + designAttemptID, Type: "dev_disposed",
		Data: []byte(`{"outcome":"passed","card":"c-design-src"}`),
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := json.Marshal(map[string]string{
		"source_card": design.ID, "source_attempt": designAttemptID, "normalize": "c-norm-design",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + designAttemptID, Type: loop.NormalizePlannedEvent, Data: plan,
	}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id, source string
	}{
		{id: "c-norm-dev", source: dev.ID},
		{id: "c-norm-design", source: design.ID},
	} {
		norm := model.Card{
			ID: spec.id, Objective: objID, Kind: model.KindNormalize, Title: spec.id,
			Tier: model.TierT3, Status: model.CardRunning, Deps: []string{spec.source},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-" + spec.id, Card: spec.id, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	r := New(home)
	r.bindStore(db)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{dev.ID, design.ID} {
		got, err := db.GetCard(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		wantReason := "normalize:c-norm-dev"
		if id == design.ID {
			wantReason = "normalize:c-norm-design"
		}
		if got.Status != model.CardWaiting || got.WaitReason != wantReason {
			t.Fatalf("source %s = status %s reason %q", id, got.Status, got.WaitReason)
		}
	}
	for _, id := range []string{"c-norm-dev", "c-norm-design"} {
		got, err := db.GetCard(ctx, id)
		if err != nil || got.Status != model.CardReady {
			t.Fatalf("normalizer %s = %+v %v", id, got, err)
		}
	}
	obj.Status = model.ObjectiveActive
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	body := "## 可冻结\n是\n## 结论\nnormalized\n"
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	passed := 0
	for _, id := range []string{"c-norm-dev", "c-norm-design"} {
		attempt := model.Attempt{
			ID: "a-pass-" + id, Card: id, Index: 1, Worktree: repo,
			Exit: &passed, StartedAt: now.Add(2 * time.Second), EndedAt: now.Add(3 * time.Second),
			Outcome: model.OutcomePassed,
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	if err := loop.DevStep(loop.WithStore(loop.WithHome(ctx, home), db), objID); err != nil {
		t.Fatal(err)
	}
	gotDev, err := db.GetCard(ctx, dev.ID)
	if err != nil || gotDev.Status != model.CardReady || gotDev.WaitReason != "" {
		t.Fatalf("dev source after success = %+v %v", gotDev, err)
	}
	gotDesign, err := db.GetCard(ctx, design.ID)
	if err != nil || gotDesign.Status != model.CardDone || gotDesign.WaitReason != "" {
		t.Fatalf("design source after success = %+v %v", gotDesign, err)
	}
}

func TestCX36CanceledNormalizeLaunchFailedReleasesSource(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	now := time.Now().UTC().Add(-time.Minute)
	exitCode := 1
	dev := model.Card{
		ID: "c-dev-src", Objective: objID, Kind: model.KindDev, Title: "dev source",
		Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:c-norm-dev",
	}
	designAttemptID := "a-design-src"
	design := model.Card{
		ID: "c-design-src", Objective: objID, Kind: model.KindDesign, Title: "design source",
		Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:c-norm-design",
	}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &design); err != nil {
		t.Fatal(err)
	}
	origin := model.Attempt{
		ID: designAttemptID, Card: design.ID, Index: 0, Worktree: repo,
		Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
	}
	if err := db.CreateAttempt(ctx, &origin); err != nil {
		t.Fatal(err)
	}
	plan, err := json.Marshal(map[string]string{
		"source_card": design.ID, "source_attempt": designAttemptID, "normalize": "c-norm-design",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + designAttemptID, Type: loop.NormalizePlannedEvent, Data: plan,
	}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		id, source string
	}{
		{id: "c-norm-dev", source: dev.ID},
		{id: "c-norm-design", source: design.ID},
	} {
		norm := model.Card{
			ID: spec.id, Objective: objID, Kind: model.KindNormalize, Title: spec.id,
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{spec.source},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-" + spec.id, Card: spec.id, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now,
			ErrorClass: model.ErrorLaunchFailed,
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	r := New(home)
	r.bindStore(db)
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	gotDev, err := db.GetCard(ctx, dev.ID)
	if err != nil || gotDev.Status != model.CardNeedsInput || gotDev.WaitReason != "" {
		t.Fatalf("dev source = %+v %v", gotDev, err)
	}
	gotDesign, err := db.GetCard(ctx, design.ID)
	if err != nil || gotDesign.Status != model.CardNeedsInput || !strings.HasPrefix(gotDesign.WaitReason, "normalization_failed") {
		t.Fatalf("design source = %+v %v", gotDesign, err)
	}
	if n := eventCount(t, db, "attempt:"+designAttemptID, "normalize_blocked"); n != 1 {
		t.Fatalf("normalize_blocked count = %d", n)
	}
	devAtt, err := db.GetAttempt(ctx, "a-c-norm-dev")
	if err != nil || devAtt.Outcome != model.OutcomeLaunchFailed {
		t.Fatalf("dev normalizer attempt = %+v %v", devAtt, err)
	}
}

func TestCX36CanceledNormalizeDoesNotReviveSource(t *testing.T) {
	t.Run("non-design source keeps terminal status", func(t *testing.T) {
		for _, status := range []model.CardStatus{model.CardCanceled, model.CardPaused, model.CardDone} {
			t.Run(string(status), func(t *testing.T) {
				ctx := context.Background()
				home, db, repo := newHome(t)
				t.Setenv("CARDEX_HOME", home)
				t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
				_, objID := seedRepo(t, db, repo, "true")
				source := model.Card{
					ID: "c-dev-src", Objective: objID, Kind: model.KindDev, Title: "kept",
					Tier: model.TierT2, Status: status, WaitReason: "normalize:c-norm",
				}
				if err := db.CreateCard(ctx, &source); err != nil {
					t.Fatal(err)
				}
				norm := model.Card{
					ID: "c-norm", Objective: objID, Kind: model.KindNormalize, Title: "normalize",
					Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
				}
				if err := db.CreateCard(ctx, &norm); err != nil {
					t.Fatal(err)
				}
				exitCode := 1
				now := time.Now().UTC().Add(-time.Minute)
				attempt := model.Attempt{
					ID: "a-norm", Card: norm.ID, Index: 0, Worktree: repo,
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
				got, err := db.GetCard(ctx, source.ID)
				if err != nil || got.Status != status || got.WaitReason != source.WaitReason {
					t.Fatalf("source = %+v %v", got, err)
				}
			})
		}
	})

	t.Run("design source changed after an older block", func(t *testing.T) {
		cases := []struct {
			name     string
			status   model.CardStatus
			wait     string
			question string
		}{
			{name: "done", status: model.CardDone, wait: ""},
			{name: "waiting again", status: model.CardWaiting, wait: "normalize:c-norm"},
			{name: "cleared wait", status: model.CardNeedsInput, wait: "operator cleared"},
			{name: "question open", status: model.CardNeedsInput, wait: "normalization_result_unusable (source attempt a-source; normalization c-norm)", question: "q-user"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := context.Background()
				home, db, repo := newHome(t)
				t.Setenv("CARDEX_HOME", home)
				t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
				_, objID := seedRepo(t, db, repo, "true")
				sourceAttempt := "a-source"
				source := model.Card{
					ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
					Tier: model.TierT2, Status: tc.status, WaitReason: tc.wait, WaitQuestionID: tc.question,
				}
				if err := db.CreateCard(ctx, &source); err != nil {
					t.Fatal(err)
				}
				exitCode := 1
				now := time.Now().UTC().Add(-time.Minute)
				origin := model.Attempt{
					ID: sourceAttempt, Card: source.ID, Index: 0, Worktree: repo,
					Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
				}
				if err := db.CreateAttempt(ctx, &origin); err != nil {
					t.Fatal(err)
				}
				norm := model.Card{
					ID: "c-norm", Objective: objID, Kind: model.KindNormalize, Title: "normalize",
					Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
				}
				if err := db.CreateCard(ctx, &norm); err != nil {
					t.Fatal(err)
				}
				plan, err := json.Marshal(map[string]string{
					"source_card": source.ID, "source_attempt": sourceAttempt, "normalize": norm.ID,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{
					Entity: "attempt:" + sourceAttempt, Type: loop.NormalizePlannedEvent, Data: plan,
				}); err != nil {
					t.Fatal(err)
				}
				blocked, err := json.Marshal(map[string]string{
					"source_card": source.ID, "source_attempt": sourceAttempt, "normalize": norm.ID,
					"normalize_attempt": "a-old", "reason": "normalization_result_unusable",
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := db.AppendEvent(ctx, &model.Event{
					Entity: "attempt:" + sourceAttempt, Type: "normalize_blocked", Data: blocked,
				}); err != nil {
					t.Fatal(err)
				}
				old := model.Attempt{
					ID: "a-old", Card: norm.ID, Index: 0, Worktree: repo,
					Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomeNoOutput,
				}
				if err := db.CreateAttempt(ctx, &old); err != nil {
					t.Fatal(err)
				}
				attempt := model.Attempt{
					ID: "a-new", Card: norm.ID, Index: 1, Worktree: repo,
					Exit: &exitCode, StartedAt: now.Add(time.Second), EndedAt: now.Add(time.Second),
				}
				if err := db.CreateAttempt(ctx, &attempt); err != nil {
					t.Fatal(err)
				}
				r := New(home)
				r.bindStore(db)
				if err := r.harvest(ctx, db); err != nil {
					t.Fatal(err)
				}
				got, err := db.GetCard(ctx, source.ID)
				if err != nil || got.Status != tc.status || got.WaitReason != tc.wait || got.WaitQuestionID != tc.question {
					t.Fatalf("source = %+v %v", got, err)
				}
				if n := eventCount(t, db, "attempt:"+sourceAttempt, "normalize_blocked"); n != 1 {
					t.Fatalf("normalize_blocked count = %d", n)
				}
			})
		}
	})

	t.Run("design source still held by the older block", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		sourceAttempt := "a-source"
		wait := "normalization_result_unusable (source attempt a-source; normalization c-norm)"
		source := model.Card{
			ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
			Tier: model.TierT2, Status: model.CardNeedsInput, WaitReason: wait,
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		origin := model.Attempt{
			ID: sourceAttempt, Card: source.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomePassed,
		}
		if err := db.CreateAttempt(ctx, &origin); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: "c-norm", Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		plan, err := json.Marshal(map[string]string{
			"source_card": source.ID, "source_attempt": sourceAttempt, "normalize": norm.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "attempt:" + sourceAttempt, Type: loop.NormalizePlannedEvent, Data: plan,
		}); err != nil {
			t.Fatal(err)
		}
		blocked, err := json.Marshal(map[string]string{
			"source_card": source.ID, "source_attempt": sourceAttempt, "normalize": norm.ID,
			"normalize_attempt": "a-old", "reason": "normalization_result_unusable",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "attempt:" + sourceAttempt, Type: "normalize_blocked", Data: blocked,
		}); err != nil {
			t.Fatal(err)
		}
		old := model.Attempt{
			ID: "a-old", Card: norm.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomeNoOutput,
		}
		if err := db.CreateAttempt(ctx, &old); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-new", Card: norm.ID, Index: 1, Worktree: repo,
			Exit: &exitCode, StartedAt: now.Add(time.Second), EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.bindStore(db)
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, source.ID)
		if err != nil || got.Status != model.CardNeedsInput || !strings.HasPrefix(got.WaitReason, "normalization_failed") {
			t.Fatalf("held source = %+v %v", got, err)
		}
		if n := eventCount(t, db, "attempt:"+sourceAttempt, "normalize_blocked"); n != 2 {
			t.Fatalf("normalize_blocked count = %d", n)
		}
	})
}

func TestCX36CanceledMissingWorktreeDisposesSingleShotAndNormalize(t *testing.T) {
	t.Run("single shot", func(t *testing.T) {
		for _, residue := range []bool{false, true} {
			name := "missing"
			if residue {
				name = "non-git"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				home, db, repo := newHome(t)
				t.Setenv("CARDEX_HOME", home)
				t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
				_, objID := seedRepo(t, db, repo, "true")
				card := model.Card{
					ID: "c-shot", Objective: objID, Title: "shot", Kind: model.KindSpike, Status: model.CardReady,
					Channel: "cursor", Model: "workhorse", Tier: model.TierT2,
					Acceptance: []string{"true"},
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
				wt := filepath.Join(t.TempDir(), "gone")
				if residue {
					wt = filepath.Join(t.TempDir(), "residue")
					if err := os.MkdirAll(wt, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				exitCode := 0
				now := time.Now().UTC().Add(-time.Minute)
				attempt := model.Attempt{
					ID: "a-shot", Card: card.ID, Worktree: wt, Exit: &exitCode,
					StartedAt: now, EndedAt: now, Route: model.Route{Channel: ch.ID, Model: "workhorse"},
				}
				authorizeSingleShotAttempt(t, db, card.ID, &attempt, now)
				stored, err := db.GetCard(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				stored.Status = model.CardCanceled
				if err := db.UpdateCard(ctx, &stored); err != nil {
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
				if err := r.harvest(ctx, db); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
					t.Fatalf("acceptance pending still present: %v", err)
				}
				got, err := db.GetCard(ctx, card.ID)
				if err != nil || got.Status != model.CardCanceled {
					t.Fatalf("card = %+v %v", got, err)
				}
				gotAtt, err := db.GetAttempt(ctx, attempt.ID)
				if err != nil || gotAtt.Outcome == "" || !strings.Contains(gotAtt.ErrorExcerpt, "worktree unavailable on terminal card") {
					t.Fatalf("attempt = %+v %v", gotAtt, err)
				}
				if n := eventCount(t, db, "attempt:"+attempt.ID, "single_shot_disposed"); n != 1 {
					t.Fatalf("single_shot_disposed count = %d", n)
				}
			})
		}
	})

	t.Run("normalize releases source", func(t *testing.T) {
		for _, residue := range []bool{false, true} {
			name := "missing"
			if residue {
				name = "non-git"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				home, db, repo := newHome(t)
				t.Setenv("CARDEX_HOME", home)
				t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
				_, objID := seedRepo(t, db, repo, "true")
				source := model.Card{
					ID: "c-dev-src", Objective: objID, Kind: model.KindDev, Title: "dev source",
					Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:c-norm",
				}
				if err := db.CreateCard(ctx, &source); err != nil {
					t.Fatal(err)
				}
				norm := model.Card{
					ID: "c-norm", Objective: objID, Kind: model.KindNormalize, Title: "normalize",
					Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
				}
				if err := db.CreateCard(ctx, &norm); err != nil {
					t.Fatal(err)
				}
				wt := filepath.Join(t.TempDir(), "gone")
				if residue {
					wt = filepath.Join(t.TempDir(), "residue")
					if err := os.MkdirAll(wt, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				exitCode := 1
				now := time.Now().UTC().Add(-time.Minute)
				attempt := model.Attempt{
					ID: "a-norm", Card: norm.ID, Index: 0, Worktree: wt,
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
				if err := r.harvest(ctx, db); err != nil {
					t.Fatal(err)
				}
				got, err := db.GetCard(ctx, source.ID)
				if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != "" {
					t.Fatalf("source = %+v %v", got, err)
				}
				gotNorm, err := db.GetCard(ctx, norm.ID)
				if err != nil || gotNorm.Status != model.CardCanceled {
					t.Fatalf("normalizer = %+v %v", gotNorm, err)
				}
				gotAtt, err := db.GetAttempt(ctx, attempt.ID)
				if err != nil || gotAtt.Outcome != model.OutcomeNoOutput || gotAtt.ErrorExcerpt != "worktree unavailable on terminal card" {
					t.Fatalf("attempt = %+v %v", gotAtt, err)
				}
				if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
					t.Fatalf("acceptance pending still present: %v", err)
				}
				if n := eventCount(t, db, "attempt:"+attempt.ID, "loop.absorbed"); n != 1 {
					t.Fatalf("loop.absorbed count = %d", n)
				}
			})
		}
	})
}

func TestCX36CanceledNormalizeCardLevelPlanReleasesSource(t *testing.T) {
	t.Run("design source with no attempt", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		normID := "c-norm"
		source := model.Card{
			ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
			Tier: model.TierT2, Status: model.CardWaiting, WaitReason: "normalize:" + normID,
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: normID, Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		plan, err := json.Marshal(map[string]string{
			"source_card": source.ID, "normalize": normID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + source.ID, Type: loop.NormalizePlannedEvent, Data: plan,
		}); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		attempt := model.Attempt{
			ID: "a-norm", Card: norm.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.bindStore(db)
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		wantReason := "normalization_failed (source attempt ; normalization " + normID + ")"
		if got.Status != model.CardNeedsInput || got.WaitReason != wantReason {
			t.Fatalf("source = %+v", got)
		}
		if n := eventCount(t, db, "card:"+source.ID, "normalize_blocked"); n != 1 {
			t.Fatalf("card normalize_blocked count = %d", n)
		}
		events, err := db.ListEvents(ctx, "card:"+source.ID)
		if err != nil {
			t.Fatal(err)
		}
		var blocked int
		for _, event := range events {
			if event.Type != "normalize_blocked" {
				continue
			}
			blocked++
			var payload struct {
				SourceCard       string `json:"source_card"`
				SourceAttempt    string `json:"source_attempt"`
				Normalize        string `json:"normalize"`
				NormalizeAttempt string `json:"normalize_attempt"`
				Reason           string `json:"reason"`
			}
			if err := json.Unmarshal(event.Data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.SourceCard != source.ID || payload.SourceAttempt != "" || payload.Normalize != normID ||
				payload.NormalizeAttempt != attempt.ID || payload.Reason != "normalization_failed" {
				t.Fatalf("normalize_blocked = %+v", payload)
			}
		}
		if blocked != 1 {
			t.Fatalf("normalize_blocked count = %d", blocked)
		}
		if n := eventCount(t, db, "attempt:"+attempt.ID, "normalize_blocked"); n != 0 {
			t.Fatalf("attempt-level normalize_blocked count = %d", n)
		}
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		if n := eventCount(t, db, "card:"+source.ID, "normalize_blocked"); n != 1 {
			t.Fatalf("second harvest normalize_blocked count = %d", n)
		}
		again, err := db.GetCard(ctx, source.ID)
		if err != nil || again.Status != model.CardNeedsInput || again.WaitReason != wantReason {
			t.Fatalf("second harvest source = %+v %v", again, err)
		}
	})

	t.Run("moved card-level hold is left alone", func(t *testing.T) {
		ctx := context.Background()
		home, db, repo := newHome(t)
		t.Setenv("CARDEX_HOME", home)
		t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
		_, objID := seedRepo(t, db, repo, "true")
		normID := "c-norm"
		source := model.Card{
			ID: "c-source", Objective: objID, Kind: model.KindDesign, Title: "source",
			Tier: model.TierT2, Status: model.CardNeedsInput, WaitReason: "operator moved this",
		}
		if err := db.CreateCard(ctx, &source); err != nil {
			t.Fatal(err)
		}
		norm := model.Card{
			ID: normID, Objective: objID, Kind: model.KindNormalize, Title: "normalize",
			Tier: model.TierT3, Status: model.CardCanceled, Deps: []string{source.ID},
		}
		if err := db.CreateCard(ctx, &norm); err != nil {
			t.Fatal(err)
		}
		plan, err := json.Marshal(map[string]string{
			"source_card": source.ID, "normalize": normID,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + source.ID, Type: loop.NormalizePlannedEvent, Data: plan,
		}); err != nil {
			t.Fatal(err)
		}
		blocked, err := json.Marshal(map[string]string{
			"source_card": source.ID, "normalize": normID,
			"normalize_attempt": "a-old", "reason": "normalization_failed",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + source.ID, Type: "normalize_blocked", Data: blocked,
		}); err != nil {
			t.Fatal(err)
		}
		exitCode := 1
		now := time.Now().UTC().Add(-time.Minute)
		old := model.Attempt{
			ID: "a-old", Card: norm.ID, Index: 0, Worktree: repo,
			Exit: &exitCode, StartedAt: now, EndedAt: now, Outcome: model.OutcomeNoOutput,
		}
		if err := db.CreateAttempt(ctx, &old); err != nil {
			t.Fatal(err)
		}
		attempt := model.Attempt{
			ID: "a-new", Card: norm.ID, Index: 1, Worktree: repo,
			Exit: &exitCode, StartedAt: now.Add(time.Second), EndedAt: now.Add(time.Second),
		}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		r := New(home)
		r.bindStore(db)
		if err := r.harvest(ctx, db); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, source.ID)
		if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != source.WaitReason {
			t.Fatalf("moved source = %+v %v", got, err)
		}
		if n := eventCount(t, db, "card:"+source.ID, "normalize_blocked"); n != 1 {
			t.Fatalf("normalize_blocked count = %d", n)
		}
	})
}

func TestCX36CanceledMissingWorktreeWritesUnavailableSummary(t *testing.T) {
	for _, residue := range []bool{false, true} {
		name := "missing"
		if residue {
			name = "non-git"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			t.Setenv("CARDEX_HOME", home)
			t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
			_, objID := seedRepo(t, db, repo, "true")
			card := model.Card{
				ID: "c-gone", Objective: objID, Kind: model.KindDev, Title: "gone",
				Tier: model.TierT2, Status: model.CardCanceled,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			wt := filepath.Join(t.TempDir(), "gone")
			if residue {
				wt = filepath.Join(t.TempDir(), "residue")
				if err := os.MkdirAll(wt, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			exitCode := 1
			now := time.Now().UTC().Add(-time.Minute)
			attempt := model.Attempt{
				ID: "a-gone", Card: card.ID, Index: 0, Worktree: wt,
				Exit: &exitCode, StartedAt: now, EndedAt: now,
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("{\"stale\":true}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r := New(home)
			r.bindStore(db)
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetCard(ctx, card.ID)
			if err != nil || got.Status != model.CardCanceled {
				t.Fatalf("card = %+v %v", got, err)
			}
			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil || gotAtt.Outcome != model.OutcomeNoOutput {
				t.Fatalf("attempt = %+v %v", gotAtt, err)
			}
			for _, name := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatalf("%s still present: %v", name, err)
				}
			}
			sum, err := harvest.LoadSummary(harvest.SummaryPath(home, attempt))
			if err != nil {
				t.Fatal(err)
			}
			if sum.AttemptID != attempt.ID || len(sum.Acceptance) != 0 || len(sum.Files) != 0 {
				t.Fatalf("summary = %+v", sum)
			}
		})
	}
}

func TestCX36ConcurrentCloseKeepsHarvestedEvidence(t *testing.T) {
	ctx := context.Background()
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
	_, objID := seedRepo(t, db, repo, "true")
	card := model.Card{
		ID: "c-raced", Objective: objID, Kind: model.KindDev, Title: "raced",
		Tier: model.TierT2, Status: model.CardCanceled,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exitCode := 0
	now := time.Now().UTC().Add(-time.Minute)
	head := rev(t, repo, "HEAD")
	attempt := model.Attempt{
		ID: "a-raced", Card: card.ID, Index: 0, Worktree: repo,
		BaseCommit: head, HeadCommit: head,
		Exit: &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	kept := []byte("{\"kept\":true}\n")
	summaryBody, err := json.Marshal(harvest.Summary{
		AttemptID:  attempt.ID,
		Runner:     "kept",
		BaseCommit: head,
		HeadCommit: head,
		Files:      []harvest.FileChange{{Path: "kept.go", Added: 3}},
		Acceptance: []harvest.AcceptanceResult{{Command: "kept-harvest", Exit: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}
	summaryBody = append(summaryBody, '\n')

	r := New(home)
	r.bindStore(db)
	r.beforeCloseCanceled = func() {
		fresh, err := db.GetAttempt(ctx, attempt.ID)
		if err != nil {
			t.Fatal(err)
		}
		fresh.Outcome = model.OutcomePassed
		if err := db.UpdateAttempt(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "summary.json"), summaryBody, 0o644); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
			if err := os.WriteFile(filepath.Join(dir, name), kept, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.RemoveAll(repo); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.harvest(ctx, db); err != nil {
		t.Fatal(err)
	}
	gotAtt, err := db.GetAttempt(ctx, attempt.ID)
	if err != nil || gotAtt.Outcome != model.OutcomePassed {
		t.Fatalf("attempt = %+v %v", gotAtt, err)
	}
	for _, name := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if string(body) != string(kept) {
			t.Fatalf("%s = %q", name, body)
		}
	}
	sum, err := harvest.LoadSummary(harvest.SummaryPath(home, attempt))
	if err != nil {
		t.Fatal(err)
	}
	if sum.AttemptID != attempt.ID || sum.Runner != "kept" || sum.HeadCommit != head ||
		len(sum.Files) != 1 || sum.Files[0].Path != "kept.go" ||
		len(sum.Acceptance) != 1 || sum.Acceptance[0].Command != "kept-harvest" {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestCX36LateCancelWritesUnavailableSummary(t *testing.T) {
	for _, remove := range []bool{false, true} {
		name := "non-git"
		if remove {
			name = "removed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			home, db, repo := newHome(t)
			t.Setenv("CARDEX_HOME", home)
			t.Setenv("GOCACHE", filepath.Join(home, "gocache"))
			_, objID := seedRepo(t, db, repo, "true")
			card := model.Card{
				ID: "c-late", Objective: objID, Kind: model.KindDev, Title: "late",
				Tier: model.TierT2, Status: model.CardRunning,
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			wt := repo
			if !remove {
				wt = filepath.Join(t.TempDir(), "residue")
				if err := os.MkdirAll(wt, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 结论\nresidue\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			exitCode := 1
			now := time.Now().UTC().Add(-time.Minute)
			attempt := model.Attempt{
				ID: "a-late", Card: card.ID, Index: 0, Worktree: wt,
				BaseCommit: rev(t, repo, "HEAD"),
				Exit:       &exitCode, StartedAt: now, EndedAt: now.Add(time.Second),
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, evidence := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
				if err := os.WriteFile(filepath.Join(dir, evidence), []byte("{\"stale\":true}\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			r := New(home)
			r.bindStore(db)
			r.beforeAcceptanceGate = func() {
				fresh, err := db.GetCard(ctx, card.ID)
				if err != nil {
					t.Fatal(err)
				}
				if fresh.Status != model.CardRunning {
					t.Fatalf("status before gate = %s", fresh.Status)
				}
				fresh.Status = model.CardCanceled
				if err := db.UpdateCard(ctx, &fresh); err != nil {
					t.Fatal(err)
				}
				if remove {
					if err := os.RemoveAll(repo); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := r.harvest(ctx, db); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetCard(ctx, card.ID)
			if err != nil || got.Status != model.CardCanceled {
				t.Fatalf("card = %+v %v", got, err)
			}
			gotAtt, err := db.GetAttempt(ctx, attempt.ID)
			if err != nil || gotAtt.Outcome != model.OutcomeNoOutput {
				t.Fatalf("attempt = %+v %v", gotAtt, err)
			}
			for _, evidence := range []string{harvest.StageEvidenceName, harvest.ShortEvidenceName} {
				if _, err := os.Stat(filepath.Join(dir, evidence)); !os.IsNotExist(err) {
					t.Fatalf("%s still present: %v", evidence, err)
				}
			}
			sum, err := harvest.LoadSummary(harvest.SummaryPath(home, attempt))
			if err != nil {
				t.Fatal(err)
			}
			if sum.AttemptID != attempt.ID || len(sum.Acceptance) != 0 || len(sum.Files) != 0 {
				t.Fatalf("summary = %+v", sum)
			}
		})
	}
}
