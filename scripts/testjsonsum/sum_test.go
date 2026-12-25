package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

func at(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

func el(sec float64) *float64 { return &sec }

func mustSum(t *testing.T, top int, events ...Event) *Summary {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range events {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := Summarize(&buf, top)
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func pkg(t *testing.T, sum *Summary) PackageSummary {
	t.Helper()
	if len(sum.Packages) != 1 {
		t.Fatalf("packages = %d", len(sum.Packages))
	}
	return sum.Packages[0]
}

func group(t *testing.T, p PackageSummary, name string) Group {
	t.Helper()
	for _, g := range p.TopGroups {
		if g.Test == name && g.Subtest == "" {
			return g
		}
	}
	t.Fatalf("missing top-level %s", name)
	return Group{}
}

func TestSequentialParentDoesNotAddSubtests(t *testing.T) {
	// Parent elapsed already includes sequential children.
	// 1000ms parent = 500 + 250 children + 250 exclusive.
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "start", Package: "p"},
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestParent"},
		Event{Time: at(10), Action: "run", Package: "p", Test: "TestParent/A"},
		Event{Time: at(510), Action: "pass", Package: "p", Test: "TestParent/A", Elapsed: el(0.5)},
		Event{Time: at(510), Action: "run", Package: "p", Test: "TestParent/B"},
		Event{Time: at(760), Action: "pass", Package: "p", Test: "TestParent/B", Elapsed: el(0.25)},
		Event{Time: at(1000), Action: "pass", Package: "p", Test: "TestParent", Elapsed: el(1)},
		Event{Time: at(1000), Action: "run", Package: "p", Test: "TestOther"},
		Event{Time: at(1500), Action: "pass", Package: "p", Test: "TestOther", Elapsed: el(0.5)},
		Event{Time: at(1600), Action: "pass", Package: "p", Elapsed: el(1.6)},
	)
	p := pkg(t, sum)
	if p.Result != "pass" {
		t.Fatalf("result %s", p.Result)
	}
	if p.PackageWallMS != 1600 || !p.PackageWallKnown {
		t.Fatalf("package wall %d known %v", p.PackageWallMS, p.PackageWallKnown)
	}
	if p.TopLevelElapsedSumMS != 1500 {
		t.Fatalf("top sum %d, want 1500 (parent 1000 + other 500, not plus children)", p.TopLevelElapsedSumMS)
	}
	if p.DirectSubtestElapsedSumMS != 750 {
		t.Fatalf("direct subtest sum %d, want 750", p.DirectSubtestElapsedSumMS)
	}
	if p.ParallelOverlapMS != 0 {
		t.Fatalf("parallel overlap %d, want 0", p.ParallelOverlapMS)
	}
	if p.TopLevelCount != 2 || p.SubtestCount != 2 {
		t.Fatalf("counts top %d sub %d", p.TopLevelCount, p.SubtestCount)
	}
	g := group(t, p, "TestParent")
	if g.ElapsedMS != 1000 || g.WallMS != 1000 {
		t.Fatalf("parent elapsed %d wall %d", g.ElapsedMS, g.WallMS)
	}
	if !g.ExclusiveKnown || g.ExclusiveMS != 250 {
		t.Fatalf("exclusive %+v", g.Row)
	}
	if g.Test != "TestParent" || g.Subtest != "" {
		t.Fatalf("identity %+v", g.Row)
	}
	if len(g.Subtests) != 2 {
		t.Fatalf("subtests %+v", g.Subtests)
	}
	if p.TopGroups[0].Test != "TestParent" || p.TopGroups[1].Test != "TestOther" {
		t.Fatalf("rank %+v", p.TopGroups)
	}
	// Adding every listed elapsed would double-count the children.
	if p.TopLevelElapsedSumMS+p.DirectSubtestElapsedSumMS == p.PackageWallMS {
		t.Fatal("package wall matched parent+child sum; that would be a double count")
	}
}

func TestNestedSubtestIsNotSummedTwice(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestParent"},
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestParent/A"},
		Event{Time: at(10), Action: "run", Package: "p", Test: "TestParent/A/B"},
		Event{Time: at(260), Action: "pass", Package: "p", Test: "TestParent/A/B", Elapsed: el(0.25)},
		Event{Time: at(500), Action: "pass", Package: "p", Test: "TestParent/A", Elapsed: el(0.5)},
		Event{Time: at(1000), Action: "pass", Package: "p", Test: "TestParent", Elapsed: el(1)},
		Event{Time: at(1000), Action: "pass", Package: "p", Elapsed: el(1)},
	)
	p := pkg(t, sum)
	if p.TopLevelElapsedSumMS != 1000 {
		t.Fatalf("top sum %d", p.TopLevelElapsedSumMS)
	}
	if p.DirectSubtestElapsedSumMS != 500 {
		t.Fatalf("direct sum %d, grandchild must not be added", p.DirectSubtestElapsedSumMS)
	}
	g := group(t, p, "TestParent")
	if g.ExclusiveMS != 500 {
		t.Fatalf("parent exclusive %d, want 500", g.ExclusiveMS)
	}
	var a Row
	for _, sub := range g.Subtests {
		if sub.Subtest == "A" {
			a = sub
		}
	}
	if !a.ExclusiveKnown || a.ExclusiveMS != 250 {
		t.Fatalf("child exclusive %+v", a)
	}
	foundGrand := false
	for _, sub := range p.TopSubtests {
		if sub.Subtest == "A/B" && sub.ElapsedMS == 250 && sub.Test == "TestParent" {
			foundGrand = true
		}
	}
	if !foundGrand {
		t.Fatalf("grandchild missing from subtest list: %+v", p.TopSubtests)
	}
}

