package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLockConfigConcurrentWriters(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())

	const writers = 8
	const rounds = 32
	start := make(chan struct{})
	errs := make(chan error, writers)
	var active atomic.Int32
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range rounds {
				unlock, err := LockConfig(home)
				if err != nil {
					errs <- err
					return
				}
				if got := active.Add(1); got != 1 {
					active.Add(-1)
					unlock()
					errs <- fmt.Errorf("lock admitted %d concurrent writers", got)
					return
				}
				runtime.Gosched()
				active.Add(-1)
				unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 0 {
		t.Fatalf("LockConfig left files in home: %v %v", files, err)
	}
}

func TestLockConfigMissingHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "missing")
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	_, err := LockConfig(home)
	if !os.IsNotExist(err) {
		t.Fatalf("LockConfig err=%v, want not exist", err)
	}
	if _, statErr := os.Stat(home); !os.IsNotExist(statErr) {
		t.Fatalf("LockConfig created home: %v", statErr)
	}
}

func TestLockConfigCrossGoroutineUnlock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())

	unlock, err := LockConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	var released atomic.Bool
	time.AfterFunc(150*time.Millisecond, func() {
		released.Store(true)
		unlock()
		unlock()
	})
	start := time.Now()
	second, err := LockConfig(home)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	second()
	second()
	if !released.Load() {
		t.Fatal("reacquired config lock before the other goroutine unlocked")
	}
	if elapsed < 100*time.Millisecond {
		t.Fatalf("reacquired config lock after %s, want it to block until unlock", elapsed)
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 0 {
		t.Fatalf("LockConfig left files in home: %v %v", files, err)
	}
}
