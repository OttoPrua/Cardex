package store

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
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
}