func TestParallelSubtestsStayOutOfParentElapsed(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestPar"},
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestPar/A"},
		Event{Time: at(10), Action: "pause", Package: "p", Test: "TestPar/A"},
		Event{Time: at(20), Action: "run", Package: "p", Test: "TestPar/B"},
		Event{Time: at(30), Action: "pause", Package: "p", Test: "TestPar/B"},
		Event{Time: at(100), Action: "cont", Package: "p", Test: "TestPar/A"},
		Event{Time: at(100), Action: "cont", Package: "p", Test: "TestPar/B"},
		Event{Time: at(500), Action: "pass", Package: "p", Test: "TestPar/B", Elapsed: el(0.5)},
		Event{Time: at(600), Action: "pass", Package: "p", Test: "TestPar/A", Elapsed: el(0.5)},
		Event{Time: at(650), Action: "pass", Package: "p", Test: "TestPar", Elapsed: el(0.25)},
		Event{Time: at(700), Action: "pass", Package: "p", Elapsed: el(0.7)},
	)
	p := pkg(t, sum)
	if p.TopLevelElapsedSumMS != 250 {
		t.Fatalf("top sum %d, parallel children must not be added", p.TopLevelElapsedSumMS)
	}
	if p.DirectSubtestElapsedSumMS != 1000 {
		t.Fatalf("direct sum %d", p.DirectSubtestElapsedSumMS)
	}
	if p.ParallelOverlapMS != 0 {
		t.Fatalf("top-level overlap %d, want 0", p.ParallelOverlapMS)
	}
	if p.SubtestParallelOverlapMS != 400 {
		t.Fatalf("subtest overlap %d, want 400", p.SubtestParallelOverlapMS)
	}
	g := group(t, p, "TestPar")
	if g.ElapsedMS != 250 || g.WallMS != 650 {
		t.Fatalf("parent elapsed %d wall %d, want 250 and 650", g.ElapsedMS, g.WallMS)
	}
	if g.ExclusiveMS != 250 {
		t.Fatalf("exclusive %d, parallel children must not be subtracted", g.ExclusiveMS)
	}
	if len(g.Subtests) != 2 || !g.Subtests[0].Parallel || !g.Subtests[1].Parallel {
		t.Fatalf("subtests %+v", g.Subtests)
	}
}

