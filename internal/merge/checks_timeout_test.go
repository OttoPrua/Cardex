package merge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCheckTimeoutKillsHangingChildAndDoesNotMerge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hanging child is a POSIX process-group fixture")
	}
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	objHang := seedObjective(t, db, repo, proj, "o-hang", "main")
	objOK := seedObjective(t, db, repo, proj, "o-ok", "ship")
	hangCard := commitCard(t, db, repo, objHang, "main", "c-hang", "a.txt", "hang\n")
	okCard := commitCard(t, db, repo, objOK, "ship", "c-ok", "b.txt", "shipped\n")

	pidFile := filepath.Join(t.TempDir(), "sleeper.pid")
	// Monitor mode is off so the grandchild stays in the check's process group.
	// It inherits the check's stdout and stderr and sleeps while holding them.
	// The shell waits, so Step returns only after the group is killed.
	hang := fmt.Sprintf("set +m; sh -c 'echo $$ > %q; exec sleep 120' & wait", pidFile)
	hangCard.Card.Acceptance = []string{hang}
	if err := db.UpdateCard(ctx, &hangCard.Card); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopRecordedProcess(pidFile) })

	q := New(db)
	if err := q.Enqueue(ctx, hangCard.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, okCard.ID); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	shipBefore, err := gitRev(repo, "ship")
	if err != nil {
		t.Fatal(err)
	}

	stepCtx := withMergeCheckBudget(ctx, 300*time.Millisecond)
	start := time.Now()
	if err := q.Step(stepCtx, objHang); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if elapsed >= 2*time.Second {
		t.Fatalf("Step took %s; hanging check did not return promptly", elapsed)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after != before {
		t.Fatalf("integration branch moved %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, hangCard.ID)
	if err != nil || got.Status == model.CardMerged || got.Status == model.CardMergeQueued {
		t.Fatalf("hanging card still mergeable: %+v %v", got, err)
	}
	if n := len(mergeSuccesses(t, db, hangCard.ID)); n != 0 {
		t.Fatalf("merge_success events: %d", n)
	}
	repair, err := db.GetCard(ctx, "rp-"+hangCard.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Kind != model.KindRepair || !strings.Contains(repair.Body, "merge check timed out") {
		t.Fatalf("timeout was not recorded:\n%s", repair.Body)
	}
	pid := recordedPID(t, pidFile)
	if processAlive(pid) {
		t.Fatalf("sleeper %d still alive after Step", pid)
	}

	if err := q.Step(ctx, objOK); err != nil {
		t.Fatal(err)
	}
	shipAfter, err := gitRev(repo, "ship")
	if err != nil || shipAfter == shipBefore {
		t.Fatalf("independent branch did not merge: %s -> %s (%v)", shipBefore, shipAfter, err)
	}
	merged, err := db.GetCard(ctx, okCard.ID)
	if err != nil || merged.Status != model.CardMerged {
		t.Fatalf("independent card %+v %v", merged, err)
	}
	mainAfter, err := gitRev(repo, "main")
	if err != nil || mainAfter != before {
		t.Fatalf("later step moved the failed branch %s -> %s (%v)", before, mainAfter, err)
	}
}

func TestFastPassingMergeCheckStillMerges(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c-pass", "a.txt", "shipped\n")
	card.Card.Acceptance = []string{"true"}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after == before {
		t.Fatalf("fast check did not merge %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("merged %+v %v", got, err)
	}
	if n := len(mergeSuccesses(t, db, card.ID)); n != 1 {
		t.Fatalf("merge_success events: %d", n)
	}
}

func TestMergeCheckCancelIsNotAPass(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command is POSIX")
	}
	marker := filepath.Join(t.TempDir(), "ran")
	command := fmt.Sprintf("touch %q", marker)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, failed := runMergeChecks(ctx, t.TempDir(), []string{command}, "true", "", false)
	if !failed || !strings.Contains(out, "merge check canceled") {
		t.Fatalf("cancel treated as a pass: failed=%v\n%s", failed, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("canceled check ran the command: %v", err)
	}
}

func TestMergeCheckCancelDoesNotFailCard(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("hanging child is a POSIX process-group fixture")
	}
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o-cancel", "main")
	card := commitCard(t, db, repo, obj, "main", "c-cancel", "a.txt", "cancel\n")

	pidFile := filepath.Join(t.TempDir(), "sleeper.pid")
	hang := fmt.Sprintf("set +m; sh -c 'echo $$ > %q; exec sleep 120' & wait", pidFile)
	card.Card.Acceptance = []string{hang}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopRecordedProcess(pidFile) })

	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}

	stepCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- q.Step(stepCtx, obj)
	}()

	pid := recordedPID(t, pidFile)
	start := time.Now()
	cancel()

	var stepErr error
	select {
	case stepErr = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Step did not return promptly after ctx cancel")
	}
	if elapsed := time.Since(start); elapsed >= 3*time.Second {
		t.Fatalf("Step took %s after cancel", elapsed)
	}
	if !errors.Is(stepErr, context.Canceled) {
		t.Fatalf("Step err = %v, want context.Canceled", stepErr)
	}
	if processAlive(pid) {
		t.Fatalf("sleeper %d still alive after cancel", pid)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after != before {
		t.Fatalf("integration branch moved %s -> %s (%v)", before, after, err)
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardMergeQueued {
		t.Fatalf("canceled merge changed card status to %q (want %q)", got.Status, model.CardMergeQueued)
	}
	if _, err := db.GetCard(ctx, "rp-"+card.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("canceled merge created repair card: err=%v", err)
	}
	if n := len(mergeSuccesses(t, db, card.ID)); n != 0 {
		t.Fatalf("merge_success events: %d", n)
	}
}

func recordedPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(200 * time.Millisecond)
	var raw []byte
	var err error
	for {
		raw, err = os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sleeper pid file: %v %q", err, raw)
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("sleeper pid %q: %v", raw, err)
	}
	return pid
}

func processAlive(pid int) bool {
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run()
		if err != nil {
			return false
		}
		if time.Now().After(deadline) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func stopRecordedProcess(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return
	}
	_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
}
