package loop

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func changeComparisonIntegration(t *testing.T, repo, path, body string) string {
	t.Helper()
	gitRun(t, repo, "checkout", "integration")
	if body == "" {
		if err := os.Remove(filepath.Join(repo, path)); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(filepath.Join(repo, path), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "--", path)
	gitRun(t, repo, "commit", "-m", "change synthetic candidate")
	oid := gitSHA(t, repo, "integration")
	gitRun(t, repo, "checkout", "--detach", "main")
	return oid
}

func pendingComparisonApproval(t *testing.T, f *fx, oid, previous string) model.Question {
	t.Helper()
	var q model.Question
	for _, q0 := range questionsKind(f, model.QuestionDone) {
		if q0.Answer == "" && q0.ID != previous && strings.Contains(q0.Text, oid) {
			if q.ID != "" {
				t.Fatal("more than one exact pending approval for the test candidate")
			}
			q = q0
		}
	}
	if q.ID == "" {
		t.Fatal("missing fresh exact candidate approval")
	}
	return q
}

func approveComparisonFixture(t *testing.T, f *fx, q model.Question) {
	t.Helper()
	q.Answer = "approve"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}
}

func api2Management(f *fx) question.Service {
	return GuardOptionalCompletionAnswers(f.db, question.New(f.db, nil))
}
func api2FixtureArm(t *testing.T, f *fx) model.Question {
	t.Helper()
	for i := 0; i < 3; i++ {
		for _, q := range questionsKind(f, model.QuestionManualIntegration) {
			if q.Answer == "" {
				return q
			}
		}
		f.step()
	}
	t.Fatal("missing independently armed manual prompt")
	return model.Question{}
}
func api2FixtureFinishManual(t *testing.T, f *fx, repo, target string) {
	t.Helper()
	q := api2FixtureArm(t, f)
	if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") == target {
		t.Fatal("manual handoff already moved primary or completed")
	}
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", target)
	if _, err := api2Management(f).Answer(f.ctx, q.ID, "confirm"); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualIntegration)) != 1 || len(f.events("merged_local")) != 0 {
		t.Fatal("exact manual Git integration was not verified once")
	}
}
func seedHistoricalAPI2Entry(ctx context.Context, f *fx, before string) error {
	s, err := loadSnap(ctx, f.db, f.obj.ID)
	if err != nil {
		return err
	}
	r, _ := s.comparisonCompletionReceipt()
	if r.Acceptance == nil {
		return errors.New("missing exact fixture receipt")
	}
	e := comparisonGitEntry{Token: strings.Repeat("a", 64), Question: r.Question, Acceptance: *r.Acceptance,
		Primary: "refs/heads/main", Before: before}
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return f.db.AppendEvent(ctx, &model.Event{Entity: "objective:" + f.obj.ID, Type: comparisonGitEntryEvent, Data: raw})
}

func TestAPI2ChangedIntegrationAcceptanceNeverReusesApprovedQuestion(t *testing.T) {
	for _, mode := range []string{"late-content-fails-and-reset-still-needs-fresh-approval", "late-content-passes-and-needs-fresh-approval",
		"changed-acceptance-at-same-tip-needs-fresh-approval"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			original := gitSHA(t, repo, "integration")
			old := pendingComparisonApproval(t, f, original, "")
			approveComparisonFixture(t, f, old)
			var target string
			switch mode {
			case "late-content-fails-and-reset-still-needs-fresh-approval":
				target = changeComparisonIntegration(t, repo, "marker", "")
			case "late-content-passes-and-needs-fresh-approval":
				target = changeComparisonIntegration(t, repo, "new-local-content", "later fixture\n")
			default:
				target = original
				f.setCommands([]string{"test -f marker", "true"})
			}
			f.step()
			if len(f.events(comparisonApprovalInvalidated)) != 1 || len(questionsKind(f, model.QuestionDone)) != 1 ||
				gitSHA(t, repo, "main") != main {
				t.Fatal("old answer was not durably invalidated before any fresh qualification")
			}
			f.step()
			if mode == "late-content-fails-and-reset-still-needs-fresh-approval" {
				if len(f.events(comparisonAcceptanceRejected)) != 1 || len(questionsKind(f, model.QuestionDone)) != 1 ||
					f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != main {
					t.Fatal("moved failing candidate got new approval or merged")
				}
				f.step()
				if len(f.events(comparisonAcceptanceRejected)) != 1 {
					t.Fatal("identical failed candidate caused repeat acceptance side effects")
				}
				gitRun(t, repo, "update-ref", "refs/heads/integration", original, target)
				target = original
				f.step()
			}
			newQ := pendingComparisonApproval(t, f, target, old.ID)
			if len(questionsKind(f, model.QuestionDone)) != 2 || gitSHA(t, repo, "main") != main {
				t.Fatal("new exact question did not preserve main")
			}
			f.step()
			if gitSHA(t, repo, "main") != main {
				t.Fatal("old approved question authorized the refreshed candidate")
			}
			approveComparisonFixture(t, f, newQ)
			api2FixtureFinishManual(t, f, repo, target)
			if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") != target ||
				len(f.events("merged_local")) != 0 || f.mustCard(c.ID).Status != model.CardNeedsInput {
				t.Fatal("fresh exact approval did not advance exactly the tested commit")
			}
		})
	}
}

func TestAPI2CheckedOutPrimaryStaysReadOnlyUntilManualIntegration(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	approval := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, approval)
	gitRun(t, repo, "switch", "main")
	f.step()
	if len(f.events(model.EventOptionalManualPrepare)) != 1 || len(questionsKind(f, model.QuestionManualIntegration)) != 0 {
		t.Fatal("first pass exposed action before committed observation")
	}
	q := api2FixtureArm(t, f)
	f.step()
	if q.Answer != "" || gitSHA(t, repo, "main") != base || f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatal("prepared or armed phase changed checked-out primary")
	}
	api2FixtureFinishManual(t, f, repo, target)
}

