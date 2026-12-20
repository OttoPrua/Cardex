package merge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"database/sql"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestUnchangedRebaseStopsLikeRepair(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	project := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, project, "o", "main")
	c1 := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "left\n")
	c2 := commitCard(t, db, repo, obj, "main", "c2", "a.txt", "right\n")
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil || q.Enqueue(ctx, c2.ID) != nil {
		t.Fatal("enqueue")
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	first := assertCardExists(t, db, rebaseID(1, c2.ID))
	if first.Kind != model.KindRebase || !strings.Contains(first.Body, "conflict_files:\n- a.txt\n") {
		t.Fatalf("first rebase %+v", first)
	}
	head, err := gitRev(repo, CardBranch(obj, c2.ID))
	if err != nil {
		t.Fatal(err)
	}
	queueExistingRebase(t, db, first.ID, head, head)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	second := assertCardExists(t, db, rebaseID(2, c2.ID))
	if second.Kind != model.KindRebase {
		t.Fatalf("second rebase %+v", second)
	}
	queueExistingRebase(t, db, second.ID, head, head)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	stopped := assertStoppedRepair(t, db, second.ID, 2)
	assertNoCard(t, db, rebaseID(3, c2.ID))
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertStoppedRepair(t, db, second.ID, 2)
	assertNoCard(t, db, rebaseID(3, c2.ID))

	if _, err := question.New(db, nil).Answer(ctx, stopped.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	follow := assertCardExists(t, db, rebaseID(3, c2.ID))
	if follow.Kind != model.KindRebase || follow.Base != CardBranch(obj, c2.ID) || len(follow.Deps) != 1 || follow.Deps[0] != second.ID {
		t.Fatalf("approved rebase follow %+v", follow)
	}
}

func TestMovedRebaseHeadResetsUnchangedBudget(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	project := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, project, "o", "main")
	c1 := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "left\n")
	c2 := commitCard(t, db, repo, obj, "main", "c2", "a.txt", "right\n")
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil || q.Enqueue(ctx, c2.ID) != nil {
		t.Fatal("enqueue")
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	base, err := gitRev(repo, CardBranch(obj, c2.ID))
	if err != nil {
		t.Fatal(err)
	}
	queueExistingRebase(t, db, rebaseID(1, c2.ID), base, base)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, rebaseID(2, c2.ID))
	moved := commitOnWorktree(t, c2.Worktree, "progress.txt", "progress\n")
	queueExistingRebase(t, db, rebaseID(2, c2.ID), moved, base)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, rebaseID(3, c2.ID))
	if len(stoppedQuestions(t, db, rebaseID(2, c2.ID))) != 0 {
		t.Fatal("progress rebase was stopped")
	}
}

func TestLegacyReadyRebaseTailHolds(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	project := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, project, "o", "main")
	root := commitCard(t, db, repo, obj, "main", "legacy-rb", "a.txt", "legacy\n")
	head, err := gitRev(repo, CardBranch(obj, root.ID))
	if err != nil {
		t.Fatal(err)
	}
	parent := root.ID
	for depth := 1; depth <= 2; depth++ {
		id := rebaseID(depth, root.ID)
		seedRebaseAttempt(t, db, obj, parent, id, head, head)
		parent = id
	}
	tail := model.Card{
		ID: rebaseID(3, root.ID), Objective: obj, Kind: model.KindRebase,
		Title: "legacy rebase tail", Tier: model.TierT2, Status: model.CardReady,
		Deps: []string{parent}, Base: CardBranch(obj, root.ID),
	}
	if err := db.CreateCard(ctx, &tail); err != nil {
		t.Fatal(err)
	}
	held, err := HoldLegacyReadyTail(ctx, db, &tail)
	if err != nil || !held {
		t.Fatalf("legacy rebase hold=%v err=%v", held, err)
	}
	assertStoppedRepair(t, db, tail.ID, 2)
	assertNoCard(t, db, rebaseID(4, root.ID))
}

