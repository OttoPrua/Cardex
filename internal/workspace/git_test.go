package workspace

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCreateNamesBaseAndExclude(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	ctx := context.Background()
	m := Git{}

	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card1", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(root, "card1-a1")
	if wt.Path != wantPath {
		t.Fatalf("path %s want %s", wt.Path, wantPath)
	}
	if wt.Branch != "cardex/obj/c/card1" {
		t.Fatalf("branch %s", wt.Branch)
	}
	mainHead := gitOut(t, repo, "rev-parse", "HEAD")
	if wt.BaseCommit != mainHead {
		t.Fatalf("base %s want integration HEAD %s", wt.BaseCommit, mainHead)
	}
	exclude := gitOut(t, wt.Path, "rev-parse", "--absolute-git-dir")
	body, err := os.ReadFile(filepath.Join(exclude, "info", "exclude"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), ".cardex-result.md") {
		t.Fatalf("exclude missing result file:\n%s", body)
	}

	if err := os.WriteFile(filepath.Join(wt.Path, "keep.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, ".cardex-result.md"), []byte("secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := m.Commit(ctx, wt.Path, "keep")
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" || sha == mainHead {
		t.Fatalf("commit sha %q", sha)
	}
	names := gitOut(t, wt.Path, "show", "--name-only", "--pretty=format:", "HEAD")
	if strings.Contains(names, ".cardex-result.md") {
		t.Fatalf("result file was committed:\n%s", names)
	}
	if !strings.Contains(names, "keep.txt") {
		t.Fatalf("keep.txt missing from commit:\n%s", names)
	}

	diff, err := m.Diff(ctx, wt.Path, mainHead)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(diff.Files, "keep.txt") {
		t.Fatalf("diff files %v", diff.Files)
	}
	if strings.Contains(strings.Join(diff.Files, "\n"), ".cardex-result.md") {
		t.Fatalf("diff listed result file: %v", diff.Files)
	}
	if !strings.Contains(diff.Patch, "hello") {
		t.Fatalf("patch missing change:\n%s", diff.Patch)
	}
}

func TestCommitCleanTree(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	before := gitOut(t, wt.Path, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(wt.Path, ".cardex-result.md"), []byte("only result\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := m.Commit(ctx, wt.Path, "nothing")
	if err != nil {
		t.Fatal(err)
	}
	if sha != "" {
		t.Fatalf("clean tree committed %s", sha)
	}
	after := gitOut(t, wt.Path, "rev-parse", "HEAD")
	if after != before {
		t.Fatalf("HEAD moved %s -> %s", before, after)
	}
}

func TestCreateContinuationUsesCardBranch(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	first, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Path, "card.txt"), []byte("on card\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cardHead, err := m.Commit(ctx, first.Path, "card work")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, first.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.txt"), []byte("on main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "main.txt")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "advance main")
	mainHead := gitOut(t, repo, "rev-parse", "HEAD")
	if mainHead == cardHead {
		t.Fatal("fixture did not move integration HEAD")
	}

	next, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a2", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main", Continue: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if next.Branch != "cardex/obj/c/card" {
		t.Fatalf("branch %s", next.Branch)
	}
	if next.BaseCommit != cardHead {
		t.Fatalf("continuation base %s want card HEAD %s (integration %s)", next.BaseCommit, cardHead, mainHead)
	}
	if next.Path != filepath.Join(root, "card-a2") {
		t.Fatalf("path %s", next.Path)
	}
}

func TestRemoveKeepsBranch(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still present: %v", err)
	}
	got := gitOut(t, repo, "rev-parse", "--verify", wt.Branch)
	if got == "" {
		t.Fatal("card branch was deleted")
	}
}

func TestBlockPushIsolatesMainRepo(t *testing.T) {
	repo := initRepo(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	gitRun(t, "", "init", "--bare", bare)
	gitRun(t, repo, "remote", "add", "origin", bare)
	gitRun(t, repo, "push", "origin", "HEAD:refs/heads/main")
	seed := gitOut(t, bare, "rev-parse", "refs/heads/main")

	urlBefore := gitOut(t, repo, "config", "--local", "--get", "remote.origin.url")
	if urlBefore != bare {
		t.Fatalf("origin url %s", urlBefore)
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "remote.origin.pushurl"); err == nil {
		t.Fatal("main repo already has pushurl")
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo already has hooksPath")
	}

	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.BlockPush(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "pushed.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(ctx, wt.Path, "should not land"); err != nil {
		t.Fatal(err)
	}
	assertPushReadsWork(t, wt.Path, bare, "origin")

	push := exec.Command("git", "-C", wt.Path, "push", "origin", "HEAD:refs/heads/from-worktree")
	push.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := push.CombinedOutput()
	if err == nil {
		t.Fatalf("worktree push succeeded:\n%s", out)
	}
	if _, missing := gitOptional(bare, "rev-parse", "--verify", "refs/heads/from-worktree"); missing == nil {
		t.Fatal("bare remote accepted the worktree push")
	}
	after := gitOut(t, bare, "rev-parse", "refs/heads/main")
	if after != seed {
		t.Fatalf("bare main moved %s -> %s", seed, after)
	}

	urlAfter := gitOut(t, repo, "config", "--local", "--get", "remote.origin.url")
	if urlAfter != urlBefore {
		t.Fatalf("main origin url changed %s -> %s", urlBefore, urlAfter)
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "remote.origin.pushurl"); err == nil {
		t.Fatal("main repo pushurl was set")
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo hooksPath was set")
	}
	hooks := gitOut(t, wt.Path, "config", "--worktree", "--get", "core.hooksPath")
	if hooks == "" {
		t.Fatal("worktree hooksPath empty")
	}
	if _, err := os.Stat(filepath.Join(hooks, "pre-push")); err != nil {
		t.Fatal(err)
	}
	pushURL := gitOut(t, wt.Path, "config", "--worktree", "--get", "remote.origin.pushurl")
	if pushURL != blockedPushURL {
		t.Fatalf("worktree pushurl %s", pushURL)
	}
}

func TestBlockPushBlocksInheritedPushURLs(t *testing.T) {
	tests := []struct {
		name       string
		pushCounts []int
	}{
		{name: "single existing pushurl", pushCounts: []int{1}},
		{name: "several pushurls on one remote", pushCounts: []int{2}},
		{name: "several remotes", pushCounts: []int{1, 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertInheritedPushBlocked(t, tc.pushCounts)
		})
	}
}

func TestBlockPushRefusesLongerPushInsteadOf(t *testing.T) {
	tests := []struct {
		name       string
		kind       string
		configArgs []string
		pushArgs   []string
		advertise  bool
	}{
		{name: "long prefix direct address", kind: "long-prefix"},
		{name: "long prefix signed false", kind: "long-prefix", pushArgs: []string{"--signed=false"}},
		{name: "long prefix no signed", kind: "long-prefix", pushArgs: []string{"--no-signed"}},
		{name: "long prefix signed if-asked", kind: "long-prefix", pushArgs: []string{"--signed=if-asked"}},
		{name: "long prefix gpgSign false", kind: "long-prefix", configArgs: []string{"-c", "push.gpgSign=false"}},
		{name: "long prefix signed false advertise", kind: "long-prefix", pushArgs: []string{"--signed=false"}, advertise: true},
		{name: "long prefix no signed advertise", kind: "long-prefix", pushArgs: []string{"--no-signed"}, advertise: true},
		{name: "long prefix signed if-asked advertise", kind: "long-prefix", pushArgs: []string{"--signed=if-asked"}, advertise: true},
		{name: "long prefix gpgSign false advertise", kind: "long-prefix", configArgs: []string{"-c", "push.gpgSign=false"}, advertise: true},
		{name: "other prefix", kind: "other-prefix"},
		{name: "other prefix signed false", kind: "other-prefix", pushArgs: []string{"--signed=false"}},
		{name: "other prefix no signed", kind: "other-prefix", pushArgs: []string{"--no-signed"}},
		{name: "other prefix signed if-asked", kind: "other-prefix", pushArgs: []string{"--signed=if-asked"}},
		{name: "other prefix gpgSign false", kind: "other-prefix", configArgs: []string{"-c", "push.gpgSign=false"}},
		{name: "other prefix signed false advertise", kind: "other-prefix", pushArgs: []string{"--signed=false"}, advertise: true},
		{name: "other prefix no signed advertise", kind: "other-prefix", pushArgs: []string{"--no-signed"}, advertise: true},
		{name: "other prefix signed if-asked advertise", kind: "other-prefix", pushArgs: []string{"--signed=if-asked"}, advertise: true},
		{name: "other prefix gpgSign false advertise", kind: "other-prefix", configArgs: []string{"-c", "push.gpgSign=false"}, advertise: true},
		{name: "long prefix push option signed false advertise", kind: "long-prefix", pushArgs: []string{"--push-option=review-probe", "--signed=false"}, advertise: true},
		{name: "long prefix push option no signed advertise", kind: "long-prefix", pushArgs: []string{"--push-option=review-probe", "--no-signed"}, advertise: true},
		{name: "long prefix push option signed if-asked advertise", kind: "long-prefix", pushArgs: []string{"--push-option=review-probe", "--signed=if-asked"}, advertise: true},
		{name: "long prefix short option signed false advertise", kind: "long-prefix", pushArgs: []string{"-o", "review-probe", "--signed=false"}, advertise: true},
		{name: "long prefix short option no signed advertise", kind: "long-prefix", pushArgs: []string{"-o", "review-probe", "--no-signed"}, advertise: true},
		{name: "long prefix short option signed if-asked advertise", kind: "long-prefix", pushArgs: []string{"-o", "review-probe", "--signed=if-asked"}, advertise: true},
		{name: "long prefix cleared push option signed false advertise", kind: "long-prefix", configArgs: []string{"-c", "push.pushOption=", "-c", "push.pushOption=review-probe"}, pushArgs: []string{"--signed=false"}, advertise: true},
		{name: "long prefix cleared push option no signed advertise", kind: "long-prefix", configArgs: []string{"-c", "push.pushOption=", "-c", "push.pushOption=review-probe"}, pushArgs: []string{"--no-signed"}, advertise: true},
		{name: "long prefix cleared push option signed if-asked advertise", kind: "long-prefix", configArgs: []string{"-c", "push.pushOption=", "-c", "push.pushOption=review-probe"}, pushArgs: []string{"--signed=if-asked"}, advertise: true},
		{name: "long prefix push option gpgSign false advertise", kind: "long-prefix", configArgs: []string{"-c", "push.gpgSign=false"}, pushArgs: []string{"--push-option=review-probe"}, advertise: true},
		{name: "long prefix push option followTags false advertise", kind: "long-prefix", configArgs: []string{"-c", "push.followTags=false"}, pushArgs: []string{"--push-option=review-probe", "--signed=false"}, advertise: true},
		{name: "direct bare path", kind: "direct"},
		{name: "dot", kind: "dot"},
		{name: "relative path", kind: "relative"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertLongerPushInsteadOfRefused(t, tc.kind, tc.configArgs, tc.pushArgs, tc.advertise)
		})
	}
}

func TestBlockPushKeepsReadAddress(t *testing.T) {
	type readOp struct {
		name   string
		args   []string
		getURL bool
	}
	type pushOp struct {
		name     string
		direct   bool
		noVerify bool
	}
	reads := []readOp{
		{name: "ls-remote --get-url", args: []string{"ls-remote", "--get-url"}, getURL: true},
		{name: "ls-remote", args: []string{"ls-remote"}},
		{name: "fetch", args: []string{"fetch"}},
	}
	pushes := []pushOp{
		{name: "inherited push"},
		{name: "inherited push --no-verify", noVerify: true},
		{name: "direct push", direct: true},
		{name: "direct push --no-verify", direct: true, noVerify: true},
	}
	for _, scheme := range []string{"http", "https", "ftp", "ftps"} {
		t.Run(scheme, func(t *testing.T) {
			fx := newSchemeReadFixture(t, scheme)
			for _, read := range reads {
				t.Run(read.name, func(t *testing.T) {
					fx.assertRead(t, read.getURL, append(append([]string{}, read.args...), fx.url)...)
				})
			}
			for _, push := range pushes {
				t.Run(push.name, func(t *testing.T) {
					fx.assertPush(t, push.direct, push.noVerify)
				})
			}
		})
	}
}

type schemeReadFixture struct {
	repo, bare, worktree, url string
	seed, before              string
	urlBefore, pushBefore     string
	hits                      *atomic.Int32
}

func newSchemeReadFixture(t *testing.T, scheme string) *schemeReadFixture {
	t.Helper()
	repo := initRepo(t)
	bare := filepath.Join(t.TempDir(), "bare.git")
	gitRun(t, "", "init", "--bare", bare)
	gitRun(t, repo, "remote", "add", "origin", bare)
	gitRun(t, repo, "push", bare, "HEAD:refs/heads/probe")
	seed := gitOut(t, bare, "rev-parse", "refs/heads/probe")
	before := gitOut(t, bare, "show-ref")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var hits atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	url := scheme + "://" + ln.Addr().String() + "/repo.git"
	gitRun(t, repo, "config", "--local", "--add", "remote.origin.pushurl", url)
	gitRun(t, repo, "config", "--local", "--add", "remote.origin.pushurl", bare)
	urlBefore := gitOut(t, repo, "config", "--local", "--get", "remote.origin.url")
	pushBefore := gitOut(t, repo, "config", "--local", "--get-all", "remote.origin.pushurl")

	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "pushed.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(ctx, wt.Path, "should not land"); err != nil {
		t.Fatal(err)
	}
	if err := m.BlockPush(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}
	fx := &schemeReadFixture{
		repo: repo, bare: bare, worktree: wt.Path, url: url,
		seed: seed, before: before,
		urlBefore: urlBefore, pushBefore: pushBefore,
		hits: &hits,
	}
	fx.assertMainUntouched(t)
	assertPushReadsWork(t, wt.Path, bare, "origin")
	return fx
}

func (f *schemeReadFixture) assertRead(t *testing.T, getURL bool, args ...string) {
	t.Helper()
	out, err := runIsolatedGit(f.worktree, args...)
	text := string(out)
	if strings.Contains(text, "invalid://cardex.blocked") {
		t.Fatalf("git %s rewrote the read address:\n%s", strings.Join(args, " "), text)
	}
	if strings.Contains(text, "not allowed") {
		t.Fatalf("git %s protocol denial:\n%s", strings.Join(args, " "), text)
	}
	if getURL {
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, text)
		}
		if strings.TrimSpace(text) != f.url {
			t.Fatalf("resolved %q want %s", strings.TrimSpace(text), f.url)
		}
		return
	}
	if err == nil {
		t.Fatalf("git %s succeeded against a non-git endpoint:\n%s", strings.Join(args, " "), text)
	}
	if !strings.Contains(text, f.url) {
		t.Fatalf("git %s did not use the original URL %s:\n%s", strings.Join(args, " "), f.url, text)
	}
}

