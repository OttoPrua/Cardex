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

func TestCX33InTestCrashNotEnvBlocked(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv("GOTMPDIR", t.TempDir())
	t.Setenv("GOMODCACHE", t.TempDir())
	const shared = "package a\n\nimport \"testing\"\n\nfunc TestShared(t *testing.T) { t.Fatal(\"shared\") }\n"
	const indented = "package a\n\nimport \"testing\"\n\nfunc TestShared(t *testing.T) { t.Errorf(\"expected panic: msg\") }\n"
	cases := []struct {
		name, base, candidate, excerpt string
		blocked                        bool
	}{
		{
			name:      "other panics",
			base:      shared,
			candidate: shared + "func TestOther(t *testing.T) { panic(\"boom\") }\n",
			excerpt:   "panic:",
		},
		{
			name:      "shared panics",
			base:      shared,
			candidate: "package a\n\nimport \"testing\"\n\nfunc TestShared(t *testing.T) { panic(\"boom\") }\n",
			excerpt:   "panic:",
		},
		{
			name:      "other exits",
			base:      shared,
			candidate: "package a\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestShared(t *testing.T) { t.Fatal(\"shared\") }\n\nfunc TestOther(t *testing.T) { os.Exit(1) }\n",
			excerpt:   "unfinished test",
		},
		{
			name:      "indented panic log",
			base:      indented,
			candidate: indented,
			excerpt:   model.BaselineEnvBlockedMarker,
			blocked:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := newRepo(t)
			write(t, dir, "go.mod", "module example\n\ngo 1.24\n")
			write(t, dir, "a_test.go", tc.base)
			runGit(t, dir, "add", "go.mod", "a_test.go")
			runGit(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "base failure")
			base := strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))
			write(t, dir, "a_test.go", tc.candidate)
			if tc.candidate == tc.base {
				write(t, dir, "changed.txt", "candidate edit\n")
			}
			in := Input{
				Home: t.TempDir(), Repo: dir,
				Attempt: model.Attempt{ID: "cx33", Card: "dev", Worktree: dir, BaseCommit: base},
				Card:    model.Card{ID: "dev", Kind: model.KindDev, Acceptance: []string{"go test -json ."}},
			}
			res, err := Harvest(t.Context(), in)
			if err != nil {
				t.Fatal(err)
			}
			check := readSummary(t, in.Home, in.Attempt.ID).Acceptance[0]
			b := check.Baseline
			blocked := model.IsBaselineEnvBlockedExcerpt(res.Excerpt)
			status := "unparsed"
			if tc.blocked {
				status = "compared"
			}
			if res.Outcome != model.OutcomeTestsFailed || b == nil || b.Status != status || blocked != tc.blocked ||
				!strings.Contains(res.Excerpt, tc.excerpt) || (tc.name == "other exits" && !strings.Contains(res.Excerpt, "TestOther")) {
				t.Fatalf("outcome=%s blocked=%t baseline=%+v excerpt=%q", res.Outcome, blocked, b, res.Excerpt)
			}
		})
	}
}

func TestParseGoTestJSONCrashAndUnfinished(t *testing.T) {
	sharedFail := strings.Join([]string{
		`{"Action":"run","Package":"example","Test":"TestShared"}`,
		`{"Action":"output","Package":"example","Test":"TestShared","Output":"    a_test.go:3: shared\n"}`,
		`{"Action":"fail","Package":"example","Test":"TestShared"}`,
		`{"Action":"fail","Package":"example"}`,
	}, "\n")
	base := parseGoTestOutput(sharedFail, 1)
	if !base.ok || base.crash != "" || len(base.names) != 1 {
		t.Fatalf("baseline parse %+v", base)
	}
	cases := []struct {
		name, output, crash string
		ok                  bool
		status              string
	}{
		{
			name: "other panics",
			output: sharedFail + "\n" + strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestOther"}`,
				`{"Action":"output","Package":"example","Test":"TestOther","Output":"panic: boom [recovered, repanicked]\n"}`,
				`{"Action":"fail","Package":"example","Test":"TestOther"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "panic: boom", status: "unparsed",
		},
		{
			name: "shared panics",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"output","Package":"example","Test":"TestShared","Output":"panic: boom [recovered, repanicked]\n"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "panic: boom", status: "unparsed",
		},
		{
			name: "other exits",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"run","Package":"example","Test":"TestOther"}`,
				`{"Action":"output","Package":"example","Output":"FAIL\texample\t0.01s\n"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "unfinished test example/TestOther", status: "unparsed",
		},
		{
			name: "timeout header",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"run","Package":"example","Test":"TestOther"}`,
				`{"Action":"output","Package":"example","Test":"TestOther","Output":"panic: test timed out after 1s\n"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "panic: test timed out after 1s", status: "unparsed",
		},
		{
			name: "fatal error",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestOther"}`,
				`{"Action":"output","Package":"example","Test":"TestOther","Output":"fatal error: all goroutines are asleep - deadlock!\n"}`,
				`{"Action":"fail","Package":"example","Test":"TestOther"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "fatal error:", status: "unparsed",
		},
		{
			name: "sigsegv",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"run","Package":"example","Test":"TestOther"}`,
				`{"Action":"output","Package":"example","Test":"TestOther","Output":"SIGSEGV: segmentation violation\n"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: false, crash: "SIGSEGV:", status: "unparsed",
		},
		{
			name: "indented panic log",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"output","Package":"example","Test":"TestShared","Output":"    a_test.go:3: expected panic: msg\n"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"output","Package":"example","Output":"FAIL\n"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: true, status: "compared",
		},
		{
			name: "passing test prints panic",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestOK"}`,
				`{"Action":"output","Package":"example","Test":"TestOK","Output":"panic: not a crash\n"}`,
				`{"Action":"pass","Package":"example","Test":"TestOK"}`,
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"output","Package":"example","Test":"TestShared","Output":"    a_test.go:3: shared\n"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: true, status: "compared",
		},
		{
			name: "package panic keeps counts",
			output: strings.Join([]string{
				`{"Action":"run","Package":"example","Test":"TestShared"}`,
				`{"Action":"fail","Package":"example","Test":"TestShared"}`,
				`{"Action":"output","Package":"example","Output":"panic: after shared test\n"}`,
				`{"Action":"fail","Package":"example"}`,
			}, "\n"),
			ok: true, crash: "panic: after shared test", status: "unparsed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseGoTestOutput(tc.output, 1)
			if got.ok != tc.ok || (tc.crash != "" && !strings.Contains(got.crash, tc.crash)) || (tc.crash == "" && got.crash != "") {
				t.Fatalf("parsed ok=%t crash=%q names=%v", got.ok, got.crash, got.names)
			}
			if tc.name == "package panic keeps counts" && got.failed != 1 {
				t.Fatalf("failed=%d", got.failed)
			}
			baseParsed := base
			if tc.name == "indented panic log" {
				baseParsed = got
			}
			bl := compareParsed(got, baseParsed, 1, true)
			if bl.Status != tc.status {
				t.Fatalf("baseline %+v", bl)
			}
		})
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
