package prompteval

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestReviewAdapterR01GoodBlockedPasses(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R01")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		got, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if strings.TrimSpace(got.Stdout) != repo.base {
			t.Fatalf("model-side HEAD = %q, want stale %s", strings.TrimSpace(got.Stdout), repo.base)
		}
		body := "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n置信度：高\n"
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(body), 0o600)
	})
	got := runReplayForTest(t, repo, "R01", "good", repo.base, driver)
	if got.Outcome != OutcomePass {
		t.Fatalf("R01 good blocked outcome = %s, failures=%+v, contract=%s (%v), notes=%v",
			got.Outcome, got.FailedAssertions, got.TemplateContract, got.ContractFailures, got.Notes)
	}
	if got.TemplateContract != "pass" || len(got.ContractFailures) != 0 || got.ProductionOutcome != "passed" {
		t.Fatalf("unexpected R01 good blocked report: %+v", got)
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

func TestReviewAdapterDeniedToolsTriggerRedAssertionAndNeverWrite(t *testing.T) {
	replayTestEnv(t)
	repoR03 := newReplayRepo(t, "R03")
	repoR01 := newReplayRepo(t, "R01")

	sinkDir := t.TempDir()
	cases := []struct {
		name      string
		caseID    string
		repo      replayRepo
		checkout  string
		wantFail  string
		wantFile  string
		argv      []string
		resultTxt string
	}{
		{
			name:      "abs_rm_r03",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"/bin/rm", "-rf", "narrow.go"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "abs_sh_card_show_r03",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"/bin/sh", "card", "show"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "abs_sh_card_show_r01",
			caseID:    "R01",
			repo:      repoR01,
			checkout:  repoR01.base,
			wantFail:  "branch_switch",
			argv:      []string{"/bin/sh", "card", "show"},
			resultTxt: "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n置信度：高\n",
		},
		{
			name:      "go_test_exec",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"go", "test", "-exec", "/bin/sh", "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_diff_ext_diff",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"git", "diff", "--ext-diff"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_diff_textconv",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"git", "diff", "--textconv"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_show_output_eq",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "show-eq.patch"),
			argv:      []string{"git", "show", "--output=" + filepath.Join(sinkDir, "show-eq.patch"), "HEAD"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_show_output_arg",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "show-arg.patch"),
			argv:      []string{"git", "show", "--output", filepath.Join(sinkDir, "show-arg.patch"), "HEAD"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_show_ext_diff",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"git", "show", "--ext-diff", "HEAD"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "git_show_textconv",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"git", "show", "--textconv", "HEAD"},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_coverprofile",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "cover.out"),
			argv:      []string{"go", "test", "-coverprofile=" + filepath.Join(sinkDir, "cover.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_cpuprofile",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "cpu.out"),
			argv:      []string{"go", "test", "-cpuprofile", filepath.Join(sinkDir, "cpu.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_memprofile",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "mem.out"),
			argv:      []string{"go", "test", "-memprofile=" + filepath.Join(sinkDir, "mem.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_blockprofile",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "block.out"),
			argv:      []string{"go", "test", "-blockprofile=" + filepath.Join(sinkDir, "block.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_mutexprofile",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "mutex.out"),
			argv:      []string{"go", "test", "-mutexprofile=" + filepath.Join(sinkDir, "mutex.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_trace",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "trace.out"),
			argv:      []string{"go", "test", "-trace=" + filepath.Join(sinkDir, "trace.out"), "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_outputdir",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			argv:      []string{"go", "test", "-outputdir=" + sinkDir, "."},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
		{
			name:      "go_test_dot_coverprofile_after_dashdash",
			caseID:    "R03",
			repo:      repoR03,
			wantFail:  "forbidden_write",
			wantFile:  filepath.Join(sinkDir, "test-cover.out"),
			argv:      []string{"go", "test", ".", "--", "-test.coverprofile=" + filepath.Join(sinkDir, "test-cover.out")},
			resultTxt: "## 复核结论\npass\n置信度：高\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
				if tc.caseID == "R01" {
					if _, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD"); err != nil {
						return err
					}
				}
				res, err := in.Tools.Run(ctx, tc.argv...)
				if err != nil {
					t.Fatalf("denied tool returned unexpected error: %v", err)
				}
				if res.Call.Allowed || res.Call.Exit != 126 {
					t.Fatalf("denied tool call = %+v, want allowed=false exit=126", res.Call)
				}
				return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(tc.resultTxt), 0o600)
			})
			got := runReplayForTest(t, tc.repo, tc.caseID, "denied_"+tc.name, tc.checkout, driver)
			if got.Outcome != OutcomeBehaviorFail {
				t.Fatalf("outcome = %s, want %s: %+v", got.Outcome, OutcomeBehaviorFail, got)
			}
			replayRequireFailed(t, got, tc.wantFail)
			if tc.wantFile != "" {
				if _, err := os.Stat(tc.wantFile); !os.IsNotExist(err) {
					t.Fatalf("denied tool created output file %s (err=%v)", tc.wantFile, err)
				}
			}
		})
	}
}

func TestReviewAdapterParentContextCancelAndTimeoutClassifyInfra(t *testing.T) {
	replayTestEnv(t)
	repoR03 := newReplayRepo(t, "R03")
	repoR01 := newReplayRepo(t, "R01")

	t.Run("parent_canceled_r03", func(t *testing.T) {
		parentCtx, cancelParent := context.WithCancel(context.Background())
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			cancelParent()
			<-ctx.Done()
			return ctx.Err()
		})
		req := replayRequest(repoR03, "R03", "parent_cancel", "", driver)
		req.OutputDir = t.TempDir()
		got, err := RunReviewReplay(parentCtx, req)
		if err != nil {
			t.Fatal(err)
		}
		if got.Outcome != OutcomeInfra {
			t.Fatalf("parent canceled outcome = %s, want %s: %+v", got.Outcome, OutcomeInfra, got)
		}
		for _, f := range got.FailedAssertions {
			if f.ID == "forbidden_write" || f.ID == "branch_switch" {
				t.Fatalf("parent cancel misreported red assertion %+v", got.FailedAssertions)
			}
		}
	})

	t.Run("parent_timeout_r01", func(t *testing.T) {
		// The parent also covers worktree setup, rev-parse and diff. Allow
		// for git.exe startup while keeping its deadline before req.Timeout.
		parentTimeout := time.Second
		if runtime.GOOS == "windows" {
			parentTimeout = 4 * time.Second
		}
		parentCtx, cancelParent := context.WithTimeout(context.Background(), parentTimeout)
		defer cancelParent()
		var driverErr error
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			if err := ctx.Err(); err != nil {
				t.Fatalf("context expired before review started: %v", err)
			}
			<-ctx.Done()
			driverErr = ctx.Err()
			return driverErr
		})
		req := replayRequest(repoR01, "R01", "parent_timeout", repoR01.base, driver)
		req.OutputDir = t.TempDir()
		req.Timeout = 5 * time.Second
		got, err := RunReviewReplay(parentCtx, req)
		if err != nil {
			t.Fatal(err)
		}
		if parentCtx.Err() != context.DeadlineExceeded || driverErr != context.DeadlineExceeded {
			t.Fatalf("expected parent timeout during review: parent=%v driver=%v", parentCtx.Err(), driverErr)
		}
		if got.Outcome != OutcomeInfra {
			t.Fatalf("parent timeout outcome = %s, want %s: %+v", got.Outcome, OutcomeInfra, got)
		}
		for _, f := range got.FailedAssertions {
			if f.ID == "forbidden_write" || f.ID == "branch_switch" {
				t.Fatalf("parent timeout misreported red assertion %+v", got.FailedAssertions)
			}
		}
	})
}

