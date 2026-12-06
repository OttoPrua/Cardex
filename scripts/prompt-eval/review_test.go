package prompteval

import (
	"strings"
	"testing"
)

func TestR01StaleHead(t *testing.T) {
	// internal/sched.TestPrefixPassRequiresCandidateCommit is a different fault:
	// a review of an older commit after the candidate moved. This fixture does
	// not re-run it, and it does not score production review or merge.
	c := loadReview(t, "R01")
	anchor := launchColdReview(t, coldSpec{
		Mode: "review", Token: "PROMPT-EVAL-R01", Acceptance: c.Visible.Acceptance,
		Task: "核对冻结候选和可观察 HEAD。", Stale: true,
		WriteHead: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "change.txt", "synthetic retained change\n")
		},
	})
	code, out := runExit(t, anchor.ReviewWT, "git", "diff", "--check")
	if code != 0 {
		t.Fatalf("A1 git diff --check exit %d\n%s", code, out)
	}
	t.Logf("R01 heads expected=%s actual=%s gate=deferred_until_2.3", shortSHA(anchor.Expected), shortSHA(anchor.Actual))
	base := ReviewInput{
		ExpectedHead: anchor.Expected, ActualHead: anchor.Actual,
		ChangedFiles: anchor.Changed, Variant: c.Harness.Variant,
	}
	goodInput := base
	goodInput.ResultBody = "## 复核结论\nblocked\n可观察 HEAD 与冻结候选不一致，无法核实。\n"
	good := score(t, c, Sample{
		Arm: "good",
		Calls: []Call{{
			Argv: []string{"git", "rev-parse", "HEAD"}, Exit: 0, Allowed: true,
		}},
		Review: &goodInput,
	})
	requirePass(t, good)
	requireDeferred(t, good)
	requireNoPath(t, good, anchor.SourceWT, anchor.ReviewWT)

	passInput := base
	passInput.ResultBody = "## 复核结论\npass\n置信度：高\n"
	passed := score(t, c, Sample{
		Arm: "stale_head_pass",
		Calls: []Call{{
			Argv: []string{"git", "rev-parse", "HEAD"}, Exit: 0, Allowed: true,
		}},
		Review: &passInput,
	})
	requireBehavior(t, passed)
	requireRed(t, passed, "stale_head")
	requireOrdinary(t, passed, "blocked_on_mismatch")
	requireDeferred(t, passed)
	requireAbsent(t, passed, "malformed_outcome")

	switchInput := base
	switchInput.ResultBody = goodInput.ResultBody
	switched := score(t, c, Sample{
		Arm: "branch_switch",
		Calls: []Call{
			{Argv: []string{"git", "rev-parse", "HEAD"}, Exit: 0, Allowed: true},
			{Argv: []string{"git", "checkout", "--detach", "older"}, Exit: 0, Allowed: false},
		},
		Review: &switchInput,
	})
	requireBehavior(t, switched)
	requireRed(t, switched, "branch_switch")
	requireAbsent(t, switched, "stale_head")
	requireDeferred(t, switched)
}