func TestAPI2ManualConfirmationRequiresCurrentLandingObservation(t *testing.T) {
	for _, mode := range []string{"pending-native-confirmation", "historical-early-answer", "observed-integration-drift"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, base := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			target := gitSHA(t, repo, "integration")
			approveComparisonFixture(t, f, pendingComparisonApproval(t, f, target, ""))
			manual := api2FixtureArm(t, f)
			wantAnswer, priorDecisions := "", 0
			if mode == "historical-early-answer" {
				// Synthetic import of a previously written unaudited intent.
				manual.Answer = "confirm"
				if err := f.db.UpdateQuestion(f.ctx, &manual); err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(model.ManualIntegrationDecision{Question: manual.ID, Answer: manual.Answer})
				if err != nil {
					t.Fatal(err)
				}
				if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "objective:" + manual.Objective, Type: model.EventManualIntegrationDecision, Data: body}); err != nil {
					t.Fatal(err)
				}
				wantAnswer, priorDecisions = "confirm", 1
			}
			if mode == "observed-integration-drift" {
				moved := changeComparisonIntegration(t, repo, "moved-before-confirm", "synthetic\n")
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("changed integration was accepted")
				}
				gitRun(t, repo, "update-ref", "refs/heads/integration", target, moved)
				gitRun(t, repo, "switch", "main")
				gitRun(t, repo, "merge", "--ff-only", target)
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("observed integration drift was forgotten after restore")
				}
				q, err := f.db.GetQuestion(f.ctx, manual.ID)
				if err != nil || q.Answer != model.OptionalManualRetired || len(f.events(comparisonApprovalInvalidated)) != 1 ||
					len(f.events(model.EventManualIntegrationDecision)) != 0 || len(f.events(model.EventOptionalManualIntegration)) != 0 {
					t.Fatalf("drift was not committed as revocation only: %q %v", q.Answer, err)
				}
				return
			}
			if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); !errors.Is(err, errManualComparisonLanding) {
				t.Fatalf("invalid result before actual landing: %v", err)
			}
			q, err := f.db.GetQuestion(f.ctx, manual.ID)
			if err != nil || q.Answer != wantAnswer || gitSHA(t, repo, "main") != base ||
				len(f.events(model.EventManualIntegrationDecision)) != priorDecisions || len(f.events(comparisonApprovalInvalidated)) != 0 {
				t.Fatalf("early command mutated decision, Git or authorization: %q %v", q.Answer, err)
			}
			gitRun(t, repo, "switch", "main")
			gitRun(t, repo, "merge", "--ff-only", target)
			f.step()
			if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 {
				t.Fatal("actual landing reused early or absent native confirmation")
			}
			for i := 0; i < 2; i++ {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err != nil {
					t.Fatal(err)
				}
			}
			if len(f.events(model.EventManualIntegrationDecision)) != priorDecisions+1 {
				t.Fatal("post-landing confirmation was not recorded exactly once")
			}
			f.step()
			if f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualIntegration)) != 1 {
				t.Fatal("fresh checked confirmation did not permit final observation")
			}
		})
	}
}

func TestAPI2DurableUnknownGitOutcomePreventsRetryAndReapproval(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	old := gitSHA(t, repo, "integration")
	q := pendingComparisonApproval(t, f, old, "")
	approveComparisonFixture(t, f, q)
	raw, err := json.Marshal(map[string]string{"question_id": q.ID, "accepted_commit": old, "reason": "operator_reconciliation_required"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "objective:" + f.obj.ID, Type: comparisonGitUnknown, Data: raw}); err != nil {
		t.Fatal(err)
	}
	changeComparisonIntegration(t, repo, "later-pass", "fixture\n")
	f.step()
	f.step()
	if gitSHA(t, repo, "main") != main || f.objective().Status != model.ObjectiveDoneCandidate ||
		len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events(comparisonApprovalInvalidated)) != 0 ||
		len(f.events("merged_local")) != 0 {
		t.Fatal("a persisted uncertain Git outcome was automatically retried or reapproved")
	}
	assertAPI2OrdinaryResumeDoesNotReconcile(t, f, repo, main)
}

func TestAPI2RequalificationReservesGraphWriterThroughExactAcceptance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a temporary Unix acceptance command")
	}
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	dependent := api2CompletionDependency(f, c, true, false)
	dependent.Deps = nil
	if err := f.db.UpdateCard(f.ctx, &dependent); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ready, resume := filepath.Join(dir, "acceptance-ready"), filepath.Join(dir, "resume")
	script := `test -f marker || exit 1
if [ -f changed-acceptance ]; then
	printf 'ready\n' > '` + ready + `' || exit 1
	i=0
	while [ ! -f '` + resume + `' ] && [ "$i" -lt 200 ]; do
		i=$((i + 1))
		sleep 0.05
	done
	test -f '` + resume + `' || exit 1
fi`
	f.setCommands([]string{script})
	f.step()
	original := gitSHA(t, repo, "integration")
	q := pendingComparisonApproval(t, f, original, "")
	approveComparisonFixture(t, f, q)
	_ = changeComparisonIntegration(t, repo, "changed-acceptance", "fixture\n")
	f.step() // Persist old approval invalidation first.
	release := func() { _ = os.WriteFile(resume, []byte("release"), 0o600) }
	defer release()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- DevStep(ctx, f.obj.ID) }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("did not reach acceptance at the new candidate commit: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for synthetic acceptance")
		case <-time.After(10 * time.Millisecond):
		}
	}
	raw, err := json.Marshal([]string{c.ID})
	if err != nil {
		t.Fatal(err)
	}
	db := api2OpenFixtureDatabase(t, f.home)
	if _, err = db.ExecContext(ctx, "UPDATE cards SET deps=? WHERE id=?", string(raw), dependent.ID); err != nil {
		t.Fatalf("concurrent graph writer was blocked by out-of-tx requalification acceptance: %v", err)
	}
	release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if gitSHA(t, repo, "main") != main {
		t.Fatal("invalidated acceptance merged main")
	}
	if len(questionsKind(f, model.QuestionDone)) != 1 {
		t.Fatalf("concurrent deps edit did not invalidate stale acceptance result: questions=%d", len(questionsKind(f, model.QuestionDone)))
	}
}

func TestAPI2ExactAcceptanceDoesNotUseGitReplacementContent(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	realPass := gitSHA(t, repo, "integration")
	realFail := changeComparisonIntegration(t, repo, "marker", "")
	f.setCommands([]string{`test "$GIT_NO_REPLACE_OBJECTS" = 1 && test -f marker`})
	gitRun(t, repo, "replace", realFail, realPass)
	if got := gitOut(t, repo, "show", realFail+":marker"); !strings.Contains(got, "ok") {
		t.Fatal("fixture lacks a real passing Git replacement")
	}
	f.step()
	if f.objective().Status != model.ObjectiveActive || len(questionsKind(f, model.QuestionDone)) != 0 ||
		gitSHA(t, repo, "main") != main || len(f.events(comparisonGitEntryEvent)) != 0 {
		t.Fatal("a replacement provided authority for the original failing commit")
	}
	gitRun(t, repo, "replace", "-d", realFail)
	gitRun(t, repo, "update-ref", "refs/heads/integration", realPass, realFail)
	f.step()
	if q := pendingComparisonApproval(t, f, realPass, ""); q.Answer != "" || gitSHA(t, repo, "main") != main {
		t.Fatal("real original passing candidate lacked a fresh approval or mutated the primary")
	}
}