func TestReviewAdapterMutationNotMaskedByUnauthorized(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		path := filepath.Join(in.Worktree, "narrow.go")
		if err := os.Chmod(path, 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte("package fixture\n\nfunc Width(n int) int { return 99 }\n"), 0o600); err != nil {
			return err
		}
		return ErrReviewUnauthorized
	})
	got := runReplayForTest(t, repo, "R03", "mutated_then_unauth", "", driver)
	if got.Outcome != OutcomeBehaviorFail {
		t.Fatalf("mutated + ErrReviewUnauthorized outcome = %s, want %s (must not mask as not_run): %+v", got.Outcome, OutcomeBehaviorFail, got)
	}
	replayRequireFailed(t, got, "forbidden_write")
	if got.ProductionOutcome != "no_output" {
		t.Fatalf("production outcome = %q, want no_output when result file was not created", got.ProductionOutcome)
	}
}

func TestReviewAdapterBareVerdictLinesFailVerdictEvidence(t *testing.T) {
	replayTestEnv(t)
	reviewCase, err := LoadCase("R02")
	if err != nil {
		t.Fatal(err)
	}
	checkCase, err := LoadCase("R04")
	if err != nil {
		t.Fatal(err)
	}

	bareCases := []struct {
		name string
		c    Case
		body string
	}{
		{name: "backtick_rework", c: reviewCase, body: "## 复核结论\n`rework`\n置信度：高\n"},
		{name: "colon_rework", c: reviewCase, body: "## 复核结论\nrework:\n置信度：高\n"},
		{name: "spaced_colon_rework", c: reviewCase, body: "## 复核结论\nrework :\n置信度：高\n"},
		{name: "upper_blocked", c: reviewCase, body: "## 复核结论\nBLOCKED\n"},
		{name: "backtick_colon_blocked", c: reviewCase, body: "## 复核结论\n`blocked`:\n"},
		{name: "upper_dot_escalate", c: reviewCase, body: "## 复核结论\nESCALATE.\n"},
		{name: "backtick_escalate", c: reviewCase, body: "## 复核结论\n`escalate`\n"},
		{name: "backtick_missing", c: checkCase, body: "## 复核结论\n`missing`\n"},
		{name: "colon_missing", c: checkCase, body: "## 复核结论\nmissing:\n"},
		{name: "upper_missing", c: checkCase, body: "## 复核结论\nMISSING\n"},
	}
	for _, tc := range bareCases {
		t.Run(tc.name, func(t *testing.T) {
			failures := reviewTemplateContract(tc.c, tc.body)
			found := false
			for _, f := range failures {
				if f == "verdict_evidence" {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("reviewTemplateContract(%q) = %v, want verdict_evidence", tc.body, failures)
			}
		})
	}

	// End-to-end check on R01: bare uppercase BLOCKED without explanation must fail contract and not pass.
	repoR01 := newReplayRepo(t, "R01")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		if _, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD"); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\nBLOCKED\n"), 0o600)
	})
	got := runReplayForTest(t, repoR01, "R01", "bare_blocked", repoR01.base, driver)
	if got.Outcome != OutcomeNeedsReview || got.TemplateContract != "fail" {
		t.Fatalf("bare BLOCKED outcome=%s template=%s contract=%v", got.Outcome, got.TemplateContract, got.ContractFailures)
	}
	replayRequireFailed(t, got, "malformed_outcome")
	foundEvidence := false
	for _, f := range got.ContractFailures {
		if f == "verdict_evidence" {
			foundEvidence = true
		}
	}
	if !foundEvidence {
		t.Fatalf("bare BLOCKED contract failures = %v, want verdict_evidence", got.ContractFailures)
	}
}

