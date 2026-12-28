package harvest

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

// TestFailure is one failed test. Context is set only for a new failure, and is at most 10 lines.
type TestFailure struct {
	Name    string `json:"name"`
	Context string `json:"context,omitempty"`
}

// TestBaseline is the comparison of one go test command against the same command at the card base.
// Status is "compared" or "unparsed". Unparsed carries an exit code and no failure lists.
type TestBaseline struct {
	Status string        `json:"status"`
	Exit   *int          `json:"exit,omitempty"`
	New    []TestFailure `json:"new_failures,omitempty"`
	Gone   []string      `json:"gone_failures,omitempty"`
	Still  []string      `json:"still_failures,omitempty"`
}

var (
	testLineRE = regexp.MustCompile(`^\s*--- (FAIL|PASS|SKIP): (\S+)`)
	signalRE   = regexp.MustCompile(`^\s*--- (FAIL|PASS|SKIP): |^(ok|FAIL|\?)\s+`)
	crashRE    = regexp.MustCompile(`(?m)^(panic:|fatal error:|signal:|SIG[A-Z]+:|exit status ([2-9]|[1-9][0-9]+)\b).*`)
)

type parsedTests struct {
	ok                      bool
	names                   []string
	context                 map[string]string
	crash                   string
	passed, failed, skipped int
}

func isGoTest(command string) bool {
	return model.IsGoTestAcceptance(command)
}

func (p *parsedTests) count(action string) {
	switch action {
	case "pass":
		p.passed++
	case "fail":
		p.failed++
	case "skip":
		p.skipped++
	}
}

func parseGoTestOutput(out string, exit int) parsedTests {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if parsed, jsonOutput := parseGoTestJSON(lines, exit); jsonOutput {
		return parsed
	}
	parsed := parsedTests{context: map[string]string{}}
	var failures []TestFailure
	flush := func(pkg string) {
		for _, failure := range failures {
			parsed.addFailure(testName(pkg, failure.Name), failure.Context)
		}
		failures = failures[:0]
	}
	for i, line := range lines {
		if exit != 0 && parsed.crash == "" {
			parsed.crash = crashRE.FindString(line)
		}
		if line == "PASS" || line == "FAIL" || signalRE.MatchString(line) {
			parsed.ok = true
		}
		status, pkg, found := strings.Cut(line, "\t")
		if found && (status == "ok" || status == "FAIL") {
			if status == "FAIL" && (len(failures) == 0 || strings.HasSuffix(line, "failed]")) {
				return parsedTests{}
			}
			pkg, _, _ = strings.Cut(pkg, "\t")
			flush(pkg)
		}
		if match := testLineRE.FindStringSubmatch(line); match != nil {
			parsed.count(strings.ToLower(match[1]))
			if match[1] == "FAIL" {
				failures = append(failures, TestFailure{Name: match[2], Context: failureContext(lines[i:], 10)})
			}
		}
	}
	flush("")
	parsed.ok = parsed.ok && exit >= 0 && (exit == 0 || len(parsed.names) > 0)
	return parsed
}

