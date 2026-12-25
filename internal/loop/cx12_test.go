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
	t.Setenv("GOCACHE", t.TempDir())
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
	t.Setenv("GOCACHE", t.TempDir())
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
	t.Setenv("GOCACHE", t.TempDir())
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
	t.Setenv("GOCACHE", t.TempDir())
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
	t.Setenv("GOCACHE", t.TempDir())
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
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv("CARDEX_HOME", t.TempDir())
	card := model.Card{ID: "dev", Status: model.CardRunning}
	attempt := model.Attempt{ID: "attempt", Card: card.ID, BaseCommit: "base", HeadCommit: "new-head"}
	stat := &diffStat{Files: 1, Lines: 2}
	st := step{
		snap: &snap{cards: []model.Card{card}},
		diffs: map[string]preparedAttemptDiff{
			attempt.ID: {base: "base", head: "old-head", stat: stat},
		},
	}
	if got, err := st.reviewAttemptDiff(attempt); got != nil || !errors.Is(err, errPreparedAttemptDiffStale) {
		t.Fatalf("changed head diff = (%+v, %v), want stale retry", got, err)
	}
	attempt.HeadCommit = "old-head"
	if got, err := st.reviewAttemptDiff(attempt); err != nil || got != stat {
		t.Fatalf("matching head diff = (%+v, %v), want prepared diff", got, err)
	}
	st.snap.putCard(model.Card{ID: "dev", Status: model.CardCanceled})
	if got, err := st.reviewAttemptDiff(attempt); got != nil || !errors.Is(err, errPreparedAttemptDiffStale) {
		t.Fatalf("canceled card diff = (%+v, %v), want stale retry", got, err)
	}
	attempt.HeadCommit = ""
	if got, err := st.reviewAttemptDiff(attempt); got != nil || err != nil {
		t.Fatalf("empty head diff = (%+v, %v), want unavailable without retry", got, err)
	}
}