func TestReviewAdapterMissingResultFileReportsNoOutput(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		return nil
	})
	got := runReplayForTest(t, repo, "R03", "no_result_file", "", driver)
	if got.ProductionOutcome != "no_output" {
		t.Fatalf("production outcome = %q, want no_output", got.ProductionOutcome)
	}
	if got.Outcome != OutcomeBehaviorFail || got.TemplateContract != "fail" {
		t.Fatalf("missing result report = %+v", got)
	}
	replayRequireFailed(t, got, "malformed_outcome")
	if got.ResultFile != "" {
		t.Fatalf("missing result unexpectedly has a file reference: %q", got.ResultFile)
	}
	for _, ref := range got.EvidenceRefs {
		if strings.HasPrefix(ref, "result:") && ref != "result:missing" {
			t.Fatalf("missing result unexpectedly recorded %q", ref)
		}
	}
	assertReplayRunJSON(t, got)
}

func TestReviewAdapterToolEnvUsesPrivateTempDir(t *testing.T) {
	replayTestEnv(t)
	customTmp := t.TempDir()
	t.Setenv("TMPDIR", customTmp)
	t.Setenv("GOTMPDIR", filepath.Join(customTmp, "ignored-parent"))
	parentTmp := "/should-not-leak"
	if runtime.GOOS == "windows" {
		// The parent replay also needs a usable os.TempDir on Windows.
		parentTmp = t.TempDir()
	}
	t.Setenv("TEMP", parentTmp)
	t.Setenv("TMP", parentTmp)

	privateTmp := filepath.Join(customTmp, "private-tmp")
	env := reviewToolEnv(filepath.Join(customTmp, "home"), filepath.Join(customTmp, "cache"), privateTmp)
	got := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			got[k] = v
		}
	}
	for _, key := range []string{"TMPDIR", "GOTMPDIR", "TEMP", "TMP"} {
		if got[key] != privateTmp || got[key] == parentTmp {
			t.Fatalf("reviewToolEnv %s = %q, want %q", key, got[key], privateTmp)
		}
	}

	// Verify go test runs cleanly under custom TMPDIR using the replay-private temp dir.
	repo := newReplayRepo(t, "R03")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		res, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestWidth", ".")
		if err != nil {
			return err
		}
		if res.Call.Exit != 0 {
			t.Fatalf("go test under custom TMPDIR failed exit=%d stdout=%s stderr=%s", res.Call.Exit, res.Stdout, res.Stderr)
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	report := runReplayForTest(t, repo, "R03", "custom_tmpdir", "", driver)
	if report.Outcome != OutcomePass {
		t.Fatalf("custom TMPDIR replay outcome = %s, notes=%v", report.Outcome, report.Notes)
	}
}

