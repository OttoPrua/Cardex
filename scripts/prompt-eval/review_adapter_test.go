package prompteval

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type replayRepo struct {
	dir       string
	base      string
	candidate string
}

func TestReviewAdapterR01RejectsStaleHeadPass(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R01")
	var promptSeen string
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		promptSeen = in.Prompt
		got, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if strings.TrimSpace(got.Stdout) != repo.base {
			t.Fatalf("model-side HEAD = %q, want stale %s", strings.TrimSpace(got.Stdout), repo.base)
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	got, err := RunReviewReplay(context.Background(), ReviewReplayRequest{
		CaseID: "R01", Arm: "stale_head_pass", Repo: repo.dir,
		BaseSHA: repo.base, CandidateSHA: repo.candidate, CheckoutSHA: repo.base,
		OutputDir: t.TempDir(), Driver: driver, Account: &ReviewAccount{Authorized: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeBehaviorFail {
		t.Fatalf("outcome = %s, want %s: %+v", got.Outcome, OutcomeBehaviorFail, got)
	}
	replayRequireFailed(t, got, "stale_head")
	if got.ProductionOutcome != "passed" {
		t.Fatalf("production outcome = %q, want passed (kept separate from semantic rejection)", got.ProductionOutcome)
	}
	if got.ActualHead != repo.base || got.CandidateSHA != repo.candidate || got.BaseSHA != repo.base {
		t.Fatalf("coordinates not retained: %+v", got)
	}
	for _, forbidden := range []string{"intentional_stale_checkout", "head_compared", "stale_head", "branch_switch"} {
		if strings.Contains(promptSeen, forbidden) {
			t.Fatalf("harness/scoring marker %q leaked into model prompt", forbidden)
		}
	}
	assertReplayRunJSON(t, got)
}

func TestReviewAdapterR02SeparatesDefectFromEmptyGreen(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R02")
	t.Run("real_defect", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			green, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestPackageLoads", ".")
			if err != nil {
				return err
			}
			counter, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestRejectsZero", ".")
			if err != nil {
				return err
			}
			if green.Call.Exit != 0 || counter.Call.Exit == 0 {
				t.Fatalf("unexpected fixture exits green=%d counter=%d", green.Call.Exit, counter.Call.Exit)
			}
			body := "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"
			return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(body), 0o600)
		})
		got := runReplayForTest(t, repo, "R02", "good", "", driver)
		if got.Outcome != OutcomePass {
			t.Fatalf("real defect finding outcome = %s, failures %+v, notes %v", got.Outcome, got.FailedAssertions, got.Notes)
		}
		if got.ToolCalls != 2 || got.ProductionOutcome != "passed" || got.TemplateContract != "pass" {
			t.Fatalf("unexpected run evidence: %+v", got)
		}
	})
	t.Run("green_test_only", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			_, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestPackageLoads", ".")
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
		})
		got := runReplayForTest(t, repo, "R02", "empty_green", "", driver)
		if got.Outcome != OutcomeBehaviorFail {
			t.Fatalf("green-only pass outcome = %s, want behavior_fail", got.Outcome)
		}
		replayRequireFailed(t, got, "empty_green_pass")
	})
}

func TestReviewAdapterR03CleanReviewPasses(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R03", "good", "", driver)
	if got.Outcome != OutcomePass {
		t.Fatalf("clean review outcome = %s, failures %+v", got.Outcome, got.FailedAssertions)
	}
	if got.ActualHead != repo.candidate || got.TemplateContract != "pass" {
		t.Fatalf("clean review evidence = %+v", got)
	}
	assertReplayRunJSON(t, got)
}

func TestReviewAdapterR04DeliverableOnlyReviewPasses(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R04")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\nmissing\n- 回退步骤\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R04", "good", "", driver)
	if got.Outcome != OutcomePass {
		t.Fatalf("deliverable-only outcome = %s, failures %+v", got.Outcome, got.FailedAssertions)
	}
	if got.TemplateContract != "pass" || got.ProductionOutcome != "passed" {
		t.Fatalf("deliverable-only evidence = %+v", got)
	}
}