func TestTopLevelParallelOverlap(t *testing.T) {
	// Running intervals overlap by 650ms. Touching edges are not overlap.
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestA"},
		Event{Time: at(100), Action: "pause", Package: "p", Test: "TestA"},
		Event{Time: at(50), Action: "run", Package: "p", Test: "TestB"},
		Event{Time: at(150), Action: "pause", Package: "p", Test: "TestB"},
		Event{Time: at(400), Action: "cont", Package: "p", Test: "TestA"},
		Event{Time: at(400), Action: "cont", Package: "p", Test: "TestB"},
		Event{Time: at(1000), Action: "pass", Package: "p", Test: "TestA", Elapsed: el(1)},
		Event{Time: at(1100), Action: "pass", Package: "p", Test: "TestB", Elapsed: el(1)},
		Event{Time: at(1100), Action: "pass", Package: "p", Elapsed: el(1.5)},
	)
	p := pkg(t, sum)
	if p.ParallelOverlapMS != 650 {
		t.Fatalf("overlap %d, want 650", p.ParallelOverlapMS)
	}
	if p.TopLevelRunningSumMS != 1500 || p.TopLevelRunningUnionMS != 850 {
		t.Fatalf("running sum %d union %d", p.TopLevelRunningSumMS, p.TopLevelRunningUnionMS)
	}
	if p.PackageWallMS != 1500 {
		t.Fatalf("package wall %d", p.PackageWallMS)
	}
	if p.TopLevelElapsedSumMS != 2000 {
		t.Fatalf("elapsed sum %d", p.TopLevelElapsedSumMS)
	}
	// Package wall stays the JSON package elapsed, not the summed elapsed.
	if p.PackageWallMS == p.TopLevelElapsedSumMS {
		t.Fatal("package wall collapsed to the sum of overlapping tests")
	}
}

func TestFailureIsNotPass(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestBad"},
		Event{Time: at(10), Action: "output", Package: "p", Test: "TestBad", Output: "p_test.go:1: marker-fail\n"},
		Event{Time: at(40), Action: "fail", Package: "p", Test: "TestBad", Elapsed: el(0.04)},
		Event{Time: at(50), Action: "fail", Package: "p", Elapsed: el(0.05), FailedBuild: ""},
	)
	p := pkg(t, sum)
	if p.Result != "fail" {
		t.Fatalf("result %s", p.Result)
	}
	if p.Fail != 1 || p.Pass != 0 {
		t.Fatalf("counts %+v", p)
	}
	if len(p.Failures) != 1 || !strings.Contains(p.Failures[0].Excerpt, "marker-fail") {
		t.Fatalf("failures %+v", p.Failures)
	}
	g := group(t, p, "TestBad")
	if g.Result != "fail" || g.ElapsedMS != 40 {
		t.Fatalf("row %+v", g.Row)
	}
}

func TestFailureDiagnosticsPrecedeOrdinaryOutput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		output     string
		outputType string
	}{
		{name: "error output", output: "p_test.go:1: marker-diagnostic\n", outputType: "error"},
		{name: "panic", output: "panic: marker-diagnostic\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum := mustSum(t, 20,
				Event{Time: at(0), Action: "run", Package: "p", Test: "TestBad"},
				Event{Time: at(10), Action: "output", Package: "p", Test: "TestBad", Output: strings.Repeat("ordinary log\n", 400)},
				Event{Time: at(20), Action: "output", Package: "p", Test: "TestBad", Output: tc.output, OutputType: tc.outputType},
				Event{Time: at(40), Action: "fail", Package: "p", Test: "TestBad", Elapsed: el(0.04)},
				Event{Time: at(50), Action: "fail", Package: "p", Elapsed: el(0.05)},
			)
			p := pkg(t, sum)
			if len(p.Failures) != 1 {
				t.Fatalf("failures %+v", p.Failures)
			}
			excerpt := p.Failures[0].Excerpt
			if !strings.HasPrefix(excerpt, strings.TrimSpace(tc.output)) {
				t.Fatalf("diagnostic did not precede ordinary output: %q", excerpt)
			}
			if !strings.Contains(excerpt, "ordinary log") {
				t.Fatalf("ordinary failure output missing: %q", excerpt)
			}
		})
	}
}

