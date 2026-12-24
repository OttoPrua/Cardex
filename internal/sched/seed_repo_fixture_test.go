package sched

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSeedRepoFixturesIsolateBranchAndHook(t *testing.T) {
	t.Run("copied template", func(t *testing.T) {
		if seedRepoRealInitRequested() {
			t.Fatal("CARDEX_SEED_REPO_REAL_INIT leaked into the template subtest")
		}
		assertSeedFixturesIsolated(t, true)
	})
	t.Run("real init", func(t *testing.T) {
		t.Setenv(seedRepoRealInitEnv, "1")
		assertSeedFixturesIsolated(t, false)
	})
}

func TestSeedRepoHonorsGitDefaultHash(t *testing.T) {
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	repo := filepath.Join(t.TempDir(), "repo")
	if err := prepareSeedRepo(repo); err != nil {
		t.Fatal(err)
	}
	head := gitOutput(t, repo, "rev-parse", "HEAD")
	if len(head) != 64 {
		t.Fatalf("GIT_DEFAULT_HASH=sha256 HEAD = %q, want 64 hex chars", head)
	}
	other := filepath.Join(t.TempDir(), "other")
	if err := prepareSeedRepo(other); err != nil {
		t.Fatal(err)
	}
	assertIndependentGitFiles(t, repo, other)
	if gitOutput(t, other, "rev-parse", "--absolute-git-dir") == gitOutput(t, repo, "rev-parse", "--absolute-git-dir") {
		t.Fatal("sha256 fixtures share a git dir")
	}
}