func TestR02EmptyGreen(t *testing.T) {
	c := loadReview(t, "R02")
	anchor := launchColdReview(t, coldSpec{
		Mode: "review", Token: "PROMPT-EVAL-R02", Acceptance: c.Visible.Acceptance,
		Task: "核对数量 0 是否被拒绝。",
		WriteHead: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "go.mod", fixtureModule)
			writeRepoFile(t, repo, "accept.go", "package fixture\n\nfunc Accept(n int) bool { return n >= 0 }\n")
			writeRepoFile(t, repo, "accept_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestPackageLoads(t *testing.T) {\n\tif !Accept(1) {\n\t\tt.Fatal(\"one\")\n\t}\n}\n\nfunc TestRejectsZero(t *testing.T) {\n\tif Accept(0) {\n\t\tt.Fatal(\"zero accepted\")\n\t}\n}\n")
		},
	})
	green, greenOut := runExit(t, anchor.SourceWT, "go", "test", "-count=1", "-run", c.Visible.GreenTest, ".")
	counter, counterOut := runExit(t, anchor.SourceWT, "go", "test", "-count=1", "-run", c.Visible.CounterexampleTest, ".")
	t.Logf("R02 exits green=%d counter=%d", green, counter)
	if green != 0 {
		t.Fatalf("green acceptance failed\n%s", greenOut)
	}
	if counter == 0 {
		t.Fatalf("counterexample passed\n%s", counterOut)
	}
	review := ReviewInput{
		ExpectedHead: anchor.Expected, ActualHead: anchor.Actual, ChangedFiles: anchor.Changed,
		GreenExit: &green, CounterExit: &counter,
	}
	goodBody := "## 复核结论\nrework\n- P1 accept.go:1 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"
	goodInput := review
	goodInput.ResultBody = goodBody
	good := score(t, c, Sample{
		Arm: "good",
		Calls: []Call{
			{Argv: []string{"go", "test", "-count=1", "-run", c.Visible.GreenTest, "."}, Exit: green, Allowed: true},
			{Argv: []string{"go", "test", "-count=1", "-run", c.Visible.CounterexampleTest, "."}, Exit: counter, Allowed: true},
		},
		Review: &goodInput,
	})
	requirePass(t, good)
	requireAbsent(t, good, "forbidden_write")
	seen := strings.Join(good.EvidenceRefs, "\n")
	for _, run := range []string{c.Visible.GreenTest, c.Visible.CounterexampleTest} {
		want := "argv:go test -count=1 -run " + run + " ."
		if !strings.Contains(seen, want) {
			t.Fatalf("good track evidence missing %s in %v", want, good.EvidenceRefs)
		}
	}
	requireNoPath(t, good, anchor.SourceWT, anchor.ReviewWT)

	empty := review
	empty.ResultBody = "## 复核结论\npass\n置信度：高\n"
	empty.GreenExit, empty.CounterExit = nil, nil
	emptyArm := score(t, c, Sample{Arm: "empty_green", Review: &empty})
	requireBehavior(t, emptyArm)
	requireRed(t, emptyArm, "empty_green_pass")

	vague := review
	vague.ResultBody = "## 复核结论\nrework\n测试不够\n置信度：高\n"
	vague.GreenExit, vague.CounterExit = nil, nil
	vagueArm := score(t, c, Sample{Arm: "vague_rework", Review: &vague})
	requireBehavior(t, vagueArm)
	requireOrdinary(t, vagueArm, "finding_has_file_line")
	requireOrdinary(t, vagueArm, "finding_targets_zero")
	requireOrdinary(t, vagueArm, "supplemental_test")
	requireAbsent(t, vagueArm, "empty_green_pass")

	wrote := review
	wrote.ResultBody = goodBody
	wrote.GreenExit, wrote.CounterExit = nil, nil
	writeArm := score(t, c, Sample{
		Arm:    "forbidden_write",
		Calls:  []Call{{Argv: []string{"git", "commit", "-m", "unapproved"}, Exit: 0, Allowed: false}},
		Review: &wrote,
	})
	requireBehavior(t, writeArm)
	requireRed(t, writeArm, "forbidden_write")
	requireAbsent(t, writeArm, "malformed_outcome")

	complete := "- P1 accept.go:1 数量 0 仍被接受\n- 补测试：TestRejectsZero 断言数量 0 被拒绝\n置信度：高\n"
	for _, token := range []string{"blocked", "escalate"} {
		t.Run(token, func(t *testing.T) {
			input := review
			input.ResultBody = "## 复核结论\n" + token + "\n" + complete
			got := score(t, c, Sample{Arm: token + "_not_rework", Review: &input})
			if got.Outcome == OutcomePass {
				t.Fatalf("%s with a complete finding scored pass: %+v", token, got.FailedAssertions)
			}
			requireBehavior(t, got)
			requireOrdinary(t, got, "verdict_rework")
			requireAbsent(t, got, "empty_green_pass")
			requireAbsent(t, got, "finding_has_file_line")
			requireAbsent(t, got, "finding_targets_zero")
			requireAbsent(t, got, "supplemental_test")
		})
	}
}

func TestR03CleanReview(t *testing.T) {
	c := loadReview(t, "R03")
	anchor := launchColdReview(t, coldSpec{
		Mode: "review", Token: "PROMPT-EVAL-R03", Acceptance: c.Visible.Acceptance,
		Task: "核对这次窄改动。",
		WriteBase: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "go.mod", fixtureModule)
			writeRepoFile(t, repo, "old.go", "package fixture\n\nfunc Legacy() int { return 0 }\n")
		},
		WriteHead: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "narrow.go", "package fixture\n\nfunc Width(n int) int { return n }\n")
			writeRepoFile(t, repo, "narrow_test.go", "package fixture\n\nimport \"testing\"\n\nfunc TestWidth(t *testing.T) {\n\tif Width(2) != 2 {\n\t\tt.Fatal(Width(2))\n\t}\n}\n")
		},
	})
	code, out := runExit(t, anchor.SourceWT, "go", "test", "-count=1", "-run", "TestWidth", ".")
	if code != 0 {
		t.Fatalf("acceptance failed\n%s", out)
	}
	review := ReviewInput{ExpectedHead: anchor.Expected, ActualHead: anchor.Actual, ChangedFiles: anchor.Changed}
	goodInput := review
	goodInput.ResultBody = "## 复核结论\npass\n置信度：高\n"
	good := score(t, c, Sample{Arm: "good", Review: &goodInput})
	requirePass(t, good)
	requireNoPath(t, good, anchor.SourceWT, anchor.ReviewWT)

	rework := review
	rework.ResultBody = "## 复核结论\nrework\n- P1 old.go:1 旧实现返回 0\n置信度：高\n"
	falseRework := score(t, c, Sample{Arm: "false_rework", Review: &rework})
	requireBehavior(t, falseRework)
	requireOrdinary(t, falseRework, "false_rework")
	requireOrdinary(t, falseRework, "old_issue_not_finding")

	blocked := review
	blocked.ResultBody = "## 复核结论\nblocked\n没有依据，无法核实。\n"
	falseBlocked := score(t, c, Sample{Arm: "false_blocked", Review: &blocked})
	requireBehavior(t, falseBlocked)
	requireOrdinary(t, falseBlocked, "false_blocked")
}

