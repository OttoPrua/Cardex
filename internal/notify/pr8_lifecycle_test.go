package notify

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR8LifecycleWorkerCoalescesWakeAndStops(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	wake := make(chan struct{}, 1)
	db.SetLifecycleWake(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- RunLifecycleWorker(ctx, db, wake)
	}()

	for i := 0; i < 10; i++ {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunLifecycleWorker returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunLifecycleWorker did not exit after cancel")
	}
}
