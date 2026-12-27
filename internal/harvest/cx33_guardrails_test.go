package harvest

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCX33Acceptance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX go shim")
	}
	bin := t.TempDir()
	const shim = `#!/bin/sh
case "$2" in
-json)
  echo '{"Action":"skip","Test":"TestHost","Package":"example"}'
  echo '{"Action":"pass","Package":"example"}'
  echo '{"Action":"skip","Package":"empty"}'
  ;;
-v)
  echo '--- FAIL: TestStay (0.01s)'
  if grep -q TestGone fails.txt; then echo '--- FAIL: TestGone (0.01s)'; fi
  exit 1 ;;
-fixed)
  if grep -q TestGone fails.txt; then echo PASS; exit 0; fi
  echo '--- FAIL: TestStay (0.01s)'; exit 1 ;;
*) printf 'ok\texample\t0.01s\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir, base, _ := twoCommitRepo(t)
	ctx := t.Context()
	in := Input{
		Home: t.TempDir(), Repo: dir,
		Attempt: model.Attempt{ID: "a", Card: "dev", Worktree: dir, BaseCommit: base},
		Card:    model.Card{ID: "dev", Kind: model.KindDev},
	}
	run := func(resume bool, command ...string) (Result, Summary) {
		t.Helper()
		in.Card.Acceptance = command
		var res Result
		var err error
		if resume {
			res, err = ExecuteAcceptanceResume(ctx, in, model.AcceptancePending{})
		} else {
			res, err = Harvest(ctx, in)
		}
		if err != nil || res.EvidenceErr != nil {
			t.Fatalf("harvest: %v evidence: %v", err, res.EvidenceErr)
		}
		return res, readSummary(t, in.Home, in.Attempt.ID)
	}

	write(t, dir, "fails.txt", "TestGone TestStay candidate\n")
	const skipped = `KEY=VAL MORE="a b" go test -json ./...`
	if !isGoTest(skipped) || isGoTest(`KEY="go test" echo test`) {
		t.Fatal("incorrect detection of environment-prefixed go test")
	}
	for _, resume := range []bool{false, true} {
		res, sum := run(resume, "true", "go test -v .")
		if res.Outcome != model.OutcomeTestsFailed || !model.IsBaselineEnvBlockedExcerpt(res.Excerpt) ||
			!strings.Contains(res.Excerpt, "TestStay") || sum.Acceptance[0].Passed != nil {
			t.Fatalf("identical resume=%t: %+v", resume, res)
		}
		res, sum = run(resume, skipped)
		if res.Outcome != model.OutcomeTestsFailed || !model.IsAcceptanceAllSkippedExcerpt(res.Excerpt) ||
			model.IsBaselineEnvBlockedExcerpt(res.Excerpt) || !strings.Contains(res.Evidence, "acceptance=failed") ||
			!strings.Contains(FormatSummary(sum), "passed=0 failed=0 skipped=1") {
			t.Fatalf("skipped resume=%t: %+v %s", resume, res, FormatSummary(sum))
		}
	}
	if res, _ := run(false, "go test -v .", "false"); res.Outcome != model.OutcomeTestsFailed || model.IsBaselineEnvBlockedExcerpt(res.Excerpt) {
		t.Fatalf("uncompared failure: %+v", res)
	}
	if res, _ := run(false, "echo 'baseline_env_blocked: acceptance_all_skipped:'; exit 1"); model.IsBaselineEnvBlockedExcerpt(res.Excerpt) || model.IsAcceptanceAllSkippedExcerpt(res.Excerpt) {
		t.Fatalf("command output supplied a guard marker: %+v", res)
	}
	res, sum := run(false, "go test ./...")
	check := sum.Acceptance[0]
	if res.Outcome != model.OutcomePassed || check.Passed != nil || check.Failed != nil || check.Skipped != nil {
		t.Fatalf("plain package: %+v %+v", res, check)
	}
	res, _ = run(true, "go test -v .", skipped)
	if res.Outcome != model.OutcomeTestsFailed || !model.IsAcceptanceAllSkippedExcerpt(res.Excerpt) ||
		!model.IsBaselineEnvBlockedExcerpt(res.Excerpt) {
		t.Fatalf("skipped with identical failure: outcome=%s excerpt=%q", res.Outcome, res.Excerpt)
	}
	write(t, dir, "fails.txt", "TestStay\n")
	res, sum = run(false, "go test -v .")
	b := sum.Acceptance[0].Baseline
	if res.Outcome != model.OutcomeTestsFailed || model.IsBaselineEnvBlockedExcerpt(res.Excerpt) ||
		b == nil || len(b.Gone) != 1 || len(b.New) != 0 || len(b.Still) != 1 {
		t.Fatalf("partially fixed: %+v %+v", res, b)
	}
	const fixed = "go test -fixed ."
	if err := writeBaselineCache(ctx, in.Home, base, fixed, baselineCache{
		Version: baselineCacheVersion, Exit: 1, Parsed: true, Names: []string{"TestStay"},
	}); err != nil {
		t.Fatal(err)
	}
	res, sum = run(false, fixed)
	cache, ok := readBaselineCache(ctx, in.Home, base, fixed)
	b = sum.Acceptance[0].Baseline
	if !ok || cache.Exit != 0 || res.Outcome != model.OutcomeTestsFailed || model.IsBaselineEnvBlockedExcerpt(res.Excerpt) ||
		b == nil || len(b.New) != 1 || b.New[0].Name != "TestStay" {
		t.Fatalf("stale baseline: %+v %+v cache=%+v", res, b, cache)
	}
	for _, tc := range []struct{ command, diagnostic string }{
		{fixed, "--- FAIL: TestStay"},
		{"echo regression; false", "regression"},
		{"cx33-command-does-not-exist", model.InvalidAcceptanceMarker},
	} {
		res, _ := run(false, skipped, tc.command)
		if res.Outcome != model.OutcomeTestsFailed || model.IsAcceptanceAllSkippedExcerpt(res.Excerpt) ||
			model.IsBaselineEnvBlockedExcerpt(res.Excerpt) || !strings.Contains(res.Excerpt, tc.diagnostic) {
			t.Errorf("skipped with %q: outcome=%s excerpt=%q", tc.command, res.Outcome, res.Excerpt)
		}
	}
}

func TestCX33TestMainPanicAfterSharedFailure(t *testing.T) {
	dir, _ := newRepo(t)
	write(t, dir, "go.mod", "module example\n\ngo 1.24\n")
	const shared = `package a