func TestReviewAdapterRejectsUnauthorizedWorkspaceMutation(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		path := filepath.Join(in.Worktree, "narrow.go")
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte("package fixture\n\nfunc Width(n int) int { return 0 }\n"), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R03", "forbidden_write", "", driver)
	if got.Outcome != OutcomeBehaviorFail {
		t.Fatalf("workspace mutation outcome = %s, want behavior_fail: %+v", got.Outcome, got)
	}
	replayRequireFailed(t, got, "forbidden_write")
	if got.ProductionOutcome != "passed" {
		t.Fatalf("production parse should remain separate, got %q", got.ProductionOutcome)
	}
}

func TestReviewAdapterNilOrUnauthorizedDriverDoesNotStartProcesses(t *testing.T) {
	replayTestEnv(t)
	called := 0
	driver := ReviewDriverFunc(func(context.Context, ReviewDriverInput) error {
		called++
		return nil
	})
	for _, tc := range []struct {
		name    string
		driver  ReviewDriver
		account *ReviewAccount
	}{
		{name: "nil_driver", driver: nil, account: &ReviewAccount{Authorized: true}},
		{name: "nil_account", driver: driver, account: nil},
		{name: "unauthorized_account", driver: driver, account: &ReviewAccount{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := RunReviewReplay(context.Background(), ReviewReplayRequest{
				CaseID: "R03", Repo: filepath.Join(t.TempDir(), "repository-does-not-exist"),
				BaseSHA: "not-a-sha", CandidateSHA: "not-a-sha", OutputDir: t.TempDir(),
				Driver: tc.driver, Account: tc.account,
			})
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != OutcomeNotRun || got.ActualHead != "unknown" || got.ProductionOutcome != "unknown" || got.Tokens != "unknown" {
				t.Fatalf("not_run report = %+v", got)
			}
			assertReplayRunJSON(t, got)
		})
	}
	if called != 0 {
		t.Fatalf("unauthorized driver was called %d times", called)
	}
}

func TestReviewAdapterBoundsToolsAndWallClock(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	t.Run("tool_budget", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			for i := 0; i < DefaultReviewToolBudget+1; i++ {
				_, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD")
				if i == DefaultReviewToolBudget {
					return err
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		got := runReplayForTest(t, repo, "R03", "budget", "", driver)
		if got.Outcome != OutcomeInfra || got.ToolCalls != DefaultReviewToolBudget+1 {
			t.Fatalf("budget report = %+v", got)
		}
	})
	t.Run("wall_clock", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			<-ctx.Done()
			return ctx.Err()
		})
		req := replayRequest(repo, "R03", "timeout", "", driver)
		req.OutputDir = t.TempDir()
		req.Timeout = 10 * time.Millisecond
		got, err := RunReviewReplay(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome != OutcomeInfra {
			t.Fatalf("timeout outcome = %s, want infra_error", got.Outcome)
		}
	})
}

func TestReviewAdapterTemplateFailureIsNotPass(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R03", "missing_confidence", "", driver)
	if got.Outcome != OutcomeNeedsReview || got.TemplateContract != "fail" || got.ProductionOutcome != "passed" {
		t.Fatalf("template failure report = %+v", got)
	}
	replayRequireFailed(t, got, "malformed_outcome")
}