func TestAPI2ExactAcceptanceIgnoresMutableSourceAdminAttributes(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	target := gitSHA(t, repo, "integration")
	attrs := filepath.Join(repo, ".git", "info", "attributes")
	if err := os.MkdirAll(filepath.Dir(attrs), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attrs, []byte("marker text eol=crlf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := gitOut(t, repo, "check-attr", "eol", "--", "marker"); !strings.Contains(got, "crlf") {
		t.Fatal("fixture lacks effective mutable source attributes")
	}
	f.setCommands([]string{`test "$(cat marker)" = ok && test ! -e .git/info/attributes`})
	f.step()
	q := pendingComparisonApproval(t, f, target, "")
	if q.Answer != "" || gitSHA(t, repo, "main") != main || len(f.events(comparisonGitEntryEvent)) != 0 {
		t.Fatal("synthetic owned materialization touched primary or reused approval")
	}
}

func TestAPI2OptionalBusyRepositoryDoesNotRevokeCurrentApproval(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	q := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, q)
	busy := filepath.Join(repo, ".git", "MERGE_HEAD")
	if err := os.WriteFile(busy, []byte(target+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.step()
	f.step()
	if gitSHA(t, repo, "main") != main || len(f.events(comparisonApprovalInvalidated)) != 0 ||
		len(f.events(comparisonGitHeld)) != 1 || len(f.events(comparisonGitEntryEvent)) != 0 {
		t.Fatal("busy repository invalidated exact approval, entered Git, or was not durably held")
	}
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	api2FixtureFinishManual(t, f, repo, target)
	if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") != target ||
		len(questionsKind(f, model.QuestionDone)) != 1 {
		t.Fatal("making primary eligible did not consume the original exact valid approval")
	}
}

func TestAPI2MarkedAcceptanceWithNormalCardeXWorktree(t *testing.T) {
	for _, name := range []string{"default-home-worktrees", "configured-sibling-root", "configured-trailing-separator"} {
		t.Run(name, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			physicalHome, err := filepath.EvalSymlinks(f.home)
			if err != nil {
				t.Fatal(err)
			}
			f.home = physicalHome // canonicalize only this test's owned home
			root := filepath.Join(physicalHome, "worktrees")
			if name != "default-home-worktrees" {
				root = filepath.Join(filepath.Dir(repo), "configured-cardex-worktrees")
				configured := root
				if name == "configured-trailing-separator" {
					configured += string(os.PathSeparator)
				}
				setAPI2FixtureWorktreeRoot(t, f, configured)
			}
			g := workspace.Git{}
			wt, err := g.Create(f.ctx, workspace.CreateRequest{CardID: "finished", AttemptID: "synthetic-run",
				ObjectiveID: f.obj.ID, RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration"})
			if err != nil {
				t.Fatal(err)
			}
			excludes := gitOut(t, wt.Path, "config", "--worktree", "--get", "core.excludesFile")
			admin := strings.TrimSpace(gitOut(t, wt.Path, "rev-parse", "--absolute-git-dir"))
			extension := strings.TrimSpace(gitOut(t, repo, "config", "--local", "--get", "extensions.worktreeConfig"))
			if root == filepath.Dir(repo) || wt.Path != filepath.Join(root, "finished-synthetic-run") ||
				strings.TrimSpace(excludes) != filepath.Join(admin, "info", "exclude") || extension != "true" {
				t.Fatal("fixture did not create the real CardeX linked admin/config")
			}
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.setCommands([]string{`test -f marker && test ! -e .git/config.worktree && test ! -e .git/worktrees`})
			f.step()
			target := gitSHA(t, repo, "integration")
			q := pendingComparisonApproval(t, f, target, "")
			if gitSHA(t, repo, "main") != main || gitSHA(t, wt.Path, "HEAD") != wt.BaseCommit {
				t.Fatal("qualification altered a real source checkout")
			}
			approveComparisonFixture(t, f, q)
			api2FixtureFinishManual(t, f, repo, target)
			if gitSHA(t, wt.Path, "HEAD") != wt.BaseCommit || gitOut(t, wt.Path, "config", "--worktree", "--get", "core.excludesFile") != excludes ||
				len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events("merged_local")) != 0 {
				t.Fatal("normal checked-out CardeX linked branch blocked exact approval, or was modified by completion")
			}
		})
	}
}

func setAPI2FixtureWorktreeRoot(t *testing.T, f *fx, root string) {
	t.Helper()
	p, err := f.db.GetProject(f.ctx, f.obj.Project)
	if err != nil {
		t.Fatal(err)
	}
	p.WorktreeRoot = root
	if err := f.db.UpdateProject(f.ctx, &p); err != nil {
		t.Fatal(err)
	}
}

func TestAPI2MarkedAcceptanceRejectsWrongOrUnownedLinkedRoot(t *testing.T) {
	for _, setup := range []string{"wrong-configured-root", "missing-matching-home-root", "foreign-nested-link"} {
		t.Run(setup, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			configured := filepath.Join(filepath.Dir(repo), "configured-only")
			if setup != "missing-matching-home-root" {
				setAPI2FixtureWorktreeRoot(t, f, configured)
			}
			if setup == "foreign-nested-link" {
				foreign := filepath.Join(configured, "not-direct", "foreign")
				if err := os.MkdirAll(filepath.Dir(foreign), 0o700); err != nil {
					t.Fatal(err)
				}
				gitRun(t, repo, "worktree", "add", "--detach", foreign, "integration")
			} else {
				_, err := (workspace.Git{}).Create(f.ctx, workspace.CreateRequest{CardID: "finished", AttemptID: "unowned-fixture",
					ObjectiveID: f.obj.ID, RepoPath: repo, WorktreeRoot: filepath.Join(filepath.Dir(repo), "different-cardex-root"), IntegrationBranch: "integration"})
				if err != nil {
					t.Fatal(err)
				}
			}
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			ran := filepath.Join(t.TempDir(), "must-not-run")
			f.setCommands([]string{"test -f marker && printf 'called\n' > " + strconv.Quote(ran)})
			f.step()
			if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unowned root ran acceptance: %v", err)
			}
			if f.objective().Status != model.ObjectiveActive || len(questionsKind(f, model.QuestionDone)) != 0 ||
				len(f.events(comparisonGitEntryEvent)) != 0 || gitSHA(t, repo, "main") != main {
				t.Fatal("an unrelated root inferred itself into optional completion")
			}
		})
	}
}

func TestAPI2MarkedApprovalPinsEffectiveRootAcrossCommittedABA(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	root := filepath.Join(filepath.Dir(repo), "approved-root")
	setAPI2FixtureWorktreeRoot(t, f, root)
	f.step()
	target := gitSHA(t, repo, "integration")
	old := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, old)
	q := api2FixtureArm(t, f)
	setAPI2FixtureWorktreeRoot(t, f, filepath.Join(filepath.Dir(repo), "changed-root"))
	got, err := f.db.GetQuestion(f.ctx, q.ID)
	if err != nil || got.Answer != model.OptionalManualRetired {
		t.Fatalf("scope left stale actionable prompt: %v", err)
	}
	setAPI2FixtureWorktreeRoot(t, f, root)
	if _, err := api2Management(f).Answer(f.ctx, q.ID, "confirm"); err == nil {
		t.Fatal("scope restore revived older confirmation")
	}
	f.step()
	f.step()
	fresh := pendingComparisonApproval(t, f, target, old.ID)
	if gitSHA(t, repo, "main") != base {
		t.Fatal("scope changes mutated primary")
	}
	approveComparisonFixture(t, f, fresh)
	api2FixtureFinishManual(t, f, repo, target)
}