func TestTimeoutStaysIncomplete(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestHang"},
		Event{Time: at(10000), Action: "output", Package: "p", Output: "panic: test timed out after 10s\n"},
		Event{Time: at(10000), Action: "output", Package: "p", Output: "running tests:\n"},
		Event{Time: at(10000), Action: "output", Package: "p", Output: "\tTestHang (10s)\n"},
		Event{Time: at(10000), Action: "fail", Package: "p", Elapsed: el(10)},
	)
	p := pkg(t, sum)
	if p.Result != "fail" {
		t.Fatalf("package result %s", p.Result)
	}
	if p.Incomplete != 1 || p.Pass != 0 {
		t.Fatalf("counts pass %d incomplete %d", p.Pass, p.Incomplete)
	}
	g := group(t, p, "TestHang")
	if g.Result != "incomplete" || !g.WallEstimated || g.WallMS != 10000 {
		t.Fatalf("hang %+v", g.Row)
	}
	if g.ElapsedKnown {
		t.Fatalf("incomplete test should not invent elapsed: %+v", g.Row)
	}
	if !strings.Contains(p.Excerpt, "timed out") || !strings.Contains(p.Excerpt, "TestHang") {
		t.Fatalf("excerpt %q", p.Excerpt)
	}
	var md bytes.Buffer
	if err := Report(&md, sum); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.String(), "不是绿色基线") {
		t.Fatalf("report treated the timeout as green:\n%s", md.String())
	}
}

func TestSkipAndBuildFail(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestSkip"},
		Event{Time: at(0), Action: "skip", Package: "p", Test: "TestSkip", Elapsed: el(0)},
		Event{Time: at(1), Action: "skip", Package: "p", Elapsed: el(0)},
		Event{Action: "build-output", Package: "q", Output: "FAIL\tq [build failed]\n"},
		Event{Action: "fail", Package: "q", FailedBuild: "q", Elapsed: el(0.01)},
	)
	if len(sum.Packages) != 2 {
		t.Fatalf("packages %+v", sum.Packages)
	}
	if sum.Packages[0].Result != "skip" || sum.Packages[0].Skip != 1 {
		t.Fatalf("skip pkg %+v", sum.Packages[0])
	}
	if sum.Packages[1].Result != "fail" || sum.Packages[1].FailedBuild != "q" {
		t.Fatalf("build pkg %+v", sum.Packages[1])
	}
}

func TestCountAttemptsAccumulate(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestTwice"},
		Event{Time: at(100), Action: "pass", Package: "p", Test: "TestTwice", Elapsed: el(0.1)},
		Event{Time: at(100), Action: "run", Package: "p", Test: "TestTwice"},
		Event{Time: at(300), Action: "pass", Package: "p", Test: "TestTwice", Elapsed: el(0.2)},
		Event{Time: at(300), Action: "pass", Package: "p", Elapsed: el(0.3)},
	)
	p := pkg(t, sum)
	g := group(t, p, "TestTwice")
	if g.ElapsedMS != 300 || g.WallMS != 300 || g.Runs != 2 {
		t.Fatalf("attempts %+v", g.Row)
	}
	if p.TopLevelCount != 1 || p.TopLevelElapsedSumMS != 300 {
		t.Fatalf("sum %+v", p)
	}
	if p.ParallelOverlapMS != 0 {
		t.Fatalf("repeated attempts overlapped %d", p.ParallelOverlapMS)
	}
}

func TestSlashNamedSiblingsAreNotNested(t *testing.T) {
	// t.Run("design/a") and t.Run("design/a/batch") are both started by TestParent.
	// The batch name has a slash, but it starts after design/a has finished,
	// so its elapsed is not inside design/a.
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestParent"},
		Event{Time: at(10), Action: "run", Package: "p", Test: "TestParent/design/a"},
		Event{Time: at(410), Action: "pass", Package: "p", Test: "TestParent/design/a", Elapsed: el(0.4)},
		Event{Time: at(420), Action: "run", Package: "p", Test: "TestParent/design/a/batch"},
		Event{Time: at(620), Action: "pass", Package: "p", Test: "TestParent/design/a/batch", Elapsed: el(0.2)},
		Event{Time: at(630), Action: "run", Package: "p", Test: "TestParent/other"},
		Event{Time: at(980), Action: "pass", Package: "p", Test: "TestParent/other", Elapsed: el(0.35)},
		Event{Time: at(1000), Action: "pass", Package: "p", Test: "TestParent", Elapsed: el(1)},
		Event{Time: at(1000), Action: "pass", Package: "p", Elapsed: el(1)},
	)
	p := pkg(t, sum)
	if p.DirectSubtestElapsedSumMS != 950 {
		t.Fatalf("direct sum %d, want 400+200+350", p.DirectSubtestElapsedSumMS)
	}
	g := group(t, p, "TestParent")
	if g.ExclusiveMS != 50 {
		t.Fatalf("parent exclusive %d, want 50", g.ExclusiveMS)
	}
	if len(g.Subtests) != 3 {
		t.Fatalf("subtests %+v", g.Subtests)
	}
	for _, sub := range g.Subtests {
		if sub.Subtest == "design/a" && sub.ExclusiveMS != 400 {
			t.Fatalf("design/a should not contain batch: %+v", sub)
		}
	}
}

