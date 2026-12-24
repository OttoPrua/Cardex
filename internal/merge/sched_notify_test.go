package merge_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/merge"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@invalid",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func openSchedFixture(t *testing.T) (string, *store.Store, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "README.md")
	gitRun(t, repo, "commit", "-m", "base")
	return home, db, repo
}

func TestCanceledOnIntegrationDeliveredByScheduler(t *testing.T) {
	ctx := context.Background()
	home, db, repo := openSchedFixture(t)
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo, TestCmd: "true"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{
		ID: "o", Project: "p", Title: "o", Origin: "codex:operator",
		Mode: model.ModeManual, FreezeMode: model.FreezeFast,
		Status: model.ObjectiveActive, IntegrationBranch: "main",
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	oldHead := gitRun(t, repo, "rev-parse", "main")

	// Land a card commit on main, then advance main further to simulate
	// crash after update-ref + card cancel + later branch advance.
	card := model.Card{
		ID: "c-canceled-landed", Objective: obj.ID, Kind: model.KindDev, Title: "canceled",
		Tier: model.TierT2, Status: model.CardCanceled,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, repo, "worktree", "add", "--detach", wt, oldHead)
	t.Cleanup(func() { _ = exec.Command("git", "-C", repo, "worktree", "remove", "--force", wt).Run() })
	if err := os.WriteFile(filepath.Join(wt, "canceled.txt"), []byte("shipped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "canceled.txt")
	gitRun(t, wt, "commit", "-m", "canceled work")
	proposedSHA := gitRun(t, wt, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(wt, "later.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, wt, "add", "later.txt")
	gitRun(t, wt, "commit", "-m", "later commit")
	laterSHA := gitRun(t, wt, "rev-parse", "HEAD")
	gitRun(t, repo, "update-ref", "refs/heads/main", laterSHA, oldHead)

	intentData, err := json.Marshal(map[string]string{
		"operation_id":     "mop-test-canceled",
		"card_id":          card.ID,
		"objective_id":     obj.ID,
		"repo":             repo,
		"branch":           "main",
		"ref":              "refs/heads/main",
		"expected_old_sha": oldHead,
		"candidate_sha":    proposedSHA,
		"proposed_sha":     proposedSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + card.ID,
		Type:   "merge_intent",
		TS:     time.Now().UTC(),
		Data:   intentData,
	}); err != nil {
		t.Fatal(err)
	}

	var delivered []notify.Message
	runner := sched.New(home)
	runner.Notify = func(_ context.Context, msg notify.Message) error {
		delivered = append(delivered, msg)
		return nil
	}
	if err := runner.Tick(ctx); err != nil {
		t.Fatalf("sched tick: %v", err)
	}
	if got := gitRun(t, repo, "rev-parse", "main"); got != laterSHA {
		t.Fatalf("main ref changed %s -> %s", laterSHA, got)
	}
	qs, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(qs) != 1 {
		t.Fatalf("questions = %+v %v", qs, err)
	}
	if qs[0].ScopeKind != "objective" || qs[0].Scope != obj.ID {
		t.Fatalf("question scope = %s/%s, want objective/%s", qs[0].ScopeKind, qs[0].Scope, obj.ID)
	}
	if len(delivered) != 1 || delivered[0].QuestionID != qs[0].ID ||
		!strings.Contains(delivered[0].Text, card.ID) ||
		!strings.Contains(delivered[0].Text, proposedSHA) ||
		!strings.Contains(delivered[0].Text, "not reverted") {
		t.Fatalf("scheduler did not deliver canceled-on-integration alert: %+v", delivered)
	}
}

func TestApprovedPersistentMergeErrorNotDispatchedAsReadyByScheduler(t *testing.T) {
	ctx := context.Background()
	home, db, repo := openSchedFixture(t)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{\"loop\":{\"retry_backoff_seconds\":0}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo, TestCmd: "true"}); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{
		ID: "o", Project: "p", Title: "o", Origin: "codex:operator",
		Mode: model.ModeManual, FreezeMode: model.FreezeFast,
		Status: model.ObjectiveActive, IntegrationBranch: "main",
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "c-iso", Objective: obj.ID, Kind: model.KindDev, Title: "iso",
		Tier: model.TierT2, Status: model.CardMergeQueued,
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	mq := merge.New(db)
	for i := 0; i < 3; i++ {
		if err := mq.Step(ctx, obj.ID); err == nil {
			t.Fatalf("step %d returned nil", i+1)
		}
	}
	qs, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(qs) != 1 {
		t.Fatalf("questions = %+v %v", qs, err)
	}
	if _, err := question.New(db, nil).Answer(ctx, qs[0].ID, "approve"); err != nil {
		t.Fatalf("answer approve: %v", err)
	}
	// Scheduler tick must resume to merge_queued (never ready) and never launch a dev attempt.
	launched := false
	runner := sched.New(home)
	runner.Notify = func(_ context.Context, _ notify.Message) error { return nil }
	runner.Launch = func(_ context.Context, _, _ string) (int, error) {
		launched = true
		return 0, nil
	}
	// Tick returns the persistent merge error from step 1 of the reset streak.
	_ = runner.Tick(ctx)
	if launched {
		t.Fatal("scheduler wrongly launched a dev attempt for an approved merge_queued card")
	}
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMergeQueued {
		t.Fatalf("card after tick = %+v %v, want merge_queued", got, err)
	}
	if attempts, err := db.ListAttempts(ctx, card.ID); err != nil || len(attempts) != 0 {
		t.Fatalf("unexpected dev attempts = %+v %v", attempts, err)
	}
}