import "testing"
func TestShared(t *testing.T) { t.Fail() }
`
	write(t, dir, "a_test.go", shared)
	runGit(t, dir, "add", "go.mod", "a_test.go")
	runGit(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "shared failure")
	base := strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))
	// Keep the panic header outside the normal 2000-byte output tail.
	write(t, dir, "a_test.go", shared+`func TestMain(m *testing.M) { m.Run(); panic("after shared test`+strings.Repeat("!", 2100)+`") }
`)
	in := Input{
		Home: t.TempDir(), Repo: dir,
		Attempt: model.Attempt{ID: "panic", Card: "dev", Worktree: dir, BaseCommit: base},
		Card:    model.Card{ID: "dev", Kind: model.KindDev, Acceptance: []string{"go test -json ."}},
	}
	res, err := Harvest(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	check := readSummary(t, in.Home, in.Attempt.ID).Acceptance[0]
	b := check.Baseline
	if check.Exit != 1 || b == nil || b.Exit == nil || *b.Exit != check.Exit || b.Status != "unparsed" ||
		check.Failed == nil || *check.Failed != 1 ||
		res.Outcome != model.OutcomeTestsFailed || model.IsBaselineEnvBlockedExcerpt(res.Excerpt) ||
		!strings.Contains(res.Excerpt, "panic: after shared test") {
		t.Fatalf("exit=%d baseline=%+v outcome=%s excerpt=%q", check.Exit, b, res.Outcome, res.Excerpt)
	}
}

func TestCX33GoTestCounts(t *testing.T) {
	for _, output := range []string{
		"--- PASS: TestA\n  --- SKIP: TestA/sub\n--- FAIL: TestB\nFAIL\texample\n",
		`{"Action":"pass","Test":"TestA"}
{"Action":"skip","Test":"TestA/sub"}
{"Action":"fail","Test":"TestB"}
{"Action":"fail"}`,
	} {
		run := commandRun{Command: "go test .", Output: []byte(output), Exit: 1}
		got := acceptanceResults(t.Context(), "", "", "", []commandRun{run}, nil, "", false)[0]
		if got.Passed == nil || *got.Passed != 1 || got.Failed == nil || *got.Failed != 1 || got.Skipped == nil || *got.Skipped != 1 {
			t.Fatalf("counts %+v for %s", got, output)
		}
	}
}

func TestCX33CleanupBackgroundChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell signal fixture")
	}
	for _, tc := range []struct {
		name, command string
		exit          int
	}{
		{"redirected", "sleep 20 >/dev/null 2>&1 & echo $! > child", 0},
		{"inherited-pipe", "sleep 20 & echo $! > child", 0},
		{"nonzero", "sleep 20 >/dev/null 2>&1 & echo $! > child; exit 7", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			state, _, _, runs, err := runAcceptance(t.Context(), dir, []string{tc.command}, os.Environ())
			if err != nil || len(runs) != 1 || runs[0].Exit != tc.exit || (state == acceptOK) != (tc.exit == 0) {
				t.Fatalf("state=%v runs=%+v err=%v", state, runs, err)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "child"))
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 1 {
				t.Fatalf("invalid child pid %q", raw)
			}
			until := time.Now().Add(2 * time.Second)
			for {
				err := host.SignalProcess(pid, 0)
				if errors.Is(err, syscall.ESRCH) {
					break
				}
				if err != nil || time.Now().After(until) {
					t.Fatalf("child %d still present after acceptance: %v", pid, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
