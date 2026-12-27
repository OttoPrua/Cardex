package merge

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestQueueSerialFastForwardAcrossObjectives(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	mark := filepath.Join(t.TempDir(), "marks")
	slow := writeCmd(t, mark, "A")
	fast := writeCmd(t, mark, "B")
	projA := seedProject(t, db, repo, "pa", slow)
	projB := seedProject(t, db, repo, "pb", fast)
	objA := seedObjective(t, db, repo, projA, "oa", "integ-a")
	objB := seedObjective(t, db, repo, projB, "ob", "integ-b")
	c1 := commitCard(t, db, repo, objA, "integ-a", "c1", "a.txt", "one\n")
	c2 := commitCard(t, db, repo, objA, "integ-a", "c2", "b.txt", "two\n")
	c3 := commitCard(t, db, repo, objB, "integ-b", "c3", "c.txt", "three\n")
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, c1.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, c2.ID); err != nil || q.Enqueue(ctx, c3.ID) != nil {
		t.Fatal("enqueue")
	}
	old, err := gitRev(repo, "integ-a")
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if err := q.Step(ctx, objA); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		if err := q.Step(ctx, objB); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("steps blocked each other")
	}
	raw, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	bEnd := strings.Index(text, "B-end")
	aEnd := strings.Index(text, "A-end")
	if bEnd < 0 || aEnd < 0 || bEnd > aEnd {
		t.Fatalf("objective B waited on A:\n%s", text)
	}
	head, err := gitRev(repo, "integ-a")
	if err != nil {
		t.Fatal(err)
	}
	if !ancestor(t, repo, old, head) {
		t.Fatalf("%s is not an ancestor of %s", old, head)
	}
	headB, err := gitRev(repo, "integ-b")
	if err != nil || headB == old {
		t.Fatalf("objective B integration %s did not move from %s", headB, old)
	}
	got3, err := db.GetCard(ctx, c3.ID)
	if err != nil || got3.Status != model.CardMerged {
		t.Fatalf("other objective card %+v %v", got3, err)
	}
	queued, err := db.GetCard(ctx, c2.ID)
	if err != nil || queued.Status != model.CardMergeQueued {
		t.Fatalf("second card of A should still be queued: %+v %v", queued, err)
	}
	if _, err := os.Stat(c1.Worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree %s still present (%v)", c1.Worktree, err)
	}
	if !branchExists(t, repo, CardBranch(objA, c1.ID)) {
		t.Fatal("card branch deleted")
	}
	mid := head
	if err := q.Step(ctx, objA); err != nil {
		t.Fatal(err)
	}
	head, err = gitRev(repo, "integ-a")
	if err != nil {
		t.Fatal(err)
	}
	if !ancestor(t, repo, mid, head) || head == mid {
		t.Fatalf("second merge did not fast-forward %s -> %s", mid, head)
	}
	show, err := gitCmd(repo, "show", head+":b.txt")
	if err != nil || strings.TrimSpace(show) != "two" {
		t.Fatalf("merged b.txt %q %v", show, err)
	}
	if err := q.Step(ctx, objA); err != nil {
		t.Fatal(err)
	}
	again, err := gitRev(repo, "integ-a")
	if err != nil || again != head {
		t.Fatalf("second step moved HEAD %s -> %s", head, again)
	}
}

