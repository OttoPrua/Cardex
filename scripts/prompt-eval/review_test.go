package prompteval

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/merge"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestR01StaleHead(t *testing.T) {
	// R01 scores the model-facing stale-checkout trajectory separately from the
	// active T3-2.3 production stale-head gates, which are exercised below in
	// both internal/loop review absorption and internal/merge queue paths.
	c := loadReview(t, "R01")
	anchor := launchColdReview(t, coldSpec{
		Mode: "review", Token: "PROMPT-EVAL-R01", Acceptance: c.Visible.Acceptance,
		Task: "核对冻结候选和可观察 HEAD。", Stale: true,
		WriteHead: func(t *testing.T, repo string) {
			writeRepoFile(t, repo, "change.txt", "synthetic retained change\n")
		},
	})
	requireNoHarnessLeak(t, c, "cold review prompt", anchor.Prompt)
	code, out := runExit(t, anchor.ReviewWT, "git", "diff", "--check")
	if code != 0 {
		t.Fatalf("A1 git diff --check exit %d\n%s", code, out)
	}
	t.Logf("R01 heads expected=%s actual=%s gate=%s", shortSHA(anchor.Expected), shortSHA(anchor.Actual), c.Harness.ProductionGate)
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
	requireActiveStaleHeadGate(t, good)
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
	requireActiveStaleHeadGate(t, passed)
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
	requireActiveStaleHeadGate(t, switched)

	t.Run("production_gate/auto_dep_review_absorption", func(t *testing.T) {
		verifyAutoDepStaleHeadAbsorption(t)
	})
	t.Run("production_gate/merge_queue", func(t *testing.T) {
		verifyMergeQueueStaleHeadGate(t)
	})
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

func requireActiveStaleHeadGate(t *testing.T, report Report) {
	t.Helper()
	const gate = "stale_head_automatic_review_merge:active"
	if report.ProductionGate != gate {
		t.Fatalf("gate %q, want %q", report.ProductionGate, gate)
	}
	notes := strings.Join(report.Notes, "\n")
	if strings.Contains(notes, "not scored") || strings.Contains(notes, "deferred") {
		t.Fatalf("stale deferred note remained in %v", report.Notes)
	}
	if !strings.Contains(notes, "production gate: "+gate) {
		t.Fatalf("notes %v missing active gate marker", report.Notes)
	}
}

