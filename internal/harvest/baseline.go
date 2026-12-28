package harvest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
)

// Version 1 could contain results influenced by candidate scratch files.
const baselineCacheVersion = 2

// Bump this namespace if the exact-object checkout/test policy changes.
// The ordinary version-2 namespace and on-disk shape remain unchanged.
const exactGitBaselineScope = "exact-git-objects-v1"

type baselineCache struct {
	Version int      `json:"version"`
	Scope   string   `json:"scope,omitempty"`
	Exit    int      `json:"exit"`
	Parsed  bool     `json:"parsed"`
	Names   []string `json:"names"`
}

func compareBaseline(ctx context.Context, home, repo, base, command string, current parsedTests, env []string, scratchRoot string) *TestBaseline {
	parsed, exit, ran := loadOrRunBaseline(ctx, home, repo, base, command, env, scratchRoot)
	return compareParsed(current, parsed, exit, ran)
}

func loadOrRunBaseline(ctx context.Context, home, repo, base, command string, env []string, scratchRoot string) (parsedTests, int, bool) {
	base = strings.TrimSpace(base)
	if base == "" || strings.TrimSpace(repo) == "" || ctx.Err() != nil {
		return parsedTests{}, 0, false
	}
	// A cached failure can outlive the environment that caused it.
	if cache, ok := readBaselineCache(ctx, home, base, command); ok && cache.Exit == 0 {
		return parsedTests{ok: cache.Parsed, names: cache.Names, context: map[string]string{}}, cache.Exit, true
	}
	scratchDir, cleanup, err := roots.PrepareAttemptScratch(scratchRoot, "baseline")
	if err != nil {
		return parsedTests{}, 0, false
	}
	defer cleanup()
	parent := scratchDir
	if parent == "" {
		parent = strings.TrimSpace(home)
	}
	exit, output, ran := runAtBase(ctx, parent, repo, base, command, roots.ApplyTempEnv(env, scratchDir))
	if !ran {
		return parsedTests{}, 0, false
	}
	parsed := parseGoTestOutput(string(output), exit)
	if parsed.ok {
		_ = writeBaselineCache(ctx, home, base, command, baselineCache{Version: baselineCacheVersion, Exit: exit, Parsed: true, Names: parsed.names})
	}
	return parsed, exit, true
}

func baselineCacheScope(ctx context.Context) string {
	if proc.ExactGitObjects(ctx) {
		return exactGitBaselineScope
	}
	return ""
}

func baselineCachePath(ctx context.Context, home, base, command string) (string, bool) {
	if strings.TrimSpace(home) == "" || strings.ContainsAny(base, `/\\`) || base == "." || base == ".." {
		return "", false
	}
	dir := filepath.Join(home, "baseline", base)
	if scope := baselineCacheScope(ctx); scope != "" {
		if !IsCommitID(base) {
			return "", false // do not cache a strict baseline under a mutable ref
		}
		dir = filepath.Join(dir, scope)
	}
	sum := sha256.Sum256([]byte(command))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json"), true
}

const baselineRetryAttempts = 20

func isRetryableBaselineFS(err error) bool {
	if err == nil || errors.Is(err, os.ErrNotExist) || runtime.GOOS != "windows" {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	var errno syscall.Errno
	// Windows ERROR_ACCESS_DENIED (5), ERROR_SHARING_VIOLATION (32), ERROR_LOCK_VIOLATION (33).
	return errors.As(err, &errno) && (errno == 5 || errno == 32 || errno == 33)
}

func sleepBaselineRetry(attempt int) {
	time.Sleep(time.Duration(min(2+2*attempt, 20)) * time.Millisecond)
}

func readBaselineCache(ctx context.Context, home, base, command string) (baselineCache, bool) {
	path, ok := baselineCachePath(ctx, home, base, command)
	if !ok {
		return baselineCache{}, false
	}
	var body []byte
	var err error
	for attempt := 0; attempt < baselineRetryAttempts; attempt++ {
		body, err = os.ReadFile(path)
		if err == nil || !isRetryableBaselineFS(err) {
			break
		}
		sleepBaselineRetry(attempt)
	}
	if err != nil {
		return baselineCache{}, false
	}
	var cache baselineCache
	if json.Unmarshal(body, &cache) != nil || cache.Version != baselineCacheVersion || cache.Scope != baselineCacheScope(ctx) || !cache.Parsed {
		return baselineCache{}, false
	}
	return cache, true
}

func writeBaselineCache(ctx context.Context, home, base, command string, cache baselineCache) error {
	path, ok := baselineCachePath(ctx, home, base, command)
	if !ok {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	cache.Scope = baselineCacheScope(ctx)
	body, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".baseline-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(append(body, '\n'))
	closeErr := tmp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	var renameErr error
	for attempt := 0; attempt < baselineRetryAttempts; attempt++ {
		renameErr = os.Rename(tmp.Name(), path)
		if renameErr == nil || !isRetryableBaselineFS(renameErr) {
			break
		}
		sleepBaselineRetry(attempt)
	}
	if renameErr != nil {
		// Another writer or an open reader on Windows can prevent replacement.
		// An existing complete entry is sufficient for this best-effort cache.
		if _, ok := readBaselineCache(ctx, home, base, command); !ok {
			return renameErr
		}
	}
	return nil
}

func runAtBase(ctx context.Context, parent, repo, base, command string, env []string) (int, []byte, bool) {
	if parent == "" {
		var err error
		parent, err = os.MkdirTemp("", "cardex-baseline-")
		if err != nil {
			return 0, nil, false
		}
		defer os.RemoveAll(parent)
	}
	wtRoot := filepath.Join(parent, "baseline", "wt")
	if err := os.MkdirAll(wtRoot, 0o755); err != nil {
		return 0, nil, false
	}
	wt, err := os.MkdirTemp(wtRoot, "wt-")
	if err != nil {
		return 0, nil, false
	}
	defer func() {
		_, _ = gitExec(context.WithoutCancel(ctx), repo, "worktree", "remove", "--force", wt)
		_ = os.RemoveAll(wt)
	}()
	if _, err := gitExec(ctx, repo, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", wt, base); err != nil {
		return 0, nil, false
	}
	cctx, cancel := context.WithTimeout(ctx, defaultAcceptanceTimeout)
	defer cancel()
	run, _ := runAcceptanceCommand(cctx, wt, command, env)
	return run.Exit, run.Output, true
}