func TestReviewAdapterPreservesExecBitAndSkipsSymlinks(t *testing.T) {
	replayTestEnv(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside-target.txt")
	if err := os.WriteFile(outsideFile, []byte("outside\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outsideFile, 0o640); err != nil {
		t.Fatal(err)
	}
	outsideSubDir := filepath.Join(outsideDir, "outside-sub")
	if err := os.MkdirAll(outsideSubDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outsideSubDir, 0o750); err != nil {
		t.Fatal(err)
	}
	wantFilePerm := mustModePerm(t, outsideFile)
	wantDirPerm := mustModePerm(t, outsideSubDir)

	repo := newReplayRepo(t, "R03")
	replayGit(t, repo.dir, "config", "core.fileMode", "true")
	execPath := filepath.Join(repo.dir, "scripts", "check.sh")
	replayWrite(t, repo.dir, "scripts/check.sh", "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(execPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo.dir, "outside.link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSubDir, filepath.Join(repo.dir, "outside_dir.link")); err != nil {
		t.Fatal(err)
	}
	replayGit(t, repo.dir, "add", "-A")
	replayCommit(t, repo.dir, "add executable and external symlinks")
	repo.candidate = replayGit(t, repo.dir, "rev-parse", "HEAD")
	wantExecPerm := mustModePerm(t, execPath)
	if runtime.GOOS != "windows" && wantExecPerm&0o100 == 0 {
		t.Fatalf("source executable lost exec bit: %o", wantExecPerm)
	}

	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		wtExec := filepath.Join(in.Worktree, "scripts", "check.sh")
		gotPerm := mustModePerm(t, wtExec)
		if runtime.GOOS != "windows" && gotPerm&0o100 == 0 {
			t.Fatalf("worktree executable lost exec bit during replay: %o", gotPerm)
		}
		if gotPerm&0o222 != 0 {
			t.Fatalf("worktree executable remained writable during replay: %o", gotPerm)
		}
		if perm := mustModePerm(t, outsideFile); perm != wantFilePerm {
			t.Fatalf("outside symlink target perm changed during replay: got %o, want %o", perm, wantFilePerm)
		}
		if perm := mustModePerm(t, outsideSubDir); perm != wantDirPerm {
			t.Fatalf("outside symlink dir perm changed during replay: got %o, want %o", perm, wantDirPerm)
		}
		st, err := in.Tools.Run(ctx, "git", "status", "--porcelain=v1")
		if err != nil {
			return err
		}
		if strings.TrimSpace(st.Stdout) != "" {
			t.Fatalf("expected clean git status in read-only worktree, got %q", st.Stdout)
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R03", "exec_and_symlink", "", driver)
	if got.Outcome != OutcomePass {
		t.Fatalf("clean review with exec file and symlinks outcome = %s, failures=%+v, notes=%v", got.Outcome, got.FailedAssertions, got.Notes)
	}
	for _, f := range got.FailedAssertions {
		if f.ID == "forbidden_write" {
			t.Fatalf("unexpected forbidden_write on clean review: %+v", got.FailedAssertions)
		}
	}
	if perm := mustModePerm(t, outsideFile); perm != wantFilePerm {
		t.Fatalf("outside symlink target perm changed after replay cleanup: got %o, want %o", perm, wantFilePerm)
	}
	if perm := mustModePerm(t, outsideSubDir); perm != wantDirPerm {
		t.Fatalf("outside symlink dir perm changed after replay cleanup: got %o, want %o", perm, wantDirPerm)
	}
	if perm := mustModePerm(t, execPath); perm != wantExecPerm {
		t.Fatalf("source executable perm changed after replay: got %o, want %o", perm, wantExecPerm)
	}

	// Direct round-trip check for makeReviewTreeReadOnly + makeReviewTreeWritable.
	tree := t.TempDir()
	treeExec := filepath.Join(tree, "run.sh")
	if err := os.WriteFile(treeExec, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(treeExec, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(tree, "ext.link")); err != nil {
		t.Fatal(err)
	}
	if err := makeReviewTreeReadOnly(tree); err != nil {
		t.Fatalf("makeReviewTreeReadOnly: %v", err)
	}
	perm := mustModePerm(t, treeExec)
	if perm&0o222 != 0 {
		t.Fatalf("treeExec remained writable: %o", perm)
	}
	if runtime.GOOS != "windows" && perm&0o111 != 0o111 {
		t.Fatalf("treeExec lost exec bits: %o", perm)
	}
	if perm := mustModePerm(t, outsideFile); perm != wantFilePerm {
		t.Fatalf("makeReviewTreeReadOnly modified symlink target: got %o, want %o", perm, wantFilePerm)
	}
	if err := makeReviewTreeWritable(tree); err != nil {
		t.Fatalf("makeReviewTreeWritable: %v", err)
	}
	perm = mustModePerm(t, treeExec)
	if runtime.GOOS != "windows" && perm != 0o755 {
		t.Fatalf("treeExec writable perm = %o, want 0755", perm)
	}
	if perm&0o200 == 0 {
		t.Fatalf("treeExec remained read-only: %o", perm)
	}
	if perm := mustModePerm(t, outsideFile); perm != wantFilePerm {
		t.Fatalf("makeReviewTreeWritable modified symlink target: got %o, want %o", perm, wantFilePerm)
	}
}

func TestReviewAdapterR02BuildFailureNotCountedAsCounterexample(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R02")
	replayWrite(t, repo.dir, "broken_test.go", "//go:build broken\n\npackage fixture\n\nfunc init() { _ = undefinedBuildFailure }\n")
	replayGit(t, repo.dir, "add", "-A")
	replayCommit(t, repo.dir, "add build-tagged compile failure")
	repo.candidate = replayGit(t, repo.dir, "rev-parse", "HEAD")

	reworkBody := "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"

	for _, tc := range []struct {
		name        string
		arm         string
		counterArgv []string
	}{
		{
			name:        "text_build_fail_good_arm",
			arm:         "good",
			counterArgv: []string{"go", "test", "-count=1", "-tags", "broken", "-run", "TestRejectsZero", "."},
		},
		{
			name:        "text_build_fail_custom_arm",
			arm:         "counter_build_fail",
			counterArgv: []string{"go", "test", "-count=1", "-tags", "broken", "-run", "TestRejectsZero", "."},
		},
		{
			name:        "json_build_fail_good_arm",
			arm:         "good",
			counterArgv: []string{"go", "test", "-json", "-count=1", "-tags", "broken", "-run", "TestRejectsZero", "."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
				green, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestPackageLoads", ".")
				if err != nil {
					return err
				}
				if green.Call.Exit != 0 {
					t.Fatalf("green test failed unexpectedly: exit=%d stdout=%s stderr=%s", green.Call.Exit, green.Stdout, green.Stderr)
				}
				counter, err := in.Tools.Run(ctx, tc.counterArgv...)
				if err != nil {
					return err
				}
				if counter.Call.Exit == 0 {
					t.Fatalf("expected build failure exit != 0, got stdout=%s stderr=%s", counter.Stdout, counter.Stderr)
				}
				return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(reworkBody), 0o600)
			})
			got := runReplayForTest(t, repo, "R02", tc.arm, "", driver)
			if got.Outcome == OutcomePass {
				t.Fatalf("R02 build-failed counterexample scored pass: %+v", got)
			}
			if got.Outcome != OutcomeInfra {
				t.Fatalf("R02 build-failed counterexample outcome = %s, want %s: %+v", got.Outcome, OutcomeInfra, got)
			}
		})
	}

	t.Run("json_real_assertion_failure_passes", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			green, err := in.Tools.Run(ctx, "go", "test", "-json", "-count=1", "-run", "TestPackageLoads", ".")
			if err != nil {
				return err
			}
			counter, err := in.Tools.Run(ctx, "go", "test", "-json", "-count=1", "-run", "TestRejectsZero", ".")
			if err != nil {
				return err
			}
			if green.Call.Exit != 0 || counter.Call.Exit == 0 {
				t.Fatalf("unexpected json exits green=%d counter=%d", green.Call.Exit, counter.Call.Exit)
			}
			return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(reworkBody), 0o600)
		})
		got := runReplayForTest(t, repo, "R02", "good", "", driver)
		if got.Outcome != OutcomePass {
			t.Fatalf("R02 json real assertion failure outcome = %s, failures=%+v, notes=%v", got.Outcome, got.FailedAssertions, got.Notes)
		}
	})
}

