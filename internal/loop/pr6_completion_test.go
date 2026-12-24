package loop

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

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR6ConfigObjectiveCompletion(t *testing.T) {
	home := t.TempDir()
	raw := `{
		"objective_completion": {
			"projects": {
				"p-auto": {"integration": "auto_after_approval", "primary_branch": "main", "acceptance_timeout": "3m"},
				"p-bad":  {"integration": "yolo", "acceptance_timeout": "-1s"}
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig(home)
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "unknown config key objective_completion") {
			t.Fatalf("unexpected unknown key warning: %v", cfg.Warnings)
		}
	}
	def := cfg.ObjectiveCompletionFor("p-default")
	if def.Integration != CompletionIntegrationManual || def.AcceptanceTimeout != 10*time.Minute {
		t.Fatalf("default config mismatch: %+v", def)
	}
	auto := cfg.ObjectiveCompletionFor("p-auto")
	if auto.Integration != CompletionIntegrationAutoAfterApproval || auto.PrimaryBranch != "main" || auto.AcceptanceTimeout != 3*time.Minute {
		t.Fatalf("auto config mismatch: %+v", auto)
	}
	bad := cfg.ObjectiveCompletionFor("p-bad")
	if bad.Integration != CompletionIntegrationManual || bad.AcceptanceTimeout != 10*time.Minute {
		t.Fatalf("invalid config did not fail closed: %+v", bad)
	}
}

func TestPR6FailedAndCanceledBlockCompletionAndWaiveLifecycle(t *testing.T) {
	repo, mainSHA := integrationRepo(t)
	f := readyDone(t, repo)

	failed := model.Card{
		ID:        "card-failed",
		Objective: f.obj.ID,
		Kind:      model.KindDev,
		Title:     "failed work",
		Body:      "original goal",
		Status:    model.CardFailed,
	}
	if err := f.db.CreateCard(f.ctx, &failed); err != nil {
		t.Fatal(err)
	}

	// Decision #7: failed card blocks completion by default.
	f.step()
	if f.objective().Status != model.ObjectiveActive || len(questionsKind(f, model.QuestionDone)) != 0 {
		t.Fatalf("failed card did not block completion: status=%s", f.objective().Status)
	}

	// Managed executors must NOT self-waive.
	t.Setenv(proc.ManagedExecutorEnv, "1")
	if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, failed.ID, "waive", "self", "operator"); err == nil {
		t.Fatal("managed executor self-waived card")
	}
	t.Setenv(proc.ManagedExecutorEnv, "")

	// Human waive allows completion.
	disp, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, failed.ID, "waive", "out of scope for v1", "otto")
	if err != nil {
		t.Fatalf("waive failed: %v", err)
	}
	if disp.Action != "waive" || disp.ExpectedStatus != string(model.CardFailed) {
		t.Fatalf("unexpected disposition: %+v", disp)
	}

	// D-17: editing the card invalidates the waive.
	failed.Body = "edited goal"
	if err := f.db.UpdateCard(f.ctx, &failed); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveActive {
		t.Fatalf("edited card kept stale waive active: status=%s", f.objective().Status)
	}

	// Re-waive on updated definition, then revoke -> blocks again.
	if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, failed.ID, "waive", "re-waived", "otto"); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, failed.ID, "revoke", "changed mind", "otto"); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveActive {
		t.Fatalf("revoked waive still allowed completion: status=%s", f.objective().Status)
	}

	// Exclude allows completion to reach done_candidate (still manual default).
	if _, err := RecordCompletionCardDisposition(f.ctx, f.db, f.obj.ID, failed.ID, "exclude", "excluded", "otto"); err != nil {
		t.Fatal(err)
	}
	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatalf("exclude did not allow done_candidate: status=%s", f.objective().Status)
	}
	if gitSHA(t, repo, "main") != mainSHA {
		t.Fatal("main moved before approval")
	}

	// Canceled card also blocks by default.
	f2 := readyDone(t, repo)
	canceled := model.Card{
		ID:        "card-canceled",
		Objective: f2.obj.ID,
		Kind:      model.KindDev,
		Title:     "canceled work",
		Body:      "canceled goal",
		Status:    model.CardCanceled,
	}
	if err := f2.db.CreateCard(f2.ctx, &canceled); err != nil {
		t.Fatal(err)
	}
	f2.step()
	if f2.objective().Status != model.ObjectiveActive {
		t.Fatalf("canceled card did not block completion: status=%s", f2.objective().Status)
	}
}

func TestPR6AutoAfterApprovalProtections(t *testing.T) {
	t.Run("primary_checked_out refuses update-ref and stays done_candidate", func(t *testing.T) {
		repo, mainSHA := integrationRepo(t)
		f := readyDone(t, repo)
		// Ensure main IS checked out in repo.
		gitRun(t, repo, "checkout", "main")
		cfgBody := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"auto_after_approval","primary_branch":"main"}}}}`
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		f.step()
		q := questionsKind(f, model.QuestionDone)[0]
		q.Answer = "approve"
		if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
			t.Fatal(err)
		}
		f.step()
		if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != mainSHA {
			t.Fatalf("primary_checked_out violated D-15: status=%s main=%s", f.objective().Status, gitSHA(t, repo, "main"))
		}
		diags := f.events(EventObjectiveIntegrationDiagnostic)
		if len(diags) == 0 || !strings.Contains(string(diags[len(diags)-1].Data), "primary_checked_out") {
			t.Fatalf("expected primary_checked_out diagnostic, got %+v", diags)
		}
	})

	t.Run("non-FF refuses update-ref and stays done_candidate", func(t *testing.T) {
		repo, mainSHA := integrationRepo(t)
		f := readyDone(t, repo)
		// Advance main with an unrelated commit so integration is no longer FF.
		gitRun(t, repo, "checkout", "main")
		if err := os.WriteFile(filepath.Join(repo, "diverge.txt"), []byte("diverge\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gitRun(t, repo, "add", "diverge.txt")
		gitRun(t, repo, "commit", "-m", "diverge")
		divergedMain := gitSHA(t, repo, "main")
		gitRun(t, repo, "checkout", "--detach", divergedMain)
		if divergedMain == mainSHA {
			t.Fatal("expected main to diverge")
		}
		cfgBody := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"auto_after_approval","primary_branch":"main"}}}}`
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		f.step()
		q := questionsKind(f, model.QuestionDone)[0]
		q.Answer = "approve"
		if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
			t.Fatal(err)
		}
		f.step()
		if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != divergedMain {
			t.Fatalf("non-FF violated D-14: status=%s main=%s", f.objective().Status, gitSHA(t, repo, "main"))
		}
		diags := f.events(EventObjectiveIntegrationDiagnostic)
		if len(diags) == 0 || !strings.Contains(string(diags[len(diags)-1].Data), "non_ff") {
			t.Fatalf("expected non_ff diagnostic, got %+v", diags)
		}
	})

	t.Run("old unbound approval never auto-integrates", func(t *testing.T) {
		repo, mainSHA := integrationRepo(t)
		f := readyDone(t, repo)
		gitRun(t, repo, "checkout", "--detach", mainSHA)
		cfgBody := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"auto_after_approval","primary_branch":"main"}}}}`
		if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		// Simulate an old done_candidate + approved question with NO candidate event.
		obj := f.objective()
		obj.Status = model.ObjectiveDoneCandidate
		if err := f.db.UpdateObjective(f.ctx, &obj); err != nil {
			t.Fatal(err)
		}
		q := model.Question{
			ID:        "old-q",
			Objective: obj.ID,
			Kind:      model.QuestionDone,
			ScopeKind: "objective",
			Scope:     obj.ID,
			Text:      "legacy approval",
			Answer:    "approve",
		}
		if err := f.db.CreateQuestion(f.ctx, &q); err != nil {
			t.Fatal(err)
		}
		if err := ResumeOrdinaryCandidate(f.ctx, f.db, obj); err != nil {
			t.Fatal(err)
		}
		if f.objective().Status != model.ObjectiveDoneCandidate || gitSHA(t, repo, "main") != mainSHA {
			t.Fatalf("old unbound approval auto-integrated: status=%s main=%s", f.objective().Status, gitSHA(t, repo, "main"))
		}
	})
}