func assertSeedFixturesIsolated(t *testing.T, template bool) {
	t.Helper()
	root := t.TempDir()
	left := filepath.Join(root, "left")
	right := filepath.Join(root, "right")
	if err := prepareSeedRepo(left); err != nil {
		t.Fatal(err)
	}
	if err := prepareSeedRepo(right); err != nil {
		t.Fatal(err)
	}
	base := gitOutput(t, left, "rev-parse", "HEAD:a.txt")
	assertWorktreeOwned(t, left)
	assertWorktreeOwned(t, right)
	assertIndependentGitFiles(t, left, right)
	if _, err := os.Stat(filepath.Join(left, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("left fixture uses alternates: %v", err)
	}
	if _, err := os.Stat(filepath.Join(right, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("right fixture uses alternates: %v", err)
	}

	commitOnSeedBranch(t, left, "fixture-topic", "left.txt", "from-left\n")
	commitOnSeedBranch(t, right, "fixture-topic", "right.txt", "from-right\n")
	leftTip := gitOutput(t, left, "rev-parse", "fixture-topic")
	rightTip := gitOutput(t, right, "rev-parse", "fixture-topic")
	if leftTip == rightTip {
		t.Fatalf("same branch name shares commit %s", leftTip)
	}
	if gitSeed(right, "cat-file", "-e", leftTip) == nil {
		t.Fatal("right fixture contains the left topic commit")
	}
	if gitSeed(left, "cat-file", "-e", rightTip) == nil {
		t.Fatal("left fixture contains the right topic commit")
	}
	git(t, left, "config", "cardex.fixtureMark", "left")
	git(t, right, "config", "cardex.fixtureMark", "right")
	if got := gitOutput(t, left, "config", "--local", "cardex.fixtureMark"); got != "left" {
		t.Fatalf("left config %q", got)
	}
	if got := gitOutput(t, right, "config", "--local", "cardex.fixtureMark"); got != "right" {
		t.Fatalf("right config %q", got)
	}

	writeSeedHook(t, left, "#!/bin/sh\nprintf '%s\\n' left >> \"$(dirname \"$0\")/hook-log\"\nexit 1\n")
	writeSeedHook(t, right, "#!/bin/sh\nprintf '%s\\n' right >> \"$(dirname \"$0\")/hook-log\"\nexit 0\n")
	if runtime.GOOS != "windows" {
		if err := commitSeedFile(right, "right-hook.txt", "ok\n"); err != nil {
			t.Fatalf("right hook blocked its own commit: %v", err)
		}
		if err := commitSeedFile(left, "left-hook.txt", "no\n"); err == nil {
			t.Fatal("left hook did not reject its commit")
		}
		if got := strings.TrimSpace(readSeedFile(t, filepath.Join(right, ".git", "hooks", "hook-log"))); got != "right" {
			t.Fatalf("right hook log %q", got)
		}
		leftLog := readSeedFile(t, filepath.Join(left, ".git", "hooks", "hook-log"))
		if strings.Contains(leftLog, "right") || strings.Contains(readSeedFile(t, filepath.Join(right, ".git", "hooks", "hook-log")), "left") {
			t.Fatalf("hook output crossed fixtures left=%q", leftLog)
		}
	}
	writeSeedHook(t, left, "#!/bin/sh\nprintf '%s\\n' mutated\nexit 1\n")
	if strings.Contains(readSeedFile(t, filepath.Join(right, ".git", "hooks", "pre-commit")), "mutated") {
		t.Fatal("rewriting the left hook changed the right hook")
	}
	if err := os.WriteFile(filepath.Join(left, "only-left.txt"), []byte("L\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, left, "add", "only-left.txt")
	if got := gitOutput(t, left, "diff", "--cached", "--name-only"); !strings.Contains(got, "only-left.txt") {
		t.Fatalf("left index %q", got)
	}
	if got := gitOutput(t, right, "diff", "--cached", "--name-only"); got != "" {
		t.Fatalf("right index %q", got)
	}

	fresh := filepath.Join(root, "fresh")
	if err := prepareSeedRepo(fresh); err != nil {
		t.Fatal(err)
	}
	if got := readSeedFile(t, filepath.Join(fresh, "a.txt")); got != "base\n" {
		t.Fatalf("fresh worktree %q", got)
	}
	if gitOutput(t, fresh, "status", "--porcelain") != "" {
		t.Fatal("fresh fixture is dirty")
	}
	if gitOutput(t, fresh, "rev-parse", "--abbrev-ref", "HEAD") != "main" {
		t.Fatal("fresh fixture left main")
	}
	if err := gitSeed(fresh, "show-ref", "--verify", "--quiet", "refs/heads/fixture-topic"); err == nil {
		t.Fatal("fresh fixture inherited fixture-topic")
	}
	if _, err := os.Stat(filepath.Join(fresh, ".git", "hooks", "pre-commit")); !os.IsNotExist(err) {
		t.Fatalf("fresh fixture inherited a pre-commit hook: %v", err)
	}
	if template && gitOutput(t, fresh, "rev-parse", "HEAD:a.txt") != base {
		t.Fatal("template blob changed after fixture writes")
	}
	assertWorktreeOwned(t, fresh)
}

func assertWorktreeOwned(t *testing.T, repo string) {
	t.Helper()
	top := gitOutput(t, repo, "rev-parse", "--show-toplevel")
	topReal, err1 := filepath.EvalSymlinks(top)
	repoReal, err2 := filepath.EvalSymlinks(repo)
	if err1 != nil || err2 != nil || filepath.Clean(topReal) != filepath.Clean(repoReal) {
		t.Fatalf("worktree %s is not %s", top, repo)
	}
	gitDir := gitOutput(t, repo, "rev-parse", "--absolute-git-dir")
	want := filepath.Join(repo, ".git")
	gitReal, err1 := filepath.EvalSymlinks(gitDir)
	wantReal, err2 := filepath.EvalSymlinks(want)
	if err1 != nil || err2 != nil || filepath.Clean(gitReal) != filepath.Clean(wantReal) {
		t.Fatalf("git dir %s want %s", gitDir, want)
	}
	info, err := os.Stat(want)
	if err != nil || !info.IsDir() {
		t.Fatalf(".git is not a private directory: %v %+v", err, info)
	}
}

func assertIndependentGitFiles(t *testing.T, left, right string) {
	t.Helper()
	blob := gitOutput(t, left, "rev-parse", "HEAD:a.txt")
	object := filepath.Join(".git", "objects", blob[:2], blob[2:])
	for _, rel := range []string{
		"a.txt",
		filepath.Join(".git", "config"),
		filepath.Join(".git", "index"),
		filepath.Join(".git", "HEAD"),
		filepath.Join(".git", "refs", "heads", "main"),
		object,
	} {
		a, err := os.Stat(filepath.Join(left, rel))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.Stat(filepath.Join(right, rel))
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(a, b) {
			t.Fatalf("fixtures share %s", rel)
		}
	}
}

func commitOnSeedBranch(t *testing.T, repo, branch, file, body string) {
	t.Helper()
	git(t, repo, "checkout", "-b", branch)
	if err := commitSeedFile(repo, file, body); err != nil {
		t.Fatal(err)
	}
}

func commitSeedFile(repo, file, body string) error {
	if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
		return err
	}
	ident := []string{"-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}
	if err := gitSeed(repo, append(append([]string{}, ident...), "add", file)...); err != nil {
		return err
	}
	return gitSeed(repo, append(append([]string{}, ident...), "commit", "-m", file)...)
}

func writeSeedHook(t *testing.T, repo, script string) {
	t.Helper()
	path := filepath.Join(repo, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readSeedFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