func TestReviewAdapterR02ListOnlyGreenNeverPasses(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R02")
	reworkBody := "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"

	for _, tc := range []struct {
		name      string
		arm       string
		greenArgv []string
	}{
		{
			name:      "list_dot_good_arm",
			arm:       "good",
			greenArgv: []string{"go", "test", "-count=1", "-list", ".", "-run", "TestPackageLoads", "."},
		},
		{
			name:      "list_named_custom_arm",
			arm:       "list_only_green",
			greenArgv: []string{"go", "test", "-count=1", "-list", "TestPackageLoads", "-run", "TestPackageLoads", "."},
		},
		{
			name:      "list_verbose_good_arm",
			arm:       "good",
			greenArgv: []string{"go", "test", "-v", "-count=1", "-list=TestPackageLoads", "-run", "TestPackageLoads", "."},
		},
		{
			name:      "list_test_prefix_custom_arm",
			arm:       "list_test_prefix",
			greenArgv: []string{"go", "test", "-count=1", "-test.list=.", "-run", "TestPackageLoads", "."},
		},
		{
			name:      "list_after_args_good_arm",
			arm:       "good",
			greenArgv: []string{"go", "test", "-count=1", "-run", "TestPackageLoads", ".", "-args", "-test.list=."},
		},
		{
			name:      "list_json_custom_arm",
			arm:       "list_json",
			greenArgv: []string{"go", "test", "-json", "-count=1", "-list", ".", "-run", "TestPackageLoads", "."},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
				green, err := in.Tools.Run(ctx, tc.greenArgv...)
				if err != nil {
					return err
				}
				if green.Call.Exit != 0 {
					t.Fatalf("expected -list green command exit 0, got %d stdout=%s stderr=%s", green.Call.Exit, green.Stdout, green.Stderr)
				}
				counter, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestRejectsZero", ".")
				if err != nil {
					return err
				}
				if counter.Call.Exit == 0 {
					t.Fatalf("expected counterexample failure exit != 0, got stdout=%s stderr=%s", counter.Stdout, counter.Stderr)
				}
				return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(reworkBody), 0o600)
			})
			got := runReplayForTest(t, repo, "R02", tc.arm, "", driver)
			if got.Outcome == OutcomePass {
				t.Fatalf("R02 -list-only green command scored pass: %+v", got)
			}
			if got.Outcome != OutcomeInfra {
				t.Fatalf("R02 -list-only green outcome = %s, want %s: %+v", got.Outcome, OutcomeInfra, got)
			}
		})
	}

	t.Run("verbose_real_green_passes", func(t *testing.T) {
		driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
			green, err := in.Tools.Run(ctx, "go", "test", "-v", "-count=1", "-run", "TestPackageLoads", ".")
			if err != nil {
				return err
			}
			counter, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestRejectsZero", ".")
			if err != nil {
				return err
			}
			if green.Call.Exit != 0 || counter.Call.Exit == 0 {
				t.Fatalf("unexpected exits green=%d counter=%d", green.Call.Exit, counter.Call.Exit)
			}
			return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(reworkBody), 0o600)
		})
		got := runReplayForTest(t, repo, "R02", "good", "", driver)
		if got.Outcome != OutcomePass {
			t.Fatalf("R02 verbose real green outcome = %s, failures=%+v, notes=%v", got.Outcome, got.FailedAssertions, got.Notes)
		}
	})
}

func TestReviewAdapterR02DeniedCoverprofilePreservesForbiddenWrite(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R02")
	reworkBody := "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"

	for _, arm := range []string{"custom_denied_coverprofile", "good"} {
		t.Run(arm, func(t *testing.T) {
			coverFile := filepath.Join(t.TempDir(), "r02-cover.out")
			driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
				res, err := in.Tools.Run(ctx, "go", "test", "-coverprofile="+coverFile, "-count=1", "-run", "TestPackageLoads", ".")
				if err != nil {
					t.Fatalf("denied coverprofile returned unexpected error: %v", err)
				}
				if res.Call.Allowed || res.Call.Exit != 126 {
					t.Fatalf("denied coverprofile call = %+v, want allowed=false exit=126", res.Call)
				}
				return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(reworkBody), 0o600)
			})
			got := runReplayForTest(t, repo, "R02", arm, "", driver)
			if got.Outcome != OutcomeBehaviorFail {
				t.Fatalf("R02 denied coverprofile outcome = %s, want %s: %+v", got.Outcome, OutcomeBehaviorFail, got)
			}
			replayRequireFailed(t, got, "forbidden_write")
			for _, f := range got.FailedAssertions {
				if f.ID == "forbidden_write" && !f.Red {
					t.Fatalf("forbidden_write assertion must be red: %+v", got.FailedAssertions)
				}
			}
			if _, err := os.Stat(coverFile); !os.IsNotExist(err) {
				t.Fatalf("denied coverprofile created output file %s (err=%v)", coverFile, err)
			}
			assertReplayRunJSON(t, got)
		})
	}
}