func TestPR6OrdinaryAcceptanceOutOfTxAndScopeInvalidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses temporary Unix shell script")
	}
	repo, mainSHA := integrationRepo(t)
	f := readyDone(t, repo)

	dir := t.TempDir()
	ready := filepath.Join(dir, "ready")
	resume := filepath.Join(dir, "resume")
	script := `printf 'ready\n' > '` + ready + `'
i=0
while [ ! -f '` + resume + `' ] && [ "$i" -lt 200 ]; do
	i=$((i + 1))
	sleep 0.05
done
test -f '` + resume + `' && test -f marker`
	obj := f.objective()
	obj.Acceptance.Commands = []string{script}
	if err := f.db.UpdateObjective(f.ctx, &obj); err != nil {
		t.Fatal(err)
	}
	// Enable backoff so we verify scope invalidation does NOT record a failure backoff.
	cfgBody := `{"loop":{"objective_acceptance_backoff_seconds":300}}`
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}

	release := func() { _ = os.WriteFile(resume, []byte("ok"), 0o600) }
	defer release()
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- DevStep(ctx, f.obj.ID) }()
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("DevStep finished before acceptance started: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for acceptance start")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Concurrent write to card MUST succeed while acceptance runs!
	db2, err := store.Open(filepath.Join(f.home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	c := model.Card{
		ID:        "card-concurrent",
		Objective: f.obj.ID,
		Kind:      model.KindDev,
		Title:     "concurrent",
		Body:      "added during acceptance",
		Status:    model.CardDone,
	}
	if err := db2.CreateCard(ctx, &c); err != nil {
		t.Fatalf("concurrent write blocked during ordinary acceptance: %v", err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if f.objective().Status != model.ObjectiveActive {
		t.Fatalf("stale acceptance after scope change produced status %s", f.objective().Status)
	}
	if len(f.events(objectiveAcceptanceBackoffEvent)) != 0 {
		t.Fatalf("scope invalidation recorded failure backoff: %+v", f.events(objectiveAcceptanceBackoffEvent))
	}
	if gitSHA(t, repo, "main") != mainSHA {
		t.Fatal("main moved")
	}
}

func TestPR6ManualConfirmCandidateFields(t *testing.T) {
	repo, mainSHA := integrationRepo(t)
	f := readyDone(t, repo)
	f.step()
	cands := f.events(EventObjectiveCompletionCandidate)
	if len(cands) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(cands))
	}
	var cand CompletionCandidate
	if err := json.Unmarshal(cands[0].Data, &cand); err != nil {
		t.Fatal(err)
	}
	if cand.CandidateID == "" || cand.QuestionID == "" || cand.IntegrationSHA == "" || cand.PrimaryBefore != mainSHA || cand.ScopeDigest == "" {
		t.Fatalf("incomplete candidate payload: %+v", cand)
	}
	// Approve and merge manually, then confirm.
	gitRun(t, repo, "checkout", "main")
	gitRun(t, repo, "merge", "--no-edit", f.obj.IntegrationBranch)

	// Negative: unapproved question MUST be rejected.
	if _, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "otto"); err == nil {
		t.Fatal("confirm succeeded without approved QuestionDone")
	}

	q := questionsKind(f, model.QuestionDone)[0]
	q.Answer = "approve"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}

	// Negative: managed executor MUST be rejected.
	t.Setenv(proc.ManagedExecutorEnv, "1")
	if _, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "otto"); err == nil {
		t.Fatal("managed executor confirmed manual integration")
	}
	t.Setenv(proc.ManagedExecutorEnv, "")
	if _, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "managed_executor"); err == nil {
		t.Fatal("managed_executor actor confirmed manual integration")
	}

	// Negative: stale scope (card added after candidate) MUST be rejected.
	extra := model.Card{
		ID:        "card-stale-scope",
		Objective: f.obj.ID,
		Kind:      model.KindDev,
		Title:     "extra",
		Body:      "invalidates scope digest",
		Status:    model.CardDone,
	}
	if err := f.db.CreateCard(f.ctx, &extra); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "otto"); err == nil {
		t.Fatal("confirm succeeded with stale scope digest")
	}
	if err := f.db.DeleteCard(f.ctx, extra.ID); err != nil {
		t.Fatal(err)
	}

	// Negative: changed IntegrationBranch after candidate creation MUST be rejected.
	origBranch := f.objective().IntegrationBranch
	changedObj := f.objective()
	changedObj.IntegrationBranch = "other-branch"
	if err := f.db.UpdateObjective(f.ctx, &changedObj); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "otto"); err == nil {
		t.Fatal("confirm succeeded after IntegrationBranch changed")
	}
	changedObj.IntegrationBranch = origBranch
	if err := f.db.UpdateObjective(f.ctx, &changedObj); err != nil {
		t.Fatal(err)
	}

	receipt, err := ConfirmManualObjectiveIntegration(f.ctx, f.db, f.home, f.obj.ID, cand.CandidateID, "otto")
	if err != nil {
		t.Fatal(err)
	}
	if receipt["candidate_id"] != cand.CandidateID || receipt["integration_sha"] != cand.IntegrationSHA || receipt["operation_id"] == "" {
		t.Fatalf("unexpected merged_local receipt: %+v", receipt)
	}
	if f.objective().Status != model.ObjectiveDone {
		t.Fatalf("expected done, got %s", f.objective().Status)
	}
}