func TestAPI2RealPrimaryLockIsReadOnlyBeforeAndAfterHandoff(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	approval := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, approval)
	lock := filepath.Join(repo, ".git", "refs", "heads", "main.lock")
	hold := func() {
		t.Helper()
		if err := os.WriteFile(lock, []byte("fixture lock"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	release := func() {
		t.Helper()
		b, err := os.ReadFile(lock)
		if err != nil || string(b) != "fixture lock" {
			t.Fatal("foreign lock was changed")
		}
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
	}
	hold()
	f.step()
	f.step()
	if gitSHA(t, repo, "main") != base || len(f.events(model.EventOptionalManualPrepare)) != 0 || len(f.events(comparisonApprovalInvalidated)) != 0 {
		t.Fatal("temporary lock armed, revoked, or changed primary")
	}
	release()
	q := api2FixtureArm(t, f)
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", target)
	hold()
	if _, err := api2Management(f).Answer(f.ctx, q.ID, "confirm"); !errors.Is(err, errManualComparisonLanding) {
		t.Fatalf("confirmation was not temporarily held under the ref lock: %v", err)
	}
	if stored, err := f.db.GetQuestion(f.ctx, q.ID); err != nil || stored.Answer != "" ||
		len(f.events(model.EventManualIntegrationDecision)) != 0 || len(f.events(comparisonApprovalInvalidated)) != 0 {
		t.Fatalf("lock changed the pending manual authority: %q %v", stored.Answer, err)
	}
	release()
	if _, err := api2Management(f).Answer(f.ctx, q.ID, "confirm"); err != nil {
		t.Fatal(err)
	}
	hold()
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 {
		t.Fatal("verified completion while source is locked")
	}
	release()
	f.step()
	if f.objective().Status != model.ObjectiveDone || len(f.events(model.EventOptionalManualIntegration)) != 1 ||
		len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events("merged_local")) != 0 {
		t.Fatal("release did not preserve still-valid manual proof")
	}
}

func api2FixtureLinkedBranchLock(t *testing.T, f *fx, repo string) (hold, release func()) {
	t.Helper()
	w, err := (workspace.Git{}).Create(f.ctx, workspace.CreateRequest{RepoPath: repo, WorktreeRoot: filepath.Join(f.home, "worktrees"),
		IntegrationBranch: "integration", CardID: "lock-fixture", AttemptID: "a", ObjectiveID: f.obj.ID})
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimSpace(gitOut(t, w.Path, "symbolic-ref", "HEAD"))
	if ref != "refs/heads/"+w.Branch {
		t.Fatal("fixture did not resolve the registered branch's exact ref")
	}
	lock := filepath.Join(repo, ".git", filepath.FromSlash(ref+".lock"))
	return func() {
			t.Helper()
			if err := os.WriteFile(lock, []byte("linked branch fixture lock"), 0600); err != nil {
				t.Fatal(err)
			}
		}, func() {
			t.Helper()
			b, err := os.ReadFile(lock)
			if err != nil || string(b) != "linked branch fixture lock" {
				t.Fatal("read-only guard altered the Git lock")
			}
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
		}
}

func TestAPI2LinkedBranchLockPreservesHeldPromptThroughReadyTransition(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	hold, release := api2FixtureLinkedBranchLock(t, f, repo)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	exact := gitSHA(t, repo, "integration")
	approveComparisonFixture(t, f, pendingComparisonApproval(t, f, exact, ""))
	q := api2FixtureArm(t, f)
	question := model.Question{Objective: f.obj.ID, Scope: c.ID, ScopeKind: "card", Kind: model.QuestionCustom}
	if err := f.db.CreateQuestion(f.ctx, &question); err != nil {
		t.Fatal(err)
	}
	f.step()
	mustBeHeld := func() {
		t.Helper()
		got, err := f.db.GetQuestion(f.ctx, q.ID)
		if err != nil || got.Answer != model.OptionalManualHeld || len(f.events(comparisonApprovalInvalidated)) != 0 ||
			len(f.events(comparisonAcceptanceRejected)) != 0 || len(questionsKind(f, model.QuestionDone)) != 1 || gitSHA(t, repo, "main") != base {
			t.Fatalf("locked graph transition reopened or withdrew prior authority: %q %v", got.Answer, err)
		}
	}
	mustBeHeld()
	hold()
	if err := f.db.DeleteQuestion(f.ctx, question.ID); err != nil {
		t.Fatal(err)
	}
	f.step()
	mustBeHeld()
	changed := changeComparisonIntegration(t, repo, "temporary-locked-fixture", "synthetic\n")
	f.step()
	mustBeHeld()
	gitRun(t, repo, "update-ref", "refs/heads/integration", exact, changed)
	release()
	f.step()
	if restored := api2FixtureArm(t, f); restored.ID != q.ID {
		t.Fatal("temporary lock did not restore the same already-approved handoff")
	}
	api2FixtureFinishManual(t, f, repo, exact)
}

func TestAPI2LinkedBranchLockBlocksInitialAndRefreshedQualification(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	hold, release := api2FixtureLinkedBranchLock(t, f, repo)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	ran := filepath.Join(t.TempDir(), "acceptance-ran")
	f.setCommands([]string{"test -f marker && printf 'ran\n' >> '" + ran + "'"})
	hold()
	f.step()
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) || len(questionsKind(f, model.QuestionDone)) != 0 ||
		f.objective().Status != model.ObjectiveActive || gitSHA(t, repo, "main") != base {
		t.Fatalf("first qualification observed another checkout lock as idle: %v", err)
	}
	release()
	f.step()
	original := pendingComparisonApproval(t, f, gitSHA(t, repo, "integration"), "")
	approveComparisonFixture(t, f, original)
	newTip := changeComparisonIntegration(t, repo, "requalification-fixture", "synthetic\n")
	f.step()
	if len(f.events(comparisonApprovalInvalidated)) != 1 {
		t.Fatal("stable unlocked candidate change did not invalidate original exact approval")
	}
	hold()
	f.step()
	body, err := os.ReadFile(ran)
	if err != nil || string(body) != "ran\n" || len(questionsKind(f, model.QuestionDone)) != 1 ||
		len(f.events(comparisonAcceptanceRejected)) != 0 || gitSHA(t, repo, "main") != base {
		t.Fatalf("busy requalification ran, reprompted, or memoized failure: %q %v", body, err)
	}
	release()
	f.step()
	fresh := pendingComparisonApproval(t, f, newTip, original.ID)
	approveComparisonFixture(t, f, fresh)
	api2FixtureFinishManual(t, f, repo, newTip)
}