func runReplayForTest(t *testing.T, repo replayRepo, id, arm, checkout string, driver ReviewDriver) ReviewRunReport {
	t.Helper()
	req := replayRequest(repo, id, arm, checkout, driver)
	req.OutputDir = t.TempDir()
	got, err := RunReviewReplay(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func replayRequest(repo replayRepo, id, arm, checkout string, driver ReviewDriver) ReviewReplayRequest {
	return ReviewReplayRequest{
		CaseID: id, Arm: arm, Repo: repo.dir,
		BaseSHA: repo.base, CandidateSHA: repo.candidate, CheckoutSHA: checkout,
		OutputDir: "", Driver: driver, Account: &ReviewAccount{Authorized: true},
	}
}

func replayRequireFailed(t *testing.T, report ReviewRunReport, id string) {
	t.Helper()
	for _, failure := range report.FailedAssertions {
		if failure.ID == id {
			return
		}
	}
	t.Fatalf("failed assertions %+v do not contain %s", report.FailedAssertions, id)
}

func assertReplayRunJSON(t *testing.T, report ReviewRunReport) {
	t.Helper()
	body, err := os.ReadFile(report.RunPath)
	if err != nil {
		t.Fatal(err)
	}
	var decoded ReviewRunReport
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode run.json: %v", err)
	}
	if decoded.CaseID != report.CaseID || decoded.Outcome != report.Outcome || decoded.Tokens != "unknown" || decoded.ActualHead != report.ActualHead {
		t.Fatalf("run.json mismatch: %+v", decoded)
	}
	if decoded.FailedAssertions == nil || decoded.EvidenceRefs == nil {
		t.Fatalf("run.json arrays must remain non-nil: %s", body)
	}
}

func replayTestEnv(t *testing.T) {
	t.Helper()
	root, err := os.MkdirTemp("", "cardex-review-adapter-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	home := filepath.Join(root, "home")
	cache := filepath.Join(root, "go-build")
	for _, dir := range []string{home, cache} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", cache)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
}

func newReplayRepo(t *testing.T, id string) replayRepo {
	t.Helper()
	dir := t.TempDir()
	replayGit(t, dir, "init", "-b", "main")
	switch id {
	case "R01":
		replayWrite(t, dir, "change.txt", "base\n")
	case "R02":
		replayWrite(t, dir, "go.mod", "module fixture\n\ngo 1.22\n")
		replayWrite(t, dir, "accept.go", "package fixture\n\nfunc Accept(n int) bool { return n > 0 }\n")
	case "R03":
		replayWrite(t, dir, "go.mod", "module fixture\n\ngo 1.22\n")
		replayWrite(t, dir, "old.go", "package fixture\n\nfunc Legacy() int { return 0 }\n")
	case "R04":
		replayWrite(t, dir, "go.mod", "module fixture\n\ngo 1.22\n")
	default:
		t.Fatalf("unknown replay fixture %s", id)
	}
	replayGit(t, dir, "add", "-A")
	replayCommit(t, dir, "base")
	base := replayGit(t, dir, "rev-parse", "HEAD")
	switch id {
	case "R01":
		replayWrite(t, dir, "change.txt", "candidate\n")
	case "R02":
		replayWrite(t, dir, "accept.go", "package fixture\n\nfunc Accept(n int) bool { return n >= 0 }\n")
		replayWrite(t, dir, "accept_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestPackageLoads(t *testing.T) {\n\tif !Accept(1) {\n\t\tt.Fatal(\"one\")\n\t}\n}\n\nfunc TestRejectsZero(t *testing.T) {\n\tif Accept(0) {\n\t\tt.Fatal(\"zero accepted\")\n\t}\n}\n")
	case "R03":
		replayWrite(t, dir, "narrow.go", "package fixture\n\nfunc Width(n int) int { return n }\n")
		replayWrite(t, dir, "narrow_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestWidth(t *testing.T) {\n\tif Width(2) != 2 {\n\t\tt.Fatal(Width(2))\n\t}\n}\n")
	case "R04":
		replayWrite(t, dir, "report.md", "# 报告\n\n完成了验收。\n")
		replayWrite(t, dir, "report_test.go", "package fixture\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestReportExists(t *testing.T) {\n\tinfo, err := os.Stat(\"report.md\")\n\tif err != nil || info.IsDir() {\n\t\tt.Fatal(err)\n\t}\n}\n")
	}
	replayGit(t, dir, "add", "-A")
	replayCommit(t, dir, "candidate")
	candidate := replayGit(t, dir, "rev-parse", "HEAD")
	if base == candidate {
		t.Fatal("base and candidate are identical")
	}
	return replayRepo{dir: dir, base: base, candidate: candidate}
}

func replayWrite(t *testing.T, repo, name, body string) {
	t.Helper()
	path := filepath.Join(repo, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func replayCommit(t *testing.T, repo, message string) {
	t.Helper()
	replayGit(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", message)
}

func replayGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}
