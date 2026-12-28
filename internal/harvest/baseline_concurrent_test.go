package harvest

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestBaselineCacheConcurrentWritesAtomic(t *testing.T) {
	ctx, home := context.Background(), t.TempDir()
	const base, command = "base", "test"
	write := func(name string) error {
		return writeBaselineCache(ctx, home, base, command, baselineCache{
			Version: baselineCacheVersion, Parsed: true, Names: []string{name, name},
		})
	}
	if err := write("initial"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := strings.Repeat(fmt.Sprint(i), 8192)
			<-start
			for range 25 {
				if err := write(name); err != nil {
					t.Error(err)
					return
				}
				got, ok := readBaselineCache(ctx, home, base, command)
				if !ok || len(got.Names) != 2 || got.Names[0] != got.Names[1] {
					t.Error("missing, truncated or mixed baseline")
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	path, ok := baselineCachePath(ctx, home, base, command)
	if !ok {
		t.Fatal("missing baseline cache path")
	}
	got, ok := readBaselineCache(ctx, home, base, command)
	if !ok || len(got.Names) != 2 || got.Names[0] != got.Names[1] {
		t.Fatalf("final baseline invalid: ok=%v got=%+v", ok, got)
	}
	orphans, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".baseline-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 0 {
		t.Fatalf("orphan temp files left behind: %v", orphans)
	}
}