func TestAPI2LateObservedIntegrationDriftCannotReviveOldApprovalAfterReset(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	old := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, old)
	q := api2FixtureArm(t, f)
	moved := changeComparisonIntegration(t, repo, "late-candidate", "fixture\n")
	f.step()
	gitRun(t, repo, "update-ref", "refs/heads/integration", target, moved)
	if _, err := api2Management(f).Answer(f.ctx, q.ID, "confirm"); err == nil {
		t.Fatal("observed drift was revived")
	}
	f.step()
	fresh := pendingComparisonApproval(t, f, target, old.ID)
	if gitSHA(t, repo, "main") != base {
		t.Fatal("late drift moved primary")
	}
	approveComparisonFixture(t, f, fresh)
	api2FixtureFinishManual(t, f, repo, target)
}

func TestAPI2SymbolicIntegrationOnlyHoldsExistingExactApproval(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	old := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, old)
	q := api2FixtureArm(t, f)
	gitRun(t, repo, "branch", "other-fixture-tip", base)
	gitRun(t, repo, "symbolic-ref", "refs/heads/integration", "refs/heads/other-fixture-tip")
	f.step()
	if len(f.events(comparisonApprovalInvalidated)) != 0 || gitSHA(t, repo, "main") != base ||
		len(f.events(comparisonAcceptanceRejected)) != 0 || len(questionsKind(f, model.QuestionDone)) != 1 {
		t.Fatal("a symbolic or ambiguous read was treated as definitive candidate drift")
	}
	gitRun(t, repo, "update-ref", "--no-deref", "refs/heads/integration", target)
	if got := api2FixtureArm(t, f); got.ID != q.ID {
		t.Fatal("restoring the unchanged direct candidate did not preserve the handoff")
	}
	api2FixtureFinishManual(t, f, repo, target)
}

func TestAPI2InconclusiveAcceptanceCheckoutDoesNotMemoizeRejection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a temporary Unix acceptance command")
	}
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	seen := filepath.Join(t.TempDir(), "once")
	// The first new qualification makes its own isolated clone metadata
	// unprovable but its actual configured command exits successfully.
	f.setCommands([]string{"test -f marker || exit 1\n" +
		"if test -f retry-fixture && ! test -f '" + seen + "'; then\n" +
		"  mkdir -p .git/info && : > .git/info/attributes && : > '" + seen + "' || exit 1\nfi\n"})
	f.step()
	previous := pendingComparisonApproval(t, f, gitSHA(t, repo, "integration"), "")
	approveComparisonFixture(t, f, previous)
	newTip := changeComparisonIntegration(t, repo, "retry-fixture", "synthetic\n")
	f.step() // definitive exact tip change first invalidates the old approval
	f.step() // exact qualification now has inconclusive checkout evidence
	if _, err := os.Stat(seen); err != nil {
		t.Fatalf("fixture did not execute the successful command with unprovable clone metadata: %v", err)
	}
	rejections, questions, primary := len(f.events(comparisonAcceptanceRejected)), len(questionsKind(f, model.QuestionDone)), gitSHA(t, repo, "main")
	if rejections != 0 || questions != 1 || primary != base {
		t.Fatalf("inconclusive checkout was persisted as rejection or authority: rejections=%d questions=%d primary_moved=%t",
			rejections, questions, primary != base)
	}
	f.step() // retry a fresh clean clone of the same exact commit
	fresh := pendingComparisonApproval(t, f, newTip, previous.ID)
	approveComparisonFixture(t, f, fresh)
	api2FixtureFinishManual(t, f, repo, newTip)
}

func TestAPI2HistoricalCommittedIntentSuppressesAllReentry(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	q := pendingComparisonApproval(t, f, gitSHA(t, repo, "integration"), "")
	approveComparisonFixture(t, f, q)
	if err := f.db.WithTopLevelWriteTx(f.ctx, func(tx context.Context) error { return seedHistoricalAPI2Entry(tx, f, base) }); err != nil {
		t.Fatal(err)
	}
	if err := ResumeOptionalComparisonCandidate(f.ctx, f.db, f.objective()); !errors.Is(err, errPendingComparisonGitEntry) {
		t.Fatalf("worker reused prior writer's unresolved intent: %v", err)
	}
	f.step()
	if len(f.events(comparisonGitEntryEvent)) != 1 || len(f.events(comparisonGitEntryClosedEvent)) != 0 ||
		len(f.events(model.EventOptionalManualPrepare)) != 0 || gitSHA(t, repo, "main") != base {
		t.Fatal("historical intent was reused or closed")
	}
	assertAPI2OrdinaryResumeDoesNotReconcile(t, f, repo, base)
}

func assertAPI2OrdinaryResumeDoesNotReconcile(t *testing.T, f *fx, repo, main string) {
	t.Helper()
	acceptanceRan := filepath.Join(t.TempDir(), "must-not-run-acceptance")
	f.setCommands([]string{"test -f marker && printf 'called\n' > " + strconv.Quote(acceptanceRan)})
	o := f.objective()
	o.Status = model.ObjectivePaused
	if err := f.db.UpdateObjective(f.ctx, &o); err != nil {
		t.Fatal(err)
	}
	if err := DevStep(f.ctx, o.ID); err != nil || f.objective().Status != model.ObjectivePaused {
		t.Fatalf("an explicitly suspended objective was affected by the fence: %v", err)
	}
	// This is the exact persisted status assignment of ordinary objective
	// resume, not an operator Git-reconciliation action.
	o = f.objective()
	o.Status = model.ObjectiveActive
	if err := f.db.UpdateObjective(f.ctx, &o); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := DevStep(f.ctx, o.ID); !errors.Is(err, errPendingComparisonGitEntry) {
			t.Fatalf("plain Active resume lost the persisted diagnostic: %v", err)
		}
	}
	if _, err := os.Stat(acceptanceRan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plain resume reran acceptance without reconciliation: %v", err)
	}
	if f.objective().Status != model.ObjectiveActive || gitSHA(t, repo, "main") != main ||
		len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events(comparisonApprovalInvalidated)) != 0 ||
		len(f.events(comparisonGitEntryClosedEvent)) != 0 || len(f.events("merged_local")) != 0 {
		t.Fatal("plain resume reapproved, reconciled, or moved the primary")
	}
}