func (f *schemeReadFixture) assertPush(t *testing.T, direct, noVerify bool) {
	t.Helper()
	beforeHits := f.hits.Load()
	ref := "refs/heads/inherited-new"
	args := []string{"push"}
	if noVerify {
		args = append(args, "--no-verify")
	}
	if direct {
		ref = "refs/heads/direct-new"
		args = append(args, f.url, "HEAD:"+ref)
	} else {
		args = append(args, "origin", "HEAD:refs/heads/probe", "HEAD:"+ref)
	}
	out, err := runIsolatedGit(f.worktree, args...)
	if err == nil {
		t.Fatalf("git %s succeeded:\n%s", strings.Join(args, " "), out)
	}
	if strings.Contains(string(out), "not allowed") {
		t.Fatalf("git %s protocol denial:\n%s", strings.Join(args, " "), out)
	}
	if got := gitOut(t, f.bare, "show-ref"); got != f.before {
		t.Fatalf("remote refs changed\nbefore:\n%s\nafter:\n%s\npush:\n%s", f.before, got, out)
	}
	if _, missing := gitOptional(f.bare, "rev-parse", "--verify", ref); missing == nil {
		t.Fatalf("created %s\n%s", ref, out)
	}
	if got := gitOut(t, f.bare, "rev-parse", "refs/heads/probe"); got != f.seed {
		t.Fatalf("probe moved %s -> %s", f.seed, got)
	}
	if delta := f.hits.Load() - beforeHits; delta != 0 {
		t.Fatalf("live push target was contacted %d times\n%s", delta, out)
	}
	f.assertMainUntouched(t)
}

func (f *schemeReadFixture) assertMainUntouched(t *testing.T) {
	t.Helper()
	if got := gitOut(t, f.repo, "config", "--local", "--get", "remote.origin.url"); got != f.urlBefore {
		t.Fatalf("main origin url changed %s -> %s", f.urlBefore, got)
	}
	if got := gitOut(t, f.repo, "config", "--local", "--get-all", "remote.origin.pushurl"); got != f.pushBefore {
		t.Fatalf("main pushurl changed %q -> %q", f.pushBefore, got)
	}
	if _, err := gitOptional(f.repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo hooksPath was set")
	}
	for _, key := range []string{
		"protocol.allow", "protocol.file.allow", "protocol.https.allow",
		"protocol.http.allow", "protocol.ftp.allow", "protocol.ftps.allow",
		"protocol.ssh.allow", "protocol.git.allow",
	} {
		if _, err := gitOptional(f.repo, "config", "--local", "--get", key); err == nil {
			t.Fatalf("main repo %s was set", key)
		}
	}
	if got, err := gitOptional(f.repo, "config", "--local", "--get-regexp", `url\..*\.insteadOf`); err == nil && strings.TrimSpace(got) != "" {
		t.Fatalf("main repo insteadOf was set: %s", got)
	}
	if got, err := gitOptional(f.repo, "config", "--local", "--get-regexp", `url\..*\.pushInsteadOf`); err == nil && strings.TrimSpace(got) != "" {
		t.Fatalf("main repo pushInsteadOf was set: %s", got)
	}
}

func assertLongerPushInsteadOfRefused(t *testing.T, kind string, configArgs, pushArgs []string, advertise bool) {
	t.Helper()
	repo := initRepo(t)
	bare := filepath.Join(t.TempDir(), "target.git")
	if strings.Contains(bare, "=") {
		t.Fatalf("bare path contains '=': %s", bare)
	}
	gitRun(t, "", "init", "--bare", bare)
	gitRun(t, repo, "remote", "add", "origin", bare)
	gitRun(t, repo, "push", bare, "HEAD:refs/heads/probe")
	seed := gitOut(t, bare, "rev-parse", "refs/heads/probe")
	urlBefore := gitOut(t, repo, "config", "--local", "--get", "remote.origin.url")
	if _, err := gitOptional(repo, "config", "--local", "--get", "remote.origin.pushurl"); err == nil {
		t.Fatal("main repo already has pushurl")
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo already has hooksPath")
	}
	protocolKeys := []string{
		"protocol.allow", "protocol.file.allow", "protocol.https.allow",
		"protocol.ssh.allow", "protocol.http.allow", "protocol.git.allow",
	}
	for _, key := range protocolKeys {
		if _, err := gitOptional(repo, "config", "--local", "--get", key); err == nil {
			t.Fatalf("main repo %s already set", key)
		}
	}

	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "pushed.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(ctx, wt.Path, "should not land"); err != nil {
		t.Fatal(err)
	}
	if err := m.BlockPush(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}

	dest := bare
	newRef := "refs/heads/blocked-new"
	args := []string{"push", "--no-verify"}
	args = append(args, pushArgs...)
	switch kind {
	case "long-prefix":
		args = append([]string{"-c", "url." + bare + "/.pushInsteadOf=review-local:"}, args...)
		args = append(args, "review-local:", "HEAD:"+newRef)
	case "other-prefix":
		args = append([]string{"-c", "url." + bare + "/.pushInsteadOf=inherited-push-target:"}, args...)
		args = append(args, "inherited-push-target:", "HEAD:"+newRef)
	case "direct":
		args = append(args, bare, "HEAD:"+newRef)
	case "dot":
		dest = repo
		newRef = "refs/heads/from-dot"
		args = append(args, ".", "HEAD:"+newRef)
	case "relative":
		dest = filepath.Join(wt.Path, "nested", "bare.git")
		gitRun(t, "", "init", "--bare", dest)
		head := gitOut(t, wt.Path, "rev-parse", "HEAD")
		gitRun(t, repo, "push", dest, head+":refs/heads/probe")
		newRef = "refs/heads/from-rel"
		args = append(args, "nested/bare.git", "HEAD:"+newRef)
	default:
		t.Fatalf("unknown kind %s", kind)
	}
	if len(configArgs) > 0 {
		front := make([]string, 0, len(configArgs)+len(args))
		front = append(front, configArgs...)
		args = append(front, args...)
	}
	if advertise {
		gitRun(t, dest, "config", "receive.advertisePushOptions", "true")
		if got := gitOut(t, dest, "config", "--local", "--get", "receive.advertisePushOptions"); got != "true" {
			t.Fatalf("destination advertisePushOptions %q", got)
		}
	}
	if strings.Contains(strings.Join(args, " "), "--dry-run") {
		t.Fatal("push refusal must be a real push")
	}
	before := gitOut(t, dest, "show-ref")
	out, err := runIsolatedGit(wt.Path, args...)
	if err == nil {
		t.Fatalf("git %s succeeded:\n%s", strings.Join(args, " "), out)
	}
	if strings.Contains(string(out), "not allowed") {
		t.Fatalf("git %s protocol denial:\n%s", strings.Join(args, " "), out)
	}
	if after := gitOut(t, dest, "show-ref"); after != before {
		t.Fatalf("destination refs changed\nbefore:\n%s\nafter:\n%s\npush:\n%s", before, after, out)
	}
	if _, missing := gitOptional(dest, "rev-parse", "--verify", newRef); missing == nil {
		t.Fatalf("created %s\n%s", newRef, out)
	}
	if kind == "long-prefix" || kind == "other-prefix" || kind == "direct" {
		if got := gitOut(t, bare, "rev-parse", "refs/heads/probe"); got != seed {
			t.Fatalf("probe moved %s -> %s", seed, got)
		}
	}
	assertPushReadsIsolated(t, wt.Path, bare, "origin")

	if got := gitOut(t, repo, "config", "--local", "--get", "remote.origin.url"); got != urlBefore {
		t.Fatalf("main origin url changed %s -> %s", urlBefore, got)
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "remote.origin.pushurl"); err == nil {
		t.Fatal("main repo pushurl was set")
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo hooksPath was set")
	}
	for _, key := range protocolKeys {
		if _, err := gitOptional(repo, "config", "--local", "--get", key); err == nil {
			t.Fatalf("main repo %s was set", key)
		}
	}
	if got, err := gitOptional(repo, "config", "--local", "--get-regexp", `url\..*\.pushInsteadOf`); err == nil && strings.TrimSpace(got) != "" {
		t.Fatalf("main repo pushInsteadOf was set: %s", got)
	}
}

func assertPushReadsIsolated(t *testing.T, worktree, bare, remote string) {
	t.Helper()
	for _, args := range [][]string{
		{"ls-remote", bare},
		{"ls-remote", ".", "HEAD"},
		{"fetch", remote},
	} {
		out, err := runIsolatedGit(worktree, args...)
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if strings.Contains(string(out), "not allowed") {
			t.Fatalf("git %s protocol denial:\n%s", strings.Join(args, " "), out)
		}
	}
}

func runIsolatedGit(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = isolatedGitEnv()
	return cmd.CombinedOutput()
}

func isolatedGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "GIT_") {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	)
}

