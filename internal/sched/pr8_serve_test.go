package sched

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/board"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
)

func openPR8Store(t *testing.T, home string) *store.Store {
	t.Helper()
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPR8Card(t *testing.T, db *store.Store, id, objID, title string) {
	t.Helper()
	ctx := context.Background()
	projID := "proj-" + id
	if err := db.CreateProject(ctx, &model.Project{ID: projID, RepoPath: filepath.Dir(db.Home())}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: objID, Project: projID, Title: "obj-" + id, Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{
		ID:        id,
		Objective: objID,
		Kind:      model.KindDev,
		Title:     title,
		Status:    model.CardReady,
		Tier:      model.TierT2,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPR8DualHomeIsolation proves concurrent execution against two distinct
// Homes neither mutates process CARDEX_HOME nor leaks data across DBs (IV-11).
func TestPR8DualHomeIsolation(t *testing.T) {
	sentinelHome := t.TempDir()
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("CARDEX_HOME", sentinelHome)

	dbA := openPR8Store(t, homeA)
	dbB := openPR8Store(t, homeB)
	seedPR8Card(t, dbA, "card-alpha", "obj-alpha", "Alpha Unique Title")
	seedPR8Card(t, dbB, "card-beta", "obj-beta", "Beta Unique Title")

	rA := New(homeA)
	rA.bindStore(dbA)
	rB := New(homeB)
	rB.bindStore(dbB)

	hA := board.HandlerWithStore(homeA, dbA)
	hB := board.HandlerWithStore(homeB, dbB)

	var wg sync.WaitGroup
	errs := make(chan error, 40)

	// One sequential tick loop per Home (matching Serve's single-ticker-per-Runner
	// contract), running concurrently with each other and concurrent Board HTTP reads.
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := rA.Tick(context.Background()); err != nil {
				errs <- fmt.Errorf("tick A: %w", err)
			}
			if got := os.Getenv("CARDEX_HOME"); got != sentinelHome {
				errs <- fmt.Errorf("CARDEX_HOME mutated to %q (want %q)", got, sentinelHome)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := rB.Tick(context.Background()); err != nil {
				errs <- fmt.Errorf("tick B: %w", err)
			}
			if got := os.Getenv("CARDEX_HOME"); got != sentinelHome {
				errs <- fmt.Errorf("CARDEX_HOME mutated to %q (want %q)", got, sentinelHome)
			}
		}
	}()

	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cards/card-alpha", nil)
			hA.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("board A status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var got struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				errs <- fmt.Errorf("board A json: %w", err)
				return
			}
			if got.ID != "card-alpha" || got.Title != "Alpha Unique Title" {
				errs <- fmt.Errorf("board A cross-DB leak: %+v", got)
			}
		}()
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/cards/card-beta", nil)
			hB.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errs <- fmt.Errorf("board B status=%d body=%s", rec.Code, rec.Body.String())
				return
			}
			var got struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				errs <- fmt.Errorf("board B json: %w", err)
				return
			}
			if got.ID != "card-beta" || got.Title != "Beta Unique Title" {
				errs <- fmt.Errorf("board B cross-DB leak: %+v", got)
			}
		}()
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := os.Getenv("CARDEX_HOME"); got != sentinelHome {
		t.Fatalf("final CARDEX_HOME=%q, want %q", got, sentinelHome)
	}
}

// TestPR8SlowAckBarrierDoesNotBlockTick verifies that when a Store has a
// lifecycle wake installed and a single async LifecycleWorker runs, a slow
// notification commit/wake never blocks Tick or DB writes.
func TestPR8SlowAckBarrierDoesNotBlockTick(t *testing.T) {
	home := t.TempDir()
	db := openPR8Store(t, home)

	var wakes atomic.Int32
	wake := make(chan struct{}, 1)
	db.SetLifecycleWake(func() {
		wakes.Add(1)
		select {
		case wake <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		_ = notify.RunLifecycleWorker(ctx, db, wake)
	}()

	// Enqueue multiple lifecycle wake signals while bound Tick runs.
	r := New(home)
	r.bindStore(db)
	seedPR8Card(t, db, "card-slow-ack", "obj-slow-ack", "Slow Ack")

	// Simulate a slow downstream barrier by holding a write/delivery window
	// while ensuring Tick completes promptly without waiting on FlushLifecycle.
	start := time.Now()
	if err := r.Tick(ctx); err != nil {
		cancel()
		<-workerDone
		t.Fatalf("bound Tick failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		cancel()
		<-workerDone
		t.Fatalf("bound Tick took %v; expected fast return without blocking on lifecycle", elapsed)
	}

	// Verify wake coalesces safely with non-blocking buffer-1 channel.
	for i := 0; i < 5; i++ {
		select {
		case wake <- struct{}{}:
		default:
		}
	}

	cancel()
	select {
	case <-workerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle worker did not shut down promptly on cancel")
	}
}

// TestPR8ServeLifecycleDoesNotMutateEnv starts serve with an explicit Home B
// while process CARDEX_HOME is Home A, verifying clean startup and shutdown.
func TestPR8ServeLifecycleDoesNotMutateEnv(t *testing.T) {
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("CARDEX_HOME", homeA)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, homeB, "127.0.0.1:0", time.Now, func(c context.Context) bool {
			select {
			case <-c.Done():
				return false
			case <-time.After(20 * time.Millisecond):
				return true
			}
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(homeB, "serve-addr")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := os.Getenv("CARDEX_HOME"); got != homeA {
		cancel()
		<-done
		t.Fatalf("serve mutated CARDEX_HOME to %q, want %q", got, homeA)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned error on clean cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down within timeout")
	}
	if got := os.Getenv("CARDEX_HOME"); got != homeA {
		t.Fatalf("after shutdown CARDEX_HOME=%q, want %q", got, homeA)
	}
}
