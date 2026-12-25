package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCX12ARC2DevStepCancelUsesWriteSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, base, head := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	card := f.card(model.Card{ID: "dev-arc2", Status: model.CardHarvesting})
	attempt := f.attempt(card, 0, model.OutcomePassed, "", "")
	attempt.Worktree = repo
	attempt.BaseCommit = base
	attempt.HeadCommit = head
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	worker, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	probe := t.TempDir()
	started := filepath.Join(probe, "started")
	release := filepath.Join(probe, "release")
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\n: > \"$CARDEX_TEST_GIT_STARTED\"\nwhile [ ! -f \"$CARDEX_TEST_GIT_RELEASE\" ]; do sleep 0.01; done\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_GIT_STARTED", started)
	t.Setenv("CARDEX_TEST_GIT_RELEASE", release)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() { _ = os.WriteFile(release, nil, 0o644) }()

	devDone := make(chan error, 1)
	go func() {
		ctx := WithStore(WithHome(context.Background(), f.home), worker)
		devDone <- DevStep(ctx, f.obj.ID)
	}()
	if !cx12WaitForFile(started, 5*time.Second) {
		t.Fatal("devStep did not reach attempt diff")
	}
	canceled := card
	canceled.Status = model.CardCanceled
	if err := f.db.UpdateCard(f.ctx, &canceled); err != nil {
		t.Fatalf("operator cancel: %v", err)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-devDone:
		if err != nil {
			t.Fatalf("devStep after concurrent cancel: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("devStep did not finish after Git was released")
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardCanceled {
		t.Fatalf("canceled card resurrected: %+v", got)
	}
}

func TestCX12ARC2DevStepConcurrentCancelNoBusySnapshot(t *testing.T) {
	f := newFx(t, model.ModeManual)
	card := f.card(model.Card{ID: "dev-arc2-wal", Status: model.CardHarvesting})
	f.attempt(card, 0, model.OutcomePassed, "", "")

	worker, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Close() })

	locked := make(chan struct{})
	release := make(chan struct{})
	cancelDone := make(chan error, 1)
	go func() {
		cancelDone <- f.db.WithWriteTx(f.ctx, func(tx context.Context) error {
			close(locked)
			<-release
			canceled := card
			canceled.Status = model.CardCanceled
			return f.db.UpdateCard(tx, &canceled)
		})
	}()
	<-locked

	devDone := make(chan error, 1)
	go func() {
		ctx := WithStore(WithHome(context.Background(), f.home), worker)
		devDone <- DevStep(ctx, f.obj.ID)
	}()
	// Give DevStep time to reach BEGIN IMMEDIATE while the operator cancel holds the writer.
	time.Sleep(50 * time.Millisecond)
	close(release)

	if err := <-cancelDone; err != nil {
		t.Fatalf("operator cancel tx: %v", err)
	}
	if err := <-devDone; err != nil {
		t.Fatalf("devStep under WAL contention: %v", err)
	}
	got, err := f.db.GetCard(f.ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardCanceled {
		t.Fatalf("canceled card resurrected under WAL contention: %+v", got)
	}
}

type orderNotifier struct {
	mu    sync.Mutex
	order *[]string
	fail  error
}

func (n *orderNotifier) Deliver(_ context.Context, notice Notice) error {
	n.mu.Lock()
	*n.order = append(*n.order, "notice:"+notice.QuestionID)
	n.mu.Unlock()
	if notice.QuestionID == "budget-arc3" {
		return n.fail
	}
	return nil
}

func TestCX12ARC3NoticeFailureStillEvaluatesCompletion(t *testing.T) {
	f := newFx(t, model.ModeManual)
	f.card(model.Card{ID: "dev-arc3", Status: model.CardDone})
	raw, err := json.Marshal(map[string]string{
		"kind":      "budget_reminder",
		"text":      "soft budget reminder",
		"origin":    f.obj.Origin,
		"objective": f.obj.ID,
		"episode":   "ep-arc3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "notice:budget-arc3",
		Type:   "notice_due",
		Data:   raw,
	}); err != nil {
		t.Fatal(err)
	}
	var order []string
	notifier := &orderNotifier{order: &order, fail: errors.New("notice down")}
	acceptanceCalls := 0
	ctx := WithObjectiveAcceptance(
		WithNotifier(WithStore(WithHome(f.ctx, f.home), f.db), notifier),
		func(context.Context, string, string, []string, string) (bool, error) {
			acceptanceCalls++
			notifier.mu.Lock()
			order = append(order, "acceptance")
			notifier.mu.Unlock()
			return true, nil
		},
	)
	err = DevStep(ctx, f.obj.ID)
	if err == nil || !strings.Contains(err.Error(), "notice down") || !strings.Contains(err.Error(), "budget-arc3") {
		t.Fatalf("notice error = %v", err)
	}
	if acceptanceCalls != 1 {
		t.Fatalf("objective acceptance calls = %d, want 1", acceptanceCalls)
	}
	if len(order) < 2 || order[0] != "notice:budget-arc3" || order[1] != "acceptance" {
		t.Fatalf("expected failing pre-completion notice before acceptance, got order=%v", order)
	}
	if got := f.objective().Status; got != model.ObjectiveDoneCandidate {
		t.Fatalf("objective status = %s, want done_candidate", got)
	}
}

func TestCX12ARC4DisposeComputesDiffBeforeWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, base, head := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	card := f.card(model.Card{ID: "dev-arc4", Status: model.CardRunning})
	exit := 0
	attempt := model.Attempt{ID: "attempt-arc4", Card: card.ID, Worktree: repo, BaseCommit: base, HeadCommit: head, Exit: &exit, EndedAt: time.Now().UTC()}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "git-called")
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\n: > \"$CARDEX_TEST_GIT_CALLED\"\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_GIT_CALLED", marker)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	blocker, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- blocker.WithWriteTx(context.Background(), func(context.Context) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	var releaseOnce sync.Once
	releaseLock := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseLock()

	disposeDone := make(chan error, 1)
	go func() {
		ctx := WithStore(WithAttempt(WithHome(context.Background(), f.home), attempt.ID), f.db)
		disposeDone <- Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed})
	}()
	called := cx12WaitForFile(marker, 5*time.Second)
	releaseLock()
	if err := <-disposeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("Git diff did not run while another store held the SQLite writer")
	}
}