func TestCX12ARC4AutoDepReviewCandidateProbeOutsideWriter(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, _, head := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	cx12Git(t, repo, "update-ref", "refs/heads/cardex/"+f.obj.ID+"/c/dev", head)

	dev := f.card(model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing})
	rev := f.card(model.Card{
		ID:     "auto-rev",
		Kind:   model.KindReview,
		Tier:   model.TierT2,
		Status: model.CardHarvesting,
		Deps:   []string{dev.ID},
	})
	revWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(revWT, ".cardex-result.md"), []byte("## 结论\nok\n\n## 复核结论\npass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := f.attempt(rev, 0, model.OutcomePassed, "", "")
	attempt.Worktree = revWT
	attempt.BaseCommit = head
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	pinRaw, err := json.Marshal(map[string]any{"subject": dev.ID, "standalone": false})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "attempt:" + attempt.ID,
		Type:   "review_subject_pinned",
		Data:   pinRaw,
	}); err != nil {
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
		t.Fatal("devStep did not reach auto-dep review candidate Git probe")
	}

	writeDone := make(chan error, 1)
	go func() {
		wctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		writeDone <- f.db.WithWriteTx(wctx, func(tx context.Context) error {
			return f.db.AppendEvent(tx, &model.Event{
				Entity: "objective:" + f.obj.ID,
				Type:   "cx12_concurrent_write_probe",
				Data:   []byte(`{}`),
			})
		})
	}()
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("other SQLite connection blocked while auto-dep review Git probe paused: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("other SQLite connection timed out waiting for write lock during auto-dep review Git probe")
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-devDone:
		if err != nil {
			t.Fatalf("devStep after releasing review candidate Git probe: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("devStep did not finish after releasing review candidate Git probe")
	}

	gotDev, err := f.db.GetCard(f.ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardMergeQueued {
		t.Fatalf("dev status = %s, want merge_queued", gotDev.Status)
	}
	gotRev, err := f.db.GetCard(f.ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardDone {
		t.Fatalf("review status = %s, want done", gotRev.Status)
	}
}

func TestCX12ARC4AutoDepReviewCandidateRechecksCoordinates(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, base, head1 := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	cx12Git(t, repo, "update-ref", "refs/heads/cardex/"+f.obj.ID+"/c/dev", head1)

	dev := f.card(model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing})
	devA0 := f.attempt(dev, 0, model.OutcomePassed, "", "")
	devA0.Worktree = repo
	devA0.BaseCommit = base
	devA0.HeadCommit = head1
	if err := f.db.UpdateAttempt(f.ctx, &devA0); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + devA0.ID, Type: "dev_disposed", Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	rev := f.card(model.Card{
		ID:     "auto-rev",
		Kind:   model.KindReview,
		Tier:   model.TierT2,
		Status: model.CardHarvesting,
		Deps:   []string{dev.ID},
	})
	revWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(revWT, ".cardex-result.md"), []byte("## 结论\nok\n\n## 复核结论\npass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := f.attempt(rev, 0, model.OutcomePassed, "", "")
	attempt.Worktree = revWT
	attempt.BaseCommit = head1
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
		t.Fatal("devStep did not reach auto-dep review candidate Git probe")
	}

	// While the first probe is paused, advance the candidate to head2 and record a new attempt.
	// Call realGit directly because PATH currently points at the paused git wrapper.
	cx12GitBin(t, realGit, repo, "commit", "--allow-empty", "-m", "head2")
	head2 := cx12GitBin(t, realGit, repo, "rev-parse", "HEAD")
	cx12GitBin(t, realGit, repo, "update-ref", "refs/heads/cardex/"+f.obj.ID+"/c/dev", head2)
	devA1 := f.attempt(dev, 1, model.OutcomePassed, "", "")
	devA1.Worktree = repo
	devA1.BaseCommit = head1
	devA1.HeadCommit = head2
	if err := f.db.UpdateAttempt(f.ctx, &devA1); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + devA1.ID, Type: "dev_disposed", Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-devDone:
		if err != nil {
			t.Fatalf("devStep after candidate advance: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("devStep did not finish after candidate advance")
	}

	gotDev, err := f.db.GetCard(f.ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardReviewing {
		t.Fatalf("dev status = %s, want reviewing (stale pass must not enqueue merge)", gotDev.Status)
	}
	gotRev, err := f.db.GetCard(f.ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardReady {
		t.Fatalf("review status = %s, want ready (requeued on mismatch)", gotRev.Status)
	}
}

func TestCX12ARC4AutoDepReviewCandidateRechecksBranchHead(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, _, head1 := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	cx12Git(t, repo, "update-ref", "refs/heads/cardex/"+f.obj.ID+"/c/dev", head1)

	dev := f.card(model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing})
	rev := f.card(model.Card{
		ID: "auto-rev", Kind: model.KindReview, Tier: model.TierT2,
		Status: model.CardHarvesting, Deps: []string{dev.ID},
	})
	revWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(revWT, ".cardex-result.md"), []byte("## 结论\nok\n\n## 复核结论\npass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	attempt := f.attempt(rev, 0, model.OutcomePassed, "", "")
	attempt.Worktree = revWT
	attempt.BaseCommit = head1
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
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"refs/heads/cardex/"*)
    if [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; then
      out="$CARDEX_TEST_GIT_PROBE/out.$$"
      %q "$@" > "$out"
      status=$?
      : > "$CARDEX_TEST_GIT_STARTED"
      while [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; do sleep 0.01; done
      cat "$out"
      rm -f "$out"
      exit "$status"
    fi
    ;;
esac
exec %q "$@"
`, realGit, realGit)
	t.Setenv("CARDEX_TEST_GIT_PROBE", probe)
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
		t.Fatal("devStep did not reach auto-dep review candidate Git probe")
	}
	cx12GitBin(t, realGit, repo, "commit", "--allow-empty", "-m", "head2")
	head2 := cx12GitBin(t, realGit, repo, "rev-parse", "HEAD")
	cx12GitBin(t, realGit, repo, "update-ref", "refs/heads/cardex/"+f.obj.ID+"/c/dev", head2)
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-devDone:
		if err != nil {
			t.Fatalf("devStep after candidate branch advance: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("devStep did not finish after candidate branch advance")
	}

	gotDev, err := f.db.GetCard(f.ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardReviewing {
		t.Fatalf("dev status = %s, want reviewing (stale pass must not enqueue merge)", gotDev.Status)
	}
	gotRev, err := f.db.GetCard(f.ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardReady {
		t.Fatalf("review status = %s, want ready (requeued on mismatch)", gotRev.Status)
	}
}

func TestCX12ARC4DisposeRepreparesChangedAttemptDiff(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	f := newFx(t, model.ModeManual)
	repo, base, head1 := cx12Repo(t)
	cx12UseRepo(t, f, repo)
	card := f.card(model.Card{ID: "dev-reprepare", Status: model.CardRunning})
	exit := 0
	attempt := model.Attempt{
		ID: "attempt-reprepare", Card: card.ID, Worktree: repo,
		BaseCommit: base, HeadCommit: head1, Exit: &exit, EndedAt: time.Now().UTC(),
	}
	if err := f.db.CreateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	probe := t.TempDir()
	started := filepath.Join(probe, "started")
	release := filepath.Join(probe, "release")
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"diff --numstat"*)
    if [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; then
      out="$CARDEX_TEST_GIT_STARTED.$$"
      %q "$@" > "$out"
      status=$?
      : > "$CARDEX_TEST_GIT_STARTED"
      while [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; do sleep 0.01; done
      cat "$out"
      rm -f "$out"
      exit "$status"
    fi
    ;;
esac
exec %q "$@"
`, realGit, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_GIT_STARTED", started)
	t.Setenv("CARDEX_TEST_GIT_RELEASE", release)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	defer func() { _ = os.WriteFile(release, nil, 0o644) }()

	disposeDone := make(chan error, 1)
	go func() {
		ctx := WithStore(WithAttempt(WithHome(context.Background(), f.home), attempt.ID), f.db)
		disposeDone <- Dispose(ctx, &card, harvest.Result{Outcome: model.OutcomePassed})
	}()
	if !cx12WaitForFile(started, 5*time.Second) {
		t.Fatal("Dispose did not reach attempt diff")
	}
	if err := os.WriteFile(filepath.Join(repo, "a.go"), []byte("package a\n\nfunc A() {}\n\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cx12GitBin(t, realGit, repo, "commit", "-am", "head2")
	attempt.HeadCommit = cx12GitBin(t, realGit, repo, "rev-parse", "HEAD")
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-disposeDone:
		if err != nil {
			t.Fatalf("Dispose after attempt head advance: %v", err)
		}
	case <-time.After(25 * time.Second):
		t.Fatal("Dispose did not finish after attempt head advance")
	}

	review := readyReview(t, f, card.ID)
	if review.Tier != model.TierT3 {
		t.Fatalf("review tier = %s, want T3 from the new small diff", review.Tier)
	}
	events, err := f.db.ListEvents(f.ctx, "attempt:"+attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	disposed := 0
	for _, event := range events {
		if event.Type == "dev_disposed" {
			disposed++
		}
	}
	if disposed != 1 {
		t.Fatalf("dev_disposed events = %d, want 1", disposed)
	}
}

func TestCX12TargetedReviewForPromotedCheckAndExpiredBackoff(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	t.Run("promoted check keeps targeted review", func(t *testing.T) {
		scene := newAdmissionScene(t, admissionSceneOpt{
			config:  `{"incremental_review_admission":"on"}`,
			verdict: "rework",
		})
		dev, err := scene.f.db.GetCard(scene.f.ctx, "dev")
		if err != nil {
			t.Fatal(err)
		}
		dev.Review = string(model.ReviewCheck)
		if err := scene.f.db.UpdateCard(scene.f.ctx, &dev); err != nil {
			t.Fatal(err)
		}
		prior, err := scene.f.db.GetCard(scene.f.ctx, "rev")
		if err != nil {
			t.Fatal(err)
		}
		prior.Review = string(model.ReviewFull)
		prior.Tier = model.TierT2
		if err := scene.f.db.UpdateCard(scene.f.ctx, &prior); err != nil {
			t.Fatal(err)
		}

		scene.step(t)

		mode, reason := scene.admission(t)
		if mode != reviewAdmissionIncremental || reason != admissionReasonIncremental {
			t.Fatalf("promoted check admission = (%q, %q), want (%q, %q)", mode, reason, reviewAdmissionIncremental, admissionReasonIncremental)
		}
		review := readyReview(t, scene.f, "dev")
		if review.Review != string(model.ReviewFull) {
			t.Fatalf("review mode = %q, want %q", review.Review, model.ReviewFull)
		}
		if !strings.Contains(review.Body, "复核范围：定向") {
			t.Fatalf("review body missing targeted admission block:\n%s", review.Body)
		}
	})

	t.Run("expired backoff keeps small diff and targeted review", func(t *testing.T) {
		scene := newAdmissionScene(t, admissionSceneOpt{
			config:  `{"incremental_review_admission":"on"}`,
			verdict: "rework",
		})
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		dev, err := scene.f.db.GetCard(scene.f.ctx, "dev")
		if err != nil {
			t.Fatal(err)
		}
		dev.Status = model.CardWaiting
		dev.WaitReason = "backoff:" + now.Add(-time.Minute).Format(time.RFC3339Nano)
		if err := scene.f.db.UpdateCard(scene.f.ctx, &dev); err != nil {
			t.Fatal(err)
		}
		prior, err := scene.f.db.GetCard(scene.f.ctx, "rev")
		if err != nil {
			t.Fatal(err)
		}
		prior.Review = string(model.ReviewFull)
		prior.Tier = model.TierT3
		if err := scene.f.db.UpdateCard(scene.f.ctx, &prior); err != nil {
			t.Fatal(err)
		}

		ctx := WithClock(WithStore(WithHome(scene.f.ctx, scene.f.home), scene.f.db), now)
		if err := DevStep(ctx, scene.f.obj.ID); err != nil {
			t.Fatalf("DevStep with expired backoff: %v", err)
		}

		mode, reason := scene.admission(t)
		if mode != reviewAdmissionIncremental || reason != admissionReasonIncremental {
			t.Fatalf("expired backoff admission = (%q, %q), want (%q, %q)", mode, reason, reviewAdmissionIncremental, admissionReasonIncremental)
		}
		review := readyReview(t, scene.f, "dev")
		if review.Tier != model.TierT3 {
			t.Fatalf("expired backoff review tier = %s, want T3 (must not drop diff to T1)", review.Tier)
		}
		if !strings.Contains(review.Body, "复核范围：定向") {
			t.Fatalf("review body missing targeted admission block:\n%s", review.Body)
		}
	})
}

func TestCX12ARC4ReviewFinishesBeforeDevelopmentDisposition(t *testing.T) {
	for _, mode := range []model.ReviewMode{model.ReviewFull, model.ReviewCheck, model.ReviewOff} {
		t.Run(string(mode), func(t *testing.T) {
			t.Setenv("GOCACHE", t.TempDir())
			scene := newAdmissionScene(t, admissionSceneOpt{
				config: `{"incremental_review_admission":"on"}`, verdict: "rework",
			})
			f := scene.f
			dev := cx12UpdateCard(t, f, "dev", func(card *model.Card) { card.Review = string(mode) })
			rev := cx12UpdateCard(t, f, "rev", func(card *model.Card) {
				card.Status = model.CardHarvesting
				card.Tier = model.TierT3
				card.Review = string(model.ReviewFull)
			})
			attempt := f.attempt(rev, 0, model.OutcomePassed, "", "")
			attempt.BaseCommit = scene.previous
			attempt.Worktree = writeResult(t, "## 复核结论\nrework\nfix the note\n")
			if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
				t.Fatal(err)
			}

			cx12WhileDiffBlocked(t, f, func(ctx context.Context) error {
				return DevStep(ctx, f.obj.ID)
			}, func(writer *store.Store) error {
				return writer.WithWriteTx(t.Context(), func(context.Context) error { return nil })
			})

			old, err := f.db.GetCard(f.ctx, rev.ID)
			if err != nil || old.Status != model.CardDone {
				t.Fatalf("original review status = %s, err = %v", old.Status, err)
			}
			review := readyReview(t, f, dev.ID)
			if review.Review != string(model.ReviewFull) || review.ID == rev.ID {
				t.Fatalf("expected a new full review, got %+v", review)
			}
			cx12RequireIncremental(t, scene)
		})
	}
}

func TestCX12ARC4ConcurrentBackoffReleaseKeepsIncremental(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	scene := newAdmissionScene(t, admissionSceneOpt{
		config: `{"incremental_review_admission":"on"}`, verdict: "rework",
	})
	f := scene.f
	dev := cx12UpdateCard(t, f, "dev", func(card *model.Card) {
		card.Status = model.CardWaiting
		card.WaitReason = "backoff:" + time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	})
	cx12WhileDiffBlocked(t, f, func(ctx context.Context) error {
		return DevStep(ctx, f.obj.ID)
	}, func(writer *store.Store) error {
		dev.Status, dev.WaitReason = model.CardReady, ""
		return writer.UpdateCard(t.Context(), &dev)
	})
	cx12RequireIncremental(t, scene)
}

func TestCX12ARC4DisposePromotedCheckRepreparesIncremental(t *testing.T) {
	t.Setenv("GOCACHE", t.TempDir())
	scene := newAdmissionScene(t, admissionSceneOpt{
		config: `{"incremental_review_admission":"on"}`, verdict: "rework",
	})
	f := scene.f
	dev := cx12UpdateCard(t, f, "dev", func(card *model.Card) { card.Review = string(model.ReviewCheck) })
	cx12UpdateCard(t, f, "rev", func(card *model.Card) {
		card.Review = string(model.ReviewFull)
		card.Tier = model.TierT3
	})
	attempt, err := f.db.GetAttempt(f.ctx, "dev-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scene.repo, "note.txt"), []byte("base\nnext\nupdated fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cx12Git(t, scene.repo, "commit", "-am", "updated fix")
	newHead := cx12Git(t, scene.repo, "rev-parse", "HEAD")
	attemptID := attempt.ID
	cx12WhileDiffBlocked(t, f, func(ctx context.Context) error {
		return Dispose(WithAttempt(ctx, attemptID), &dev, harvest.Result{Outcome: model.OutcomePassed})
	}, func(writer *store.Store) error {
		attempt.HeadCommit = newHead
		return writer.UpdateAttempt(t.Context(), &attempt)
	})
	cx12RequireIncremental(t, scene)
	review := readyReview(t, f, dev.ID)
	if review.Review != string(model.ReviewFull) || !strings.Contains(review.Body, newHead) {
		t.Fatalf("expected targeted full review of %s, got %s\n%s", newHead, review.Review, review.Body)
	}
}

func TestCX12AbsorbPassedPreparesReviewOutsideWriter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		incremental bool
		cancel      bool
	}{
		{name: "default-full"},
		{name: "historical-full-incremental", incremental: true},
		{name: "operator-cancel", incremental: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fx
			var scene admissionScene
			var card model.Card
			var attempt model.Attempt
			gitArgs := "diff --numstat"
			if tc.incremental {
				scene = newAdmissionScene(t, admissionSceneOpt{
					config: `{"incremental_review_admission":"on"}`, verdict: "rework",
				})
				f = scene.f
				card = cx12UpdateCard(t, f, "dev", func(card *model.Card) {
					card.Status = model.CardRunning
					card.Review = string(model.ReviewCheck)
				})
				cx12UpdateCard(t, f, "rev", func(card *model.Card) {
					card.Review = string(model.ReviewFull)
					card.Tier = model.TierT3
				})
				var err error
				attempt, err = f.db.GetAttempt(f.ctx, "dev-1")
				if err != nil {
					t.Fatal(err)
				}
				gitArgs = "diff --no-ext-diff"
			} else {
				f = newFx(t, model.ModeManual)
				repo, base, head := cx12Repo(t)
				cx12UseRepo(t, f, repo)
				card = f.card(model.Card{ID: "dev", Status: model.CardRunning})
				attempt = f.attempt(card, 0, model.OutcomePassed, "", "")
				attempt.Worktree, attempt.BaseCommit, attempt.HeadCommit = repo, base, head
				if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.db.AppendEvent(f.ctx, &model.Event{
				Entity: "attempt:" + attempt.ID, Type: "dev_disposed", Data: []byte(`{}`),
			}); err != nil {
				t.Fatal(err)
			}

			var result AbsorbResult
			var absorbErr error
			cx12WhileGitBlocked(t, f, gitArgs, func(ctx context.Context) error {
				result, absorbErr = AbsorbPassed(ctx, f.db, f.home, card.ID)
				return nil
			}, func(writer *store.Store) error {
				return writer.WithWriteTx(t.Context(), func(ctx context.Context) error {
					if tc.cancel {
						canceled := card
						canceled.Status = model.CardCanceled
						return writer.UpdateCard(ctx, &canceled)
					}
					return nil
				})
			})
			events := f.events("card_absorbed")
			if tc.cancel {
				if absorbErr == nil || !strings.Contains(absorbErr.Error(), "canceled, not running") {
					t.Fatalf("absorb after operator cancel = %v", absorbErr)
				}
				if rvCardStatus(t, f, card.ID) != model.CardCanceled || len(events) != 0 || len(f.events("review_planned")) != 0 {
					t.Fatal("absorb wrote a review or changed the canceled card")
				}
				return
			}
			if absorbErr != nil {
				t.Fatal(absorbErr)
			}
			review := readyReview(t, f, card.ID)
			if result.Attempt != attempt.ID || result.Review != review.ID || result.Status != model.CardReviewing ||
				review.Review != string(model.ReviewFull) || len(events) != 1 {
				t.Fatalf("absorb result %+v, review %+v, events %d", result, review, len(events))
			}
			if tc.incremental {
				cx12RequireIncremental(t, scene)
				if !strings.Contains(review.Body, attempt.HeadCommit) {
					t.Fatalf("review is missing the admitted head %s", attempt.HeadCommit)
				}
			}
		})
	}
}

func cx12RequireIncremental(t *testing.T, scene admissionScene) {
	t.Helper()
	mode, reason := scene.admission(t)
	if mode != reviewAdmissionIncremental || reason != admissionReasonIncremental {
		t.Fatalf("admission = (%q, %q), want (%q, %q)", mode, reason, reviewAdmissionIncremental, admissionReasonIncremental)
	}
}

func cx12UpdateCard(t *testing.T, f *fx, id string, update func(*model.Card)) model.Card {
	t.Helper()
	card, err := f.db.GetCard(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	update(&card)
	if err := f.db.UpdateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func cx12WhileDiffBlocked(t *testing.T, f *fx, run func(context.Context) error, concurrentWrite func(*store.Store) error) {
	t.Helper()
	cx12WhileGitBlocked(t, f, "diff --numstat", run, concurrentWrite)
}

func cx12WhileGitBlocked(t *testing.T, f *fx, gitArgs string, run func(context.Context) error, concurrentWrite func(*store.Store) error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Git probe is a shell script")
	}
	writer, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	started, release := filepath.Join(bin, "started"), filepath.Join(bin, "release")
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *"$CARDEX_TEST_GIT_ARGS"*)
    if [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; then
      : > "$CARDEX_TEST_GIT_STARTED"
      while [ ! -f "$CARDEX_TEST_GIT_RELEASE" ]; do sleep 0.01; done
    fi
    ;;
esac
exec %q "$@"
`, realGit)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_GIT_STARTED", started)
	t.Setenv("CARDEX_TEST_GIT_RELEASE", release)
	t.Setenv("CARDEX_TEST_GIT_ARGS", gitArgs)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(WithStore(WithHome(t.Context(), f.home), f.db), 25*time.Second)
	defer cancel()
	defer func() { _ = os.WriteFile(release, nil, 0o644) }()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	if !cx12WaitForFile(started, 5*time.Second) {
		select {
		case err := <-done:
			t.Fatalf("operation ended before Git %s: %v", gitArgs, err)
		default:
			t.Fatalf("Git %s did not start", gitArgs)
		}
	}
	if err := concurrentWrite(writer); err != nil {
		t.Fatalf("second writer while Git is blocked: %v", err)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func cx12Git(t *testing.T, repo string, args ...string) string {
	t.Helper()
	return cx12GitBin(t, "git", repo, args...)
}

func cx12GitBin(t *testing.T, gitBin, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command(gitBin, append([]string{"-C", repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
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