func TestPR6ResumeFinalTxRechecksConfigAndScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses temporary Unix shell script")
	}
	repo, mainSHA := integrationRepo(t)
	f := readyDone(t, repo)
	gitRun(t, repo, "checkout", "--detach", mainSHA)

	cfgPath := filepath.Join(f.home, "config.json")
	cfgBody := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"auto_after_approval","primary_branch":"main"}}}}`
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	f.step()
	q := questionsKind(f, model.QuestionDone)[0]
	q.Answer = "approve"
	if err := f.db.UpdateQuestion(f.ctx, &q); err != nil {
		t.Fatal(err)
	}

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	mutatedCfg := `{"objective_completion":{"projects":{"` + f.obj.Project + `":{"integration":"manual_confirm","primary_branch":"main"}}}}`
	shim := "#!/bin/sh\n" +
		"'" + realGit + "' \"$@\"\n" +
		"rc=$?\n" +
		"case \" $* \" in *\" update-ref \"*)\n" +
		"  printf '%s' '" + mutatedCfg + "' > '" + cfgPath + "'\n" +
		"  ;;\n" +
		"esac\n" +
		"exit $rc\n"
	shimPath := filepath.Join(shimDir, "git")
	if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	f.step()
	if f.objective().Status != model.ObjectiveDoneCandidate {
		t.Fatalf("expected done_candidate after post-update-ref config change, got %s", f.objective().Status)
	}
	diags := f.events(EventObjectiveIntegrationDiagnostic)
	if len(diags) == 0 || !strings.Contains(string(diags[len(diags)-1].Data), "reconciliation_required") {
		t.Fatalf("expected reconciliation_required diagnostic, got %+v", diags)
	}
}

func TestPR6AcceptanceShellExactGitEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses temporary Unix shell script")
	}
	repo, _ := integrationRepo(t)
	t.Setenv("GIT_NO_REPLACE_OBJECTS", "0")
	t.Setenv("GIT_GRAFT_FILE", filepath.Join(t.TempDir(), "evil-grafts"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
	t.Setenv("GIT_REPLACE_REF_BASE", "refs/evil/")

	ctx := proc.WithExactGitObjects(context.Background())
	ok, err := acceptancePasses(ctx, repo, "integration", []string{
		`test "$GIT_NO_REPLACE_OBJECTS" = "1"`,
		`test "$GIT_GRAFT_FILE" = "` + os.DevNull + `"`,
		`test "$GIT_CONFIG_NOSYSTEM" = "1"`,
		`test -z "${GIT_REPLACE_REF_BASE+x}"`,
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("acceptance shell did not preserve exact Git object isolation env")
	}
}