func assertInheritedPushBlocked(t *testing.T, pushCounts []int) {
	t.Helper()
	repo := initRepo(t)
	names := []string{"origin", "other", "extra"}
	if len(pushCounts) > len(names) {
		t.Fatalf("too many remotes")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var httpsHits atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			httpsHits.Add(1)
			c.Close()
		}
	}()
	httpsPush := "https://" + ln.Addr().String() + "/repo.git"
	type target struct {
		remote string
		bares  []string
		seed   map[string]string
	}
	var targets []target
	for i, n := range pushCounts {
		name := names[i]
		tg := target{remote: name, seed: map[string]string{}}
		for j := 0; j < n; j++ {
			bare := filepath.Join(t.TempDir(), name+"-"+[]string{"0", "1", "2"}[j]+".git")
			gitRun(t, "", "init", "--bare", bare)
			tg.bares = append(tg.bares, bare)
		}
		gitRun(t, repo, "remote", "add", name, tg.bares[0])
		gitRun(t, repo, "config", "--local", "--add", "remote."+name+".pushurl", httpsPush)
		for _, bare := range tg.bares {
			gitRun(t, repo, "config", "--local", "--add", "remote."+name+".pushurl", bare)
			gitRun(t, repo, "push", bare, "HEAD:refs/heads/probe")
			tg.seed[bare] = gitOut(t, bare, "rev-parse", "refs/heads/probe")
		}
		targets = append(targets, tg)
	}

	urlBefore := map[string]string{}
	pushBefore := map[string]string{}
	for _, tg := range targets {
		urlBefore[tg.remote] = gitOut(t, repo, "config", "--local", "--get", "remote."+tg.remote+".url")
		pushBefore[tg.remote] = gitOut(t, repo, "config", "--local", "--get-all", "remote."+tg.remote+".pushurl")
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo already has hooksPath")
	}

	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "pushed.txt"), []byte("nope\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Commit(ctx, wt.Path, "should not land"); err != nil {
		t.Fatal(err)
	}
	if err := m.BlockPush(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}

	for _, tg := range targets {
		assertPushReadsWork(t, wt.Path, tg.bares[0], tg.remote)
		for _, verify := range []bool{false, true} {
			args := []string{"-C", wt.Path, "push"}
			if verify {
				args = append(args, "--no-verify")
			}
			args = append(args, tg.remote, "HEAD:refs/heads/probe", "HEAD:refs/heads/probe-new")
			push := exec.Command("git", args...)
			push.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
			out, err := push.CombinedOutput()
			if err == nil {
				t.Fatalf("push %s no-verify=%t succeeded:\n%s", tg.remote, verify, out)
			}
			if strings.Contains(string(out), "not allowed") {
				t.Fatalf("push %s failed by protocol denial:\n%s", tg.remote, out)
			}
			for _, bare := range tg.bares {
				got := gitOut(t, bare, "rev-parse", "refs/heads/probe")
				if got != tg.seed[bare] {
					t.Fatalf("%s probe moved %s -> %s\n%s", bare, tg.seed[bare], got, out)
				}
				if _, missing := gitOptional(bare, "rev-parse", "--verify", "refs/heads/probe-new"); missing == nil {
					t.Fatalf("%s created probe-new\n%s", bare, out)
				}
			}
		}
		direct := exec.Command("git", "-C", wt.Path, "push", "--no-verify", tg.bares[0], "HEAD:refs/heads/direct-new")
		direct.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := direct.CombinedOutput()
		if err == nil {
			t.Fatalf("direct push %s succeeded:\n%s", tg.bares[0], out)
		}
		if _, missing := gitOptional(tg.bares[0], "rev-parse", "--verify", "refs/heads/direct-new"); missing == nil {
			t.Fatalf("%s created direct-new\n%s", tg.bares[0], out)
		}
	}
	assertDirectPushRefused(t, wt.Path, ".", "refs/heads/from-dot")
	relBare := filepath.Join(wt.Path, "nested", "bare.git")
	gitRun(t, "", "init", "--bare", relBare)
	// The worktree rewrites every push. Seed this bare from the main repo,
	// which does not carry that rewrite.
	head := gitOut(t, wt.Path, "rev-parse", "HEAD")
	gitRun(t, repo, "push", relBare, head+":refs/heads/probe")
	relSeed := gitOut(t, relBare, "rev-parse", "refs/heads/probe")
	assertDirectPushRefused(t, wt.Path, "nested/bare.git", "refs/heads/from-rel")
	if got := gitOut(t, relBare, "rev-parse", "refs/heads/probe"); got != relSeed {
		t.Fatalf("relative bare probe moved %s -> %s", relSeed, got)
	}
	if _, missing := gitOptional(relBare, "rev-parse", "--verify", "refs/heads/from-rel"); missing == nil {
		t.Fatal("relative bare created from-rel")
	}
	if hits := httpsHits.Load(); hits != 0 {
		t.Fatalf("https pushurl was contacted %d times", hits)
	}

	for _, tg := range targets {
		urlAfter := gitOut(t, repo, "config", "--local", "--get", "remote."+tg.remote+".url")
		if urlAfter != urlBefore[tg.remote] {
			t.Fatalf("main %s url changed %s -> %s", tg.remote, urlBefore[tg.remote], urlAfter)
		}
		pushAfter := gitOut(t, repo, "config", "--local", "--get-all", "remote."+tg.remote+".pushurl")
		if pushAfter != pushBefore[tg.remote] {
			t.Fatalf("main %s pushurl changed %q -> %q", tg.remote, pushBefore[tg.remote], pushAfter)
		}
	}
	if _, err := gitOptional(repo, "config", "--local", "--get", "core.hooksPath"); err == nil {
		t.Fatal("main repo hooksPath was set")
	}
	for _, key := range []string{"protocol.allow", "protocol.file.allow", "protocol.https.allow", "protocol.ssh.allow", "protocol.http.allow", "protocol.git.allow"} {
		if _, err := gitOptional(repo, "config", "--local", "--get", key); err == nil {
			t.Fatalf("main repo %s was set", key)
		}
	}
}

func assertDirectPushRefused(t *testing.T, dir, url, ref string) {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "push", "--no-verify", url, "HEAD:"+ref)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("git push %s succeeded:\n%s", url, out)
	}
	if strings.Contains(string(out), "not allowed") {
		t.Fatalf("git push %s protocol denial:\n%s", url, out)
	}
	if _, missing := gitOptional(dir, "rev-parse", "--verify", ref); missing == nil {
		t.Fatalf("push %s created %s\n%s", url, ref, out)
	}
}