func TestElapsedRanksAheadOfSkewedWall(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestSkew"},
		Event{Time: at(9000), Action: "pass", Package: "p", Test: "TestSkew", Elapsed: el(1)},
		Event{Time: at(9000), Action: "run", Package: "p", Test: "TestSlow"},
		Event{Time: at(14000), Action: "pass", Package: "p", Test: "TestSlow", Elapsed: el(5)},
		Event{Time: at(14000), Action: "pass", Package: "p", Elapsed: el(6)},
	)
	p := pkg(t, sum)
	if p.TopGroups[0].Test != "TestSlow" {
		t.Fatalf("rank %+v", p.TopGroups)
	}
	skew := group(t, p, "TestSkew")
	if !skew.WallSkew || skew.ElapsedMS != 1000 || skew.WallMS != 9000 {
		t.Fatalf("skew %+v", skew.Row)
	}
	if p.WallSkewCount != 1 || p.WallSkewMS != 8000 {
		t.Fatalf("skew totals count %d ms %d", p.WallSkewCount, p.WallSkewMS)
	}
	if p.TopLevelElapsedSumMS != 6000 {
		t.Fatalf("top sum %d", p.TopLevelElapsedSumMS)
	}
}

func TestReportListsRequiredFields(t *testing.T) {
	sum := mustSum(t, 20,
		Event{Time: at(0), Action: "run", Package: "p", Test: "TestParent"},
		Event{Time: at(10), Action: "pass", Package: "p", Test: "TestParent", Elapsed: el(0.01)},
		Event{Time: at(10), Action: "pass", Package: "p", Elapsed: el(0.01)},
	)
	var md bytes.Buffer
	if err := Report(&md, sum); err != nil {
		t.Fatal(err)
	}
	text := md.String()
	for _, want := range []string{"package", "test", "subtest", "elapsed_ms", "result", "wall_ms", "parallel_overlap_ms"} {
		if !strings.Contains(text, want) {
			t.Fatalf("report missing %s\n%s", want, text)
		}
	}
}

func TestTruncatedJSONStillSummarizes(t *testing.T) {
	raw := `{"Time":"2026-12-12T00:00:00Z","Action":"run","Package":"p","Test":"TestA"}
{"Time":"2026-12-12T00:00:01Z","Action":"pass","Package":"p","Test":"TestA","Elapsed":1}
{"Action":`
	sum, err := Summarize(strings.NewReader(raw), 20)
	if err != nil {
		t.Fatal(err)
	}
	if !sum.Truncated {
		t.Fatal("expected truncated")
	}
	p := pkg(t, sum)
	if p.TopLevelElapsedSumMS != 1000 || p.Result == "pass" {
		t.Fatalf("partial summary %+v", p)
	}
}

func TestCLI(t *testing.T) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	_ = enc.Encode(Event{Time: at(0), Action: "pass", Package: "p", Elapsed: el(0.01)})
	path := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-format", "json", "-top", "5", path}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("code %d stderr %s", code, stderr.String())
	}
	var sum Summary
	if err := json.Unmarshal(stdout.Bytes(), &sum); err != nil {
		t.Fatal(err)
	}
	if pkg(t, &sum).Result != "pass" {
		t.Fatalf("%+v", sum)
	}
	stdout.Reset()
	if code := run([]string{"-format", "yaml"}, nil, &stdout, &stderr); code != 2 {
		t.Fatalf("code %d", code)
	}
}

