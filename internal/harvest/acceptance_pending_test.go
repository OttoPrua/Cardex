package harvest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestPreserveSwitchDefaultsOff(t *testing.T) {
	if preserveCandidateOnTimeout("") || preserveCandidateOnTimeout(t.TempDir()) {
		t.Fatal("missing config enabled preserve")
	}
	home := t.TempDir()
	for _, body := range []string{
		"",
		"{}",
		"[]",
		"{",
		`{"acceptance":{}}`,
		`{"acceptance":{"preserve_candidate_on_timeout":false}}`,
		`{"acceptance":{"preserve_candidate_on_timeout":null}}`,
		`{"acceptance":{"preserve_candidate_on_timeout":"true"}}`,
		`{"acceptance":{"timeout_seconds":1}}`,
	} {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if preserveCandidateOnTimeout(home) {
			t.Fatalf("config %s enabled preserve", body)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"acceptance":{"preserve_candidate_on_timeout":true,"timeout_seconds":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !preserveCandidateOnTimeout(home) {
		t.Fatal("explicit true stayed off")
	}
}

func TestAcceptanceResumeSwitchDefaultsOff(t *testing.T) {
	if ResumePendingEnabled("") || ResumePendingEnabled(t.TempDir()) {
		t.Fatal("missing config enabled resume")
	}
	home := t.TempDir()
	for _, body := range []string{
		"",
		"{}",
		`{"acceptance":{}}`,
		`{"acceptance":{"resume_pending":false}}`,
		`{"acceptance":{"resume_pending":null}}`,
		`{"acceptance":{"resume_pending":"true"}}`,
		`{"acceptance":{"preserve_candidate_on_timeout":true}}`,
	} {
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if ResumePendingEnabled(home) {
			t.Fatalf("config %s enabled resume", body)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"acceptance":{"preserve_candidate_on_timeout":false,"resume_pending":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ResumePendingEnabled(home) || preserveCandidateOnTimeout(home) {
		t.Fatal("resume and preserve were not independent")
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"acceptance":{"preserve_candidate_on_timeout":true,"resume_pending":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ResumePendingEnabled(home) || !preserveCandidateOnTimeout(home) {
		t.Fatal("explicit true stayed off")
	}
}

func TestTimeoutSourcePreservable(t *testing.T) {
	old := "exit=0 events=0 truncated=false changes=true acceptance=timeout result=missing class="
	source, ok := TimeoutSourceFromEvidence(old)
	if ok || source != "" || timeoutSourcePreservable(source, ok) {
		t.Fatalf("old evidence source %q ok %v", source, ok)
	}
	if decide(facts{Acceptance: acceptTimeout}) != model.OutcomeTimeout {
		t.Fatal("old evidence changed the retry outcome")
	}
	for _, source := range []string{TimeoutSourceExecutor, TimeoutSourceBoth, TimeoutSourceUnknown, ""} {
		if timeoutSourcePreservable(source, source != "") || (source == "" && timeoutSourcePreservable(source, false)) {
			t.Fatalf("source %q was preservable", source)
		}
	}
	if !timeoutSourcePreservable(TimeoutSourceAcceptance, true) {
		t.Fatal("acceptance source was not preservable")
	}
	if recordedTimeoutSource(false, false, model.OutcomeTimeout) != TimeoutSourceUnknown {
		t.Fatal("unattributed timeout changed")
	}
	if timeoutSourcePreservable(recordedTimeoutSource(false, false, model.OutcomeTimeout), true) {
		t.Fatal("unknown source was preservable")
	}

	home := t.TempDir()
	path := SummaryPath(home, model.Attempt{ID: "old"})
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"attempt_id":"old","base_commit":"abc","head_commit":"def","files":[],"acceptance":[{"command":"go test .","exit":1,"duration_ms":10}]}`)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum, err := LoadSummary(path)
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimeoutSource != "" || timeoutSourcePreservable(sum.TimeoutSource, false) || strings.Contains(FormatSummary(sum), "timeout_source") {
		t.Fatalf("old summary source %q\n%s", sum.TimeoutSource, FormatSummary(sum))
	}
}

func TestAcceptancePendingContractAndPassBit(t *testing.T) {
	if model.AcceptanceContractDigest(nil) != "" || model.AcceptanceContractDigest([]string{" ", ""}) != "" {
		t.Fatal("empty contract has a digest")
	}
	one := model.AcceptanceContractDigest([]string{" go test ./internal/harvest "})
	two := model.AcceptanceContractDigest([]string{"go test ./internal/harvest", "go test ./internal/model"})
	if one == "" || one == two || !strings.HasPrefix(one, "sha256:") {
		t.Fatalf("digests %s %s", one, two)
	}
	index, ok := acceptanceDeadlineIndex([]string{"exit 1", " sleep 30 "}, []commandRun{
		{Command: "exit 1", Exit: 1},
		{Command: "sleep 30", Stop: acceptanceDeadlineStop},
	})
	if !ok || index != 1 {
		t.Fatalf("index %d ok %v", index, ok)
	}
	if _, ok := acceptanceDeadlineIndex([]string{"true"}, []commandRun{{Command: "sleep 30", Stop: acceptanceDeadlineStop}}); ok {
		t.Fatal("replaced contract was accepted")
	}
	if _, ok := acceptanceDeadlineIndex([]string{"go test"}, []commandRun{{Command: "go test", Exit: 1}}); ok {
		t.Fatal("process exit was an acceptance deadline")
	}
	record := model.AcceptancePending{
		Version: model.AcceptancePendingVersion, AttemptID: "att", CardID: "c",
		Phase: model.AcceptancePendingPhase, State: "passed",
		BaseCommit: strings.Repeat("ab", 20), CandidateHead: strings.Repeat("cd", 20),
		AcceptanceDigest: one, Reason: model.AcceptancePendingReasonDeadline,
	}
	if record.Valid() || record.CountsAsPassed() {
		t.Fatal("passed state counted as a recoverable pass")
	}
	record.State = model.AcceptancePendingState
	record.BaseCommit = "abc"
	if record.Valid() || record.CountsAsPassed() {
		t.Fatal("short sha counted as a pass")
	}
}

func TestTrustedFrozenCheckout(t *testing.T) {
	dir, head := newRepo(t)
	in := harvestInput(dir, head, model.Card{ID: "c", Kind: model.KindDev}, 0, nil, "")
	in.Attempt.HeadCommit = head
	ctx := context.Background()
	if !trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("ordinary checkout was not trusted")
	}
	in.Attempt.Branch = "main"
	if !trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("matching branch was not trusted")
	}
	in.Attempt.Branch = "other"
	if trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("foreign branch was trusted")
	}
	in.Attempt.Branch = ""
	in.Card.StrictDeps = true
	if trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("strict writer checkout was trusted without a receipt")
	}
	in.Card.Kind = model.KindReview
	in.Attempt.BaseCommit = head
	exact := proc.WithExactGitObjects(ctx)
	if !in.Card.UsesStrictReviewObjects(in.Attempt) || !trustedFrozenCheckout(exact, in, dir, head) {
		t.Fatal("strict review checkout was not trusted")
	}
	if trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("strict review without exact objects was trusted")
	}
	in.Card.StrictDeps = false
	in.Card.Kind = model.KindDev
	in.Attempt.Worktree = filepath.Join(dir, "elsewhere")
	if trustedFrozenCheckout(ctx, in, dir, head) {
		t.Fatal("a different worktree was trusted")
	}
}

func TestHarvestAcceptanceTimeoutPreserve(t *testing.T) {
	t.Run("valid acceptance timeout", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserve(t, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, "")
		assertAcceptanceTimeout(t, res)
		if res.Evidence != evidenceLine(0, 0, false, true, "timeout", "missing", "", TimeoutSourceAcceptance) {
			t.Fatalf("evidence changed: %s", res.Evidence)
		}
		if strings.Contains(res.Evidence, "pending") || strings.Contains(res.Excerpt, "usage") {
			t.Fatalf("evidence or excerpt gained a pending marker: %s %s", res.Evidence, res.Excerpt)
		}
		got := res.TimeoutSource
		if decide(facts{Acceptance: acceptTimeout}) != model.OutcomeTimeout || got != TimeoutSourceAcceptance {
			t.Fatalf("retry outcome changed, source %s", got)
		}
		record := loadPending(t, home, base, head)
		if record.AttemptID != "att" || record.CardID != "c" || record.Phase != model.AcceptancePendingPhase ||
			record.State != model.AcceptancePendingState || record.BaseCommit != base || record.CandidateHead != head ||
			record.CheckIndex != 0 || record.Reason != model.AcceptancePendingReasonDeadline ||
			record.AcceptanceDigest != model.AcceptanceContractDigest([]string{"sleep 30"}) || record.CountsAsPassed() {
			t.Fatalf("record %+v", record)
		}
		assertNoPassArtifacts(t, home, base, head, res)
		if strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD")) != head {
			t.Fatal("preserve created a commit")
		}
		raw := readPendingRaw(t, home)
		for _, key := range []string{"usage", "tokens", "model", "outcome"} {
			if _, ok := raw[key]; ok {
				t.Fatalf("pending record has %s: %v", key, raw)
			}
		}
		if raw["state"] != model.AcceptancePendingState {
			t.Fatalf("state %v", raw["state"])
		}
	})

	t.Run("switch off and missing config", func(t *testing.T) {
		for _, body := range []string{"", `{"acceptance":{"preserve_candidate_on_timeout":false}}`, `{}`} {
			dir, base, head := candidateRepo(t)
			home := t.TempDir()
			if body != "" {
				if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			res := harvestPreserve(t, dir, base, head, home, model.Card{
				ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
			}, 0, "")
			assertAcceptanceTimeout(t, res)
			if res.Evidence != evidenceLine(0, 0, false, true, "timeout", "missing", "", TimeoutSourceAcceptance) {
				t.Fatalf("config %s evidence %s", body, res.Evidence)
			}
			assertNoPending(t, home)
			assertNoPassArtifacts(t, home, base, head, res)
			sum := readSummary(t, home, "att")
			if sum.TimeoutSource != TimeoutSourceAcceptance || strings.Contains(FormatSummary(sum), "pending") {
				t.Fatalf("summary changed:\n%s", FormatSummary(sum))
			}
		}
	})

	t.Run("executor timeout", func(t *testing.T) {
		dir, head := newRepo(t)
		home := preserveHome(t, true)
		res, err := Harvest(context.Background(), preserveInput(dir, head, head, home, model.Card{
			ID: "c", Kind: model.KindDev,
		}, 1, model.ErrorTimeout))
		if err != nil {
			t.Fatal(err)
		}
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceExecutor)
		assertNoPending(t, home)
		assertNoPassArtifacts(t, home, head, head, res)
	})

	t.Run("both", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserve(t, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 1, model.ErrorTimeout)
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceBoth)
		assertNoPending(t, home)
	})

	t.Run("go test exits on its own", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res, err := Harvest(context.Background(), preserveInput(dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"printf 'panic: test timed out\\nFAIL\\n'; exit 1"},
		}, 0, ""))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomeTestsFailed || res.TimeoutSource != "" || strings.Contains(res.Evidence, "timeout_source=") {
			t.Fatalf("outcome %s source %q evidence %s", res.Outcome, res.TimeoutSource, res.Evidence)
		}
		assertNoPending(t, home)
		attempt := model.Attempt{ID: "att", Card: "c", BaseCommit: base, HeadCommit: head, Outcome: res.Outcome}
		stage, err := LoadStageEvidence(home, attempt)
		if err != nil {
			t.Fatal(err)
		}
		if stage.Outcome != model.OutcomeTestsFailed || stage.Candidate != head {
			t.Fatalf("stage evidence %+v", stage)
		}
	})

	t.Run("parent cancel", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(200 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		_, err := Harvest(ctx, preserveInput(dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, ""))
		if time.Since(start) > 5*time.Second {
			t.Fatalf("cancel hung for %s", time.Since(start))
		}
		if err == nil {
			t.Fatal("cancel returned a result")
		}
		assertNoPending(t, home)
	})

	t.Run("head changed during acceptance", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserveWithBudget(t, 2*time.Second, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev,
			Acceptance: []string{"git -c user.name=cardex -c user.email=cardex@cardex.invalid -c commit.gpgsign=false commit --allow-empty -m moved && exec sleep 30"},
		}, 0, "")
		assertAcceptanceTimeout(t, res)
		if strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD")) == head {
			t.Fatal("HEAD did not change")
		}
		assertNoPending(t, home)
	})

	t.Run("worktree polluted", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserveWithBudget(t, 2*time.Second, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"printf dirty > dirty.txt && exec sleep 30"},
		}, 0, "")
		assertAcceptanceTimeout(t, res)
		if _, err := os.Stat(filepath.Join(dir, "dirty.txt")); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD")) != head {
			t.Fatal("pollution committed")
		}
		assertNoPending(t, home)
	})

	t.Run("budget stop", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserve(t, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, model.ErrorBudgetLimited)
		assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorBudgetLimited, TimeoutSourceAcceptance)
		assertNoPending(t, home)
	})

	t.Run("violation", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserve(t, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"sleep 30"},
		}, 0, model.ErrorViolation)
		if res.Outcome != model.OutcomeViolation || res.TimeoutSource != TimeoutSourceAcceptance {
			t.Fatalf("outcome %s source %s", res.Outcome, res.TimeoutSource)
		}
		assertNoPending(t, home)
	})

	t.Run("card canceled", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res := harvestPreserve(t, dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Status: model.CardCanceled, Acceptance: []string{"sleep 30"},
		}, 0, "")
		assertAcceptanceTimeout(t, res)
		assertNoPending(t, home)
	})

	t.Run("passing candidate stays passed", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := preserveHome(t, true)
		res, err := Harvest(context.Background(), preserveInput(dir, base, head, home, model.Card{
			ID: "c", Kind: model.KindDev, Acceptance: []string{"true"},
		}, 0, ""))
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != model.OutcomePassed || res.TimeoutSource != "" || strings.Contains(res.Evidence, "timeout_source=") {
			t.Fatalf("outcome %s source %q evidence %s", res.Outcome, res.TimeoutSource, res.Evidence)
		}
		assertNoPending(t, home)
		attempt := model.Attempt{ID: "att", Card: "c", BaseCommit: base, HeadCommit: head, Outcome: res.Outcome}
		if _, err := LoadStageEvidence(home, attempt); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("switch off keeps an existing pending file", func(t *testing.T) {
		dir, base, head := candidateRepo(t)
		home := t.TempDir()
		in := preserveInput(dir, base, head, home, model.Card{ID: "c", Kind: model.KindDev}, 1, model.ErrorTimeout)
		body := []byte("{\"version\":1,\"state\":\"pending\"}\n")
		if err := os.MkdirAll(roots.AttemptDir(home, "att", ""), 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(roots.AttemptDir(home, "att", ""), AcceptancePendingName)
		if err := os.WriteFile(path, body, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Harvest(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(body) {
			t.Fatalf("switch off rewrote pending: %s %v", got, err)
		}
	})
}

func preserveHome(t *testing.T, on bool) string {
	t.Helper()
	home := t.TempDir()
	if !on {
		return home
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"acceptance":{"preserve_candidate_on_timeout":true}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return home
}

func candidateRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir, base = newRepo(t)
	write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
	runGit(t, dir, "add", "b.go")
	runGit(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "candidate")
	head = strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))
	return dir, base, head
}

func preserveInput(dir, base, head, home string, card model.Card, exit int, class model.ErrorClass) Input {
	in := harvestInput(dir, base, card, exit, nil, class)
	in.Home = home
	in.Attempt.HeadCommit = head
	return in
}

func harvestPreserve(t *testing.T, dir, base, head, home string, card model.Card, exit int, class model.ErrorClass) Result {
	t.Helper()
	return harvestPreserveWithBudget(t, 300*time.Millisecond, dir, base, head, home, card, exit, class)
}

func harvestPreserveWithBudget(t *testing.T, budget time.Duration, dir, base, head, home string, card model.Card, exit int, class model.ErrorClass) Result {
	t.Helper()
	// Start the deadline at acceptance so preflight Git calls cannot consume
	// the time needed to start Git sh and mutate the Windows checkout.
	ctx := WithAcceptanceBudget(context.Background(), budget)
	start := time.Now()
	res, err := Harvest(ctx, preserveInput(dir, base, head, home, card, exit, class))
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("acceptance hung for %s", time.Since(start))
	}
	return res
}

func assertAcceptanceTimeout(t *testing.T, res Result) {
	t.Helper()
	assertTimeoutSource(t, res, model.OutcomeTimeout, model.ErrorTimeout, TimeoutSourceAcceptance)
}

func assertNoPending(t *testing.T, home string) {
	t.Helper()
	path := filepath.Join(roots.AttemptDir(home, "att", ""), AcceptancePendingName)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("pending record exists: %v", err)
	}
}

func loadPending(t *testing.T, home, base, head string) model.AcceptancePending {
	t.Helper()
	record, err := LoadAcceptancePending(home, model.Attempt{ID: "att", Card: "c", BaseCommit: base, HeadCommit: head})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func readPendingRaw(t *testing.T, home string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(roots.AttemptDir(home, "att", ""), AcceptancePendingName))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertNoPassArtifacts(t *testing.T, home, base, head string, res Result) {
	t.Helper()
	attempt := model.Attempt{ID: "att", Card: "c", BaseCommit: base, HeadCommit: head, Outcome: res.Outcome}
	dir := roots.AttemptDir(home, "att", "")
	for _, name := range []string{StageEvidenceName, ShortEvidenceName} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("pass artifact %s: %v", name, err)
		}
	}
	pending, err := os.ReadFile(filepath.Join(dir, AcceptancePendingName))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(pending) > 0 {
		if err := os.WriteFile(filepath.Join(dir, StageEvidenceName), pending, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadStageEvidence(home, attempt); err == nil {
			t.Fatal("pending record loaded as stage evidence")
		}
		if _, ok := ProjectShortEvidence(pending, base, head); ok {
			t.Fatal("pending record loaded as a short-pack verdict")
		}
	}
}
