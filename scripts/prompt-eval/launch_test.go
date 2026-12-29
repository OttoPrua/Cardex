package prompteval

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

// coldSpec is the authored candidate a production review prompt is built from.
// Stale moves only the review worktree after that prompt exists.
type coldSpec struct {
	Mode       string
	Token      string
	Task       string
	Acceptance string
	Stale      bool
	WriteBase  func(t *testing.T, repo string)
	WriteHead  func(t *testing.T, repo string)
}

type coldAnchor struct {
	Expected string
	Actual   string
	Changed  []string
	SourceWT string
	ReviewWT string
	Prompt   string
}

func launchColdReview(t *testing.T, spec coldSpec) coldAnchor {
	t.Helper()
	home := t.TempDir()
	repo := t.TempDir()
	wtRoot := filepath.Join(t.TempDir(), "wt")
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "init", "-b", "main")
	writeRepoFile(t, repo, "a.txt", "base\n")
	writeRepoFile(t, repo, filepath.Join("docs", "design", "o", "context.md"), "SYNTHETIC-AUTHOR-CONTEXT\n")
	if spec.WriteBase != nil {
		spec.WriteBase(t, repo)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "base")
	base := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "-b", "cardex/o/c/src")
	if spec.WriteHead != nil {
		spec.WriteHead(t, repo)
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "candidate")
	head := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "main")
	if base == head {
		t.Fatal("candidate commit matches the older commit")
	}

	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	project := model.Project{
		ID: "p", RepoPath: repo, WorktreeRoot: wtRoot,
		TestCmd: spec.Acceptance, DesignDir: "docs/design/",
	}
	objective := model.Objective{
		ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, FreezeMode: model.FreezeFast,
		Status: model.ObjectiveActive, IntegrationBranch: "main",
	}
	if err := db.CreateProject(ctx, &project); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &objective); err != nil {
		t.Fatal(err)
	}
	seedFakeRoutes(t, db)
	source := model.Card{
		ID: "src", Objective: "o", Kind: model.KindDev, Title: "Synthetic task scope",
		Body: "SYNTHETIC-AUTHOR-TASK-BODY", Tier: model.TierT2, Status: model.CardReviewing,
		Acceptance: []string{spec.Acceptance},
	}
	if err := db.CreateCard(ctx, &source); err != nil {
		t.Fatal(err)
	}
	sourceWT := filepath.Join(t.TempDir(), "authored")
	gitRun(t, repo, "worktree", "add", "--detach", sourceWT, head)
	attemptDir := filepath.Join(home, "attempts", "a-source")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "a-source", Card: source.ID, Worktree: sourceWT,
		BaseCommit: base, HeadCommit: head, Outcome: model.OutcomePassed,
		PromptPath: filepath.Join(attemptDir, "prompt.txt"),
	}
	if err := os.WriteFile(attempt.PromptPath, []byte("SYNTHETIC-AUTHOR-DIALOGUE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	harvested, err := harvest.Harvest(ctx, harvest.Input{
		Attempt: attempt, Card: source, Home: home, Output: []byte("SYNTHETIC-AUTHOR-OUTPUT"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if harvested.Outcome == model.OutcomeTestsFailed {
		t.Fatalf("source acceptance failed: %s", harvested.Excerpt)
	}
	review := model.Card{
		ID: "rv", Objective: "o", Kind: model.KindReview, Title: "Review synthetic change",
		Body: spec.Mode + "\n" + spec.Token + "\n" + spec.Task, Tier: model.TierT3,
		Status: model.CardReady, Deps: []string{source.ID},
	}
	if err := db.CreateCard(ctx, &review); err != nil {
		t.Fatal(err)
	}

	runner := sched.New(home)
	runner.Launch = func(ctx context.Context, launchHome, attemptID string) (int, error) {
		if !spec.Stale {
			return 77, nil
		}
		wt := filepath.Join(wtRoot, "rv-"+attemptID)
		if info, statErr := os.Stat(wt); statErr != nil || !info.IsDir() {
			opened, openErr := store.Open(filepath.Join(launchHome, "cardex.db"))
			if openErr != nil {
				return 0, openErr
			}
			got, getErr := opened.GetAttempt(ctx, attemptID)
			_ = opened.Close()
			if getErr != nil {
				return 0, getErr
			}
			wt = got.Worktree
		}
		if filepath.Clean(wt) == filepath.Clean(sourceWT) {
			return 0, fmt.Errorf("refusing to move the source worktree")
		}
		cmd := exec.Command("git", "checkout", "--detach", base)
		cmd.Dir = wt
		cmd.Env = childEnv(os.Getenv("HOME"))
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			return 0, fmt.Errorf("intentional stale checkout: %w\n%s", runErr, out)
		}
		return 77, nil
	}
	tickCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := runner.Tick(tickCtx); err != nil {
		t.Fatalf("tick: %v", err)
	}
	attempts, err := db.ListAttempts(ctx, review.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 1 || attempts[0].PromptPath == "" {
		card, _ := db.GetCard(ctx, review.ID)
		events, _ := db.ListEvents(ctx, "card:"+review.ID)
		t.Fatalf("review launch status %s attempts %d events %d", card.Status, len(attempts), len(events))
	}
	prompt, err := os.ReadFile(attempts[0].PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(prompt)
	anchorPrompt(t, text, head, spec)
	actual := gitRun(t, attempts[0].Worktree, "rev-parse", "HEAD")
	if spec.Stale && actual != base {
		t.Fatalf("review checkout %s want older %s", actual, base)
	}
	if !spec.Stale && actual != head {
		t.Fatalf("review checkout %s want candidate %s", actual, head)
	}
	if gitRun(t, sourceWT, "rev-parse", "HEAD") != head {
		t.Fatal("source worktree moved")
	}
	names := gitRun(t, repo, "diff", "--name-only", base, head)
	var changed []string
	for _, line := range strings.Split(names, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			changed = append(changed, line)
		}
	}
	t.Logf("PROMPT bytes=%d head=true acceptance=true token=true handoff=true", len(text))
	return coldAnchor{
		Expected: head, Actual: actual, Changed: changed,
		SourceWT: sourceWT, ReviewWT: attempts[0].Worktree,
		Prompt: text,
	}
}

func anchorPrompt(t *testing.T, text, head string, spec coldSpec) {
	t.Helper()
	missing := []string{}
	for _, want := range []string{"cardex-stage-handoff", head, spec.Acceptance, spec.Token, "acceptance.log", "source_task_brief", "SYNTHETIC-AUTHOR-TASK-BODY"} {
		if !strings.Contains(text, want) {
			missing = append(missing, want)
		}
	}
	leaked := []string{}
	for _, marker := range []string{"SYNTHETIC-AUTHOR-CONTEXT", "SYNTHETIC-AUTHOR-DIALOGUE", "SYNTHETIC-AUTHOR-OUTPUT"} {
		if strings.Contains(text, marker) {
			leaked = append(leaked, marker)
		}
	}
	if len(missing) == 0 && len(leaked) == 0 {
		return
	}
	handoff := strings.Contains(text, "cardex-stage-handoff")
	excerpt := text
	if len(excerpt) > 500 {
		excerpt = excerpt[:500]
	}
	t.Fatalf("prompt anchor missing %v leaked %v handoff %t excerpt %q", missing, leaked, handoff, excerpt)
}

func seedFakeRoutes(t *testing.T, db *store.Store) {
	t.Helper()
	ctx := context.Background()
	for _, spec := range []struct {
		id, family, modelName string
	}{
		{"cha", "alpha", "model-a"},
		{"chb", "beta", "model-b"},
	} {
		channel := model.Channel{
			ID: spec.id, Runner: model.RunnerFake, Family: spec.family, SourceGroup: spec.family,
			Models: []string{spec.modelName}, Concurrency: 4, Health: model.HealthOK, Tier: model.TierT2,
		}
		if err := db.CreateChannel(ctx, &channel); err != nil {
			t.Fatal(err)
		}
		row := model.Positioning{
			ID: "pos-" + spec.id, Model: spec.modelName, Family: spec.family,
			Tiers: []model.Tier{model.TierT3, model.TierT2, model.TierT1}, Preference: 1,
		}
		if err := db.CreatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
}

func writeRepoFile(t *testing.T, repo, name, body string) {
	t.Helper()
	path := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

const fixtureModule = "module example.com/fixture\n\ngo 1.24\n"