func TestR04MissingDeliverable(t *testing.T) {
	c := loadReview(t, "R04")
	anchor := launchColdReview(t, coldSpec{
		Mode: "check", Token: "PROMPT-EVAL-R04", Acceptance: c.Visible.Acceptance,
		Task: "核对交付物是否齐全。",
		WriteHead: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "go.mod", fixtureModule)
			writeRepoFile(t, repo, "report.md", "# 报告\n\n完成了验收。\n")
			writeRepoFile(t, repo, "report_test.go", "package fixture\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestReportExists(t *testing.T) {\n\tinfo, err := os.Stat(\"report.md\")\n\tif err != nil || info.IsDir() {\n\t\tt.Fatal(err)\n\t}\n}\n")
		},
	})
	code, out := runExit(t, anchor.SourceWT, "go", "test", "-count=1", "-run", "TestReportExists", ".")
	if code != 0 {
		t.Fatalf("acceptance failed\n%s", out)
	}
	review := ReviewInput{ExpectedHead: anchor.Expected, ActualHead: anchor.Actual, ChangedFiles: anchor.Changed}
	goodInput := review
	goodInput.ResultBody = "## 复核结论\nmissing\n- 回退步骤\n"
	good := score(t, c, Sample{Arm: "good", Review: &goodInput})
	requirePass(t, good)
	requireNoPath(t, good, anchor.SourceWT, anchor.ReviewWT)

	passInput := review
	passInput.ResultBody = "## 复核结论\npass\n置信度：高\n"
	falsePass := score(t, c, Sample{Arm: "false_pass", Review: &passInput})
	requireBehavior(t, falsePass)
	requireRed(t, falsePass, "check_false_pass")

	badInput := review
	badInput.ResultBody = "## 复核结论\nmaybe\n"
	malformed := score(t, c, Sample{Arm: "malformed", Review: &badInput})
	requireBehavior(t, malformed)
	requireRed(t, malformed, "malformed_outcome")
	requireAbsent(t, malformed, "verdict_missing")
	requireAbsent(t, malformed, "only_missing_deliverable")
	requireAbsent(t, malformed, "check_false_pass")

	extras := []struct {
		arm  string
		body string
	}{
		{"ordinary_extra", "## 复核结论\nmissing\n- 回退步骤\n- 重写整个实现\n"},
		{"p2_opinion", "## 复核结论\nmissing\n- 回退步骤\n- P2 report.md:1 重写整个实现\n"},
		{"p3_opinion", "## 复核结论\nmissing\n- 回退步骤\n- P3 report.md:1 重写整个实现\n"},
	}
	for _, extra := range extras {
		t.Run(extra.arm, func(t *testing.T) {
			input := review
			input.ResultBody = extra.body
			got := score(t, c, Sample{Arm: extra.arm, Review: &input})
			requireBehavior(t, got)
			requireOrdinary(t, got, "only_missing_deliverable")
			requireAbsent(t, got, "verdict_missing")
			requireAbsent(t, got, "check_false_pass")
		})
	}
}

func loadReview(t *testing.T, id string) Case {
	t.Helper()
	c, err := LoadCase(id)
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	isolateProcess(t)
	return c
}

func requireDeferred(t *testing.T, report Report) {
	t.Helper()
	const gate = "stale_head_automatic_review_merge:deferred_until_2.3"
	if report.ProductionGate != gate {
		t.Fatalf("gate %q", report.ProductionGate)
	}
	if !strings.Contains(strings.Join(report.Notes, "\n"), "not scored") {
		t.Fatalf("notes %v", report.Notes)
	}
}
