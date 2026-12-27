package harvest

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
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

func TestParseGoTestJSONBenchAndCount(t *testing.T) {
	quietBench := strings.Join([]string{
		`{"Action":"run","Package":"example","Test":"BenchmarkQuiet"}`,
		`{"Action":"output","Package":"example","Test":"BenchmarkQuiet","Output":"BenchmarkQuiet-8\t1\t10 ns/op\n"}`,
		`{"Action":"pass","Package":"example"}`,
	}, "\n")
	skipAndBench := strings.Join([]string{
		`{"Action":"run","Package":"example","Test":"TestSkip"}`,
		`{"Action":"skip","Package":"example","Test":"TestSkip"}`,
		`{"Action":"run","Package":"example","Test":"BenchmarkLog"}`,
		`{"Action":"output","Package":"example","Test":"BenchmarkLog","Output":"    bench_test.go:4: panic: not a crash\n"}`,
		`{"Action":"bench","Package":"example","Test":"BenchmarkLog"}`,
		`{"Action":"run","Package":"example","Test":"BenchmarkQuiet"}`,
		`{"Action":"output","Package":"example","Test":"BenchmarkQuiet","Output":"panic: printed by a passing benchmark\n"}`,
		`{"Action":"pass","Package":"example"}`,
	}, "\n")
	multi := strings.Join([]string{
		`{"Action":"run","Package":"example/a","Test":"BenchmarkQuiet"}`,
		`{"Action":"pass","Package":"example/a"}`,
		`{"Action":"run","Package":"example/b","Test":"TestFail"}`,
		`{"Action":"output","Package":"example/b","Test":"TestFail","Output":"    b_test.go:3: ordinary\n"}`,
		`{"Action":"fail","Package":"example/b","Test":"TestFail"}`,
		`{"Action":"fail","Package":"example/b"}`,
	}, "\n")
	passThenCrash := func(second string) string {
		return strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"TestTwice"}`,
			`{"Action":"output","Package":"example","Test":"TestTwice","Output":"panic: recovered in log\n"}`,
			`{"Action":"pass","Package":"example","Test":"TestTwice"}`,
			`{"Action":"run","Package":"example","Test":"TestTwice"}`,
			second,
			`{"Action":"fail","Package":"example"}`,
		}, "\n")
	}
	t.Run("events", func(t *testing.T) {
		quiet := parseGoTestOutput(quietBench, 0)
		if !quiet.ok || quiet.crash != "" || quiet.passed+quiet.failed+quiet.skipped != 0 {
			t.Fatalf("quiet benchmark %+v", quiet)
		}
		if bl := compareParsed(quiet, quiet, 0, true); bl.Status != "compared" {
			t.Fatalf("quiet baseline %+v", bl)
		}
		both := parseGoTestOutput(skipAndBench, 0)
		if !both.ok || both.crash != "" || both.passed != 0 || both.failed != 0 || both.skipped != 1 {
			t.Fatalf("skip+bench %+v", both)
		}
		checks := acceptanceResults(t.Context(), "", "", "", []commandRun{{
			Command: "go test -json -bench=. .", Output: []byte(skipAndBench), Exit: 0,
		}}, nil, "", false)
		if len(checks) != 1 || !checks[0].AllSkipped() {
			t.Fatalf("all-skipped counts %+v", checks)
		}
		if bl := compareParsed(both, both, 0, true); bl.Status != "compared" {
			t.Fatalf("skip+bench baseline %+v", bl)
		}
		got := parseGoTestOutput(multi, 1)
		if !got.ok || got.crash != "" || len(got.names) != 1 || got.names[0] != "example/b/TestFail" {
			t.Fatalf("multi %+v", got)
		}
		if bl := compareParsed(got, got, 1, true); bl.Status != "compared" || len(bl.Still) != 1 || len(bl.New) != 0 {
			t.Fatalf("multi baseline %+v", bl)
		}
		sig := parseGoTestOutput(passThenCrash(`{"Action":"output","Package":"example","Test":"TestTwice","Output":"SIGSEGV: segmentation violation\n"}`), 1)
		if sig.ok || !strings.Contains(sig.crash, "SIGSEGV:") || strings.Contains(sig.crash, "unfinished") || strings.Count(sig.crash, "TestTwice") > 1 {
			t.Fatalf("sigsegv %+v", sig)
		}
		timeout := parseGoTestOutput(passThenCrash(`{"Action":"output","Package":"example","Test":"TestTwice","Output":"panic: test timed out after 1s\n"}`), 1)
		if timeout.ok || !strings.Contains(timeout.crash, "panic: test timed out after 1s") || strings.Contains(timeout.crash, "unfinished") || strings.Count(timeout.crash, "TestTwice") > 1 {
			t.Fatalf("timeout %+v", timeout)
		}
		exitOut := parseGoTestOutput(passThenCrash(`{"Action":"output","Package":"example","Test":"TestTwice","Output":"=== RUN   TestTwice\n"}`), 1)
		if exitOut.ok || exitOut.crash != "unfinished test example/TestTwice" {
			t.Fatalf("os.Exit %+v", exitOut)
		}
		ordinary := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"TestTwice"}`,
			`{"Action":"output","Package":"example","Test":"TestTwice","Output":"panic: recovered in log\n"}`,
			`{"Action":"pass","Package":"example","Test":"TestTwice"}`,
			`{"Action":"run","Package":"example","Test":"TestTwice"}`,
			`{"Action":"output","Package":"example","Test":"TestTwice","Output":"    twice_test.go:9: ordinary\n"}`,
			`{"Action":"fail","Package":"example","Test":"TestTwice"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n"), 1)
		base := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"TestTwice"}`,
			`{"Action":"output","Package":"example","Test":"TestTwice","Output":"    twice_test.go:9: ordinary\n"}`,
			`{"Action":"fail","Package":"example","Test":"TestTwice"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n"), 1)
		if !ordinary.ok || ordinary.crash != "" || ordinary.passed != 1 || ordinary.failed != 1 {
			t.Fatalf("ordinary rerun %+v", ordinary)
		}
		if bl := compareParsed(ordinary, base, 1, true); bl.Status != "compared" || len(bl.New) != 0 || len(bl.Still) != 1 {
			t.Fatalf("ordinary baseline %+v", bl)
		}
		stuck := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"TestOther"}`,
			`{"Action":"pass","Package":"example"}`,
		}, "\n"), 0)
		if stuck.ok || !strings.Contains(stuck.crash, "unfinished test example/TestOther") {
			t.Fatalf("package pass must not finish a normal test %+v", stuck)
		}
		benchExit := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"BenchmarkExit"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n"), 1)
		if benchExit.ok || !strings.Contains(benchExit.crash, "unfinished test example/BenchmarkExit") {
			t.Fatalf("package fail must keep an unfinished benchmark %+v", benchExit)
		}
		passThenFatal := strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"BenchmarkAPass"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkAPass","Output":"panic: printed by a passing benchmark\n"}`,
			`{"Action":"run","Package":"example","Test":"BenchmarkBFatal"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkBFatal","Output":"    b_test.go:8: ordinary\n"}`,
			`{"Action":"fail","Package":"example","Test":"BenchmarkBFatal"}`,
			`{"Action":"output","Package":"example","Output":"FAIL\n"}`,
			`{"Action":"output","Package":"example","Output":"exit status 1\n"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n")
		errorThenPass := strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"BenchmarkAError"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkAError","Output":"    b_test.go:4: ordinary error\n"}`,
			`{"Action":"fail","Package":"example","Test":"BenchmarkAError"}`,
			`{"Action":"run","Package":"example","Test":"BenchmarkBPass"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkBPass","Output":"BenchmarkBPass-8\t1\t10 ns/op\n"}`,
			`{"Action":"output","Package":"example","Output":"FAIL\n"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n")
		subFail := strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"BenchmarkSubFail"}`,
			`{"Action":"run","Package":"example","Test":"BenchmarkSubFail/pass"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkSubFail/pass","Output":"BenchmarkSubFail/pass-8\t1\t10 ns/op\n"}`,
			`{"Action":"run","Package":"example","Test":"BenchmarkSubFail/fail"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkSubFail/fail","Output":"    sub_test.go:9: ordinary\n"}`,
			`{"Action":"fail","Package":"example","Test":"BenchmarkSubFail/fail"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkSubFail","Output":"--- FAIL: BenchmarkSubFail\n"}`,
			`{"Action":"fail","Package":"example","Test":"BenchmarkSubFail"}`,
			`{"Action":"output","Package":"example","Output":"FAIL\n"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n")
		for _, tc := range []struct {
			name, output string
			names        []string
		}{
			{"pass then fatal", passThenFatal, []string{"example/BenchmarkBFatal"}},
			{"error then pass", errorThenPass, []string{"example/BenchmarkAError"}},
			{"sub fail", subFail, []string{"example/BenchmarkSubFail/fail", "example/BenchmarkSubFail"}},
		} {
			got := parseGoTestOutput(tc.output, 1)
			if !got.ok || got.crash != "" || len(got.names) != len(tc.names) {
				t.Fatalf("%s %+v", tc.name, got)
			}
			for i, name := range tc.names {
				if got.names[i] != name {
					t.Fatalf("%s name[%d]=%s", tc.name, i, got.names[i])
				}
			}
			if bl := compareParsed(got, got, 1, true); bl.Status != "compared" || len(bl.Still) != len(tc.names) || len(bl.New) != 0 {
				t.Fatalf("%s baseline %+v", tc.name, bl)
			}
		}
		benchThenExit := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"BenchmarkAFail"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkAFail","Output":"    q_test.go:8: ordinary\n"}`,
			`{"Action":"fail","Package":"example","Test":"BenchmarkAFail"}`,
			`{"Action":"run","Package":"example","Test":"BenchmarkBExit"}`,
			`{"Action":"output","Package":"example","Test":"BenchmarkBExit","Output":"exit status 1\n"}`,
			`{"Action":"output","Package":"example","Output":"FAIL\texample\t0.01s\n"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n"), 1)
		if benchThenExit.ok || benchThenExit.crash != "unfinished test example/BenchmarkBExit" || len(benchThenExit.names) != 1 || benchThenExit.names[0] != "example/BenchmarkAFail" {
			t.Fatalf("failed benchmark then os.Exit %+v", benchThenExit)
		}
		failLineKeepsTest := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example","Test":"TestShared"}`,
			`{"Action":"fail","Package":"example","Test":"TestShared"}`,
			`{"Action":"run","Package":"example","Test":"TestOther"}`,
			`{"Action":"output","Package":"example","Output":"FAIL\n"}`,
			`{"Action":"fail","Package":"example"}`,
		}, "\n"), 1)
		if failLineKeepsTest.ok || failLineKeepsTest.crash != "unfinished test example/TestOther" {
			t.Fatalf("FAIL line must not finish a normal test %+v", failLineKeepsTest)
		}
	})

	t.Run("go test -json", func(t *testing.T) {
		t.Setenv("CARDEX_HOME", t.TempDir())
		t.Setenv("GOCACHE", t.TempDir())
		t.Setenv("GOTMPDIR", t.TempDir())
		t.Setenv("GOMODCACHE", t.TempDir())
		dir := t.TempDir()
		writeModuleFile(t, dir, "go.mod", "module example\n\ngo 1.24\n")
		writeModuleFile(t, dir, "p/p_test.go", `package p

import "testing"

func TestSkip(t *testing.T) { t.Skip("nope") }

func BenchmarkQuiet(b *testing.B) {
	for b.Loop() {
		_ = 1
	}
}

func BenchmarkLog(b *testing.B) {
	b.Log("panic: not a crash")
	for b.Loop() {
		_ = 1
	}
}
`)
		writeModuleFile(t, dir, "q/q_test.go", `package q

import "testing"

func TestFail(t *testing.T) { t.Fatal("ordinary") }
`)
		writeModuleFile(t, dir, "r/r_test.go", `package r

import (
	"fmt"
	"os"
	"testing"
	"time"
)

func markOnce() bool {
	path := os.Getenv("MARKER")
	if _, err := os.Stat(path); err != nil {
		if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
			panic(err)
		}
		return true
	}
	return false
}

func TestPanicThenFatal(t *testing.T) {
	if markOnce() {
		fmt.Println("panic: recovered in log")
		return
	}
	t.Fatal("ordinary")
}

func TestPanicThenExit(t *testing.T) {
	if markOnce() {
		fmt.Println("panic: recovered in log")
		return
	}
	os.Exit(1)
}

func TestPanicThenTimeout(t *testing.T) {
	if markOnce() {
		return
	}
	time.Sleep(5 * time.Second)
}
`)
		quietOut, quietExit := runGoTestJSON(t, dir, "-count=1", "-bench=.", "-benchtime=1x", "-run=^$", "./p")
		quiet := parseGoTestOutput(quietOut, quietExit)
		if quietExit != 0 || !quiet.ok || quiet.crash != "" {
			t.Fatalf("bench package exit=%d parsed=%+v", quietExit, quiet)
		}
		if bl := compareParsed(quiet, quiet, quietExit, true); bl.Status != "compared" {
			t.Fatalf("bench baseline %+v", bl)
		}
		skipOut, skipExit := runGoTestJSON(t, dir, "-count=1", "-bench=.", "-benchtime=1x", "-run=TestSkip", "./p")
		skip := parseGoTestOutput(skipOut, skipExit)
		if skipExit != 0 || !skip.ok || skip.crash != "" || skip.passed != 0 || skip.skipped != 1 {
			t.Fatalf("skip+bench exit=%d parsed=%+v", skipExit, skip)
		}
		checks := acceptanceResults(t.Context(), "", "", "", []commandRun{{
			Command: "go test -json -bench=. ./p", Output: []byte(skipOut), Exit: skipExit,
		}}, nil, "", false)
		if len(checks) != 1 || !checks[0].AllSkipped() {
			t.Fatalf("skip+bench counts %+v", checks)
		}
		if bl := compareParsed(skip, skip, skipExit, true); bl.Status != "compared" {
			t.Fatalf("skip+bench baseline %+v", bl)
		}
		multiOut, multiExit := runGoTestJSON(t, dir, "-count=1", "-bench=.", "-benchtime=1x", "./p", "./q")
		multi := parseGoTestOutput(multiOut, multiExit)
		if multiExit == 0 || !multi.ok || multi.crash != "" || len(multi.names) != 1 || !strings.HasSuffix(multi.names[0], "/TestFail") {
			t.Fatalf("multi exit=%d parsed=%+v", multiExit, multi)
		}
		if bl := compareParsed(multi, multi, multiExit, true); bl.Status != "compared" || len(bl.Still) != 1 || len(bl.New) != 0 {
			t.Fatalf("multi baseline %+v", bl)
		}

		fatalOut, fatalExit := runCounted(t, dir, "TestPanicThenFatal", "")
		fatal := parseGoTestOutput(fatalOut, fatalExit)
		base := parseGoTestOutput(strings.Join([]string{
			`{"Action":"run","Package":"example/r","Test":"TestPanicThenFatal"}`,
			`{"Action":"output","Package":"example/r","Test":"TestPanicThenFatal","Output":"    r_test.go:1: ordinary\n"}`,
			`{"Action":"fail","Package":"example/r","Test":"TestPanicThenFatal"}`,
			`{"Action":"fail","Package":"example/r"}`,
		}, "\n"), 1)
		if fatalExit == 0 || !fatal.ok || fatal.crash != "" || fatal.passed != 1 || fatal.failed != 1 {
			t.Fatalf("panic-then-fatal exit=%d parsed=%+v", fatalExit, fatal)
		}
		if bl := compareParsed(fatal, base, 1, true); bl.Status != "compared" || len(bl.New) != 0 || len(bl.Still) != 1 {
			t.Fatalf("panic-then-fatal baseline %+v parsed=%+v", bl, fatal)
		}
		exitOut, exitCode := runCounted(t, dir, "TestPanicThenExit", "")
		exited := parseGoTestOutput(exitOut, exitCode)
		if exitCode == 0 || exited.ok || strings.Count(exited.crash, "TestPanicThenExit") != 1 || !strings.Contains(exited.crash, "unfinished test") {
			t.Fatalf("os.Exit exit=%d parsed=%+v", exitCode, exited)
		}
		timeOut, timeExit := runCounted(t, dir, "TestPanicThenTimeout", "1s")
		timed := parseGoTestOutput(timeOut, timeExit)
		if timeExit == 0 || timed.ok || !strings.Contains(timed.crash, "panic: test timed out after") || strings.Contains(timed.crash, "unfinished") || strings.Count(timed.crash, "TestPanicThenTimeout") > 1 {
			t.Fatalf("timeout exit=%d parsed=%+v", timeExit, timed)
		}
		if runtime.GOOS != "windows" {
			writeModuleFile(t, dir, "k/k_test.go", `package k

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

func TestPanicThenKill(t *testing.T) {
	path := os.Getenv("MARKER")
	if _, err := os.Stat(path); err != nil {
		fmt.Println("panic: recovered in log")
		if err := os.WriteFile(path, []byte("1"), 0o644); err != nil {
			panic(err)
		}
		return
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGSEGV)
	select {}
}
`)
			killOut, killExit := runCounted(t, dir, "TestPanicThenKill", "")
			killed := parseGoTestOutput(killOut, killExit)
			if killExit == 0 || killed.ok || !strings.Contains(killed.crash, "SIGSEGV:") || strings.Contains(killed.crash, "unfinished") || strings.Contains(killed.crash, "recovered in log") || strings.Count(killed.crash, "TestPanicThenKill") > 1 {
				t.Fatalf("sigsegv exit=%d parsed=%+v", killExit, killed)
			}
		}
		writeModuleFile(t, dir, "s/s_test.go", `package s

import "testing"

func BenchmarkAPass(b *testing.B) {
	for b.Loop() {
		_ = 1
	}
}

func BenchmarkBFatal(b *testing.B) {
	b.Fatal("ordinary")
}
`)
		writeModuleFile(t, dir, "u/u_test.go", `package u

import "testing"

func BenchmarkAError(b *testing.B) {
	b.Error("ordinary error")
}

func BenchmarkBPass(b *testing.B) {
	for b.Loop() {
		_ = 1
	}
}
`)
		writeModuleFile(t, dir, "v/v_test.go", `package v

import "testing"

func BenchmarkSubFail(b *testing.B) {
	b.Run("pass", func(b *testing.B) {
		for b.Loop() {
			_ = 1
		}
	})
	b.Run("fail", func(b *testing.B) {
		b.Fatal("ordinary")
	})
}
`)
		writeModuleFile(t, dir, "w/w_test.go", `package w

import (
	"os"
	"testing"
)

func BenchmarkAFail(b *testing.B) {
	b.Fatal("ordinary")
}

func BenchmarkBExit(b *testing.B) {
	os.Exit(1)
}
`)
		assertComparedBench := func(pkg string, names ...string) {
			t.Helper()
			out, code := runGoTestJSON(t, dir, "-count=1", "-bench=.", "-benchtime=1x", "-run=^$", pkg)
			got := parseGoTestOutput(out, code)
			if code == 0 || !got.ok || got.crash != "" || len(got.names) != len(names) {
				t.Fatalf("%s exit=%d parsed=%+v\n%s", pkg, code, got, out)
			}
			for i, name := range names {
				if !strings.HasSuffix(got.names[i], "/"+name) {
					t.Fatalf("%s name[%d]=%s", pkg, i, got.names[i])
				}
			}
			if bl := compareParsed(got, got, code, true); bl.Status != "compared" || len(bl.Still) != len(names) || len(bl.New) != 0 {
				t.Fatalf("%s baseline %+v", pkg, bl)
			}
		}
		assertComparedBench("./s", "BenchmarkBFatal")
		assertComparedBench("./u", "BenchmarkAError")
		assertComparedBench("./v", "BenchmarkSubFail/fail", "BenchmarkSubFail")
		benchExitOut, benchExitCode := runGoTestJSON(t, dir, "-count=1", "-bench=.", "-benchtime=1x", "-run=^$", "./w")
		benchExited := parseGoTestOutput(benchExitOut, benchExitCode)
		if benchExitCode == 0 || benchExited.ok || benchExited.crash != "unfinished test example/w/BenchmarkBExit" || len(benchExited.names) != 1 || !strings.HasSuffix(benchExited.names[0], "/BenchmarkAFail") {
			t.Fatalf("bench then os.Exit exit=%d parsed=%+v\n%s", benchExitCode, benchExited, benchExitOut)
		}
		if bl := compareParsed(benchExited, benchExited, benchExitCode, true); bl.Status != "unparsed" {
			t.Fatalf("bench then os.Exit baseline %+v", bl)
		}
	})
}

func runCounted(t *testing.T, dir, testName, timeout string) (string, int) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv("MARKER", marker)
	args := []string{"-count=2", "-run", testName}
	if timeout != "" {
		args = append(args, "-timeout", timeout)
	}
	pkg := "./r"
	if testName == "TestPanicThenKill" {
		pkg = "./k"
	}
	args = append(args, pkg)
	return runGoTestJSON(t, dir, args...)
}

func runGoTestJSON(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"test", "-json"}, args...)...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err == nil {
		return buf.String(), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("go test %v: %v\n%s", args, err, buf.String())
	}
	return buf.String(), exitErr.ExitCode()
}

func writeModuleFile(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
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