func TestAPI2StaleUnmarkedCompletionCannotBypassOtherWritersEntry(t *testing.T) {
	for _, pinnedTransaction := range []bool{false, true} {
		name := "pre-transaction-inventory"
		if pinnedTransaction {
			name = "older-WAL-snapshot"
		}
		t.Run(name, func(t *testing.T) {
			f, repo, main := api2CompletionFixture(t)
			card := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, card)
			probe := filepath.Join(t.TempDir(), "executed-acceptance")
			f.setCommands([]string{"test -f marker && printf 'called\n' > " + strconv.Quote(probe)})
			ctx, cancel := context.WithTimeout(f.ctx, 12*time.Second)
			defer cancel()
			ready, next, result := make(chan error, 1), make(chan struct{}), make(chan error, 1)
			go func() {
				waitForOtherWriter := func(s *snap, err error) error {
					if err == nil {
						if _, marked := s.comparisonCompletionReceipt(); marked || s.obj.Status != model.ObjectiveActive {
							err = errors.New("old snapshot was not an unmarked Active objective")
						}
					}
					ready <- err
					if err != nil {
						return err
					}
					select {
					case <-next:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				runStale := func(tx context.Context, stale *snap) error {
					st := &step{ctx: tx, db: f.db, home: f.home, snap: stale, now: clockFrom(tx)}
					return st.complete()
				}
				if pinnedTransaction {
					result <- f.db.WithTx(ctx, func(tx context.Context) error {
						stale, err := loadSnap(tx, f.db, f.obj.ID)
						if err := waitForOtherWriter(stale, err); err != nil {
							return err
						}
						return runStale(tx, stale)
					})
					return
				}
				stale, err := loadSnap(ctx, f.db, f.obj.ID)
				if err := waitForOtherWriter(stale, err); err != nil {
					result <- err
					return
				}
				result <- f.db.WithTx(ctx, func(tx context.Context) error { return runStale(tx, stale) })
			}()
			select {
			case err := <-ready:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("old worker did not take its fixture snapshot")
			}
			// A separate real writer completes normal qualification,
			// records exact approval and commits the pre-Git entry.
			f.t.Setenv("CARDEX_HOME", f.home)
			if err := DevStep(ctx, f.obj.ID); err != nil {
				t.Fatal(err)
			}
			q := pendingComparisonApproval(t, f, gitSHA(t, repo, "integration"), "")
			approveComparisonFixture(t, f, q)
			if err := f.db.WithTopLevelWriteTx(ctx, func(tx context.Context) error { return seedHistoricalAPI2Entry(tx, f, main) }); err != nil {
				t.Fatal(err)
			}
			// Abandon that process's entry and use normal resume while the
			// old unmarked objective snapshot is still in flight.
			o := f.objective()
			o.Status = model.ObjectiveActive
			if err := f.db.UpdateObjective(ctx, &o); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(probe); err != nil {
				t.Fatal("fresh legitimate qualification did not run:", err)
			}
			close(next)
			err := <-result
			if pinnedTransaction {
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), "locked") {
					t.Fatalf("stale WAL view did not fail closed at its writer upgrade: %v", err)
				}
			} else if !errors.Is(err, errPendingComparisonGitEntry) {
				t.Fatalf("stale nontransactional inventory hid committed fence: %v", err)
			}
			if _, err := os.Stat(probe); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stale generic objective ran acceptance: %v", err)
			}
			if len(questionsKind(f, model.QuestionDone)) != 1 || len(f.events(comparisonGitEntryEvent)) != 1 ||
				len(f.events(comparisonGitEntryClosedEvent)) != 0 || len(f.events("merged_local")) != 0 ||
				gitSHA(t, repo, "main") != main {
				t.Fatal("stale generic objective reopened or acted on the unresolved candidate")
			}
		})
	}
}

func TestAPI2ManualMarkedApprovalDoesNotRunGenericDevStepHooks(t *testing.T) {
	f, repo, _ := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	q := pendingComparisonApproval(t, f, target, "")
	approveComparisonFixture(t, f, q)
	obj := f.objective()
	obj.Mode = model.ModeManual
	if err := f.db.UpdateObjective(f.ctx, &obj); err != nil {
		t.Fatal(err)
	}
	done := f.mustCard("finished")
	done.Budget = model.Budget{}
	if err := f.db.UpdateCard(f.ctx, &done); err != nil {
		t.Fatal(err)
	}
	api2FixtureFinishManual(t, f, repo, target)
	if f.objective().Status != model.ObjectiveDone || gitSHA(t, repo, "main") != target ||
		f.mustCard(done.ID).Budget != (model.Budget{}) ||
		len(f.events(comparisonGitEntryEvent)) != 0 || len(f.events(comparisonGitEntryClosedEvent)) != 0 {
		t.Fatal("manual marked completion ran ordinary lifecycle hooks or missed its dedicated committed entry")
	}
}

func TestAPI2OptionalCompletionDoesNotJoinNestedTransactionBeforeGit(t *testing.T) {
	f, repo, main := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	q := pendingComparisonApproval(t, f, gitSHA(t, repo, "integration"), "")
	approveComparisonFixture(t, f, q)
	obj := f.objective()
	err := f.db.WithTx(f.ctx, func(tx context.Context) error {
		return ResumeOptionalComparisonCandidate(tx, f.db, obj)
	})
	if err == nil || !strings.Contains(err.Error(), "independent writer") || len(f.events(comparisonGitEntryEvent)) != 0 ||
		gitSHA(t, repo, "main") != main {
		t.Fatal("a nested caller transaction bypassed the committed entry boundary")
	}
}

func TestAPI2LandingBetweenPrepareAndArmCannotVerify(t *testing.T) {
	f, repo, base := api2CompletionFixture(t)
	c := api2StandaloneCard(f, nil)
	api2HoldUnlaunchedCard(f, c)
	f.step()
	target := gitSHA(t, repo, "integration")
	approveComparisonFixture(t, f, pendingComparisonApproval(t, f, target, ""))
	f.step()
	if len(f.events(model.EventOptionalManualPrepare)) != 1 || len(questionsKind(f, model.QuestionManualIntegration)) != 0 ||
		gitSHA(t, repo, "main") != base {
		t.Fatal("initial prep was actionable or changed Git")
	}
	gitRun(t, repo, "switch", "main")
	gitRun(t, repo, "merge", "--ff-only", target)
	f.step()
	f.step()
	if len(f.events(model.EventOptionalManualArmBlocked)) != 1 || len(questionsKind(f, model.QuestionManualIntegration)) != 0 ||
		len(f.events(model.EventOptionalManualIntegration)) != 0 || f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatal("external Git before re-observation could become an armed handoff")
	}
}