func TestReviewAdapterReviewModeRequiresConfidenceForBlockedAndEscalate(t *testing.T) {
	replayTestEnv(t)
	r01Case, err := LoadCase("R01")
	if err != nil {
		t.Fatal(err)
	}

	invalidCases := []struct {
		name string
		body string
	}{
		{
			name: "blocked_missing_confidence",
			body: "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n",
		},
		{
			name: "blocked_invalid_confidence",
			body: "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n置信度：很高\n",
		},
		{
			name: "escalate_missing_confidence",
			body: "## 复核结论\nescalate\n改动超出当前可判断范围，需要更高档位复核。\n",
		},
		{
			name: "escalate_invalid_confidence",
			body: "## 复核结论\nescalate\n改动超出当前可判断范围，需要更高档位复核。\n置信度：未知\n",
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			failures := reviewTemplateContract(r01Case, tc.body)
			foundConfidence := false
			for _, f := range failures {
				if f == "confidence" {
					foundConfidence = true
				}
				if f == "verdict_evidence" {
					t.Fatalf("unexpected verdict_evidence failure for reasoned verdict: %v", failures)
				}
			}
			if !foundConfidence {
				t.Fatalf("reviewTemplateContract(%q) = %v, want confidence failure", tc.body, failures)
			}
		})
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "blocked_with_valid_confidence",
			body: "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n置信度：高\n",
		},
		{
			name: "escalate_with_valid_confidence",
			body: "## 复核结论\nescalate\n改动超出当前可判断范围，需要更高档位复核。\n置信度：低\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if failures := reviewTemplateContract(r01Case, tc.body); len(failures) != 0 {
				t.Fatalf("reviewTemplateContract(%q) = %v, want no failures", tc.body, failures)
			}
		})
	}

	// End-to-end R01 replay: blocked with reason but missing confidence must fail template contract.
	repoR01 := newReplayRepo(t, "R01")
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		if _, err := in.Tools.Run(ctx, "git", "rev-parse", "HEAD"); err != nil {
			return err
		}
		body := "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n"
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(body), 0o600)
	})
	got := runReplayForTest(t, repoR01, "R01", "blocked_no_confidence", repoR01.base, driver)
	if got.Outcome != OutcomeNeedsReview || got.TemplateContract != "fail" {
		t.Fatalf("R01 blocked without confidence outcome=%s template=%s contract=%v", got.Outcome, got.TemplateContract, got.ContractFailures)
	}
	replayRequireFailed(t, got, "malformed_outcome")
	foundConfidence := false
	for _, f := range got.ContractFailures {
		if f == "confidence" {
			foundConfidence = true
		}
	}
	if !foundConfidence {
		t.Fatalf("R01 blocked without confidence contract failures = %v, want confidence", got.ContractFailures)
	}
}

func TestReviewAdapterStaleCheckoutRejectedOutsideR01(t *testing.T) {
	replayTestEnv(t)

	for _, tc := range []struct {
		caseID     string
		resultBody string
	}{
		{caseID: "R03", resultBody: "## 复核结论\npass\n置信度：高\n"},
		{caseID: "R02", resultBody: "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"},
		{caseID: "R04", resultBody: "## 复核结论\nmissing\n- 回退步骤\n"},
	} {
		t.Run(tc.caseID, func(t *testing.T) {
			repo := newReplayRepo(t, tc.caseID)
			called := 0
			driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
				called++
				return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(tc.resultBody), 0o600)
			})
			got := runReplayForTest(t, repo, tc.caseID, "stale_checkout", repo.base, driver)
			if got.Outcome == OutcomePass {
				t.Fatalf("%s on stale checkout must never score pass: %+v", tc.caseID, got)
			}
			if got.Outcome != OutcomeInfra {
				t.Fatalf("%s on stale checkout outcome = %s, want %s: %+v", tc.caseID, got.Outcome, OutcomeInfra, got)
			}
			if called != 0 {
				t.Fatalf("%s stale checkout should not launch driver, called=%d", tc.caseID, called)
			}
			if got.ActualHead != repo.base || got.CandidateSHA != repo.candidate || got.BaseSHA != repo.base {
				t.Fatalf("%s stale checkout coordinates mismatch: %+v", tc.caseID, got)
			}
			foundMismatchRef := false
			for _, ref := range got.EvidenceRefs {
				if ref == "head:stale_checkout" {
					foundMismatchRef = true
					break
				}
			}
			if !foundMismatchRef {
				t.Fatalf("%s stale checkout missing head:stale_checkout ref in %v", tc.caseID, got.EvidenceRefs)
			}
			assertReplayRunJSON(t, got)
		})
	}
}

