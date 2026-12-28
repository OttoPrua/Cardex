package store

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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

	first, err := LockConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	var firstOnce sync.Once
	unlockFirst := func() {
		firstOnce.Do(func() {
			first()
			first()
		})
	}

	acquired := make(chan error, 1)
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSecond) }) }
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(entered)
		second, err := LockConfig(home)
		acquired <- err
		if err != nil {
			return
		}
		<-releaseSecond
		second()
		second()
	}()
	defer func() {
		unlockFirst()
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	}()

	<-entered
	// The waiter closes entered before LockConfig. Yield so a lock that does
	// not exclude this process can acquire, then observe that it has not.
	// Unlock only after that observation. There is no minimum elapsed time:
	// a correct wait can be shorter than any fixed budget if the holder is
	// scheduled late.
	for range 64 {
		runtime.Gosched()
		select {
		case err := <-acquired:
			if err != nil {
				t.Fatal(err)
			}
			t.Fatal("reacquired config lock before unlock")
		default:
		}
	}

	go unlockFirst()
	select {
	case err = <-acquired:
	case <-time.After(15 * time.Second):
		t.Fatal("config lock was not released to the waiting goroutine")
	}
	if err != nil {
		t.Fatal(err)
	}
	release()
	<-done

	files, err := os.ReadDir(home)
	if err != nil || len(files) != 0 {
		t.Fatalf("LockConfig left files in home: %v %v", files, err)
	}
}

func TestLockConfigDifferentTemp(t *testing.T) {
	if os.Getenv("CARDEX_LOCK_CHILD") == "1" {
		runConfigLockChild()
		return
	}
	if runtime.GOOS != "windows" {
		t.Skip("windows session temp lock is shared across TMP and TEMP")
	}
	home := t.TempDir()
	gocache := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", gocache)
	tmpA := t.TempDir()
	tmpB := t.TempDir()

	a := startConfigLockChild(t, home, gocache, tmpA)
	a.waitFor(t, "locking")
	a.waitFor(t, "locked")

	b := startConfigLockChild(t, home, gocache, tmpB)
	b.waitFor(t, "locking")
	b.mustNotSee(t, "locked", time.Second)

	a.signalUnlock()
	a.waitFor(t, "unlocked")
	b.waitFor(t, "locked")
	b.signalUnlock()
	b.waitFor(t, "unlocked")

	files, err := os.ReadDir(home)
	if err != nil || len(files) != 0 {
		t.Fatalf("LockConfig left files in home: %v %v", files, err)
	}
}

func TestLockConfigMissingLockDir(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows lock directory is outside home")
	}
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	body := []byte("{\n  \"active_profile\": \"prior\"\n}\n")
	if err := os.WriteFile(filepath.Join(home, "config.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "no-local")
	t.Setenv("LocalAppData", local)

	_, err := LockConfig(home)
	if err == nil {
		t.Fatal("expected config lock error")
	}
	if errors.Is(err, os.ErrNotExist) || os.IsNotExist(err) {
		t.Fatalf("lock failure looks like a missing home: %v", err)
	}
	if !strings.Contains(err.Error(), "config lock") || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(filepath.Join(local, "Temp"))) {
		t.Fatalf("lock failure is not recognizable: %v", err)
	}
	got, readErr := os.ReadFile(filepath.Join(home, "config.json"))
	if readErr != nil || string(got) != string(body) {
		t.Fatalf("active config changed: %q %v", got, readErr)
	}
	if _, statErr := os.Stat(local); !os.IsNotExist(statErr) {
		t.Fatalf("missing lock directory was created: %v", statErr)
	}
	files, readErr := os.ReadDir(home)
	if readErr != nil || len(files) != 1 || files[0].Name() != "config.json" {
		t.Fatalf("home files = %v %v", files, readErr)
	}
}

type configLockProc struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan string
	stderr   *bytes.Buffer
	waitOnce sync.Once
	waitErr  error
}

func startConfigLockChild(t *testing.T, home, gocache, tmp string) *configLockProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockConfigDifferentTemp$")
	cmd.Env = withoutTempEnv(os.Environ(),
		"TMP="+tmp,
		"TEMP="+tmp,
		"CARDEX_HOME="+home,
		"GOCACHE="+gocache,
		"CARDEX_LOCK_CHILD=1",
		"CARDEX_LOCK_HOME="+home,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	proc := &configLockProc{cmd: cmd, stdin: stdin, lines: lines, stderr: stderr}
	t.Cleanup(func() {
		if proc.cmd.Process != nil {
			_ = proc.cmd.Process.Kill()
		}
		_ = proc.wait()
	})
	return proc
}

func (p *configLockProc) wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
	})
	return p.waitErr
}

func (p *configLockProc) signalUnlock() {
	_, _ = io.WriteString(p.stdin, "unlock\n")
	_ = p.stdin.Close()
}

func (p *configLockProc) waitFor(t *testing.T, want string) {
	t.Helper()
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				_ = p.wait()
				t.Fatalf("lock process exited before %s: %v stderr=%s", want, p.waitErr, p.stderr.String())
			}
			if line == want {
				return
			}
		case <-timer.C:
			if p.cmd.Process != nil {
				_ = p.cmd.Process.Kill()
			}
			_ = p.wait()
			t.Fatalf("timed out waiting for %s stderr=%s", want, p.stderr.String())
		}
	}
}

func (p *configLockProc) mustNotSee(t *testing.T, forbidden string, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case line, ok := <-p.lines:
			if !ok {
				_ = p.wait()
				t.Fatalf("lock process exited while holding peer: %v stderr=%s", p.waitErr, p.stderr.String())
			}
			if line == forbidden {
				t.Fatalf("saw %s while the other process held the lock stderr=%s", forbidden, p.stderr.String())
			}
		case <-timer.C:
			return
		}
	}
}

func withoutTempEnv(env []string, extra ...string) []string {
	drop := map[string]struct{}{"TMP": {}, "TEMP": {}, "TMPDIR": {}}
	out := make([]string, 0, len(env)+len(extra))
	for _, e := range env {
		key, _, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		if _, found := drop[strings.ToUpper(key)]; found {
			continue
		}
		out = append(out, e)
	}
	return append(out, extra...)
}

func runConfigLockChild() {
	home := os.Getenv("CARDEX_LOCK_HOME")
	if home == "" {
		fmt.Fprintln(os.Stderr, "missing CARDEX_LOCK_HOME")
		os.Exit(2)
	}
	writeLockLine("locking")
	unlock, err := LockConfig(home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lock: %v\n", err)
		os.Exit(1)
	}
	writeLockLine("locked")
	buf := make([]byte, 32)
	if _, err := os.Stdin.Read(buf); err != nil {
		fmt.Fprintf(os.Stderr, "wait unlock: %v\n", err)
		os.Exit(1)
	}
	unlock()
	unlock()
	writeLockLine("unlocked")
}

func writeLockLine(s string) {
	_, _ = io.WriteString(os.Stdout, s+"\n")
	_ = os.Stdout.Sync()
}