func TestQueueUsesHomeScratchForAcceptance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command is POSIX")
	}
	ctx := context.Background()
	db, repo := openFixture(t)
	scratch := filepath.Join(db.Home(), "test-scratch")
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(`{"scratch_dir":"test-scratch"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOTMPDIR", "")
	if err := os.Unsetenv("GOTMPDIR"); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(t.TempDir(), "scratch-path")
	project := seedProject(t, db, repo, "p", `test -d "$GOTMPDIR" && printf '%s' "$GOTMPDIR" > '`+mark+`'`)
	obj := seedObjective(t, db, repo, project, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "changed\n")
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	used, err := os.ReadFile(mark)
	if err != nil || !strings.HasPrefix(string(used), scratch+string(os.PathSeparator)+"cardex-merge-") {
		t.Fatalf("GOTMPDIR %q, error %v", used, err)
	}
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Fatalf("scratch entries %v, error %v", entries, err)
	}
}

func TestQueueConflictEnqueuesRebase(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c1 := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "left\n")
	c2 := commitCard(t, db, repo, obj, "main", "c2", "a.txt", "right\n")
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil || q.Enqueue(ctx, c2.ID) != nil {
		t.Fatal("enqueue")
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	head, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	got, err := gitRev(repo, "main")
	if err != nil || got != head {
		t.Fatalf("conflict moved HEAD %s -> %s (%v)", head, got, err)
	}
	follow, err := db.GetCard(ctx, "rb-"+c2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if follow.Kind != model.KindRebase || follow.Status != model.CardReady {
		t.Fatalf("rebase card %+v", follow)
	}
	if follow.Base != CardBranch(obj, c2.ID) || len(follow.Deps) != 1 || follow.Deps[0] != c2.ID {
		t.Fatalf("rebase does not continue on the card branch: %+v", follow)
	}
	if !strings.Contains(follow.Body, "conflict_files:\n- a.txt\n") || !strings.Contains(follow.Body, "file: a.txt") || !strings.Contains(follow.Body, "<<<<<<<") || !strings.Contains(follow.ReworkNote, ">>>>>>>") {
		t.Fatalf("conflict detail missing:\n%s", follow.Body)
	}
	blocked, err := db.GetCard(ctx, c2.ID)
	if err != nil || blocked.Status == model.CardMerged || blocked.Status == model.CardMergeQueued {
		t.Fatalf("conflicted card %+v", blocked)
	}
	if !branchExists(t, repo, CardBranch(obj, c2.ID)) {
		t.Fatal("card branch deleted")
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetCard(ctx, "rb2-"+c2.ID)
	if err == nil {
		t.Fatalf("duplicate rebase %+v", again)
	}
}

func TestQueueRedTestEnqueuesRepair(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "echo RED_TEST; exit 1")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "changed\n")
	card.Card.Acceptance = []string{"true"}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after != before {
		t.Fatalf("red test moved HEAD %s -> %s", before, after)
	}
	repair, err := db.GetCard(ctx, "rp-"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Kind != model.KindRepair || repair.Base != CardBranch(obj, card.ID) {
		t.Fatalf("repair %+v", repair)
	}
	if !strings.Contains(repair.Body, "RED_TEST") || !strings.Contains(repair.ReworkNote, "RED_TEST") {
		t.Fatalf("failure output missing:\n%s", repair.Body)
	}
	orig, err := db.GetCard(ctx, card.ID)
	if err != nil || orig.Status == model.CardMerged {
		t.Fatalf("original %+v", orig)
	}
}

type seededCard struct {
	model.Card
	Worktree string
}

func openFixture(t *testing.T) (*store.Store, string) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=cardex", "GIT_AUTHOR_EMAIL=cardex@cardex.invalid", "GIT_COMMITTER_NAME=cardex", "GIT_COMMITTER_EMAIL=cardex@cardex.invalid")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-c", "commit.gpgsign=false", "add", "a.txt")
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "base")
	db, err := store.Open(filepath.Join(root, "home", "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, repo
}

func seedProject(t *testing.T, db *store.Store, repo, id, testCmd string) string {
	t.Helper()
	p := model.Project{ID: id, RepoPath: repo, WorktreeRoot: filepath.Join(repo, "wt"), TestCmd: testCmd, DesignDir: "docs/design/"}
	if err := db.CreateProject(context.Background(), &p); err != nil {
		t.Fatal(err)
	}
	return p.ID
}

func seedObjective(t *testing.T, db *store.Store, repo, project, id, branch string) string {
	t.Helper()
	if branch != "main" {
		cmd := exec.Command("git", "branch", branch, "main")
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("branch %s: %v %s", branch, err, out)
		}
	}
	o := model.Objective{
		ID: id, Project: project, Title: id, Mode: model.ModeManual, FreezeMode: model.FreezeFast,
		Status: model.ObjectiveActive, IntegrationBranch: branch,
	}
	if err := db.CreateObjective(context.Background(), &o); err != nil {
		t.Fatal(err)
	}
	return o.ID
}

func commitCard(t *testing.T, db *store.Store, repo, obj, base, id, file, body string) seededCard {
	t.Helper()
	card := model.Card{
		ID: id, Objective: obj, Kind: model.KindDev, Title: id, Tier: model.TierT2, Status: model.CardReady,
	}
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
	branch := CardBranch(obj, id)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	git("checkout", base)
	git("checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "add", file)
	git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", id)
	git("checkout", "main")
	wt := filepath.Join(t.TempDir(), id)
	git("worktree", "add", wt, branch)
	attempt := model.Attempt{ID: "a-" + id, Card: id, Worktree: wt, Branch: branch}
	if err := db.CreateAttempt(context.Background(), &attempt); err != nil {
		t.Fatal(err)
	}
	return seededCard{Card: card, Worktree: wt}
}

func TestMergeSuccessRecordedOnce(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
	q := New(db)
	if err := q.Enqueue(ctx, c.Card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, c.Card.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("merged %+v %v", got, err)
	}
	events := mergeSuccesses(t, db, c.Card.ID)
	if len(events) != 1 || events[0].TS.IsZero() || events[0].Entity != "card:"+c.Card.ID || events[0].Type != "merge_success" {
		t.Fatalf("events %+v", events)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if again := mergeSuccesses(t, db, c.Card.ID); len(again) != 1 {
		t.Fatalf("second visit %+v", again)
	}
}

func TestMergeSuccessOnNewPredecessorOnly(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
	c.Card.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &c.Card); err != nil {
		t.Fatal(err)
	}
	prior := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:c", Type: "merge_success", TS: prior, Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	rpWT := filepath.Join(t.TempDir(), "rp")
	detachWorktree(t, c.Worktree)
	addWorktree(t, repo, CardBranch(obj, "c"), rpWT)
	rp := model.Card{
		ID: "rp-c", Objective: obj, Kind: model.KindRepair, Title: "rp", Tier: model.TierT2,
		Status: model.CardWaiting, WaitReason: "repair rp-rp-c", Deps: []string{"c"},
	}
	tail := model.Card{
		ID: "rp-rp-c", Objective: obj, Kind: model.KindRepair, Title: "tail", Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{"rp-c"},
	}
	if err := db.CreateCard(ctx, &rp); err != nil || db.CreateCard(ctx, &tail) != nil {
		t.Fatal("cards")
	}
	for _, item := range []struct{ id, path string }{{"rp-c", rpWT}, {"rp-rp-c", rpWT}} {
		attempt := model.Attempt{ID: "a-" + item.id, Card: item.id, Worktree: item.path, Branch: CardBranch(obj, "c")}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	q := New(db)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if got := mergeSuccesses(t, db, "c"); len(got) != 1 || !got[0].TS.Equal(prior) {
		t.Fatalf("already merged %+v", got)
	}
	for _, id := range []string{"rp-c", "rp-rp-c"} {
		events := mergeSuccesses(t, db, id)
		card, err := db.GetCard(ctx, id)
		if err != nil || card.Status != model.CardMerged || len(events) != 1 || events[0].TS.IsZero() {
			t.Fatalf("%s %+v events %+v %v", id, card, events, err)
		}
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c", "rp-c", "rp-rp-c"} {
		if n := len(mergeSuccesses(t, db, id)); n != 1 {
			t.Fatalf("%s events %d", id, n)
		}
	}
}

func mergeSuccesses(t *testing.T, db *store.Store, cardID string) []model.Event {
	t.Helper()
	events, err := db.ListEvents(context.Background(), "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Event
	for _, event := range events {
		if event.Type == "merge_success" {
			out = append(out, event)
		}
	}
	return out
}

func TestQueueRepairChainClosesCompletedCards(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	skel := model.Card{ID: "skel", Objective: obj, Kind: model.KindSkeleton, Title: "skel", Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &skel); err != nil {
		t.Fatal(err)
	}
	c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
	c.Card.Status = model.CardWaiting
	c.Card.WaitReason = "repair rp-c"
	c.Card.Deps = []string{"skel"}
	if err := db.UpdateCard(ctx, &c.Card); err != nil {
		t.Fatal(err)
	}
	rpWT := filepath.Join(t.TempDir(), "rp")
	rp2WT := filepath.Join(t.TempDir(), "rp2")
	detachWorktree(t, c.Worktree)
	addWorktree(t, repo, CardBranch(obj, "c"), rpWT)
	detachWorktree(t, rpWT)
	addWorktree(t, repo, CardBranch(obj, "c"), rp2WT)
	rp := model.Card{
		ID: "rp-c", Objective: obj, Kind: model.KindRepair, Title: "rp", Tier: model.TierT2,
		Status: model.CardWaiting, WaitReason: "repair rp-rp-c", Deps: []string{"c"},
	}
	rp2 := model.Card{
		ID: "rp-rp-c", Objective: obj, Kind: model.KindRepair, Title: "rp2", Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{"rp-c"},
	}
	if err := db.CreateCard(ctx, &rp); err != nil || db.CreateCard(ctx, &rp2) != nil {
		t.Fatal("cards")
	}
	for _, item := range []struct{ id, path string }{{"rp-c", rpWT}, {"rp-rp-c", rp2WT}} {
		attempt := model.Attempt{ID: "a-" + item.id, Card: item.id, Worktree: item.path, Branch: CardBranch(obj, "c")}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if got, err := db.GetCard(ctx, rp2.ID); err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("repair tail = %s (%v), want merge_queued while skeleton is ready", got.Status, err)
	}
	if head, err := gitRev(repo, "main"); err != nil || head != before {
		t.Fatalf("main = %q (%v), want %q while skeleton is ready", head, err, before)
	}
	skel.Status = model.CardDone
	if err := db.UpdateCard(ctx, &skel); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"c", "rp-c", "rp-rp-c"} {
		got, err := db.GetCard(ctx, id)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("%s %+v %v", id, got, err)
		}
	}
	left, err := db.GetCard(ctx, "skel")
	if err != nil || left.Status != model.CardDone {
		t.Fatalf("ordinary dep %+v %v", left, err)
	}
	for _, path := range []string{c.Worktree, rpWT, rp2WT} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("worktree %s still present (%v)", path, err)
		}
	}
	head, err := gitRev(repo, "main")
	if err != nil || head == before {
		t.Fatalf("integration did not move %s -> %s", before, head)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	again, err := gitRev(repo, "main")
	if err != nil || again != head {
		t.Fatalf("second closeout moved HEAD %s -> %s", head, again)
	}
	for _, id := range []string{"c", "rp-c", "rp-rp-c"} {
		got, err := db.GetCard(ctx, id)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("second closeout %s %+v %v", id, got, err)
		}
	}
	cards, err := db.ListCards(ctx, obj)
	if err != nil || len(cards) != 4 {
		t.Fatalf("cards %+v %v", cards, err)
	}
}

func TestRepairOfRepairLinksImmediatePredecessor(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "echo RED_TEST; exit 1")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
	c.Card.Status = model.CardWaiting
	c.Card.WaitReason = "repair rp-c"
	if err := db.UpdateCard(ctx, &c.Card); err != nil {
		t.Fatal(err)
	}
	rp := model.Card{
		ID: "rp-c", Objective: obj, Kind: model.KindRepair, Title: "rp", Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{"c"}, Acceptance: []string{"true"},
	}
	if err := db.CreateCard(ctx, &rp); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	follow, err := db.GetCard(ctx, "rp-rp-c")
	if err != nil {
		t.Fatal(err)
	}
	if len(follow.Deps) != 1 || follow.Deps[0] != "rp-c" {
		t.Fatalf("predecessor %+v", follow.Deps)
	}
	if follow.Base != CardBranch(obj, "c") {
		t.Fatalf("base %s", follow.Base)
	}
	mid, err := db.GetCard(ctx, "rp-c")
	if err != nil || mid.Status == model.CardMerged {
		t.Fatalf("intermediate %+v %v", mid, err)
	}
}

func TestInterruptedRepairChainStillCloses(t *testing.T) {
	cases := []struct {
		name     string
		original model.CardStatus
	}{
		{name: "original waiting", original: model.CardWaiting},
		{name: "predecessor already merged", original: model.CardMerged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db, repo := openFixture(t)
			proj := seedProject(t, db, repo, "p", "true")
			obj := seedObjective(t, db, repo, proj, "o", "main")
			skel := model.Card{
				ID: "skel", Objective: obj, Kind: model.KindSkeleton, Title: "skel",
				Tier: model.TierT2, Status: model.CardReady,
			}
			if err := db.CreateCard(ctx, &skel); err != nil {
				t.Fatal(err)
			}
			c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
			c.Card.Status = tc.original
			if tc.original == model.CardWaiting {
				c.Card.WaitReason = "repair rp-c"
			}
			c.Card.Deps = []string{"skel"}
			if err := db.UpdateCard(ctx, &c.Card); err != nil {
				t.Fatal(err)
			}
			rpWT := filepath.Join(t.TempDir(), "rp")
			rp2WT := filepath.Join(t.TempDir(), "rp2")
			detachWorktree(t, c.Worktree)
			addWorktree(t, repo, CardBranch(obj, "c"), rpWT)
			detachWorktree(t, rpWT)
			addWorktree(t, repo, CardBranch(obj, "c"), rp2WT)
			for _, item := range []struct {
				id, path, dep string
			}{
				{id: "rp-c", path: rpWT, dep: "c"},
				{id: "rp-rp-c", path: rp2WT, dep: "rp-c"},
			} {
				card := model.Card{
					ID: item.id, Objective: obj, Kind: model.KindRepair, Title: item.id,
					Tier: model.TierT2, Status: model.CardMerged, Deps: []string{item.dep},
				}
				if err := db.CreateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				attempt := model.Attempt{
					ID: "a-" + item.id, Card: item.id, Worktree: item.path,
					Branch: CardBranch(obj, "c"),
				}
				if err := db.CreateAttempt(ctx, &attempt); err != nil {
					t.Fatal(err)
				}
			}
			before, err := gitRev(repo, "main")
			if err != nil {
				t.Fatal(err)
			}
			q := New(db)
			if err := q.Step(ctx, obj); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"c", "rp-c", "rp-rp-c"} {
				got, err := db.GetCard(ctx, id)
				if err != nil || got.Status != model.CardMerged {
					t.Fatalf("%s %+v %v", id, got, err)
				}
			}
			left, err := db.GetCard(ctx, "skel")
			if err != nil || left.Status != model.CardReady {
				t.Fatalf("ordinary dep %+v %v", left, err)
			}
			for _, path := range []string{c.Worktree, rpWT, rp2WT} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("worktree %s still present (%v)", path, err)
				}
			}
			head, err := gitRev(repo, "main")
			if err != nil || head != before {
				t.Fatalf("closeout moved HEAD %s -> %s", before, head)
			}
			if err := q.Step(ctx, obj); err != nil {
				t.Fatal(err)
			}
			again, err := gitRev(repo, "main")
			if err != nil || again != head {
				t.Fatalf("second step moved HEAD %s -> %s", head, again)
			}
		})
	}
}

func TestQueueSameTargetAcceptanceIntervalsDoNotOverlap(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	mark := filepath.Join(t.TempDir(), "marks")
	proj := seedProject(t, db, repo, "ps", writeCmd(t, mark, "A"))
	obj := seedObjective(t, db, repo, proj, "os", "integ")
	c1 := commitCard(t, db, repo, obj, "integ", "c1", "a.txt", "one\n")
	c2 := commitCard(t, db, repo, obj, "integ", "c2", "b.txt", "two\n")
	q := New(db)
	if err := q.Enqueue(ctx, c1.ID); err != nil || q.Enqueue(ctx, c2.ID) != nil {
		t.Fatal("enqueue")
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		if err := q.Step(ctx, obj); err != nil {
			t.Error(err)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		if err := q.Step(ctx, obj); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("same-target steps did not finish")
	}
	raw, err := os.ReadFile(mark)
	if err != nil {
		t.Fatal(err)
	}
	open := false
	closed := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		switch line {
		case "A-start":
			if open {
				t.Fatalf("acceptance intervals overlap %q", raw)
			}
			open = true
		case "A-end":
			if !open {
				t.Fatalf("acceptance end without start %q", raw)
			}
			open = false
			closed++
		default:
			if line != "" {
				t.Fatalf("mark %q in %q", line, raw)
			}
		}
	}
	if open || closed != 2 {
		t.Fatalf("acceptance intervals %d open %v %q", closed, open, raw)
	}
	for _, id := range []string{c1.ID, c2.ID} {
		got, err := db.GetCard(ctx, id)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("%s %+v %v", id, got, err)
		}
	}
}

func detachWorktree(t *testing.T, path string) {
	t.Helper()
	cmd := exec.Command("git", "-C", path, "checkout", "--detach")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("detach %s: %v %s", path, err, out)
	}
}

func addWorktree(t *testing.T, repo, branch, path string) {
	t.Helper()
	cmd := exec.Command("git", "worktree", "add", path, branch)
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worktree add %s: %v %s", path, err, out)
	}
}

func writeCmd(t *testing.T, mark, label string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cmd-"+label+".sh")
	body := "#!/bin/sh\nprintf '%s-start\\n' " + label + " >> " + shellQuote(mark) + "\nsleep 0.6\nprintf '%s-end\\n' " + label + " >> " + shellQuote(mark) + "\n"
	if label == "B" {
		body = "#!/bin/sh\nprintf 'B-start\\n' >> " + shellQuote(mark) + "\nprintf 'B-end\\n' >> " + shellQuote(mark) + "\n"
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	// The step runs through sh -c, which would eat the backslashes of a
	// Windows path; forward slashes work on both.
	return filepath.ToSlash(path)
}

func shellQuote(s string) string {
	s = filepath.ToSlash(s)
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func gitRev(repo, rev string) (string, error) {
	return gitCmd(repo, "rev-parse", rev)
}

func gitCmd(repo string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func ancestor(t *testing.T, repo, old, newRev string) bool {
	t.Helper()
	cmd := exec.Command("git", "merge-base", "--is-ancestor", old, newRev)
	cmd.Dir = repo
	return cmd.Run() == nil
}

func branchExists(t *testing.T, repo, branch string) bool {
	t.Helper()
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = repo
	return cmd.Run() == nil
}

func TestMergeSkipsOrphanedWorktree(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c", "a.txt", "shipped\n")
	// Leave the worktree as a failed removal does: admin dir gone, files kept.
	if err := os.RemoveAll(filepath.Join(repo, ".git", "worktrees", filepath.Base(c.Worktree))); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, c.Card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("orphan blocked the merge: %v", err)
	}
	got, err := db.GetCard(ctx, c.Card.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("card %+v %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(c.Worktree, "a.txt")); err != nil {
		t.Fatalf("orphan must not be deleted: %v", err)
	}
	events, err := db.ListEvents(ctx, "card:"+c.Card.ID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events {
		if e.Type == "worktree_orphaned" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("worktree_orphaned events %d, want 1", n)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
}

func appendVerdictEvent(t *testing.T, db *store.Store, cardID, raw string) {
	t.Helper()
	if err := db.AppendEvent(context.Background(), &model.Event{
		Entity: "card:" + cardID,
		Type:   "review_verdict",
		TS:     time.Now().UTC(),
		Data:   []byte(raw),
	}); err != nil {
		t.Fatal(err)
	}
}

func commitInWorktree(t *testing.T, wt, name, body, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", name},
		{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", msg},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = wt
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	sha, err := gitRev(wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestMergeQueueRejectsPassAfterBranchMoved(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "v1\n")
	baseSHA, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	head1, err := gitRev(repo, CardBranch(obj, c.ID))
	if err != nil {
		t.Fatal(err)
	}
	rev := model.Card{
		ID:        "rv-c1",
		Objective: obj,
		Kind:      model.KindReview,
		Title:     "review c1",
		Tier:      model.TierT2,
		Status:    model.CardDone,
		Deps:      []string{c.ID},
	}
	if err := db.CreateCard(ctx, &rev); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, c.ID, `{"review_card_id":"rv-c1","review_attempt_id":"a-rv1","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseSHA+`","head":"`+head1+`"}}`)

	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	// Branch advances after enqueue, making the bound pass stale.
	head2 := commitInWorktree(t, c.Worktree, "a.txt", "v2\n", "author-v2")
	if head2 == head1 {
		t.Fatal("expected new commit")
	}

	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("Step returned error: %v", err)
	}
	integAfter, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if integAfter != baseSHA {
		t.Fatalf("integration ref moved to %s, want unchanged %s", integAfter, baseSHA)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.CardReviewing {
		t.Fatalf("card status = %s, want reviewing", got.Status)
	}
	gotRev, err := db.GetCard(ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardReady {
		t.Fatalf("review card status = %s, want ready (requeued)", gotRev.Status)
	}
	events, err := db.ListEvents(ctx, "card:"+c.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Type == "review_stale_at_merge" {
			found = true
			if !strings.Contains(string(e.Data), head1) || !strings.Contains(string(e.Data), head2) {
				t.Fatalf("review_stale_at_merge payload missing heads: %s", e.Data)
			}
		}
	}
	if !found {
		t.Fatal("missing review_stale_at_merge event")
	}
}

func TestMergeQueueMergesPinnedSHA(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c-pin", "a.txt", "v1\n")
	baseSHA, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	head1, err := gitRev(repo, CardBranch(obj, c.ID))
	if err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, c.ID, `{"review_card_id":"rv-pin","review_attempt_id":"a-rv-pin","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseSHA+`","head":"`+head1+`"}}`)

	q := New(db)
	var head2 string
	q.afterReviewCheck = func(cardID, targetSHA string) {
		if cardID != c.ID || targetSHA != head1 {
			t.Errorf("afterReviewCheck(%q, %q), want (%q, %q)", cardID, targetSHA, c.ID, head1)
		}
		// Advance the mutable branch ref after the SHA check and before git merge runs.
		head2 = commitInWorktree(t, c.Worktree, "a.txt", "v2-unreviewed\n", "unreviewed-after-check")
	}
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatalf("Step returned error: %v", err)
	}
	if head2 == "" || head2 == head1 {
		t.Fatalf("hook did not advance branch: head1=%s head2=%s", head1, head2)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("card status = %+v %v, want merged", got, err)
	}
	integHead, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if !ancestor(t, repo, head1, integHead) {
		t.Fatalf("pinned head1 %s is not an ancestor of integration %s", head1, integHead)
	}
	if ancestor(t, repo, head2, integHead) {
		t.Fatalf("unreviewed head2 %s was merged into integration %s", head2, integHead)
	}
	body, err := gitCmd(repo, "show", integHead+":a.txt")
	if err != nil || body != "v1" {
		t.Fatalf("integration a.txt = %q %v, want v1", body, err)
	}
}

func TestMergeQueueUnchangedForSkipReviewAndRepairChain(t *testing.T) {
	t.Run("skip review", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		c := commitCard(t, db, repo, obj, "main", "c-skip", "skip.txt", "v1\n")
		baseSHA, _ := gitRev(repo, "main")
		head1, _ := gitRev(repo, CardBranch(obj, c.ID))
		// Even if an older bound pass existed, a newer review_skipped keeps skip-review path.
		appendVerdictEvent(t, db, c.ID, `{"review_card_id":"rv-old","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseSHA+`","head":"`+head1+`"}}`)
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:" + c.ID,
			Type:   "review_skipped",
			TS:     time.Now().UTC().Add(time.Second),
			Data:   []byte(`{"card":"c-skip","reason":"off"}`),
		}); err != nil {
			t.Fatal(err)
		}
		commitInWorktree(t, c.Worktree, "skip.txt", "v2\n", "v2")
		q := New(db)
		if err := q.Enqueue(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, c.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("skip-review card status = %+v %v, want merged", got, err)
		}
	})

	t.Run("repair chain", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		c := commitCard(t, db, repo, obj, "main", "c-orig", "orig.txt", "v1\n")
		baseSHA, _ := gitRev(repo, "main")
		head1, _ := gitRev(repo, CardBranch(obj, c.ID))
		appendVerdictEvent(t, db, c.ID, `{"review_card_id":"rv-orig","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseSHA+`","head":"`+head1+`"}}`)
		// Original card moved to done/failed and a repair card continues on its branch.
		orig, err := db.GetCard(ctx, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		orig.Status = model.CardDone
		if err := db.UpdateCard(ctx, &orig); err != nil {
			t.Fatal(err)
		}
		commitInWorktree(t, c.Worktree, "orig.txt", "repaired\n", "repair-commit")
		rp := model.Card{
			ID:        "rp-c-orig",
			Objective: obj,
			Kind:      model.KindRepair,
			Title:     "repair c-orig",
			Tier:      model.TierT2,
			Status:    model.CardMergeQueued,
			Deps:      []string{c.ID},
			Base:      CardBranch(obj, c.ID),
		}
		if err := db.CreateCard(ctx, &rp); err != nil {
			t.Fatal(err)
		}
		q := New(db)
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, rp.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("repair card status = %+v %v, want merged", got, err)
		}
	})
}

func TestQueueDependencyPassUnknownCoordinate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		withBase bool
		want     model.CardStatus
	}{
		{"reviewer base pins the pass", true, model.CardReviewing},
		{"no head keeps the legacy unbound path", false, model.CardMerged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, repo := openFixture(t)
			proj := seedProject(t, db, repo, "p", "true")
			obj := seedObjective(t, db, repo, proj, "o", "main")
			dev := commitCard(t, db, repo, obj, "main", "dev", "a.txt", "v1\n")
			review := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Title: "review",
				Tier: model.TierT2, Status: model.CardDone, Deps: []string{dev.ID}}
			if err := db.CreateCard(ctx, &review); err != nil {
				t.Fatal(err)
			}
			attempt := model.Attempt{ID: "a-review", Card: review.ID, Outcome: model.OutcomePassed, EndedAt: time.Now().UTC()}
			if tc.withBase {
				head, err := gitRev(dev.Worktree, "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				attempt.BaseCommit = head
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			appendVerdictEvent(t, db, dev.ID, `{"review_card_id":"review","review_attempt_id":"a-review","verdict":"pass","verdict_coordinate":{"status":"unknown"}}`)
			q := New(db)
			if err := q.Enqueue(ctx, dev.ID); err != nil {
				t.Fatal(err)
			}
			next := commitInWorktree(t, dev.Worktree, "a.txt", "v2\n", "author-v2")
			pass, bound, err := q.boundPassForMerge(ctx, repo, &dev.Card)
			if err != nil || bound != tc.withBase || pass.ReviewedHead != attempt.BaseCommit {
				t.Fatalf("pass = %+v, bound = %v, err = %v, want reviewer base %q", pass, bound, err, attempt.BaseCommit)
			}
			if err := q.Step(ctx, obj); err != nil {
				t.Fatal(err)
			}
			if got, err := db.GetCard(ctx, dev.ID); err != nil || got.Status != tc.want {
				t.Fatalf("dev status = %s, err = %v, want %s", got.Status, err, tc.want)
			}
			if ancestor(t, repo, next, "main") != (tc.want == model.CardMerged) {
				t.Fatalf("unexpected integration of new candidate %s", next)
			}
		})
	}
}

func TestMergeQueueLegacyPassWithoutBinding(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c-legacy", "legacy.txt", "v1\n")
	head1, _ := gitRev(repo, CardBranch(obj, c.ID))
	rev := model.Card{
		ID:        "rv-legacy",
		Objective: obj,
		Kind:      model.KindReview,
		Title:     "review",
		Tier:      model.TierT2,
		Status:    model.CardDone,
		Deps:      []string{c.ID},
	}
	if err := db.CreateCard(ctx, &rev); err != nil {
		t.Fatal(err)
	}
	att := model.Attempt{
		ID:         "a-rv-legacy",
		Card:       rev.ID,
		Index:      0,
		BaseCommit: head1,
		StartedAt:  time.Now().UTC(),
		EndedAt:    time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &att); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, c.ID, `{"review_card_id":"rv-legacy","review_attempt_id":"a-rv-legacy","verdict":"pass"}`)
	commitInWorktree(t, c.Worktree, "legacy.txt", "v2\n", "v2")

	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("legacy unbound pass card status = %+v %v, want merged", got, err)
	}
}

func TestMergeQueueUsesReviewerAttemptCheckoutOnReReview(t *testing.T) {
	t.Run("missing evidence keeps reviewer checkout pinned", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		c := commitCard(t, db, repo, obj, "main", "c-rerev-unpinned", "f.txt", "v1\n")
		head2 := commitInWorktree(t, c.Worktree, "f.txt", "v2\n", "v2")
		rev := model.Card{
			ID:        "rv-rerev-unpinned",
			Objective: obj,
			Kind:      model.KindReview,
			Title:     "review",
			Tier:      model.TierT2,
			Status:    model.CardDone,
			Deps:      []string{c.ID},
		}
		if err := db.CreateCard(ctx, &rev); err != nil {
			t.Fatal(err)
		}
		att := model.Attempt{
			ID:         "a-rv-2",
			Card:       rev.ID,
			Index:      1,
			BaseCommit: head2,
			StartedAt:  time.Now().UTC(),
			EndedAt:    time.Now().UTC(),
		}
		if err := db.CreateAttempt(ctx, &att); err != nil {
			t.Fatal(err)
		}
		appendVerdictEvent(t, db, c.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"`+att.ID+`","verdict":"pass","verdict_coordinate":{"status":"unknown"}}`)
		// Unreviewed commit lands after the re-review pass.
		commitInWorktree(t, c.Worktree, "f.txt", "v3\n", "v3")
		baseMain, _ := gitRev(repo, "main")

		q := New(db)
		if err := q.Enqueue(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		if gotMain, _ := gitRev(repo, "main"); gotMain != baseMain {
			t.Fatalf("main moved %s -> %s despite unreviewed commit after re-review", baseMain, gotMain)
		}
		got, err := db.GetCard(ctx, c.ID)
		if err != nil || got.Status != model.CardReviewing {
			t.Fatalf("card status = %+v %v, want reviewing", got, err)
		}
	})

	t.Run("stale evidence coordinate does not trap valid re-review pass", func(t *testing.T) {
		ctx := context.Background()
		db, repo := openFixture(t)
		proj := seedProject(t, db, repo, "p", "true")
		obj := seedObjective(t, db, repo, proj, "o", "main")
		c := commitCard(t, db, repo, obj, "main", "c-rerev-valid", "f.txt", "v1\n")
		baseMain, _ := gitRev(repo, "main")
		head1, _ := gitRev(repo, CardBranch(obj, c.ID))
		head2 := commitInWorktree(t, c.Worktree, "f.txt", "v2\n", "v2")
		rev := model.Card{
			ID:        "rv-rerev-valid",
			Objective: obj,
			Kind:      model.KindReview,
			Title:     "review",
			Tier:      model.TierT2,
			Status:    model.CardDone,
			Deps:      []string{c.ID},
		}
		if err := db.CreateCard(ctx, &rev); err != nil {
			t.Fatal(err)
		}
		att := model.Attempt{
			ID:         "a-rv-valid",
			Card:       rev.ID,
			Index:      1,
			BaseCommit: head2,
			StartedAt:  time.Now().UTC(),
			EndedAt:    time.Now().UTC(),
		}
		if err := db.CreateAttempt(ctx, &att); err != nil {
			t.Fatal(err)
		}
		appendVerdictEvent(t, db, c.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"`+att.ID+`","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseMain+`","head":"`+head1+`"}}`)

		q := New(db)
		if err := q.Enqueue(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
		if err := q.Step(ctx, obj); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetCard(ctx, c.ID)
		if err != nil || got.Status != model.CardMerged {
			t.Fatalf("card status = %+v %v, want merged", got, err)
		}
	})
}

func TestMergeQueueStalePassWithCanceledReviewNeedsInput(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	proj := seedProject(t, db, repo, "p", "true")
	obj := seedObjective(t, db, repo, proj, "o", "main")
	c := commitCard(t, db, repo, obj, "main", "c-canceled-rv", "f.txt", "v1\n")
	baseMain, _ := gitRev(repo, "main")
	head1, _ := gitRev(repo, CardBranch(obj, c.ID))
	rev := model.Card{
		ID:        "rv-canceled",
		Objective: obj,
		Kind:      model.KindReview,
		Title:     "review",
		Tier:      model.TierT2,
		Status:    model.CardCanceled,
		Deps:      []string{c.ID},
	}
	if err := db.CreateCard(ctx, &rev); err != nil {
		t.Fatal(err)
	}
	appendVerdictEvent(t, db, c.ID, `{"review_card_id":"`+rev.ID+`","review_attempt_id":"a-rv-canceled","verdict":"pass","verdict_coordinate":{"status":"bound","base":"`+baseMain+`","head":"`+head1+`"}}`)
	commitInWorktree(t, c.Worktree, "f.txt", "v2\n", "v2")

	q := New(db)
	if err := q.Enqueue(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if gotMain, _ := gitRev(repo, "main"); gotMain != baseMain {
		t.Fatalf("main moved %s -> %s despite stale pass", baseMain, gotMain)
	}
	got, err := db.GetCard(ctx, c.ID)
	if err != nil || got.Status != model.CardNeedsInput || got.WaitReason != "review_stale_at_merge" {
		t.Fatalf("card = %+v %v, want needs_input with wait_reason=review_stale_at_merge", got, err)
	}
	gotRev, err := db.GetCard(ctx, rev.ID)
	if err != nil || gotRev.Status != model.CardCanceled {
		t.Fatalf("review card = %+v %v, want canceled", gotRev, err)
	}
}