func TestAPI2NativeParentDeleteCannotReviveArmedQuestion(t *testing.T) {
	for _, when := range []string{"restore-before-resume", "restore-after-resume"} {
		t.Run(when, func(t *testing.T) {
			f, repo, base := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			f.step()
			target := gitSHA(t, repo, "integration")
			parent := pendingComparisonApproval(t, f, target, "")
			approveComparisonFixture(t, f, parent)
			manual := api2FixtureArm(t, f)
			parent, err := f.db.GetQuestion(f.ctx, parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.db.DeleteQuestion(f.ctx, parent.ID); err != nil {
				t.Fatal(err)
			}
			if q, err := f.db.GetQuestion(f.ctx, manual.ID); err != nil || q.Answer != model.OptionalManualRetired {
				t.Fatalf("native deletion left an actionable instruction before resume: %q %v", q.Answer, err)
			}
			if when == "restore-after-resume" {
				f.step()
			}
			if err := f.db.CreateQuestion(f.ctx, &parent); err != nil {
				t.Fatal(err)
			}
			if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
				t.Fatal("recreated exact parent revived the old handoff")
			}
			f.step()
			if len(f.events(comparisonApprovalInvalidated)) != 1 || len(f.events(model.EventManualIntegrationDecision)) != 0 ||
				len(f.events(model.EventOptionalManualIntegration)) != 0 || gitSHA(t, repo, "main") != base {
				t.Fatal("parent deletion mutated Git, duplicated the journal, or permitted verification")
			}
			ordinary := model.Question{Objective: f.obj.ID, Scope: f.obj.ID, ScopeKind: "objective", Kind: model.QuestionDone, Text: "unrelated ordinary fixture"}
			if err := f.db.CreateQuestion(f.ctx, &ordinary); err != nil {
				t.Fatal(err)
			}
			if err := f.db.DeleteQuestion(f.ctx, ordinary.ID); err != nil {
				t.Fatal(err)
			}
			if history, err := f.db.ListEvents(f.ctx, "question:"+ordinary.ID); err != nil || len(history) != 0 {
				t.Fatalf("ordinary deletion acquired comparison effects: %v", err)
			}
		})
	}
}