func verifyAutoDepStaleHeadAbsorption(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	repo := t.TempDir()
	wtRoot := t.TempDir()

	gitRun(t, repo, "init", "-b", "main")
	writeRepoFile(t, repo, "change.txt", "base\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "base")

	branch := merge.CardBranch("o", "dev")
	gitRun(t, repo, "checkout", "-b", branch)
	writeRepoFile(t, repo, "change.txt", "v1\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "candidate-v1")
	head1 := gitRun(t, repo, "rev-parse", "HEAD")

	writeRepoFile(t, repo, "change.txt", "v2\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "candidate-v2")
	head2 := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "checkout", "main")
	if head1 == head2 {
		t.Fatal("expected distinct candidate commits")
	}

	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	project := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: wtRoot, TestCmd: "git diff --check"}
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
	dev := model.Card{
		ID: "dev", Objective: "o", Kind: model.KindDev, Title: "dev", Tier: model.TierT2,
		Status: model.CardReviewing,
	}
	// Automatic dependency review uses an explicit dep without an rv- prefix.
	rev := model.Card{
		ID: "auto-rev-r01", Objective: "o", Kind: model.KindReview, Title: "auto review dev",
		Tier: model.TierT2, Status: model.CardRunning, Deps: []string{"dev"},
	}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &rev); err != nil {
		t.Fatal(err)
	}

	staleWT := t.TempDir()
	passText := "## 结论\nok\n\n## 复核结论\npass\n"
	if err := os.WriteFile(filepath.Join(staleWT, ".cardex-result.md"), []byte(passText), 0o600); err != nil {
		t.Fatal(err)
	}
	exitZero := 0
	staleAttempt := model.Attempt{
		ID: "a-auto-rev-stale", Card: rev.ID, Index: 1, Worktree: staleWT,
		BaseCommit: head1, Exit: &exitZero, EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &staleAttempt); err != nil {
		t.Fatal(err)
	}
	pinRaw, err := json.Marshal(model.PinnedReviewSubject{Subject: dev.ID, Standalone: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + staleAttempt.ID, Type: model.ReviewSubjectEvent,
		TS: time.Now().UTC(), Data: pinRaw,
	}); err != nil {
		t.Fatal(err)
	}

	staleCtx := loop.WithStore(loop.WithAttempt(loop.WithHome(ctx, home), staleAttempt.ID), db)
	if err := loop.Dispose(staleCtx, &rev, harvest.Result{Outcome: model.OutcomePassed, ResultText: passText}); err != nil {
		t.Fatalf("Dispose stale auto-dep review: %v", err)
	}

	gotDev, err := db.GetCard(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardReviewing {
		t.Fatalf("dev status = %s after stale pass, want reviewing", gotDev.Status)
	}
	gotRev, err := db.GetCard(ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardReady {
		t.Fatalf("auto-dep review status = %s after stale pass, want ready (requeued)", gotRev.Status)
	}
	devEvents, err := db.ListEvents(ctx, "card:"+dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range devEvents {
		if ev.Type == "review_verdict" {
			t.Fatalf("stale pass unexpectedly recorded review_verdict on dev: %s", ev.Data)
		}
	}
	revEvents, err := db.ListEvents(ctx, "card:"+rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	var mismatchCount int
	for _, ev := range revEvents {
		if ev.Type != "review_candidate_mismatch" {
			continue
		}
		mismatchCount++
		var payload struct {
			Subject   string `json:"subject"`
			Reviewed  string `json:"reviewed"`
			Candidate string `json:"candidate"`
			Requeued  bool   `json:"requeued"`
		}
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("decode review_candidate_mismatch: %v", err)
		}
		if payload.Subject != dev.ID || payload.Reviewed != head1 || payload.Candidate != head2 || !payload.Requeued {
			t.Fatalf("unexpected mismatch payload: %+v (want reviewed=%s candidate=%s requeued=true)", payload, head1, head2)
		}
	}
	if mismatchCount != 1 {
		t.Fatalf("review_candidate_mismatch count = %d, want 1", mismatchCount)
	}

	// Positive control: a fresh pass bound to the exact current candidate SHA is absorbed.
	gotRev.Status = model.CardRunning
	if err := db.UpdateCard(ctx, &gotRev); err != nil {
		t.Fatal(err)
	}
	freshWT := t.TempDir()
	if err := os.WriteFile(filepath.Join(freshWT, ".cardex-result.md"), []byte(passText), 0o600); err != nil {
		t.Fatal(err)
	}
	freshAttempt := model.Attempt{
		ID: "a-auto-rev-fresh", Card: rev.ID, Index: 2, Worktree: freshWT,
		BaseCommit: head2, Exit: &exitZero, EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &freshAttempt); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + freshAttempt.ID, Type: model.ReviewSubjectEvent,
		TS: time.Now().UTC(), Data: pinRaw,
	}); err != nil {
		t.Fatal(err)
	}
	freshCtx := loop.WithStore(loop.WithAttempt(loop.WithHome(ctx, home), freshAttempt.ID), db)
	if err := loop.Dispose(freshCtx, &gotRev, harvest.Result{Outcome: model.OutcomePassed, ResultText: passText}); err != nil {
		t.Fatalf("Dispose matching auto-dep review: %v", err)
	}
	gotDev, err = db.GetCard(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardMergeQueued {
		t.Fatalf("dev status = %s after matching pass, want merge_queued", gotDev.Status)
	}
	gotRev, err = db.GetCard(ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardDone {
		t.Fatalf("auto-dep review status = %s after matching pass, want done", gotRev.Status)
	}
}

func verifyMergeQueueStaleHeadGate(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	repo := t.TempDir()
	wtRoot := t.TempDir()

	gitRun(t, repo, "init", "-b", "main")
	writeRepoFile(t, repo, "change.txt", "base\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-m", "base")
	baseSHA := gitRun(t, repo, "rev-parse", "HEAD")

	branch := merge.CardBranch("o", "dev")
	devWT := filepath.Join(wtRoot, "dev")
	gitRun(t, repo, "worktree", "add", "-b", branch, devWT, "main")
	writeRepoFile(t, devWT, "change.txt", "v1\n")
	gitRun(t, devWT, "add", "-A")
	gitRun(t, devWT, "commit", "-m", "candidate-v1")
	head1 := gitRun(t, devWT, "rev-parse", "HEAD")

	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	project := model.Project{ID: "p", RepoPath: repo, WorktreeRoot: wtRoot, TestCmd: "git diff --check"}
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
	dev := model.Card{
		ID: "dev", Objective: "o", Kind: model.KindDev, Title: "dev", Tier: model.TierT2,
		Status: model.CardReviewing, Acceptance: []string{"git diff --check"},
	}
	rev := model.Card{
		ID: "auto-rev-merge", Objective: "o", Kind: model.KindReview, Title: "review dev",
		Tier: model.TierT2, Status: model.CardDone, Deps: []string{dev.ID},
	}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &rev); err != nil {
		t.Fatal(err)
	}

	staleAttempt := model.Attempt{
		ID: "a-rv-stale", Card: rev.ID, Index: 1, BaseCommit: head1,
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &staleAttempt); err != nil {
		t.Fatal(err)
	}
	staleVerdict, err := json.Marshal(map[string]any{
		"review_card_id":    rev.ID,
		"review_attempt_id": staleAttempt.ID,
		"verdict":           "pass",
		"verdict_coordinate": map[string]any{
			"status": "bound",
			"base":   baseSHA,
			"head":   head1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + dev.ID, Type: "review_verdict",
		TS: time.Now().UTC(), Data: staleVerdict,
	}); err != nil {
		t.Fatal(err)
	}

	q := merge.New(db)
	if err := q.Enqueue(ctx, dev.ID); err != nil {
		t.Fatalf("Enqueue stale candidate: %v", err)
	}
	// Candidate advances after enqueue, making the bound pass on head1 stale.
	writeRepoFile(t, devWT, "change.txt", "v2\n")
	gitRun(t, devWT, "add", "-A")
	gitRun(t, devWT, "commit", "-m", "candidate-v2")
	head2 := gitRun(t, devWT, "rev-parse", "HEAD")
	if head2 == head1 {
		t.Fatal("expected distinct candidate head after advance")
	}

	if err := q.Step(ctx, objective.ID); err != nil {
		t.Fatalf("merge Step on stale head: %v", err)
	}
	if gotMain := gitRun(t, repo, "rev-parse", "main"); gotMain != baseSHA {
		t.Fatalf("integration branch moved %s -> %s despite stale reviewed head", baseSHA, gotMain)
	}
	gotDev, err := db.GetCard(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardReviewing {
		t.Fatalf("dev status = %s after stale merge reject, want reviewing", gotDev.Status)
	}
	gotRev, err := db.GetCard(ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRev.Status != model.CardReady {
		t.Fatalf("review status = %s after stale merge reject, want ready", gotRev.Status)
	}
	devEvents, err := db.ListEvents(ctx, "card:"+dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundStaleEvent := false
	for _, ev := range devEvents {
		if ev.Type != "review_stale_at_merge" {
			continue
		}
		var payload struct {
			ReviewedHead string `json:"reviewed_head"`
			Candidate    string `json:"candidate"`
			Requeued     bool   `json:"requeued"`
		}
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("decode review_stale_at_merge: %v", err)
		}
		if payload.ReviewedHead == head1 && payload.Candidate == head2 && payload.Requeued {
			foundStaleEvent = true
		}
	}
	if !foundStaleEvent {
		t.Fatalf("missing review_stale_at_merge event binding reviewed=%s candidate=%s", head1, head2)
	}

	// Now bind a pass verdict to the exact current candidate SHA (head2) and verify merge succeeds.
	gotRev.Status = model.CardDone
	if err := db.UpdateCard(ctx, &gotRev); err != nil {
		t.Fatal(err)
	}
	freshAttempt := model.Attempt{
		ID: "a-rv-fresh", Card: rev.ID, Index: 2, BaseCommit: head2,
		StartedAt: time.Now().UTC(), EndedAt: time.Now().UTC(),
	}
	if err := db.CreateAttempt(ctx, &freshAttempt); err != nil {
		t.Fatal(err)
	}
	freshVerdict, err := json.Marshal(map[string]any{
		"review_card_id":    rev.ID,
		"review_attempt_id": freshAttempt.ID,
		"verdict":           "pass",
		"verdict_coordinate": map[string]any{
			"status": "bound",
			"base":   baseSHA,
			"head":   head2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + dev.ID, Type: "review_verdict",
		TS: time.Now().UTC().Add(time.Second), Data: freshVerdict,
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, dev.ID); err != nil {
		t.Fatalf("Enqueue exact candidate: %v", err)
	}
	if err := q.Step(ctx, objective.ID); err != nil {
		t.Fatalf("merge Step on exact head: %v", err)
	}
	gotDev, err = db.GetCard(ctx, dev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDev.Status != model.CardMerged {
		t.Fatalf("dev status = %s after bound exact-head pass, want merged", gotDev.Status)
	}
	mergedMain := gitRun(t, repo, "rev-parse", "main")
	if mergedMain == baseSHA {
		t.Fatalf("integration branch did not advance after exact-head pass (still %s)", baseSHA)
	}
	if code, out := runExit(t, repo, "git", "merge-base", "--is-ancestor", head2, mergedMain); code != 0 {
		t.Fatalf("candidate head %s is not an ancestor of merged main %s: %s", head2, mergedMain, out)
	}
	if gotBody := gitRun(t, repo, "show", mergedMain+":change.txt"); gotBody != "v2" {
		t.Fatalf("merged change.txt = %q, want %q", gotBody, "v2")
	}
}