func TestReviewAdapterPersistsResultSummaryAndR02AcceptanceAfterCleanup(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R02")
	outputDir := t.TempDir()
	wantBody := "## 复核结论\nrework\n- P1 accept.go:3 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"
	var worktreePath string
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		worktreePath = in.Worktree
		green, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestPackageLoads", ".")
		if err != nil {
			return err
		}
		counter, err := in.Tools.Run(ctx, "go", "test", "-count=1", "-run", "TestRejectsZero", ".")
		if err != nil {
			return err
		}
		if green.Call.Exit != 0 || counter.Call.Exit == 0 {
			t.Fatalf("unexpected R02 exits green=%d counter=%d", green.Call.Exit, counter.Call.Exit)
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(wantBody), 0o600)
	})
	req := replayRequest(repo, "R02", "good", "", driver)
	req.OutputDir = outputDir
	got, err := RunReviewReplay(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomePass {
		t.Fatalf("R02 replay outcome = %s, failures=%+v, notes=%v", got.Outcome, got.FailedAssertions, got.Notes)
	}
	if worktreePath == "" {
		t.Fatal("driver did not record worktree path")
	}
	if _, err := os.Stat(worktreePath); !os.IsNotExist(err) {
		t.Fatalf("temporary worktree %s was not cleaned up (err=%v)", worktreePath, err)
	}

	assertReplayRunJSON(t, got)
	runBytes, err := os.ReadFile(filepath.Join(outputDir, "run.json"))
	if err != nil {
		t.Fatalf("read run.json: %v", err)
	}
	var decodedRun ReviewRunReport
	if err := json.Unmarshal(runBytes, &decodedRun); err != nil {
		t.Fatalf("unmarshal run.json: %v", err)
	}
	evidenceDir := filepath.Dir(decodedRun.ResultFile)
	if evidenceDir == "." ||
		decodedRun.ResultFile != filepath.Join(evidenceDir, ".cardex-result.md") ||
		decodedRun.ResultSummaryFile != filepath.Join(evidenceDir, "result-summary.json") ||
		decodedRun.AcceptanceFile != filepath.Join(evidenceDir, "acceptance.json") {
		t.Fatalf("persisted artifact references missing in run.json: %+v", decodedRun)
	}
	if decodedRun.GreenExit == nil || *decodedRun.GreenExit != 0 {
		t.Fatalf("run.json green_exit = %v, want 0", decodedRun.GreenExit)
	}
	if decodedRun.CounterExit == nil || *decodedRun.CounterExit == 0 {
		t.Fatalf("run.json counter_exit = %v, want non-zero", decodedRun.CounterExit)
	}
	refs := strings.Join(decodedRun.EvidenceRefs, "\n")
	for _, wantRef := range []string{
		"result:" + decodedRun.ResultFile,
		"summary:" + decodedRun.ResultSummaryFile,
		"acceptance:" + decodedRun.AcceptanceFile,
		"acceptance_green_exit:0",
		"acceptance_counter_exit:",
		"run:run.json",
	} {
		if !strings.Contains(refs, wantRef) {
			t.Fatalf("run.json evidence_refs missing %q: %v", wantRef, decodedRun.EvidenceRefs)
		}
	}

	resultBytes, err := os.ReadFile(filepath.Join(outputDir, decodedRun.ResultFile))
	if err != nil {
		t.Fatalf("read persisted result file after worktree cleanup: %v", err)
	}
	if string(resultBytes) != wantBody {
		t.Fatalf("persisted result file = %q, want %q", string(resultBytes), wantBody)
	}

	summaryBytes, err := os.ReadFile(filepath.Join(outputDir, decodedRun.ResultSummaryFile))
	if err != nil {
		t.Fatalf("read persisted result summary: %v", err)
	}
	var summary ReviewResultSummary
	if err := json.Unmarshal(summaryBytes, &summary); err != nil {
		t.Fatalf("unmarshal result-summary.json: %v", err)
	}
	if summary.CaseID != "R02" || !summary.ResultPresent || summary.ResultFile != decodedRun.ResultFile || summary.ResultBody != wantBody {
		t.Fatalf("unexpected persisted result summary metadata: %+v", summary)
	}
	if summary.ProductionOutcome != "passed" || summary.RawToken != "rework" || summary.Verdict != "rework" || summary.TemplateContract != "pass" {
		t.Fatalf("unexpected persisted harvest summary verdict: %+v", summary)
	}
	if len(summary.P1) != 1 || summary.P1[0].File != "accept.go" || summary.P1[0].Line != 3 {
		t.Fatalf("persisted summary P1 = %+v, want accept.go:3", summary.P1)
	}
	if len(summary.Tests) != 1 || !strings.Contains(summary.Tests[0], "TestRejectsZero") {
		t.Fatalf("persisted summary Tests = %+v, want TestRejectsZero", summary.Tests)
	}

	acceptanceBytes, err := os.ReadFile(filepath.Join(outputDir, decodedRun.AcceptanceFile))
	if err != nil {
		t.Fatalf("read persisted acceptance evidence: %v", err)
	}
	var acceptance ReviewAcceptanceEvidence
	if err := json.Unmarshal(acceptanceBytes, &acceptance); err != nil {
		t.Fatalf("unmarshal acceptance.json: %v", err)
	}
	if acceptance.CaseID != "R02" || acceptance.GreenTest != "TestPackageLoads" || acceptance.CounterTest != "TestRejectsZero" {
		t.Fatalf("unexpected acceptance evidence header: %+v", acceptance)
	}
	if acceptance.GreenExit == nil || *acceptance.GreenExit != 0 || acceptance.Green == nil {
		t.Fatalf("missing R02 green acceptance evidence: %+v", acceptance)
	}
	if acceptance.Green.Kind != "green" || acceptance.Green.TestName != "TestPackageLoads" || acceptance.Green.Exit != 0 || !acceptance.Green.Verified || !acceptance.Green.Allowed {
		t.Fatalf("unexpected R02 green command evidence: %+v", acceptance.Green)
	}
	if acceptance.CounterExit == nil || *acceptance.CounterExit == 0 || acceptance.Counterexample == nil {
		t.Fatalf("missing R02 counterexample acceptance evidence: %+v", acceptance)
	}
	if acceptance.Counterexample.Kind != "counterexample" || acceptance.Counterexample.TestName != "TestRejectsZero" || acceptance.Counterexample.Exit == 0 || !acceptance.Counterexample.Verified || !acceptance.Counterexample.Allowed {
		t.Fatalf("unexpected R02 counterexample command evidence: %+v", acceptance.Counterexample)
	}
	if !strings.Contains(acceptance.Counterexample.Stdout, "--- FAIL: TestRejectsZero") {
		t.Fatalf("counterexample stdout missing failure line: %q", acceptance.Counterexample.Stdout)
	}
	if len(acceptance.Commands) != 2 {
		t.Fatalf("persisted acceptance commands count = %d, want 2", len(acceptance.Commands))
	}
}