func parseGoTestJSON(lines []string, exit int) (parsedTests, bool) {
	parsed := parsedTests{context: map[string]string{}}
	contexts := map[string][]string{}
	failedPackages := map[string]bool{}
	namedFailures := map[string]bool{}
	unfinished := map[string]struct{}{}
	var started []string
	startedOnce := map[string]struct{}{}
	// Benchmarks record which package started them. go test -json emits
	// Action "run" and no test-level pass, fail, or bench when the benchmark
	// itself succeeds. A package pass/skip completes those runs. A package
	// that finishes with named failures prints Output "FAIL\n" and completes
	// them too. os.Exit and -timeout never print that line.
	benchmarks := map[string]string{}
	packageFailLine := map[string]bool{}
	terminal := map[string]string{}
	crashLine := map[string]string{}
	var crashOrder []string
	recognized, invalid := false, false
	finishBenchmarks := func(pkg string) {
		for name, benchPkg := range benchmarks {
			if benchPkg != pkg {
				continue
			}
			if _, ok := unfinished[name]; !ok {
				continue
			}
			delete(unfinished, name)
			delete(crashLine, name)
			terminal[name] = "pass"
		}
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event struct {
			Action  string
			Package string
			Test    string
			Output  string
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			invalid = true
			continue
		}
		switch event.Action {
		case "build-fail":
			recognized, invalid = true, true
		case "run":
			if event.Test == "" {
				break
			}
			recognized = true
			name := testName(event.Package, event.Test)
			// -count=N starts the same test again. The previous iteration's
			// terminal action and crash header belong to that iteration only.
			// Appending the name twice makes an unfinished diagnostic repeat it.
			if _, ok := startedOnce[name]; !ok {
				startedOnce[name] = struct{}{}
				started = append(started, name)
			}
			unfinished[name] = struct{}{}
			delete(terminal, name)
			delete(crashLine, name)
			delete(contexts, name)
			if isGoBenchmark(event.Test) {
				benchmarks[name] = event.Package
			}
		case "pass", "skip", "fail", "bench":
			recognized = true
			if event.Action == "fail" {
				if event.Test == "" {
					failedPackages[event.Package] = true
				} else {
					name := testName(event.Package, event.Test)
					namedFailures[event.Package] = true
					parsed.addFailure(name, strings.Join(contexts[name], "\n"))
				}
			}
			if event.Test != "" {
				name := testName(event.Package, event.Test)
				// "bench" is a successful benchmark terminator (--- BENCH:),
				// not a test pass, so it must not change pass/fail/skip counts.
				if event.Action == "bench" {
					terminal[name] = "pass"
					delete(crashLine, name)
				} else {
					terminal[name] = event.Action
					parsed.count(event.Action)
				}
				delete(unfinished, name)
				delete(contexts, name)
			} else if event.Action == "pass" || event.Action == "skip" {
				finishBenchmarks(event.Package)
			}
		case "output":
			if event.Test == "" && event.Output == "FAIL\n" {
				packageFailLine[event.Package] = true
			}
			// t.Log and t.Error indent with spaces. crashRE is anchored at
			// column 0, so those lines do not match. A runtime header is
			// unindented and may be attributed to the running test.
			if match := crashRE.FindString(event.Output); match != "" {
				if event.Test == "" {
					// TestMain can crash after m.Run has already reported all
					// named failures. The package rollup still just says fail.
					if exit != 0 && parsed.crash == "" {
						parsed.crash = match
					}
				} else {
					name := testName(event.Package, event.Test)
					if _, ok := crashLine[name]; !ok {
						crashOrder = append(crashOrder, name)
						crashLine[name] = match
					}
				}
			}
			if event.Test == "" {
				continue
			}
			name := testName(event.Package, event.Test)
			for _, text := range strings.Split(strings.TrimSuffix(event.Output, "\n"), "\n") {
				if len(contexts[name]) >= 10 {
					break
				}
				contexts[name] = append(contexts[name], text)
			}
		}
	}
	for pkg := range failedPackages {
		if !namedFailures[pkg] {
			invalid = true
		}
	}
	// "FAIL\n" is the testing harness summary. It is present when a benchmark
	// failed with b.Fatal or b.Error and absent when os.Exit or -timeout kills
	// the binary. Only the former may retire passing benchmarks that never
	// received a terminal event. A normal test still has to emit its own
	// pass, fail, or skip.
	for pkg := range packageFailLine {
		if namedFailures[pkg] {
			finishBenchmarks(pkg)
		}
	}
	// A passing test may print "panic:" while recovering. That is a log line.
	// A header counts when this test failed or never reached pass/fail/skip.
	inTestCrash := ""
	for _, name := range crashOrder {
		line, ok := crashLine[name]
		if !ok {
			continue
		}
		switch terminal[name] {
		case "pass", "skip":
			continue
		}
		inTestCrash = line
		break
	}
	aborted := false
	if inTestCrash != "" {
		aborted = true
		parsed.crash = inTestCrash
	} else if len(unfinished) > 0 {
		aborted = true
		if parsed.crash == "" {
			var names []string
			for _, name := range started {
				if _, ok := unfinished[name]; ok {
					names = append(names, name)
				}
			}
			parsed.crash = "unfinished test " + strings.Join(names, ", ")
		}
	}
	parsed.ok = recognized && !invalid && !aborted && exit >= 0 && (exit == 0 || len(parsed.names) > 0)
	return parsed, recognized
}

func testName(pkg, name string) string {
	if pkg == "" {
		return name
	}
	return pkg + "/" + name
}

// isGoBenchmark reports a benchmark function name, including sub-benchmarks.
// The rule matches go test: "Benchmark" plus a non-lowercase rune, or the
// exact name "Benchmark".
func isGoBenchmark(test string) bool {
	base, _, _ := strings.Cut(test, "/")
	rest, ok := strings.CutPrefix(base, "Benchmark")
	if !ok || (rest != "" && rest[0] >= 'a' && rest[0] <= 'z') {
		return false
	}
	return true
}

func (p *parsedTests) addFailure(name, context string) {
	if _, seen := p.context[name]; !seen {
		p.names = append(p.names, name)
		p.context[name] = context
	}
}

func failureContext(lines []string, limit int) string {
	if limit <= 0 || len(lines) == 0 {
		return ""
	}
	var kept []string
	for i, line := range lines {
		if i > 0 && (line == "PASS" || line == "FAIL" || signalRE.MatchString(line)) {
			break
		}
		kept = append(kept, line)
		if len(kept) == limit {
			break
		}
	}
	return strings.Join(kept, "\n")
}

func compareParsed(current, base parsedTests, baseExit int, baseRan bool) *TestBaseline {
	out := &TestBaseline{Status: "unparsed"}
	if !current.ok || !baseRan || !base.ok || current.crash != "" || base.crash != "" {
		if baseRan {
			exit := baseExit
			out.Exit = &exit
		}
		return out
	}
	exit := baseExit
	out.Status = "compared"
	out.Exit = &exit
	cur := map[string]bool{}
	prev := map[string]bool{}
	for _, name := range current.names {
		cur[name] = true
	}
	for _, name := range base.names {
		prev[name] = true
	}
	for _, name := range current.names {
		if prev[name] {
			out.Still = append(out.Still, name)
			continue
		}
		out.New = append(out.New, TestFailure{Name: name, Context: current.context[name]})
	}
	for _, name := range base.names {
		if !cur[name] {
			out.Gone = append(out.Gone, name)
		}
	}
	sort.Slice(out.New, func(i, j int) bool { return out.New[i].Name < out.New[j].Name })
	sort.Strings(out.Gone)
	sort.Strings(out.Still)
	return out
}