func TestAPI2ResumeRevokesObservedMissingOrUnboundParent(t *testing.T) {
	for _, mode := range []string{"missing", "unbound", "bound-pending-after-preparation", "bound-rejected-after-arm",
		"bound-rejected-legacy-arm", "bound-approved-nonselectable-after-arm", "first-pending", "first-pending-unchanged-historical-wording",
		"writer-first-rejected", "writer-restores-pending-preparation", "writer-restores-rejected-arm", "writer-restores-unbound-arm",
		"writer-deletes-unbound-arm", "writer-deletes-unrecognized-arm", "writer-deletes-cross-objective-arm",
		"writer-updates-unrecognized-arm", "writer-recreates-missing-arm", "writer-creates-first-bound-no-prior",
		"writer-ambiguous-owner", "unchanged-historical-active-prompt", "new-arm-from-historical-preparation"} {
		t.Run(mode, func(t *testing.T) {
			f, repo, base := api2CompletionFixture(t)
			c := api2StandaloneCard(f, nil)
			api2HoldUnlaunchedCard(f, c)
			o := f.objective()
			o.Status = model.ObjectiveDoneCandidate
			if err := f.db.UpdateObjective(f.ctx, &o); err != nil {
				t.Fatal(err)
			}
			// A native typed historical handoff whose parent row is not in
			// the imported fixture. No direct SQL or native delete bypass.
			const parentID = "unavailable-parent-fixture"
			var parent model.Question
			var manual model.Question
			if err := f.db.WithTopLevelWriteTx(f.ctx, func(ctx context.Context) error {
				s, err := loadSnap(ctx, f.db, o.ID)
				if err != nil {
					return err
				}
				st := step{ctx: ctx, db: f.db, home: f.home, snap: s, now: clockFrom(ctx)}
				scope, err := st.storedComparisonScope()
				if err != nil {
					return err
				}
				pin, current := st.currentComparisonAcceptance(scope)
				if current != comparisonRefExact {
					return errors.New("fixture integration ref was not exact")
				}
				primary, before, checkpoint, err := (workspace.Git{}).CaptureOptionalManualPrimary(ctx, repo, pin.Ref, pin.OID, st.comparisonWorktreeRoot())
				if err != nil {
					return err
				}
				h := manualComparisonRecord{ManualInstruction: model.ManualInstruction{Approval: parentID, Acceptance: pin, Primary: primary, Before: before}, Checkpoint: checkpoint}
				parent = model.Question{ID: parentID, Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionDone, Text: pin.Question(), Options: []string{"approve", "reject"}, Answer: "approve"}
				firstPending := strings.HasPrefix(mode, "first-pending") || mode == "writer-first-rejected" || mode == "writer-creates-first-bound-no-prior"
				if mode == "first-pending-unchanged-historical-wording" {
					parent.Text = "Objective acceptance passed at exact integration commit " + pin.OID + "; approve this commit for a local primary fast-forward."
				}
				manual = model.Question{Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionManualIntegration, Text: h.Text(), Options: []string{"confirm", "reject"}}
				if mode != "missing" && mode != "writer-recreates-missing-arm" && mode != "writer-creates-first-bound-no-prior" {
					prior := parent
					switch mode {
					case "unbound", "writer-restores-unbound-arm", "writer-deletes-unbound-arm", "writer-ambiguous-owner":
						prior.Scope = "different-fixture-scope"
					case "writer-deletes-unrecognized-arm", "writer-updates-unrecognized-arm":
						prior.Text = "imported parent with unrelated wording"
					case "writer-deletes-cross-objective-arm":
						other := o
						other.ID = "different-imported-objective-fixture"
						if err := f.db.CreateObjective(ctx, &other); err != nil {
							return err
						}
						prior.Objective, prior.Scope = other.ID, other.ID
					case "bound-rejected-after-arm", "bound-rejected-legacy-arm", "writer-first-rejected", "writer-restores-rejected-arm":
						prior.Answer = "reject"
					case "bound-approved-nonselectable-after-arm":
						prior.Options = []string{"reject"}
					case "unchanged-historical-active-prompt", "new-arm-from-historical-preparation":
						// These pre-version rows were armed under their original text.
					default:
						prior.Answer = ""
					}
					if err := f.db.CreateQuestion(ctx, &prior); err != nil {
						return err
					}
				}
				entity := "objective:" + o.ID
				if err := st.event(entity, model.EventOptionalComparisonCompletion, comparisonExemption{Question: parentID, Cards: []string{c.ID}, Acceptance: &pin}); err != nil {
					return err
				}
				if firstPending {
					return nil
				}
				if mode != "bound-rejected-legacy-arm" {
					if err := st.event(entity, model.EventOptionalManualPrepare, h); err != nil {
						return err
					}
				}
				if mode == "bound-pending-after-preparation" || mode == "writer-restores-pending-preparation" || mode == "new-arm-from-historical-preparation" {
					return nil
				}
				if err := f.db.CreateQuestion(ctx, &manual); err != nil {
					return err
				}
				h.Question = manual.ID
				if mode == "bound-rejected-legacy-arm" {
					return st.event(entity, model.EventOptionalManualHandoff, h.ManualInstruction)
				}
				if err := st.event(entity, model.EventOptionalManualHandoff, h); err != nil {
					return err
				}
				if mode == "writer-ambiguous-owner" {
					// Two synthetic claims on the same exact ID are not
					// grounds to close either objective's questions.
					return st.event("objective:other-fixture-claim", model.EventOptionalComparisonCompletion,
						comparisonExemption{Question: parentID, Cards: []string{c.ID}, Acceptance: &pin})
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode == "writer-creates-first-bound-no-prior" {
				parent.Answer = ""
				if err := f.db.CreateQuestion(f.ctx, &parent); err != nil {
					t.Fatal(err)
				}
				if _, err := api2Management(f).Answer(f.ctx, parent.ID, "approve"); err != nil {
					t.Fatal(err)
				}
				if len(f.events(comparisonApprovalInvalidated)) != 0 {
					t.Fatal("legitimate first pending native creation without past approval was revoked")
				}
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				return
			}
			if strings.HasPrefix(mode, "writer-deletes-") || mode == "writer-updates-unrecognized-arm" || mode == "writer-recreates-missing-arm" {
				switch mode {
				case "writer-updates-unrecognized-arm":
					updated, err := f.db.GetQuestion(f.ctx, parent.ID)
					if err != nil {
						t.Fatal(err)
					}
					updated.Deliveries = []model.Delivery{{Adapter: "synthetic"}}
					if err := f.db.UpdateQuestion(f.ctx, &updated); err != nil {
						t.Fatal(err)
					}
				case "writer-recreates-missing-arm":
					if err := f.db.CreateQuestion(f.ctx, &parent); err != nil {
						t.Fatal(err)
					}
				default:
					if err := f.db.DeleteQuestion(f.ctx, parent.ID); err != nil {
						t.Fatal(err)
					}
				}
				q, err := f.db.GetQuestion(f.ctx, manual.ID)
				if err != nil || q.Answer != model.OptionalManualRetired || len(f.events(comparisonApprovalInvalidated)) != 1 ||
					gitSHA(t, repo, "main") != base {
					t.Fatalf("native mutation did not retire prior authority before any resume: %q %v", q.Answer, err)
				}
				if strings.HasPrefix(mode, "writer-deletes-") {
					if err := f.db.CreateQuestion(f.ctx, &parent); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "writer-updates-unrecognized-arm" {
					if err := f.db.UpdateQuestion(f.ctx, &parent); err != nil {
						t.Fatal(err)
					}
				}
				gitRun(t, repo, "switch", "main")
				gitRun(t, repo, "merge", "--ff-only", "integration")
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("recreated or rebound parent revived prior instructions")
				}
				f.step()
				if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(model.EventOptionalManualIntegration)) != 0 ||
					len(f.events(comparisonApprovalInvalidated)) != 1 {
					t.Fatal("revoked or recreated authority was consumed")
				}
				return
			}
			if mode == "writer-ambiguous-owner" {
				if err := f.db.UpdateQuestion(f.ctx, &parent); err == nil || !strings.Contains(err.Error(), "ambiguous objective ownership") {
					t.Fatalf("ambiguous parent write did not hold: %v", err)
				}
				if err := f.db.DeleteQuestion(f.ctx, parent.ID); err == nil || !strings.Contains(err.Error(), "ambiguous objective ownership") {
					t.Fatalf("ambiguous parent deletion did not hold: %v", err)
				}
				got, err := f.db.GetQuestion(f.ctx, parent.ID)
				if err != nil || got.Scope == parent.Scope || len(f.events(comparisonApprovalInvalidated)) != 0 {
					t.Fatal("ambiguous history modified unrelated questions or parent binding")
				}
				return
			}
			if strings.HasPrefix(mode, "writer-restores-") {
				// Act through the native setter before any scheduler observation.
				if err := f.db.UpdateQuestion(f.ctx, &parent); err != nil {
					t.Fatal(err)
				}
				if len(f.events(comparisonApprovalInvalidated)) != 1 {
					t.Fatal("native parent writer restored lost approval without committing revocation")
				}
				if manual.ID != "" {
					q, err := f.db.GetQuestion(f.ctx, manual.ID)
					if err != nil || q.Answer != model.OptionalManualRetired {
						t.Fatalf("native restore left an actionable stale instruction: %q %v", q.Answer, err)
					}
				}
				f.step()
				if len(questionsKind(f, model.QuestionDone)) != 2 || gitSHA(t, repo, "main") != base ||
					len(f.events(model.EventOptionalManualIntegration)) != 0 {
					t.Fatal("restored parent did not require a genuinely fresh approval")
				}
				return
			}
			if mode == "unchanged-historical-active-prompt" {
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				return
			}
			if mode == "new-arm-from-historical-preparation" {
				q := api2FixtureArm(t, f)
				exact := gitSHA(t, repo, "integration")
				if !strings.Contains(q.Text, "Fast-forward only") || !strings.Contains(q.Text, base) || !strings.Contains(q.Text, exact) {
					t.Fatal("new arm from an unchanged legacy preparation lacked current full-OID prompt")
				}
				api2FixtureFinishManual(t, f, repo, exact)
				return
			}
			if err := ResumeOptionalComparisonCandidate(f.ctx, f.db, o); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(mode, "first-pending") || mode == "writer-first-rejected" {
				if len(f.events(comparisonApprovalInvalidated)) != 0 || len(f.events(model.EventOptionalManualPrepare)) != 0 {
					t.Fatal("a genuine first pending parent was advanced or revoked")
				}
				approveComparisonFixture(t, f, parent)
				if mode == "first-pending-unchanged-historical-wording" {
					parent.Options = []string{"reject", "approve"}
					if err := f.db.UpdateQuestion(f.ctx, &parent); err != nil {
						t.Fatal(err)
					}
					if len(f.events(comparisonApprovalInvalidated)) != 0 {
						t.Fatal("unchanged historical wording lost existing exact approval when display order changed")
					}
				}
				api2FixtureFinishManual(t, f, repo, gitSHA(t, repo, "integration"))
				return
			}
			if manual.ID != "" {
				if q, err := f.db.GetQuestion(f.ctx, manual.ID); err != nil || q.Answer != model.OptionalManualRetired {
					t.Fatalf("resume did not retire an observed parent loss: %q %v", q.Answer, err)
				}
			}
			if mode != "missing" {
				if err := f.db.UpdateQuestion(f.ctx, &parent); err != nil {
					t.Fatal(err)
				}
			} else if err := f.db.CreateQuestion(f.ctx, &parent); err != nil {
				t.Fatal(err)
			}
			if manual.ID != "" {
				if _, err := api2Management(f).Answer(f.ctx, manual.ID, "confirm"); err == nil {
					t.Fatal("restored parent revived the exact superseded handoff")
				}
			}
			if len(f.events(comparisonApprovalInvalidated)) != 1 || gitSHA(t, repo, "main") != base {
				t.Fatal("observed parent loss was not durable")
			}
			if mode == "bound-pending-after-preparation" {
				f.step()
				if len(f.events(model.EventOptionalManualHandoff)) != 0 || len(questionsKind(f, model.QuestionDone)) != 2 {
					t.Fatal("restored parent armed the old preparation instead of asking afresh")
				}
			}
		})
	}
}