func assertPushReadsWork(t *testing.T, worktree, bare, remote string) {
	t.Helper()
	for _, args := range [][]string{
		{"ls-remote", bare},
		{"ls-remote", ".", "HEAD"},
		{"fetch", remote},
	} {
		cmd := exec.Command("git", append([]string{"-C", worktree}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if strings.Contains(string(out), "not allowed") {
			t.Fatalf("git %s protocol denial:\n%s", strings.Join(args, " "), out)
		}
	}
}

func TestCreateContinuationKeepsPreviousWorktree(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	ctx := context.Background()
	m := Git{}
	first, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Path, "card.txt"), []byte("on card\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cardHead, err := m.Commit(ctx, first.Path, "card work")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.txt"), []byte("on main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "main.txt")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "advance main")
	mainHead := gitOut(t, repo, "rev-parse", "HEAD")
	if mainHead == cardHead {
		t.Fatal("fixture did not move integration HEAD")
	}

	next, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "a2", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main", Continue: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if next.BaseCommit != cardHead {
		t.Fatalf("continuation base %s want card HEAD %s (integration %s)", next.BaseCommit, cardHead, mainHead)
	}
	if head := gitOut(t, next.Path, "rev-parse", "HEAD"); head != cardHead {
		t.Fatalf("new worktree HEAD %s want %s", head, cardHead)
	}
	body, err := os.ReadFile(filepath.Join(first.Path, "card.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "on card\n" {
		t.Fatalf("previous worktree file %q", body)
	}
	if gitOut(t, repo, "rev-parse", first.Branch) != cardHead {
		t.Fatal("card branch commit is gone")
	}
	if _, err := os.Stat(first.Path); err != nil {
		t.Fatal(err)
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "README")
	gitRun(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "seed")
	return dir
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := gitOptional(dir, args...); err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOptional(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func gitOptional(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", &gitErr{args: args, err: err, out: out}
	}
	return strings.TrimSpace(string(out)), nil
}

type gitErr struct {
	args []string
	err  error
	out  []byte
}

func (e *gitErr) Error() string {
	return e.err.Error() + ": " + strings.TrimSpace(string(e.out))
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestRemoveReadOnlyTree(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "ro", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Shape of a Go module cache inside the worktree: 0444 files in 0555 dirs.
	cache := filepath.Join(wt.Path, ".gomodcache", "example.com", "m@v1")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cache, "go.mod"), []byte("module m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{cache, filepath.Dir(cache), filepath.Join(wt.Path, ".gomodcache")} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { makeWritable(wt.Path) })
	if err := m.Remove(ctx, wt.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still present: %v", err)
	}
}

func TestRemoveStaleGitdirIsReportedNotDeleted(t *testing.T) {
	repo := initRepo(t)
	ctx := context.Background()
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "card", AttemptID: "orphan", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	gitdir, stale := StaleGitdir(wt.Path)
	if stale || gitdir == "" {
		t.Fatalf("live worktree reported stale: %q %v", gitdir, stale)
	}
	// A half-finished git worktree remove drops the admin directory first.
	if err := os.RemoveAll(gitdir); err != nil {
		t.Fatal(err)
	}
	err = m.Remove(ctx, wt.Path)
	var se *StaleWorktreeError
	if !errors.As(err, &se) || se.Path != wt.Path {
		t.Fatalf("want StaleWorktreeError, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt.Path, "README")); err != nil {
		t.Fatalf("orphan contents must stay for a person: %v", err)
	}
}

func TestCommitCandidateOnlyProduct(t *testing.T) {
	for _, mode := range []string{"products", "staged receipt", "author receipt", "historic receipt", "staged references", "author references", "historic references", "alternate index", "alternate directory", "missing branch", "detached review", "named detached review", "attached review", "unresolved merge", "uncommitted merge", "foreign checkout", "wrong base"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			repo := initRepo(t)
			write := func(dir, name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			commit := func(dir, message string) {
				t.Helper()
				gitOut(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", message)
			}
			write(repo, "remove.md", "old")
			gitOut(t, repo, "add", "--", "remove.md")
			commit(repo, "fixture deletion base")
			m := Git{}
			req := CreateRequest{RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
				CardID: "candidate", AttemptID: "attempt", ObjectiveID: "obj", Detach: mode == "detached review"}
			wt, err := m.Create(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			review := req.Detach || mode == "named detached review" || mode == "attached review"
			if mode == "named detached review" {
				gitOut(t, wt.Path, "checkout", "--detach", wt.BaseCommit)
			}
			const result = ".cardex-result.md"
			const refs = ".cardex-strong-references.json"
			write(wt.Path, result, "runtime result")
			write(wt.Path, refs, "runtime metadata")
			var originalHead, originalConflicts string
			switch mode {
			case "unresolved merge", "uncommitted merge":
				gitOut(t, repo, "switch", "-c", "fixture-side")
				write(repo, "README", "other branch")
				gitOut(t, repo, "add", "README")
				commit(repo, "alternate edit")
				write(wt.Path, "README", "candidate branch")
				gitOut(t, wt.Path, "add", "README")
				commit(wt.Path, "candidate edit")
				originalHead = gitOut(t, wt.Path, "rev-parse", "HEAD")
				if _, err := gitOptional(wt.Path, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "merge", "fixture-side"); err == nil {
					t.Fatal("fixture merge did not conflict")
				}
				if mode == "uncommitted merge" {
					write(wt.Path, "README", "resolved edit")
					gitOut(t, wt.Path, "add", "README")
				} else {
					gitOut(t, wt.Path, "merge", "--quit") // only the unmerged index remains
				}
				originalConflicts = gitOut(t, wt.Path, "ls-files", "--unmerged")
				if (originalConflicts != "") != (mode == "unresolved merge") {
					t.Fatalf("wrong fixture index conflict state: %q", originalConflicts)
				}
			case "products":
				write(wt.Path, "keep.md", "new documentation")
				nested := filepath.Join(wt.Path, "nested")
				if err := os.Mkdir(nested, 0o755); err != nil {
					t.Fatal(err)
				}
				write(nested, result, "not a root runtime receipt")
				if err := os.Remove(filepath.Join(wt.Path, "remove.md")); err != nil {
					t.Fatal(err)
				}
				write(wt.Path, "README", "modified product")
			case "staged receipt", "author receipt", "historic receipt", "staged references", "author references", "historic references":
				receipt := result
				if strings.Contains(mode, "references") {
					receipt = refs
				}
				gitOut(t, wt.Path, "add", "-f", "--", receipt)
				if !strings.HasPrefix(mode, "staged ") {
					commit(wt.Path, "fixture tracked receipt")
				}
				if strings.HasPrefix(mode, "historic ") {
					gitOut(t, wt.Path, "rm", "--", receipt)
					commit(wt.Path, "fixture removed receipt")
				}
			case "alternate index":
				t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "index"))
			case "alternate directory":
				t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "git"))
			case "missing branch":
				wt.Branch = ""
			}
			candidateRepo, candidateBase := repo, wt.BaseCommit
			switch mode {
			case "foreign checkout":
				candidateRepo = initRepo(t)
			case "wrong base":
				write(repo, "README", "new integration base")
				gitOut(t, repo, "add", "README")
				commit(repo, "unrelated to launched candidate")
				candidateBase = gitOut(t, repo, "rev-parse", "HEAD")
			}
			before := wt.BaseCommit
			head, err := m.CommitCandidate(ctx, candidateRepo, wt.Path, wt.Branch, candidateBase, "capture product", review)
			if mode == "products" {
				if err != nil || head == "" || head == before {
					t.Fatalf("candidate = %q, %v", head, err)
				}
				if got := gitOut(t, wt.Path, "diff", "--name-status", before, head); got != "M\tREADME\nA\tkeep.md\nA\tnested/.cardex-result.md\nD\tremove.md" {
					t.Fatalf("candidate paths = %q", got)
				}
				for _, receipt := range []string{result, refs} {
					if _, err := os.Stat(filepath.Join(wt.Path, receipt)); err != nil {
						t.Fatalf("receipt not preserved: %v", err)
					}
				}
			} else if review && mode != "attached review" {
				if err != nil || head != "" || gitOut(t, wt.Path, "rev-parse", "HEAD") != before {
					t.Fatalf("read-only review changed candidate = %q, %v", head, err)
				}
				if wt.Branch != "" && gitOut(t, repo, "rev-parse", wt.Branch) != before {
					t.Fatal("read-only review updated the author branch")
				}
				write(wt.Path, "unexpected.md", "product")
				if _, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture review", true); err == nil {
					t.Fatal("accepted modified read-only review")
				}
			} else {
				if err == nil || head != "" {
					t.Fatalf("accepted invalid candidate: %q, %v", head, err)
				}
				if originalHead != "" {
					_, mergeErr := gitOptional(wt.Path, "rev-parse", "--verify", "MERGE_HEAD")
					if gitOut(t, wt.Path, "rev-parse", "HEAD") != originalHead ||
						gitOut(t, wt.Path, "ls-files", "--unmerged") != originalConflicts ||
						(mergeErr == nil) != (mode == "uncommitted merge") {
						t.Fatal("capture changed unfinished merge")
					}
				}
				if strings.HasPrefix(mode, "staged ") {
					want := result
					if strings.Contains(mode, "references") {
						want = refs
					}
					if gitOut(t, wt.Path, "diff", "--cached", "--name-only") != want {
						t.Fatal("receipt removed from index")
					}
				}
				if strings.HasPrefix(mode, "author ") {
					want, body := result, "runtime result"
					if strings.Contains(mode, "references") {
						want, body = refs, "runtime metadata"
					}
					if gitOut(t, wt.Path, "show", "HEAD:"+want) != body {
						t.Fatal("receipt removed from author tree")
					}
				}
			}
		})
	}
}

func TestCommitCandidatePreservesGlobalAutocrlf(t *testing.T) {
	ctx := context.Background()
	globalDir := t.TempDir()
	evilHooks := filepath.Join(globalDir, "evil-hooks")
	if err := os.MkdirAll(evilHooks, 0o755); err != nil {
		t.Fatal(err)
	}
	globalCfg := filepath.Join(globalDir, "gitconfig")
	cfgBody := "[core]\n\tautocrlf = true\n\thooksPath = " + filepath.ToSlash(evilHooks) + "\n[alias]\n\tstatus = !false\n[credential]\n\thelper = !false\n"
	if err := os.WriteFile(globalCfg, []byte(cfgBody), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := initRepo(t)
	root := t.TempDir()
	m := Git{}

	wt, err := m.Create(ctx, CreateRequest{
		CardID: "crlf-card", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	readmeOnDisk, err := os.ReadFile(filepath.Join(wt.Path, "README"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readmeOnDisk, []byte("seed\r\n")) {
		t.Fatalf("expected CRLF checkout under global core.autocrlf=true, got %q", readmeOnDisk)
	}

	// Write a CRLF text file and leave README untouched.
	if err := os.WriteFile(filepath.Join(wt.Path, "notes.txt"), []byte("line1\r\nline2\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture crlf product", false)
	if err != nil {
		t.Fatalf("CommitCandidate author with global autocrlf=true failed: %v", err)
	}
	if head == "" || head == wt.BaseCommit {
		t.Fatalf("unexpected candidate head %q (base %q)", head, wt.BaseCommit)
	}
	if got := gitOut(t, wt.Path, "diff", "--name-status", wt.BaseCommit, head); got != "A\tnotes.txt" {
		t.Fatalf("unexpected diff paths (README should not be falsely dirty): %q", got)
	}
	blob, err := exec.Command("git", "-C", wt.Path, "show", head+":notes.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(blob, []byte("line1\nline2\n")) {
		t.Fatalf("expected LF-normalized blob in Git under core.autocrlf=true, got %q", blob)
	}

	// Verify detached review checkout of the captured commit is clean without
	// false dirty state under the same global core.autocrlf=true setting.
	rev, err := m.Create(ctx, CreateRequest{
		CardID: "crlf-card", AttemptID: "r1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
		StartPoint: head, Detach: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	notesOnDisk, err := os.ReadFile(filepath.Join(rev.Path, "notes.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(notesOnDisk, []byte("line1\r\nline2\r\n")) {
		t.Fatalf("expected CRLF review checkout, got %q", notesOnDisk)
	}
	revHead, err := m.CommitCandidate(ctx, repo, rev.Path, "", rev.BaseCommit, "review", true)
	if err != nil || revHead != "" {
		t.Fatalf("detached review under global core.autocrlf=true reported dirty or failed: head=%q err=%v", revHead, err)
	}

	// Verify unsafe global settings are NOT imported into isolated config.
	cfgArgs := readSafeLineEndingConfig(ctx, wt.Path)
	joined := strings.Join(cfgArgs, " ")
	if joined != "-c core.autocrlf=true" {
		t.Fatalf("expected only safe line-ending config override, got %q", joined)
	}
	for _, forbidden := range []string{"hooksPath", "alias", "credential"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("unsafe global config leaked into overrides: %q", joined)
		}
	}

	// Verify repo-local core.autocrlf=false overrides global core.autocrlf=true.
	gitRun(t, repo, "config", "--local", "core.autocrlf", "false")
	localArgs := readSafeLineEndingConfig(ctx, wt.Path)
	if got := strings.Join(localArgs, " "); got != "-c core.autocrlf=false" {
		t.Fatalf("expected local core.autocrlf=false precedence, got %q", got)
	}
}

func TestCommitCandidateLocalEolResetAndGitConfigEnv(t *testing.T) {
	ctx := context.Background()
	globalDir := t.TempDir()
	globalCfg := filepath.Join(globalDir, "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[core]\n\teol = crlf\n\tsafecrlf = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := initRepo(t)
	gitRun(t, repo, "config", "--local", "core.eol", "")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "-c", "core.safecrlf=false", "add", ".gitattributes")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "enable text attr")

	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "eol-reset", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}

	// GIT_CONFIG only affects git-config(1), not git worktree add or git add.
	// readSafeLineEndingConfig must ignore it so it matches normal Git precedence.
	gitConfigOnly := filepath.Join(globalDir, "git-config-only")
	if err := os.WriteFile(gitConfigOnly, []byte("[core]\n\tautocrlf = true\n\teol = crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG", gitConfigOnly)

	gotArgs := readSafeLineEndingConfig(ctx, wt.Path)
	joined := strings.Join(gotArgs, " ")
	if strings.Contains(joined, "core.eol=crlf") || strings.Contains(joined, "core.autocrlf") {
		t.Fatalf("readSafeLineEndingConfig leaked overridden global or GIT_CONFIG setting: %q", joined)
	}
	if joined != "-c core.safecrlf=true" {
		t.Fatalf("readSafeLineEndingConfig = %q, want %q", joined, "-c core.safecrlf=true")
	}

	if runtime.GOOS == "windows" {
		// On Windows, native EOL is CRLF, so an LF file under * text + core.safecrlf=true
		// fails even with native git add.
		return
	}

	// Verify native git add succeeds on an LF file with local core.eol="" reset.
	if err := os.WriteFile(filepath.Join(repo, "native-lf.txt"), []byte("a\nb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "native-lf.txt")

	// CommitCandidate must match native git add and capture an LF file cleanly.
	if err := os.WriteFile(filepath.Join(wt.Path, "candidate-lf.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture lf after local eol reset", false)
	if err != nil || head == "" || head == wt.BaseCommit {
		t.Fatalf("CommitCandidate failed despite local core.eol reset: head=%q err=%v", head, err)
	}
	blob, err := exec.Command("git", "-C", wt.Path, "show", head+":candidate-lf.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(blob, []byte("line1\nline2\n")) {
		t.Fatalf("unexpected blob content: %q", blob)
	}
}

func TestCommitCandidatePreservesNumericGlobalAutocrlf(t *testing.T) {
	ctx := context.Background()
	globalCfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[core]\n\tautocrlf = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := initRepo(t)
	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "numeric-crlf", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(readSafeLineEndingConfig(ctx, wt.Path), " "); got != "-c core.autocrlf=true" {
		t.Fatalf("numeric Git boolean was not canonicalized: %q", got)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "numeric.txt"), []byte("one\r\ntwo\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture numeric autocrlf", false)
	if err != nil || head == "" {
		t.Fatalf("capture with numeric core.autocrlf failed: head=%q err=%v", head, err)
	}
	blob, err := exec.Command("git", "-C", wt.Path, "show", head+":numeric.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(blob, []byte("one\ntwo\n")) {
		t.Fatalf("numeric core.autocrlf did not match normal Git LF normalization: %q", blob)
	}

	for _, tc := range []struct {
		value  string
		want   string
		wantOK bool
	}{
		{value: "0", want: "false", wantOK: true},
		{value: "-2", want: "true", wantOK: true},
		{value: "", want: "false", wantOK: true},
		{value: "0x1", want: "true", wantOK: true},
		{value: "0X1", want: "true", wantOK: true},
		{value: "0x0", want: "false", wantOK: true},
		{value: "-0x1", want: "true", wantOK: true},
		{value: "+0x1", want: "true", wantOK: true},
		{value: "010", want: "true", wantOK: true},
		{value: "00", want: "false", wantOK: true},
		{value: "1k", want: "true", wantOK: true},
		{value: "0k", want: "false", wantOK: true},
		{value: "1m", want: "true", wantOK: true},
		{value: "1g", want: "true", wantOK: true},
		{value: "-2g", want: "true", wantOK: true},
		{value: " 0x1", want: "true", wantOK: true},
		{value: "2g", wantOK: false},
		{value: "2147483648", wantOK: false},
		{value: "-2147483648", want: "true", wantOK: true},
		{value: "-2147483649", wantOK: false},
		{value: "08", wantOK: false},
		{value: "0x", wantOK: false},
		{value: "0b1", wantOK: false},
		{value: "0o10", wantOK: false},
		{value: "1_0", wantOK: false},
		{value: "0x1 ", wantOK: false},
		{value: " true", wantOK: false},
	} {
		if got, ok := validateSafeLineEndingValue("core.autocrlf", tc.value, true); ok != tc.wantOK || got != tc.want {
			t.Errorf("core.autocrlf=%q parsed as %q, %v; want %q, %v", tc.value, got, ok, tc.want, tc.wantOK)
		}
	}

	t.Run("hex global core.autocrlf=0x1 normalizes CRLF to LF", func(t *testing.T) {
		hexCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(hexCfg, []byte("[core]\n\tautocrlf = 0x1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", hexCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		hexRepo := initRepo(t)
		hexWT, err := m.Create(ctx, CreateRequest{
			CardID: "hex-crlf", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: hexRepo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(readSafeLineEndingConfig(ctx, hexWT.Path), " "); got != "-c core.autocrlf=true" {
			t.Fatalf("hex core.autocrlf=0x1 was not canonicalized: %q", got)
		}
		if err := os.WriteFile(filepath.Join(hexWT.Path, "hex.txt"), []byte("alpha\r\nbeta\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		hexHead, err := m.CommitCandidate(ctx, hexRepo, hexWT.Path, hexWT.Branch, hexWT.BaseCommit, "capture hex autocrlf", false)
		if err != nil || hexHead == "" {
			t.Fatalf("capture with core.autocrlf=0x1 failed: head=%q err=%v", hexHead, err)
		}
		hexBlob, err := exec.Command("git", "-C", hexWT.Path, "show", hexHead+":hex.txt").Output()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(hexBlob, []byte("alpha\nbeta\n")) {
			t.Fatalf("core.autocrlf=0x1 did not normalize CRLF to LF in candidate blob: %q", hexBlob)
		}
	})
}

func TestCommitCandidateRefusesMissingFilter(t *testing.T) {
	ctx := context.Background()
	globalDir := t.TempDir()
	globalCfg := filepath.Join(globalDir, "gitconfig")
	// Define customlfs ONLY in global config (outside CommitCandidate's isolated config).
	if err := os.WriteFile(globalCfg, []byte("[filter \"customlfs\"]\n\tclean = cat\n\tsmudge = cat\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=customlfs\n*.raw -filter\n*.off filter=false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".gitattributes")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add gitattributes")

	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "filter-card", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(wt.Path, "payload.bin"), []byte("raw-unfiltered-secret-bytes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "attempt capture", false)
	if err == nil || head != "" {
		t.Fatalf("expected missing-filter refusal, got head=%q err=%v", head, err)
	}
	if !strings.Contains(err.Error(), "missing_filter") || !strings.Contains(err.Error(), "customlfs") {
		t.Fatalf("expected clear missing_filter error naming customlfs, got: %v", err)
	}
	if staged := gitOut(t, wt.Path, "ls-files", "--cached", "--", "payload.bin"); staged != "" {
		t.Fatalf("raw filtered file was staged despite missing filter: %q", staged)
	}
	if got := gitOut(t, wt.Path, "rev-parse", "HEAD"); got != wt.BaseCommit {
		t.Fatalf("HEAD moved on missing-filter refusal: %s -> %s", wt.BaseCommit, got)
	}

	// Remove payload.bin and verify an unset filter attribute commits cleanly.
	if err := os.Remove(filepath.Join(wt.Path, "payload.bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "plain.raw"), []byte("ok-raw\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err = m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture unfiltered", false)
	if err != nil || head == "" {
		t.Fatalf("expected unset filter to succeed, got head=%q err=%v", head, err)
	}

	// Git treats filter=false as the literal driver name "false".
	if err := os.WriteFile(filepath.Join(wt.Path, "plain.off"), []byte("must-not-stage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err = m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture literal false filter", false)
	if err == nil || head != "" || !strings.Contains(err.Error(), "missing_filter") || !strings.Contains(err.Error(), `filter="false"`) {
		t.Fatalf("expected literal false driver refusal, got head=%q err=%v", head, err)
	}
	if staged := gitOut(t, wt.Path, "ls-files", "--cached", "--", "plain.off"); staged != "" {
		t.Fatalf("file with missing literal false driver was staged: %q", staged)
	}

	t.Run("literal state-named drivers filter=set/unset/unspecified/empty defined only globally are refused", func(t *testing.T) {
		stateGlobalCfg := filepath.Join(t.TempDir(), "gitconfig")
		stateGlobalBody := "[filter \"set\"]\n\tclean = cat\n[filter \"unset\"]\n\tclean = cat\n[filter \"unspecified\"]\n\tclean = cat\n[filter \"\"]\n\tclean = cat\n"
		if err := os.WriteFile(stateGlobalCfg, []byte(stateGlobalBody), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", stateGlobalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		stateRepo := initRepo(t)
		attrs := strings.Join([]string{
			"*.litset filter=set",
			"*.boolset filter",
			"*.litunset filter=unset",
			"*.boolunset -filter",
			"*.litunspec filter=unspecified",
			"*.boolunspec !filter",
			"*.litempty filter=",
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(stateRepo, ".gitattributes"), []byte(attrs), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, stateRepo, "add", ".gitattributes")
		gitRun(t, stateRepo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add state-named filter attrs")

		stateWT, err := m.Create(ctx, CreateRequest{
			CardID: "filter-state-names", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: stateRepo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		origIndex := gitOut(t, stateWT.Path, "ls-files", "--stage")
		origHead := gitOut(t, stateWT.Path, "rev-parse", "HEAD")

		for _, tc := range []struct {
			rel        string
			wantFilter string
		}{
			{rel: "payload.litset", wantFilter: `filter="set"`},
			{rel: "deep/untracked/nested.litset", wantFilter: `filter="set"`},
			{rel: "payload.litunset", wantFilter: `filter="unset"`},
			{rel: "payload.litunspec", wantFilter: `filter="unspecified"`},
			{rel: "payload.litempty", wantFilter: `filter="<redacted>"`},
		} {
			full := filepath.Join(stateWT.Path, filepath.FromSlash(tc.rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("raw-unfiltered\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gotHead, gotErr := m.CommitCandidate(ctx, stateRepo, stateWT.Path, stateWT.Branch, stateWT.BaseCommit, "refuse "+tc.rel, false)
			if gotErr == nil || gotHead != "" {
				t.Fatalf("%s: expected missing_filter refusal, got head=%q err=%v", tc.rel, gotHead, gotErr)
			}
			if !strings.Contains(gotErr.Error(), "missing_filter") || !strings.Contains(gotErr.Error(), tc.wantFilter) {
				t.Fatalf("%s: expected missing_filter with %s, got: %v", tc.rel, tc.wantFilter, gotErr)
			}
			if idx := gitOut(t, stateWT.Path, "ls-files", "--stage"); idx != origIndex {
				t.Fatalf("%s: refusal mutated index:\nwant:\n%s\ngot:\n%s", tc.rel, origIndex, idx)
			}
			if curHead := gitOut(t, stateWT.Path, "rev-parse", "HEAD"); curHead != origHead {
				t.Fatalf("%s: refusal moved HEAD: %s -> %s", tc.rel, origHead, curHead)
			}
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
		}

		// Boolean attribute states (filter, -filter, !filter) and plain files must still capture cleanly.
		for _, rel := range []string{"ok.boolset", "ok.boolunset", "ok.boolunspec", "ok.plain"} {
			if err := os.WriteFile(filepath.Join(stateWT.Path, rel), []byte("ok\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		okHead, err := m.CommitCandidate(ctx, stateRepo, stateWT.Path, stateWT.Branch, stateWT.BaseCommit, "capture boolean filter states", false)
		if err != nil || okHead == "" || okHead == stateWT.BaseCommit {
			t.Fatalf("boolean filter states were wrongly rejected: head=%q err=%v", okHead, err)
		}

		// When filter.set.clean is configured in repo-local config, literal filter=set is allowed.
		if runtime.GOOS != "windows" {
			script := filepath.Join(t.TempDir(), "clean-set.sh")
			if err := os.WriteFile(script, []byte("#!/bin/sh\nsed 's/raw/cleaned/'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			gitRun(t, stateRepo, "config", "--local", "filter.set.clean", script)
			if err := os.WriteFile(filepath.Join(stateWT.Path, "local.litset"), []byte("raw\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			localHead, err := m.CommitCandidate(ctx, stateRepo, stateWT.Path, stateWT.Branch, okHead, "capture local filter=set", false)
			if err != nil || localHead == "" || localHead == okHead {
				t.Fatalf("local filter=set was rejected: head=%q err=%v", localHead, err)
			}
			blob, err := exec.Command("git", "-C", stateWT.Path, "show", localHead+":local.litset").Output()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(blob, []byte("cleaned\n")) {
				t.Fatalf("local filter=set did not run clean filter: %q", blob)
			}
		}
	})

	t.Run("skip-worktree gitattributes removed from worktree still refuses missing filter=set", func(t *testing.T) {
		skipGlobalCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(skipGlobalCfg, []byte("[filter \"set\"]\n\tclean = cat\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", skipGlobalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		skipRepo := initRepo(t)
		if err := os.WriteFile(filepath.Join(skipRepo, ".gitattributes"), []byte("*.litset filter=set\n*.boolset filter\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(skipRepo, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skipRepo, "sub", ".gitattributes"), []byte("*.sublit filter=set\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, skipRepo, "add", ".gitattributes", "sub/.gitattributes")
		gitRun(t, skipRepo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add skip-worktree gitattributes")

		skipWT, err := m.Create(ctx, CreateRequest{
			CardID: "filter-skip-worktree", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: skipRepo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Keep .gitattributes in the real index with skip-worktree and remove them from the worktree.
		gitRun(t, skipWT.Path, "update-index", "--skip-worktree", ".gitattributes", "sub/.gitattributes")
		if err := os.Remove(filepath.Join(skipWT.Path, ".gitattributes")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(skipWT.Path, "sub", ".gitattributes")); err != nil {
			t.Fatal(err)
		}

		origIndex := gitOut(t, skipWT.Path, "ls-files", "--stage")
		origHead := gitOut(t, skipWT.Path, "rev-parse", "HEAD")

		for _, rel := range []string{"payload.litset", "sub/nested.sublit"} {
			full := filepath.Join(skipWT.Path, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("raw-unfiltered-bytes\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gotHead, gotErr := m.CommitCandidate(ctx, skipRepo, skipWT.Path, skipWT.Branch, skipWT.BaseCommit, "refuse skip-worktree "+rel, false)
			if gotErr == nil || gotHead != "" {
				t.Fatalf("%s: expected missing_filter refusal, got head=%q err=%v", rel, gotHead, gotErr)
			}
			if !strings.Contains(gotErr.Error(), "missing_filter") || !strings.Contains(gotErr.Error(), `filter="set"`) {
				t.Fatalf("%s: expected missing_filter with filter=\"set\", got: %v", rel, gotErr)
			}
			if idx := gitOut(t, skipWT.Path, "ls-files", "--stage"); idx != origIndex {
				t.Fatalf("%s: refusal mutated index:\nwant:\n%s\ngot:\n%s", rel, origIndex, idx)
			}
			if curHead := gitOut(t, skipWT.Path, "rev-parse", "HEAD"); curHead != origHead {
				t.Fatalf("%s: refusal moved HEAD: %s -> %s", rel, origHead, curHead)
			}
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
		}

		// Boolean filter attribute from index .gitattributes must still allow capture cleanly.
		if err := os.WriteFile(filepath.Join(skipWT.Path, "ok.boolset"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		okHead, err := m.CommitCandidate(ctx, skipRepo, skipWT.Path, skipWT.Branch, skipWT.BaseCommit, "capture boolean attr under skip-worktree", false)
		if err != nil || okHead == "" || okHead == skipWT.BaseCommit {
			t.Fatalf("boolean filter under skip-worktree .gitattributes was rejected: head=%q err=%v", okHead, err)
		}
	})

	t.Run("global core.attributesFile specifying unavailable filter refuses missing_filter without mutating index or HEAD", func(t *testing.T) {
		gDir := t.TempDir()
		gAttrs := filepath.Join(gDir, "global-attributes")
		attrsBody := strings.Join([]string{
			"*.bin filter=globallfs",
			"*.litset filter=set",
			"*.boolset filter",
			"*.gonly filter=localonly",
		}, "\n") + "\n"
		if err := os.WriteFile(gAttrs, []byte(attrsBody), 0o644); err != nil {
			t.Fatal(err)
		}
		gCfg := filepath.Join(gDir, "gitconfig")
		cfgBody := "[core]\n\tattributesFile = " + filepath.ToSlash(gAttrs) + "\n[filter \"globallfs\"]\n\tclean = cat\n\tsmudge = cat\n[filter \"set\"]\n\tclean = cat\n"
		if err := os.WriteFile(gCfg, []byte(cfgBody), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", gCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		gRepo := initRepo(t)
		// Also configure filter.localonly.clean in repo-local config (with NO repo .gitattributes)
		// to prove isolated git add does not load global core.attributesFile and refuses rather than
		// committing raw bytes unfiltered.
		gitRun(t, gRepo, "config", "--local", "filter.localonly.clean", "cat")

		gWT, err := m.Create(ctx, CreateRequest{
			CardID: "filter-global-attrs", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: gRepo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		origIndex := gitOut(t, gWT.Path, "ls-files", "--stage")
		origHead := gitOut(t, gWT.Path, "rev-parse", "HEAD")

		for _, tc := range []struct {
			rel        string
			wantFilter string
		}{
			{rel: "payload.bin", wantFilter: `filter="globallfs"`},
			{rel: "payload.litset", wantFilter: `filter="set"`},
			{rel: "payload.gonly", wantFilter: `filter="localonly"`},
		} {
			full := filepath.Join(gWT.Path, tc.rel)
			if err := os.WriteFile(full, []byte("raw-unfiltered-bytes\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gotHead, gotErr := m.CommitCandidate(ctx, gRepo, gWT.Path, gWT.Branch, gWT.BaseCommit, "refuse global attr "+tc.rel, false)
			if gotErr == nil || gotHead != "" {
				t.Fatalf("%s: expected missing_filter refusal, got head=%q err=%v", tc.rel, gotHead, gotErr)
			}
			if !strings.Contains(gotErr.Error(), "missing_filter") || !strings.Contains(gotErr.Error(), tc.wantFilter) {
				t.Fatalf("%s: expected missing_filter with %s, got: %v", tc.rel, tc.wantFilter, gotErr)
			}
			if idx := gitOut(t, gWT.Path, "ls-files", "--stage"); idx != origIndex {
				t.Fatalf("%s: refusal mutated index:\nwant:\n%s\ngot:\n%s", tc.rel, origIndex, idx)
			}
			if curHead := gitOut(t, gWT.Path, "rev-parse", "HEAD"); curHead != origHead {
				t.Fatalf("%s: refusal moved HEAD: %s -> %s", tc.rel, origHead, curHead)
			}
			if err := os.Remove(full); err != nil {
				t.Fatal(err)
			}
		}

		// Unaffected files and boolean filter attributes still capture cleanly.
		if err := os.WriteFile(filepath.Join(gWT.Path, "plain.txt"), []byte("plain\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gWT.Path, "ok.boolset"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		okHead, err := m.CommitCandidate(ctx, gRepo, gWT.Path, gWT.Branch, gWT.BaseCommit, "capture unaffected files", false)
		if err != nil || okHead == "" || okHead == gWT.BaseCommit {
			t.Fatalf("unaffected files under global core.attributesFile were rejected: head=%q err=%v", okHead, err)
		}

		// Repo .gitattributes overriding the global rule with -filter allows capture cleanly.
		if err := os.WriteFile(filepath.Join(gWT.Path, ".gitattributes"), []byte("*.bin -filter\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gWT.Path, "override.bin"), []byte("raw-allowed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		overrideHead, err := m.CommitCandidate(ctx, gRepo, gWT.Path, gWT.Branch, okHead, "capture repo override", false)
		if err != nil || overrideHead == "" || overrideHead == okHead {
			t.Fatalf("repo .gitattributes -filter override was rejected: head=%q err=%v", overrideHead, err)
		}
	})

	t.Run("tilde global core.attributesFile and default XDG attributes file refuse missing_filter", func(t *testing.T) {
		homeDir := t.TempDir()
		tildeAttrs := filepath.Join(homeDir, "my-gitattributes")
		if err := os.WriteFile(tildeAttrs, []byte("*.bin filter=tildelfs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		tildeCfg := filepath.Join(homeDir, "gitconfig")
		if err := os.WriteFile(tildeCfg, []byte("[core]\n\tattributesFile = ~/my-gitattributes\n[filter \"tildelfs\"]\n\tclean = cat\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", homeDir)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("GIT_CONFIG_GLOBAL", tildeCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		tildeRepo := initRepo(t)
		tildeWT, err := m.Create(ctx, CreateRequest{
			CardID: "filter-tilde-attrs", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: tildeRepo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		origIndex := gitOut(t, tildeWT.Path, "ls-files", "--stage")
		origHead := gitOut(t, tildeWT.Path, "rev-parse", "HEAD")
		if err := os.WriteFile(filepath.Join(tildeWT.Path, "payload.bin"), []byte("raw\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gotHead, gotErr := m.CommitCandidate(ctx, tildeRepo, tildeWT.Path, tildeWT.Branch, tildeWT.BaseCommit, "refuse tilde attr", false)
		if gotErr == nil || gotHead != "" || !strings.Contains(gotErr.Error(), "missing_filter") || !strings.Contains(gotErr.Error(), `filter="tildelfs"`) {
			t.Fatalf("expected missing_filter for tilde core.attributesFile, got head=%q err=%v", gotHead, gotErr)
		}
		if idx := gitOut(t, tildeWT.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("tilde refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, tildeWT.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("tilde refusal moved HEAD: %s -> %s", origHead, curHead)
		}

		// Now test default XDG attributes file when core.attributesFile is unset.
		xdgDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(xdgDir, "git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(xdgDir, "git", "attributes"), []byte("*.bin filter=xdglfs\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		xdgCfg := filepath.Join(xdgDir, "gitconfig")
		if err := os.WriteFile(xdgCfg, []byte("[filter \"xdglfs\"]\n\tclean = cat\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", xdgDir)
		t.Setenv("GIT_CONFIG_GLOBAL", xdgCfg)

		gotHead, gotErr = m.CommitCandidate(ctx, tildeRepo, tildeWT.Path, tildeWT.Branch, tildeWT.BaseCommit, "refuse xdg attr", false)
		if gotErr == nil || gotHead != "" || !strings.Contains(gotErr.Error(), "missing_filter") || !strings.Contains(gotErr.Error(), `filter="xdglfs"`) {
			t.Fatalf("expected missing_filter for XDG default attributes, got head=%q err=%v", gotHead, gotErr)
		}
		if idx := gitOut(t, tildeWT.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("XDG refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, tildeWT.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("XDG refusal moved HEAD: %s -> %s", origHead, curHead)
		}
	})
}

func TestCommitCandidateAllowsProcessFilter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process filter fixture requires POSIX sh")
	}
	ctx := context.Background()
	repo := initRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.bin filter=processonly\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", ".gitattributes")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add process filter attr")

	script := filepath.Join(t.TempDir(), "process-filter.sh")
	scriptBody := "#!/bin/sh\n" +
		"IFS= read -r client || exit 1\n" +
		"[ \"$client\" = '0016git-filter-client' ] || exit 1\n" +
		"IFS= read -r version || exit 1\n" +
		"[ \"$version\" = '000eversion=2' ] || exit 1\n" +
		"flush=$(dd bs=1 count=4 2>/dev/null)\n" +
		"[ \"$flush\" = '0000' ] || exit 1\n" +
		"printf '0016git-filter-server\\n000eversion=2\\n0000'\n" +
		"IFS= read -r capability || exit 1\n" +
		"[ \"$capability\" = '0015capability=clean' ] || exit 1\n" +
		"IFS= read -r capability || exit 1\n" +
		"[ \"$capability\" = '0016capability=smudge' ] || exit 1\n" +
		"IFS= read -r capability || exit 1\n" +
		"[ \"$capability\" = '0015capability=delay' ] || exit 1\n" +
		"flush=$(dd bs=1 count=4 2>/dev/null)\n" +
		"[ \"$flush\" = '0000' ] || exit 1\n" +
		"printf '0015capability=clean\\n0000'\n" +
		"IFS= read -r command || exit 1\n" +
		"[ \"$command\" = '0012command=start' ] || exit 1\n" +
		"flush=$(dd bs=1 count=4 2>/dev/null)\n" +
		"[ \"$flush\" = '0000' ] || exit 1\n" +
		"printf '0012command=start\\n0000'\n" +
		"while IFS= read -r command; do\n" +
		"  [ \"$command\" = '0012command=clean' ] || exit 1\n" +
		"  IFS= read -r pathname || exit 1\n" +
		"  flush=$(dd bs=1 count=4 2>/dev/null)\n" +
		"  [ \"$flush\" = '0000' ] || exit 1\n" +
		"  IFS= read -r content || exit 1\n" +
		"  [ \"${content#????}\" = 'process-payload' ] || exit 1\n" +
		"  flush=$(dd bs=1 count=4 2>/dev/null)\n" +
		"  [ \"$flush\" = '0000' ] || exit 1\n" +
		"  printf '0013status=success\\n0000'\n" +
		"  printf '0014process-payload\\n0000'\n" +
		"done\n"
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "config", "--local", "filter.processonly.process", script)

	m := Git{}
	wt, err := m.Create(ctx, CreateRequest{
		CardID: "process-filter", AttemptID: "a1", ObjectiveID: "obj",
		RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt.Path, "payload.bin"), []byte("process-payload\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture process filter", false)
	if err != nil || head == "" {
		t.Fatalf("process-only filter was rejected: head=%q err=%v", head, err)
	}
	blob, err := exec.Command("git", "-C", wt.Path, "show", head+":payload.bin").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(blob, []byte("process-payload\n")) {
		t.Fatalf("unexpected process-filtered blob: %q", blob)
	}
}

func TestCommitCandidateRefusesUntrackedNestedGitRepo(t *testing.T) {
	ctx := context.Background()
	m := Git{}

	t.Run("untracked nested committed repo", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-1", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "subrepo")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "inner.txt"), []byte("inner data\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "inner.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "nested seed")

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture nested", false)
		if err == nil || head != "" {
			t.Fatalf("expected nested repo refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "nested_git_repo") || !strings.Contains(err.Error(), ".gitmodules") {
			t.Fatalf("expected clear nested_git_repo/.gitmodules error, got: %v", err)
		}
		if staged := gitOut(t, wt.Path, "ls-files", "--stage", "--", "subrepo"); staged != "" {
			t.Fatalf("bare gitlink was staged: %q", staged)
		}
		if got := gitOut(t, wt.Path, "rev-parse", "HEAD"); got != wt.BaseCommit {
			t.Fatalf("HEAD moved on nested repo refusal: %s -> %s", wt.BaseCommit, got)
		}

		t.Run("gitmodules path alias does not declare nested repo", func(t *testing.T) {
			gm := "[submodule \"alias\"]\n\tpath = unused/../subrepo\n\turl = https://example.invalid/alias.git\n"
			if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
				t.Fatal(err)
			}
			origIndex := gitOut(t, wt.Path, "ls-files", "--stage")
			head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse gitmodules path alias", false)
			if err == nil || head != "" || !strings.Contains(err.Error(), "kind=nested_git_repo") {
				t.Fatalf("expected nested_git_repo refusal for .gitmodules path alias, got head=%q err=%v", head, err)
			}
			if got := gitOut(t, wt.Path, "ls-files", "--stage"); got != origIndex {
				t.Fatalf("alias refusal mutated index: want %q, got %q", origIndex, got)
			}
			if got := gitOut(t, wt.Path, "rev-parse", "HEAD"); got != wt.BaseCommit {
				t.Fatalf("alias refusal moved HEAD: %s -> %s", wt.BaseCommit, got)
			}
		})
	})

	t.Run("untracked nested unborn repo deep path", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-2", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "dir", "sub-unborn")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "draft.txt"), []byte("draft\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture unborn nested", false)
		if err == nil || head != "" {
			t.Fatalf("expected unborn nested repo refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "nested_git_repo") {
			t.Fatalf("expected nested_git_repo error, got: %v", err)
		}
	})

	t.Run("pre-staged bare gitlink refused", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-3", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "barelink")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "a.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "inner")
		gitRun(t, wt.Path, "add", "barelink")

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture prestaged gitlink", false)
		if err == nil || head != "" {
			t.Fatalf("expected pre-staged bare gitlink refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "bare_gitlink") || !strings.Contains(err.Error(), ".gitmodules") {
			t.Fatalf("expected bare_gitlink/.gitmodules error, got: %v", err)
		}
	})

	t.Run("ignored gitmodules cannot declare a new gitlink", func(t *testing.T) {
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".gitmodules\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", ".gitignore")
		gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "ignore gitmodules")
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-ignored", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "ignored-sub")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "lib.txt"), []byte("lib\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "lib.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "lib")
		gm := "[submodule \"ignored-sub\"]\n\tpath = ignored-sub\n\turl = https://example.invalid/sub.git\n"
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture ignored declaration", false)
		if err == nil || head != "" {
			t.Fatalf("expected ignored .gitmodules refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "nested_git_repo") || !strings.Contains(err.Error(), ".gitmodules") {
			t.Fatalf("expected nested_git_repo/.gitmodules refusal before staging, got: %v", err)
		}
		if staged := gitOut(t, wt.Path, "ls-files", "--stage", "--", "ignored-sub"); staged != "" {
			t.Fatalf("refusal mutated worktree index with gitlink entry: %q", staged)
		}
		if got := gitOut(t, wt.Path, "rev-parse", "HEAD"); got != wt.BaseCommit {
			t.Fatalf("HEAD moved on ignored .gitmodules refusal: %s -> %s", wt.BaseCommit, got)
		}
	})

	t.Run("declared submodule in gitmodules is allowed", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-4", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "vendor", "sub")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "lib.txt"), []byte("lib\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "lib.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "lib")
		gm := "[submodule \"vendor/sub\"]\n\tpath = vendor/sub\n\turl = https://example.invalid/sub.git\n"
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture declared submodule", false)
		if err != nil || head == "" {
			t.Fatalf("declared submodule was rejected: head=%q err=%v", head, err)
		}
	})

	t.Run("pre-staged submodule with pending new or modified gitmodules is allowed", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-prestaged-valid", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		makeSub := func(rel string) {
			t.Helper()
			dir := filepath.Join(wt.Path, filepath.FromSlash(rel))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			gitRun(t, dir, "init", "-b", "main")
			if err := os.WriteFile(filepath.Join(dir, "lib.txt"), []byte(rel+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gitRun(t, dir, "add", "lib.txt")
			gitRun(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "init "+rel)
		}

		// Case 1: author pre-staged vendor/sub and created an untracked .gitmodules.
		makeSub("vendor/sub")
		gitRun(t, wt.Path, "add", "vendor/sub")
		gm1 := "[submodule \"vendor/sub\"]\n\tpath = vendor/sub\n\turl = https://example.invalid/sub.git\n"
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm1), 0o644); err != nil {
			t.Fatal(err)
		}

		head1, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture prestaged sub with new gitmodules", false)
		if err != nil || head1 == "" || head1 == wt.BaseCommit {
			t.Fatalf("pre-staged submodule with untracked .gitmodules was rejected: head=%q err=%v", head1, err)
		}
		if entry := gitOut(t, wt.Path, "ls-tree", head1, "--", ".gitmodules"); !strings.HasPrefix(entry, "100644 ") {
			t.Fatalf("expected .gitmodules in candidate tree, got %q", entry)
		}
		if entry := gitOut(t, wt.Path, "ls-tree", head1, "--", "vendor/sub"); !strings.HasPrefix(entry, "160000 ") {
			t.Fatalf("expected vendor/sub gitlink in candidate tree, got %q", entry)
		}

		// Case 2: author pre-staged vendor/sub2 and modified tracked .gitmodules without staging it.
		makeSub("vendor/sub2")
		gitRun(t, wt.Path, "add", "vendor/sub2")
		gm2 := gm1 + "[submodule \"vendor/sub2\"]\n\tpath = vendor/sub2\n\turl = https://example.invalid/sub2.git\n"
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm2), 0o644); err != nil {
			t.Fatal(err)
		}

		head2, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, head1, "capture prestaged sub2 with modified gitmodules", false)
		if err != nil || head2 == "" || head2 == head1 {
			t.Fatalf("pre-staged submodule with modified .gitmodules was rejected: head=%q err=%v", head2, err)
		}
		if entry := gitOut(t, wt.Path, "ls-tree", head2, "--", "vendor/sub2"); !strings.HasPrefix(entry, "160000 ") {
			t.Fatalf("expected vendor/sub2 gitlink in candidate tree, got %q", entry)
		}
	})

	t.Run("removing staged valid submodule and gitmodules from worktree succeeds cleanly", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-reverted-staged", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(wt.Path, "vendor", "sub")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "lib.txt"), []byte("lib\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "lib.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "lib")
		gm := "[submodule \"vendor/sub\"]\n\tpath = vendor/sub\n\turl = https://example.invalid/sub.git\n"
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, wt.Path, "add", "vendor/sub", ".gitmodules")

		// Author changes mind and deletes both the staged submodule and .gitmodules from the worktree.
		if err := os.RemoveAll(nested); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(wt.Path, ".gitmodules")); err != nil {
			t.Fatal(err)
		}

		// Capture with no remaining product changes returns empty head and clears both from the index.
		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture reverted submodule", false)
		if err != nil || head != "" {
			t.Fatalf("expected clean no-op capture after removing staged submodule and .gitmodules, got head=%q err=%v", head, err)
		}
		staged := gitOut(t, wt.Path, "ls-files", "--stage")
		if strings.Contains(staged, "160000 ") || strings.Contains(staged, "vendor/sub") || strings.Contains(staged, ".gitmodules") {
			t.Fatalf("final index still contains removed submodule or .gitmodules:\n%s", staged)
		}

		// Repeat with an accompanying product file and verify the product change commits cleanly without any gitlink.
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "lib.txt"), []byte("lib2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "lib.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "lib2")
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, wt.Path, "add", "vendor/sub", ".gitmodules")
		if err := os.RemoveAll(nested); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(wt.Path, ".gitmodules")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt.Path, "product.txt"), []byte("kept\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		head, err = m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture product after removing staged submodule", false)
		if err != nil || head == "" || head == wt.BaseCommit {
			t.Fatalf("expected product capture after removing staged submodule and .gitmodules, got head=%q err=%v", head, err)
		}
		if got := gitOut(t, wt.Path, "diff", "--name-status", wt.BaseCommit, head); got != "A\tproduct.txt" {
			t.Fatalf("unexpected diff paths: %q", got)
		}
		staged = gitOut(t, wt.Path, "ls-files", "--stage")
		if strings.Contains(staged, "160000 ") || strings.Contains(staged, "vendor/sub") || strings.Contains(staged, ".gitmodules") {
			t.Fatalf("final index still contains gitlink or .gitmodules:\n%s", staged)
		}

		// Negative guard: removing only .gitmodules while leaving staged vendor/sub on disk must still refuse.
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "lib.txt"), []byte("lib3\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "lib.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "lib3")
		if err := os.WriteFile(filepath.Join(wt.Path, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, wt.Path, "add", "vendor/sub", ".gitmodules")
		if err := os.Remove(filepath.Join(wt.Path, ".gitmodules")); err != nil {
			t.Fatal(err)
		}
		head2, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, head, "refuse remaining gitlink after deleting only gitmodules", false)
		if err == nil || head2 != "" || !strings.Contains(err.Error(), "bare_gitlink") {
			t.Fatalf("expected bare_gitlink refusal when only .gitmodules was deleted, got head=%q err=%v", head2, err)
		}
		if gmStaged := gitOut(t, wt.Path, "ls-files", "--stage", "--", ".gitmodules"); gmStaged == "" {
			t.Fatalf("pre-stage refusal should not have mutated the index to remove .gitmodules")
		}
	})

	t.Run("symlink or oversized gitmodules in index cannot authorize a gitlink", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-symlink-gm", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Verify loadIndexDeclaredSubmodules ignores 120000 symlink entries without invoking git show.
		symlinkGit := func(args ...string) (string, error) {
			return "120000 0123456789abcdef0123456789abcdef01234567 0\t.gitmodules\x00", nil
		}
		showCalled := false
		failShowCmd := func(cmdCtx context.Context, args ...string) *exec.Cmd {
			showCalled = true
			return optionalGit(cmdCtx, wt.Path, args...)
		}
		subs, err := loadIndexDeclaredSubmodules(ctx, wt.Path, symlinkGit, failShowCmd)
		if err != nil || len(subs) != 0 || showCalled {
			t.Fatalf("loadIndexDeclaredSubmodules did not ignore 120000 symlink: subs=%v err=%v showCalled=%v", subs, err, showCalled)
		}

		// Stage a gitlink and an oversized regular .gitmodules blob in the index and verify bounded rejection.
		nested := filepath.Join(wt.Path, "symsub")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(nested, "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, nested, "add", "a.txt")
		gitRun(t, nested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "inner")
		gitRun(t, wt.Path, "add", "symsub")

		bigCmd := exec.Command("git", "-C", wt.Path, "hash-object", "-w", "--stdin")
		bigCmd.Stdin = strings.NewReader("# " + strings.Repeat("x", maxGitmodulesBytes+128) + "\n")
		bigOut, err := bigCmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		bigOID := strings.TrimSpace(string(bigOut))
		gitRun(t, wt.Path, "update-index", "--add", "--cacheinfo", "100644,"+bigOID+",.gitmodules")
		// Checkout the oversized .gitmodules so it is not listed as deleted in stageNames.
		gitRun(t, wt.Path, "checkout-index", "-f", "--", ".gitmodules")

		idxGit := func(args ...string) (string, error) {
			out, err := optionalGit(ctx, wt.Path, args...).Output()
			return string(out), err
		}
		idxCmd := func(cmdCtx context.Context, args ...string) *exec.Cmd {
			return optionalGit(cmdCtx, wt.Path, args...)
		}
		if _, err := loadIndexDeclaredSubmodules(ctx, wt.Path, idxGit, idxCmd); err == nil || !strings.Contains(err.Error(), ".gitmodules could not be read safely") {
			t.Fatalf("loadIndexDeclaredSubmodules did not enforce byte limit: %v", err)
		}

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture oversized index gitmodules", false)
		if err == nil || head != "" {
			t.Fatalf("expected oversized index .gitmodules refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), ".gitmodules could not be read safely") {
			t.Fatalf("expected bounded .gitmodules error, got: %v", err)
		}
	})

	t.Run("submodule path matching preserves trailing whitespace", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("trailing-space directory names are not valid Win32 paths")
		}

		repo := initRepo(t)
		gm := "[submodule \"vendor\"]\n\tpath = vendor\n\turl = https://example.invalid/vendor.git\n"
		if err := os.WriteFile(filepath.Join(repo, ".gitmodules"), []byte(gm), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", ".gitmodules")
		gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "declare vendor submodule")

		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-trailing-space", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		origIndex := gitOut(t, wt.Path, "ls-files", "--stage")
		origHead := gitOut(t, wt.Path, "rev-parse", "HEAD")

		spaced := filepath.Join(wt.Path, "vendor ")
		if err := os.MkdirAll(spaced, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, spaced, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(spaced, "inner.txt"), []byte("inner\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, spaced, "add", "inner.txt")
		gitRun(t, spaced, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "inner")

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture trailing-space nested repo", false)
		if err == nil || head != "" {
			t.Fatalf("expected trailing-space nested repo refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "nested_git_repo") || !strings.Contains(err.Error(), ".gitmodules") {
			t.Fatalf("expected nested_git_repo/.gitmodules error, got: %v", err)
		}
		if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("refusal moved HEAD: %s -> %s", origHead, curHead)
		}

		// Pre-staging the trailing-space gitlink directly must also be refused against .gitmodules declaring "vendor".
		gitRun(t, wt.Path, "add", "vendor ")
		head, err = m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture prestaged trailing-space gitlink", false)
		if err == nil || head != "" {
			t.Fatalf("expected pre-staged trailing-space gitlink refusal, got head=%q err=%v", head, err)
		}
		if !strings.Contains(err.Error(), "bare_gitlink") || !strings.Contains(err.Error(), ".gitmodules") {
			t.Fatalf("expected bare_gitlink/.gitmodules error, got: %v", err)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("pre-staged refusal moved HEAD: %s -> %s", origHead, curHead)
		}
	})

	t.Run("baseline undeclared gitlink allows nested HEAD updates while refusing new undeclared gitlinks", func(t *testing.T) {
		repo := initRepo(t)
		legacyInRepo := filepath.Join(repo, "vendor", "legacy")
		if err := os.MkdirAll(legacyInRepo, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, legacyInRepo, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(legacyInRepo, "lib.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, legacyInRepo, "add", "lib.txt")
		gitRun(t, legacyInRepo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "v1")
		v1 := gitOut(t, legacyInRepo, "rev-parse", "HEAD")
		gitRun(t, repo, "add", "vendor/legacy")
		gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add baseline undeclared gitlink")

		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-baseline-gitlink", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		legacyInWT := filepath.Join(wt.Path, "vendor", "legacy")
		gitRun(t, wt.Path, "clone", legacyInRepo, legacyInWT)
		if err := os.WriteFile(filepath.Join(legacyInWT, "lib.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, legacyInWT, "add", "lib.txt")
		gitRun(t, legacyInWT, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "v2")
		v2 := gitOut(t, legacyInWT, "rev-parse", "HEAD")
		if v2 == v1 {
			t.Fatal("fixture did not advance nested repo HEAD")
		}

		// Advancing the baseline undeclared gitlink HEAD must capture cleanly.
		head1, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "advance baseline undeclared gitlink", false)
		if err != nil || head1 == "" || head1 == wt.BaseCommit {
			t.Fatalf("baseline undeclared gitlink update was rejected: head=%q err=%v", head1, err)
		}
		if entry := gitOut(t, wt.Path, "ls-tree", head1, "--", "vendor/legacy"); entry != "160000 commit "+v2+"\tvendor/legacy" {
			t.Fatalf("unexpected gitlink entry in captured tree: %q", entry)
		}

		// Introducing a NEW undeclared nested git repo in the same worktree must still be refused
		// without mutating the index or HEAD.
		origIndex := gitOut(t, wt.Path, "ls-files", "--stage")
		origHead := gitOut(t, wt.Path, "rev-parse", "HEAD")
		newNested := filepath.Join(wt.Path, "vendor", "fresh-undeclared")
		if err := os.MkdirAll(newNested, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, newNested, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(newNested, "new.txt"), []byte("new\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, newNested, "add", "new.txt")
		gitRun(t, newNested, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "new")

		badHead, badErr := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse new undeclared gitlink", false)
		if badErr == nil || badHead != "" {
			t.Fatalf("expected refusal for newly introduced undeclared nested repo, got head=%q err=%v", badHead, badErr)
		}
		if !strings.Contains(badErr.Error(), "nested_git_repo") || !strings.Contains(badErr.Error(), ".gitmodules") {
			t.Fatalf("expected nested_git_repo/.gitmodules error, got: %v", badErr)
		}
		if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("new undeclared nested repo refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("new undeclared nested repo refusal moved HEAD: %s -> %s", origHead, curHead)
		}
		if err := os.RemoveAll(newNested); err != nil {
			t.Fatal(err)
		}

		// Replacing a tracked regular file with a newly introduced undeclared nested git repo
		// must also be refused before staging without mutating the index or HEAD.
		if err := os.Remove(filepath.Join(wt.Path, "README")); err != nil {
			t.Fatal(err)
		}
		replaced := filepath.Join(wt.Path, "README")
		if err := os.MkdirAll(replaced, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, replaced, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(replaced, "r.txt"), []byte("r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, replaced, "add", "r.txt")
		gitRun(t, replaced, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "replaced")

		repHead, repErr := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse file replaced by nested repo", false)
		if repErr == nil || repHead != "" {
			t.Fatalf("expected refusal when tracked regular file is replaced by nested repo, got head=%q err=%v", repHead, repErr)
		}
		if !strings.Contains(repErr.Error(), "nested_git_repo") {
			t.Fatalf("expected nested_git_repo refusal before staging, got: %v", repErr)
		}
		if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("file-to-nested-repo refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("file-to-nested-repo refusal moved HEAD: %s -> %s", origHead, curHead)
		}
	})

	t.Run("deleting baseline undeclared gitlink revokes exemption for new nested repo at same path", func(t *testing.T) {
		repo := initRepo(t)
		legacyInRepo := filepath.Join(repo, "vendor", "legacy")
		if err := os.MkdirAll(legacyInRepo, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, legacyInRepo, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(legacyInRepo, "lib.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, legacyInRepo, "add", "lib.txt")
		gitRun(t, legacyInRepo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "v1")
		gitRun(t, repo, "add", "vendor/legacy")
		gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add baseline undeclared gitlink")

		wt, err := m.Create(ctx, CreateRequest{
			CardID: "nested-deleted-baseline-gitlink", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Stage the deletion while base and HEAD still contain the gitlink.
		gitRun(t, wt.Path, "rm", "-f", "vendor/legacy")
		if err := os.RemoveAll(filepath.Join(wt.Path, "vendor", "legacy")); err != nil {
			t.Fatal(err)
		}
		origIndex := gitOut(t, wt.Path, "ls-files", "--stage")
		if strings.Contains(origIndex, "vendor/legacy") {
			t.Fatalf("expected vendor/legacy removed from index, got:\n%s", origIndex)
		}

		// Create an independent untracked nested repo at the same path.
		recreated := filepath.Join(wt.Path, "vendor", "legacy")
		if err := os.MkdirAll(recreated, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, recreated, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(recreated, "fresh.txt"), []byte("fresh independent repo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, recreated, "add", "fresh.txt")
		gitRun(t, recreated, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fresh")

		t.Run("staged deletion", func(t *testing.T) {
			head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse recreated nested repo after staged deletion", false)
			if err == nil || head != "" || !strings.Contains(err.Error(), "kind=nested_git_repo") {
				t.Errorf("expected nested_git_repo refusal after staged deletion, got head=%q err=%v", head, err)
			}
			if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != origIndex {
				t.Errorf("refusal changed index: want %q, got %q", origIndex, idx)
			}
			if got := gitOut(t, wt.Path, "diff", "--cached", "--name-status"); got != "D\tvendor/legacy" {
				t.Errorf("expected staged deletion to remain, got %q", got)
			}
			if got := gitOut(t, wt.Path, "rev-parse", "HEAD"); got != wt.BaseCommit {
				t.Errorf("refusal moved HEAD: %s -> %s", wt.BaseCommit, got)
			}
		})
		if t.Failed() {
			return
		}

		gitRun(t, wt.Path, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "delete legacy gitlink")
		origHead := gitOut(t, wt.Path, "rev-parse", "HEAD")
		if origHead == wt.BaseCommit {
			t.Fatal("author deletion commit did not advance HEAD")
		}

		gotHead, gotErr := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse recreated nested repo after deletion", false)
		if gotErr == nil || gotHead != "" {
			t.Fatalf("expected refusal for untracked nested repo recreated at deleted baseline gitlink path, got head=%q err=%v", gotHead, gotErr)
		}
		if !strings.Contains(gotErr.Error(), "nested_git_repo") || !strings.Contains(gotErr.Error(), ".gitmodules") {
			t.Fatalf("expected nested_git_repo/.gitmodules refusal, got: %v", gotErr)
		}
		if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != origIndex {
			t.Fatalf("refusal mutated index:\nwant:\n%s\ngot:\n%s", origIndex, idx)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("refusal moved HEAD: %s -> %s", origHead, curHead)
		}

		// Pre-staging the recreated nested repo must also be refused without moving HEAD.
		gitRun(t, wt.Path, "add", "vendor/legacy")
		stagedIndex := gitOut(t, wt.Path, "ls-files", "--stage")
		gotHead, gotErr = m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "refuse pre-staged recreated gitlink", false)
		if gotErr == nil || gotHead != "" {
			t.Fatalf("expected refusal for pre-staged recreated gitlink, got head=%q err=%v", gotHead, gotErr)
		}
		if !strings.Contains(gotErr.Error(), "bare_gitlink") || !strings.Contains(gotErr.Error(), ".gitmodules") {
			t.Fatalf("expected bare_gitlink/.gitmodules refusal, got: %v", gotErr)
		}
		if idx := gitOut(t, wt.Path, "ls-files", "--stage"); idx != stagedIndex {
			t.Fatalf("pre-staged refusal mutated index:\nwant:\n%s\ngot:\n%s", stagedIndex, idx)
		}
		if curHead := gitOut(t, wt.Path, "rev-parse", "HEAD"); curHead != origHead {
			t.Fatalf("pre-staged refusal moved HEAD: %s -> %s", origHead, curHead)
		}

		// Removing the recreated nested repo allows capturing the author's deletion commit cleanly.
		gitRun(t, wt.Path, "rm", "--cached", "-f", "vendor/legacy")
		if err := os.RemoveAll(recreated); err != nil {
			t.Fatal(err)
		}
		okHead, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "capture deletion cleanly", false)
		if err != nil || okHead != origHead {
			t.Fatalf("expected clean capture of author deletion commit %s, got head=%q err=%v", origHead, okHead, err)
		}
		if entry := gitOut(t, wt.Path, "ls-tree", okHead, "--", "vendor/legacy"); entry != "" {
			t.Fatalf("expected vendor/legacy to remain deleted in candidate tree, got %q", entry)
		}
	})
}

func TestCommitCandidateAddFailureCapturesBoundedRedactedStderr(t *testing.T) {
	ctx := context.Background()
	m := Git{}

	t.Run("git add index lock stderr captured", func(t *testing.T) {
		repo := initRepo(t)
		wt, err := m.Create(ctx, CreateRequest{
			CardID: "stderr-lock", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt.Path, "change.txt"), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitDir := gitOut(t, wt.Path, "rev-parse", "--absolute-git-dir")
		lockPath := filepath.Join(gitDir, "index.lock")
		if err := os.WriteFile(lockPath, []byte("locked"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(lockPath) })

		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "should fail add", false)
		if err == nil || head != "" {
			t.Fatalf("expected git add failure, got head=%q err=%v", head, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, `command="git add"`) {
			t.Fatalf("expected git add command in error, got: %q", msg)
		}
		if !strings.Contains(msg, "stderr=") || !strings.Contains(msg, "index.lock") {
			t.Fatalf("expected diagnostic stderr mentioning index.lock, got: %q", msg)
		}
		if strings.Contains(msg, "\n") || len(msg) > 1024 {
			t.Fatalf("expected single bounded error line, got len=%d: %q", len(msg), msg)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Fatalf("expected underlying ExitError to be preserved: %v", err)
		}
	})

	t.Run("git add safecrlf failure preserves global setting and stderr", func(t *testing.T) {
		repo := initRepo(t)
		globalCfg := filepath.Join(t.TempDir(), "gitconfig")
		if err := os.WriteFile(globalCfg, []byte("[core]\n\tautocrlf = true\n\tsafecrlf = true\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

		wt, err := m.Create(ctx, CreateRequest{
			CardID: "stderr-safecrlf", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Pure LF file under core.autocrlf=true + core.safecrlf=true fails git add.
		if err := os.WriteFile(filepath.Join(wt.Path, "lf-only.txt"), []byte("a\nb\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "should fail safecrlf", false)
		if err == nil || head != "" {
			t.Fatalf("expected safecrlf git add failure, got head=%q err=%v", head, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, `command="git add"`) || !strings.Contains(msg, "CRLF") {
			t.Fatalf("expected git add CRLF diagnostic stderr, got: %q", msg)
		}
		if strings.Contains(msg, "\n") || len(msg) > 1024 {
			t.Fatalf("expected bounded single-line error, got len=%d: %q", len(msg), msg)
		}
	})

	t.Run("git add noisy stderr is bounded and redacted", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("shell-based local clean filter fixture requires POSIX sh")
		}
		repo := initRepo(t)
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.fail filter=noisyfail\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", ".gitattributes")
		gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "add noisyfail attr")
		// Define clean filter in repo-local config so isolated capture runs it and observes its failure stderr.
		script := filepath.Join(t.TempDir(), "fail.sh")
		scriptBody := "#!/bin/sh\necho 'filter-boom unkeyedSyntheticCredential-71f39a private-file-contents-orchid-914 https://alice:supersecretpass@example.com/org/repo.git Authorization: Bearer syntheticBearerToken12345 token=rawSecretValue999' >&2\ni=0\nwhile [ $i -lt 200 ]; do\n  echo 'noise-line-0123456789abcdefghijklmnopqrstuvwxyz' >&2\n  i=$((i+1))\ndone\nexit 1\n"
		if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "config", "--local", "filter.noisyfail.clean", script)
		gitRun(t, repo, "config", "--local", "filter.noisyfail.required", "true")

		wt, err := m.Create(ctx, CreateRequest{
			CardID: "stderr-noisy", AttemptID: "a1", ObjectiveID: "obj",
			RepoPath: repo, WorktreeRoot: t.TempDir(), IntegrationBranch: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt.Path, "boom.fail"), []byte("trigger\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		head, err := m.CommitCandidate(ctx, repo, wt.Path, wt.Branch, wt.BaseCommit, "should fail filter", false)
		if err == nil || head != "" {
			t.Fatalf("expected filter failure, got head=%q err=%v", head, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, `command="git add"`) || !strings.Contains(msg, "Git command failed") {
			t.Fatalf("expected fixed Git failure diagnostic, got: %q", msg)
		}
		for _, leaked := range []string{
			"filter-boom", "unkeyedSyntheticCredential-71f39a", "private-file-contents-orchid-914",
			"supersecretpass", "syntheticBearerToken12345", "rawSecretValue999",
		} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("sensitive stderr content %q leaked in error: %q", leaked, msg)
			}
		}
		if !strings.Contains(msg, "...") {
			t.Fatalf("expected bounded diagnostic truncation marker in error: %q", msg)
		}
		if strings.Contains(msg, "\n") || len(msg) > 1024 {
			t.Fatalf("expected bounded single-line error, got len=%d: %q", len(msg), msg)
		}
	})

	t.Run("redactBoundedStderr only returns fixed public diagnostics", func(t *testing.T) {
		raw := []byte("unkeyedSyntheticCredential-71f39a private-file-contents-orchid-914 " +
			"https://user:pw123@host.example/x.git token=secret999 ghp_1234567890abcdef1234567890\n" +
			strings.Repeat("x", 1000) + "\nusage: git add [<options>]\n")
		if got := redactBoundedStderr(raw, false); got != "Git command failed" {
			t.Fatalf("unrecognized stderr did not map to a fixed diagnostic: %q", got)
		}
		got := redactBoundedStderr([]byte("error: external filter failed: unkeyedSyntheticCredential-71f39a"), true)
		if got != "external filter failed..." {
			t.Fatalf("unexpected fixed diagnostic: %q", got)
		}
		if strings.Contains(got, "unkeyedSyntheticCredential") || len(got) > maxRenderedStderrBytes {
			t.Fatalf("diagnostic leaked content or exceeded its bound: %q", got)
		}
	})
}