func TestQueueConflictCapturesExactFiles(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("base-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "add", "b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "b"); err != nil {
		t.Fatal(err)
	}
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c1 := commitCardFiles(t, db, repo, obj, "main", "c1", map[string]string{"a.txt": "left-a\n", "b.txt": "left-b\n"})
	c2 := commitCardFiles(t, db, repo, obj, "main", "c2", map[string]string{"a.txt": "right-a\n", "b.txt": "right-b\n"})
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil || q.Enqueue(ctx, c2.ID) != nil {
		t.Fatal("enqueue")
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	follow, err := db.GetCard(ctx, "rb-"+c2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(follow.Body, "conflict_files:\n- a.txt\n- b.txt\n") && !strings.Contains(follow.Body, "conflict_files:\n- b.txt\n- a.txt\n") {
		t.Fatalf("exact conflict files missing:\n%s", follow.Body)
	}
	if strings.Count(follow.Body, "<<<<<<<") == 0 {
		t.Fatalf("bounded conflict markers missing:\n%s", follow.Body)
	}
}

func TestConflictReportBoundsHunkDump(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if _, err := gitCmd(dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-b", "main")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "base")
	huge := strings.Repeat("LEFT\n", 4000)
	otherHuge := strings.Repeat("RIGHT\n", 4000)
	if err := os.WriteFile(filepath.Join(dir, "huge.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "huge.txt")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "file")
	git("checkout", "-b", "other")
	if err := os.WriteFile(filepath.Join(dir, "huge.txt"), []byte(otherHuge), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "huge.txt")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "right")
	git("checkout", "main")
	if err := os.WriteFile(filepath.Join(dir, "huge.txt"), []byte(huge), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "huge.txt")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "left")
	if _, err := gitCmd(dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "merge", "--no-edit", "other"); err == nil {
		t.Fatal("expected conflict")
	}
	report, err := conflictReport(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report, "conflict_files:\n- huge.txt\n") {
		t.Fatalf("file list missing:\n%s", report[:min(len(report), 200)])
	}
	if len(report) > maxConflictHunkBytes+1024 {
		t.Fatalf("conflict report dumped %d bytes", len(report))
	}
	if !strings.Contains(report, conflictHunksTruncated) {
		t.Fatalf("expected truncated hunks, got %d bytes", len(report))
	}
}

func rebaseID(depth int, root string) string {
	return strings.Repeat("rb-", depth) + root
}

func queueExistingRebase(t *testing.T, db *store.Store, id, head, base string) {
	t.Helper()
	ctx := context.Background()
	card, err := db.GetCard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardMergeQueued
	card.WaitReason = ""
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 1
	attempt := model.Attempt{
		ID: "a-" + id, Card: id, BaseCommit: base, HeadCommit: head,
		EndedAt: time.Now().UTC(), Outcome: model.OutcomeTestsFailed, Exit: &exit,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
}

func seedRebaseAttempt(t *testing.T, db *store.Store, obj, parent, id, head, base string) {
	t.Helper()
	card := model.Card{
		ID: id, Objective: obj, Kind: model.KindRebase, Title: id, Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{parent}, Base: CardBranch(obj, strings.TrimPrefix(strings.TrimPrefix(id, "rb-"), "rb-")),
	}
	if _, err := db.GetCard(context.Background(), id); errors.Is(err, sql.ErrNoRows) {
		if err := db.CreateCard(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	queueExistingRebase(t, db, id, head, base)
}

func commitOnWorktree(t *testing.T, worktree, file, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktree, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(worktree, "add", file); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(worktree, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", file); err != nil {
		t.Fatal(err)
	}
	rev, err := gitRev(worktree, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

func commitCardFiles(t *testing.T, db *store.Store, repo, obj, base, id string, files map[string]string) seededCard {
	t.Helper()
	card := model.Card{
		ID: id, Objective: obj, Kind: model.KindDev, Title: id, Tier: model.TierT2, Status: model.CardReady,
	}
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
	branch := CardBranch(obj, id)
	if _, err := gitCmd(repo, "checkout", base); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "checkout", "-b", branch); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := gitCmd(repo, "add", name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gitCmd(repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", id); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), id)
	if _, err := gitCmd(repo, "worktree", "add", wt, branch); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "a-" + id, Card: id, Worktree: wt, Branch: branch}
	if err := db.CreateAttempt(context.Background(), &attempt); err != nil {
		t.Fatal(err)
	}
	return seededCard{Card: card, Worktree: wt}
}