func TestCX12ARC4DisposeIncrementalAdmissionBeforeWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(`{"incremental_review_admission":"on"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, base, head := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	card := f.card(model.Card{ID: "dev-arc4-inc", Status: model.CardRunning})
	exit := 0
	attempt := model.Attempt{ID: "attempt-arc4-inc", Card: card.ID, Worktree: repo, BaseCommit: base, HeadCommit: head, Exit: &exit, EndedAt: time.Now().UTC()}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	probe := t.TempDir()
	admissionCalled := filepath.Join(probe, "admission-git")
	lockReleased := filepath.Join(probe, "lock-released")
	postLockGit := filepath.Join(probe, "post-lock-git")
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
if [ -f "$CARDEX_TEST_LOCK_RELEASED" ]; then
  printf '%%s\n' "$*" >> "$CARDEX_TEST_POST_LOCK_GIT"
fi
case "$*" in
  *"--no-ext-diff"*) : > "$CARDEX_TEST_ADMISSION_GIT" ;;
esac
exec %q "$@"
`, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_ADMISSION_GIT", admissionCalled)
	t.Setenv("CARDEX_TEST_LOCK_RELEASED", lockReleased)
	t.Setenv("CARDEX_TEST_POST_LOCK_GIT", postLockGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	blocker, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- blocker.WithWriteTx(context.Background(), func(context.Context) error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	var releaseOnce sync.Once
	releaseLock := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseLock()

	disposeDone := make(chan error, 1)
	go func() {
		ctx := WithStore(WithAttempt(WithHome(context.Background(), f.home), attempt.ID), f.db)
		disposeDone <- Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed})
	}()
	called := cx12WaitForFile(admissionCalled, 5*time.Second)
	if err := os.WriteFile(lockReleased, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	releaseLock()
	if err := <-disposeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("incremental review admission Git did not run while another store held the SQLite writer")
	}
	if post, err := os.ReadFile(postLockGit); err == nil && len(post) > 0 {
		t.Fatalf("Git ran inside Dispose write tx after writer lock released: %s", post)
	}
}

func TestCX12ARC4PreparedAttemptDiffRechecksHead(t *testing.T) {
	card := model.Card{ID: "dev", Status: model.CardRunning}
	attempt := model.Attempt{ID: "attempt", Card: card.ID, BaseCommit: "base", HeadCommit: "new-head"}
	stat := &diffStat{Files: 1, Lines: 2}
	st := step{
		snap: &snap{cards: []model.Card{card}},
		diffs: map[string]preparedAttemptDiff{
			attempt.ID: {base: "base", head: "old-head", status: card.Status, stat: stat},
		},
	}
	if got := st.reviewAttemptDiff(attempt); got != nil {
		t.Fatalf("changed head reused diff: %+v", got)
	}
	attempt.HeadCommit = "old-head"
	if got := st.reviewAttemptDiff(attempt); got != stat {
		t.Fatalf("matching head lost prepared diff: %+v", got)
	}
}

func cx12Repo(t *testing.T) (string, string, string) {
	t.Helper()
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a.go")
	run("commit", "-m", "base")
	base := run("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n\nfunc A() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("commit", "-am", "head")
	return repo, base, run("rev-parse", "HEAD")
}

func cx12UseRepo(t *testing.T, f *fx, repo string) {
	t.Helper()
	project, err := f.db.GetProject(f.ctx, f.obj.Project)
	if err != nil {
		t.Fatal(err)
	}
	project.RepoPath = repo
	if err := f.db.UpdateProject(f.ctx, &project); err != nil {
		t.Fatal(err)
	}
}

func cx12WaitForFile(path string, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