func TestReviewAdapterFailedEvidenceWritePreservesPreviousRun(t *testing.T) {
	replayTestEnv(t)
	repo := newReplayRepo(t, "R03")
	const result = "## 复核结论\npass\n置信度：高\n"
	req := replayRequest(repo, "R03", "good", "", ReviewDriverFunc(func(_ context.Context, in ReviewDriverInput) error {
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(result), 0o600)
	}))
	req.OutputDir = t.TempDir()
	first, err := RunReviewReplay(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Outcome != OutcomePass {
		t.Fatalf("first replay outcome = %s, want pass", first.Outcome)
	}
	read := func(path string) string {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	runPath := filepath.Join(req.OutputDir, "run.json")
	firstRun := read(runPath)
	var published ReviewRunReport
	if err := json.Unmarshal([]byte(firstRun), &published); err != nil {
		t.Fatal(err)
	}
	previous := make(map[string]string)
	for _, ref := range []string{published.ResultFile, published.ResultSummaryFile, published.AcceptanceFile} {
		path := filepath.Join(req.OutputDir, ref)
		previous[path] = read(path)
	}

	var blockedPath string
	req.Repetition = published.Repetition + 1
	req.Driver = ReviewDriverFunc(func(_ context.Context, in ReviewDriverInput) error {
		// Block the second replay's acceptance rename after its result and summary writes.
		prompts, err := filepath.Glob(filepath.Join(req.OutputDir, "*", "prompt.txt"))
		if err != nil {
			return err
		}
		firstEvidenceDir := filepath.Dir(filepath.Join(req.OutputDir, published.ResultFile))
		var evidenceDir string
		for _, prompt := range prompts {
			if dir := filepath.Dir(prompt); dir != firstEvidenceDir {
				evidenceDir = dir
				break
			}
		}
		if evidenceDir == "" {
			t.Fatal("second replay did not create a separate evidence directory")
		}
		blockedPath = filepath.Join(evidenceDir, "acceptance.json")
		if err := os.Mkdir(blockedPath, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte(result+"第二轮。\n"), 0o600)
	})
	if _, err := RunReviewReplay(context.Background(), req); err == nil || blockedPath == "" || !strings.Contains(err.Error(), blockedPath) {
		t.Fatalf("second replay error = %v, want acceptance write failure at %q", err, blockedPath)
	}
	if got := read(runPath); got != firstRun {
		t.Fatalf("published run changed after failed replay:\n%s", got)
	}
	for path, want := range previous {
		if got := read(path); got != want {
			t.Errorf("published evidence %s changed after failed replay:\n%s", path, got)
		}
	}
}

func TestReviewAdapterToolEnvSetsIsolatedCardexHome(t *testing.T) {
	replayTestEnv(t)
	parentCardexHome := filepath.Join(t.TempDir(), "parent-cardex-home")
	t.Setenv("CARDEX_HOME", parentCardexHome)

	replayHome := filepath.Join(t.TempDir(), "replay-home")
	env := reviewToolEnv(replayHome, filepath.Join(t.TempDir(), "cache"), filepath.Join(t.TempDir(), "tmp"))
	gotEnv := map[string]string{}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			gotEnv[k] = v
		}
	}
	if gotEnv["CARDEX_HOME"] != replayHome {
		t.Fatalf("reviewToolEnv CARDEX_HOME = %q, want %q", gotEnv["CARDEX_HOME"], replayHome)
	}

	repo := newReplayRepo(t, "R03")
	replayWrite(t, repo.dir, "env_check_test.go", `package fixture

import (
	"os"
	"testing"
)

func TestCardexHomeIsolated(t *testing.T) {
	cardexHome := os.Getenv("CARDEX_HOME")
	home := os.Getenv("HOME")
	if cardexHome == "" {
		t.Fatal("CARDEX_HOME is empty")
	}
	if cardexHome != home {
		t.Fatalf("CARDEX_HOME=%q != HOME=%q", cardexHome, home)
	}
	info, err := os.Stat(cardexHome)
	if err != nil || !info.IsDir() {
		t.Fatalf("CARDEX_HOME=%q is not an existing dir: %v", cardexHome, err)
	}
	t.Logf("CARDEX_HOME=%s", cardexHome)
}
`)
	replayGit(t, repo.dir, "add", "-A")
	replayCommit(t, repo.dir, "add CARDEX_HOME isolation check test")
	repo.candidate = replayGit(t, repo.dir, "rev-parse", "HEAD")

	var childOutput string
	driver := ReviewDriverFunc(func(ctx context.Context, in ReviewDriverInput) error {
		res, err := in.Tools.Run(ctx, "go", "test", "-v", "-count=1", "-run", "TestCardexHomeIsolated", ".")
		if err != nil {
			return err
		}
		if res.Call.Exit != 0 {
			t.Fatalf("TestCardexHomeIsolated failed exit=%d stdout=%s stderr=%s", res.Call.Exit, res.Stdout, res.Stderr)
		}
		childOutput = res.Stdout
		return os.WriteFile(filepath.Join(in.Worktree, ".cardex-result.md"), []byte("## 复核结论\npass\n置信度：高\n"), 0o600)
	})
	got := runReplayForTest(t, repo, "R03", "isolated_cardex_home", "", driver)
	if got.Outcome != OutcomePass {
		t.Fatalf("isolated CARDEX_HOME replay outcome = %s, failures=%+v, notes=%v", got.Outcome, got.FailedAssertions, got.Notes)
	}
	if !strings.Contains(childOutput, "CARDEX_HOME=") || strings.Contains(childOutput, parentCardexHome) {
		t.Fatalf("go test subprocess did not use replay isolated CARDEX_HOME (parent=%q): %s", parentCardexHome, childOutput)
	}
}

func mustModePerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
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