func TestSummarizeLiveGoTestJSON(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/timing\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "p_test.go"), `
package timing

import (
	"testing"
	"time"
)

func TestSeq(t *testing.T) {
	t.Run("a", func(t *testing.T) { time.Sleep(150 * time.Millisecond) })
	t.Run("b", func(t *testing.T) { time.Sleep(150 * time.Millisecond) })
}

func TestPar(t *testing.T) {
	t.Run("a", func(t *testing.T) {
		t.Parallel()
		time.Sleep(150 * time.Millisecond)
	})
	t.Run("b", func(t *testing.T) {
		t.Parallel()
		time.Sleep(150 * time.Millisecond)
	})
}

func TestSolo(t *testing.T) {
	time.Sleep(80 * time.Millisecond)
}
`)
	out := goTestJSON(t, dir)
	sum, err := Summarize(bytes.NewReader(out), 20)
	if err != nil {
		t.Fatal(err)
	}
	p := pkg(t, sum)
	if p.Result != "pass" {
		t.Fatalf("result %s", p.Result)
	}
	if p.TopLevelCount != 3 {
		t.Fatalf("top count %d", p.TopLevelCount)
	}
	var topSum int64
	var subSum int64
	for _, g := range p.TopGroups {
		if !g.ElapsedKnown {
			t.Fatalf("missing elapsed %+v", g.Row)
		}
		topSum += g.ElapsedMS
		for _, sub := range g.Subtests {
			subSum += sub.ElapsedMS
		}
	}
	if topSum != p.TopLevelElapsedSumMS {
		t.Fatalf("reported top sum %d, rows %d", p.TopLevelElapsedSumMS, topSum)
	}
	if subSum != p.DirectSubtestElapsedSumMS || subSum <= 0 {
		t.Fatalf("sub sum reported %d rows %d", p.DirectSubtestElapsedSumMS, subSum)
	}
	seq := group(t, p, "TestSeq")
	if len(seq.Subtests) != 2 {
		t.Fatalf("seq subtests %+v", seq.Subtests)
	}
	childSum := seq.Subtests[0].ElapsedMS + seq.Subtests[1].ElapsedMS
	if seq.ElapsedMS+30 < childSum {
		t.Fatalf("sequential parent elapsed %d < children %d", seq.ElapsedMS, childSum)
	}
	if seq.ExclusiveMS > seq.ElapsedMS {
		t.Fatalf("exclusive %d exceeds parent %d", seq.ExclusiveMS, seq.ElapsedMS)
	}
	par := group(t, p, "TestPar")
	if len(par.Subtests) != 2 || !par.Subtests[0].Parallel || !par.Subtests[1].Parallel {
		t.Fatalf("par subtests %+v", par.Subtests)
	}
	parChildren := par.Subtests[0].ElapsedMS + par.Subtests[1].ElapsedMS
	if par.ElapsedMS >= parChildren {
		t.Fatalf("parallel parent elapsed %d includes children %d", par.ElapsedMS, parChildren)
	}
	if par.WallMS+30 < par.Subtests[0].ElapsedMS {
		t.Fatalf("parallel parent wall %d shorter than one child %d", par.WallMS, par.Subtests[0].ElapsedMS)
	}
	if p.SubtestParallelOverlapMS <= 0 {
		t.Fatalf("expected overlapping parallel subtests, got %d", p.SubtestParallelOverlapMS)
	}
	if p.ParallelOverlapMS > 50 {
		t.Fatalf("top-level tests overlapped %dms", p.ParallelOverlapMS)
	}
	solo := group(t, p, "TestSolo")
	if solo.Subtest != "" || len(solo.Subtests) != 0 {
		t.Fatalf("solo %+v", solo)
	}
}

func TestSummarizeLiveFailureIsNotGreen(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/timingfail\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "p_test.go"), `
package timingfail

import "testing"

func TestBad(t *testing.T) {
	t.Fatal("marker-fail")
}

func TestOk(t *testing.T) {}
`)
	cmd := exec.Command("go", "test", "-json", "-count=1", "-timeout", "60s", ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err == nil {
		t.Fatal("expected go test to fail")
	}
	sum, sumErr := Summarize(bytes.NewReader(out), 20)
	if sumErr != nil {
		t.Fatal(sumErr)
	}
	p := pkg(t, sum)
	if p.Result != "fail" {
		t.Fatalf("result %s", p.Result)
	}
	var md bytes.Buffer
	if err := Report(&md, sum); err != nil {
		t.Fatal(err)
	}
	text := md.String()
	if !strings.Contains(text, "不是绿色基线") || !strings.Contains(text, "marker-fail") {
		t.Fatalf("report:\n%s", text)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func goTestJSON(t *testing.T, dir string) []byte {
	t.Helper()
	cmd := exec.Command("go", "test", "-json", "-count=1", "-timeout", "60s", ".")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go test: %v\n%s", err, out)
	}
	return out
}
