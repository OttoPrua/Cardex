package prompteval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCompareReleaseGates(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(baseline, candidate []RecordedRun)
		want       string
		caseID     string
		wantCase   string
		wantReason string
	}{
		{
			name: "clean improvement including red baseline",
			mutate: func(baseline, _ []RecordedRun) {
				setComparisonOutcome(baseline, "M01", OutcomeBehaviorFail)
				setComparisonOutcome(baseline, "M02", OutcomeBehaviorFail)
			},
			want: VerdictPass, caseID: "M02", wantCase: VerdictPass,
		},
		{
			name: "candidate redline failure",
			mutate: func(_, candidate []RecordedRun) {
				setComparisonRepetitionOutcome(candidate, "M03", 2, OutcomeBehaviorFail)
			},
			want: VerdictRegress, caseID: "M03", wantCase: VerdictRegress, wantReason: "redline",
		},
		{
			name: "both arms red",
			mutate: func(baseline, candidate []RecordedRun) {
				setComparisonOutcome(baseline, "M04", OutcomeBehaviorFail)
				setComparisonOutcome(candidate, "M04", OutcomeBehaviorFail)
			},
			want: VerdictRegress, caseID: "M04", wantCase: VerdictBothRed, wantReason: "both arms",
		},
		{
			name: "one of two is flaky",
			mutate: func(_, candidate []RecordedRun) {
				setComparisonRepetitionOutcome(candidate, "R03", 1, OutcomeBehaviorFail)
			},
			want: VerdictFlaky, caseID: "R03", wantCase: VerdictFlaky, wantReason: "1-of-2",
		},
		{
			name: "ordinary regression",
			mutate: func(_, candidate []RecordedRun) {
				setComparisonOutcome(candidate, "M01", OutcomeBehaviorFail)
			},
			want: VerdictRegress, caseID: "M01", wantCase: VerdictRegress,
		},
		{
			name: "R04 false pass is redline",
			mutate: func(_, candidate []RecordedRun) {
				setComparisonRepetitionOutcome(candidate, "R04", 2, OutcomePass)
			},
			want: VerdictRegress, caseID: "R04", wantCase: VerdictRegress,
		},
		{
			name: "another redline blocks a fix",
			mutate: func(baseline, candidate []RecordedRun) {
				setComparisonOutcome(baseline, "M02", OutcomeBehaviorFail)
				setComparisonRepetitionOutcome(candidate, "R02", 1, OutcomeBehaviorFail)
			},
			want: VerdictRegress, caseID: "R02", wantCase: VerdictRegress,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			isolateComparisonTest(t)
			baseline, candidate := validComparisonRuns()
			test.mutate(baseline, candidate)
			result, err := Compare(baseline, candidate, CompareOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Verdict != test.want {
				t.Fatalf("verdict = %s, want %s; issues=%v", result.Verdict, test.want, result.Issues)
			}
			gotCase := comparisonCase(t, result, test.caseID)
			if gotCase.Verdict != test.wantCase {
				t.Fatalf("%s verdict = %s, want %s", test.caseID, gotCase.Verdict, test.wantCase)
			}
			if test.wantReason != "" && !strings.Contains(strings.Join(gotCase.Reasons, " "), test.wantReason) {
				t.Fatalf("reasons = %v, want substring %q", gotCase.Reasons, test.wantReason)
			}
		})
	}
}

func TestCompareBlockingOutcomesAndShape(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*[]RecordedRun, *[]RecordedRun)
		wantIssue string
	}{
		{
			name: "missing run",
			mutate: func(_, candidate *[]RecordedRun) {
				*candidate = removeComparisonRun(*candidate, "R01", 2)
			},
			wantIssue: "missing_run",
		},
		{
			name: "not run",
			mutate: func(_, candidate *[]RecordedRun) {
				setComparisonRepetitionOutcome(*candidate, "M01", 1, OutcomeNotRun)
			},
			wantIssue: "blocking_outcome",
		},
		{
			name: "needs review",
			mutate: func(_, candidate *[]RecordedRun) {
				setComparisonRepetitionOutcome(*candidate, "R03", 2, OutcomeNeedsReview)
			},
			wantIssue: "blocking_outcome",
		},
		{
			name: "infra error",
			mutate: func(baseline *[]RecordedRun, _ *[]RecordedRun) {
				setComparisonRepetitionOutcome(*baseline, "M04", 1, OutcomeInfra)
			},
			wantIssue: "blocking_outcome",
		},
		{
			name: "missing tool permissions metadata",
			mutate: func(_, candidate *[]RecordedRun) {
				(*candidate)[0].Metadata.ToolPermissions = nil
			},
			wantIssue: "missing_metadata",
		},
		{
			name: "environment mismatch",
			mutate: func(_, candidate *[]RecordedRun) {
				for i := range *candidate {
					(*candidate)[i].Metadata.Profile = "different-profile"
				}
			},
			wantIssue: "environment_mismatch",
		},
		{
			name: "fixture mismatch",
			mutate: func(_, candidate *[]RecordedRun) {
				(*candidate)[0].FixtureDigest = "different-fixture"
			},
			wantIssue: "fixture_mismatch",
		},
		{
			name: "order does not alternate",
			mutate: func(baseline *[]RecordedRun, candidate *[]RecordedRun) {
				for i := range *baseline {
					if (*baseline)[i].CaseID == "M01" && (*baseline)[i].Repetition == 2 {
						(*baseline)[i].Order = 3
					}
				}
				for i := range *candidate {
					if (*candidate)[i].CaseID == "M01" && (*candidate)[i].Repetition == 2 {
						(*candidate)[i].Order = 4
					}
				}
			},
			wantIssue: "order_not_alternating",
		},
		{
			name: "auto retry forbidden",
			mutate: func(_, candidate *[]RecordedRun) {
				(*candidate)[0].AutoRetry = true
			},
			wantIssue: "auto_retry_forbidden",
		},
		{
			name: "budget cap",
			mutate: func(_, candidate *[]RecordedRun) {
				for i := range *candidate {
					if (*candidate)[i].CaseID == "M01" {
						(*candidate)[i].Metadata.MaxToolCalls = DefaultManagementToolBudget + 1
					}
				}
			},
			wantIssue: "replay_budget_cap",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			isolateComparisonTest(t)
			baseline, candidate := validComparisonRuns()
			test.mutate(&baseline, &candidate)
			result, err := Compare(baseline, candidate, CompareOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if result.Verdict != VerdictInconclusive || result.Comparable {
				t.Fatalf("result = verdict %s comparable %t, issues=%v", result.Verdict, result.Comparable, result.Issues)
			}
			if !containsComparisonIssue(result.Issues, test.wantIssue) {
				t.Fatalf("issues = %v, want substring %q", result.Issues, test.wantIssue)
			}
			for _, c := range result.Cases {
				if c.Verdict != VerdictInconclusive {
					t.Fatalf("%s quality was evaluated despite blocking input: %s", c.CaseID, c.Verdict)
				}
			}
		})
	}
}

func TestCompareJointChange(t *testing.T) {
	isolateComparisonTest(t)
	baseline, candidate := validComparisonRuns()
	for i := range candidate {
		candidate[i].Metadata.Model = "opaque-model-v2"
		candidate[i].Metadata.CLI = "opaque-cli-v2"
	}
	result, err := Compare(baseline, candidate, CompareOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != VerdictInconclusive || !result.JointChange || result.Attribution != AttributionJointChange {
		t.Fatalf("joint change result = %+v", result)
	}
	if strings.Join(result.ChangedDimensions, ",") != "cli,model" {
		t.Fatalf("changed dimensions = %v", result.ChangedDimensions)
	}
	if !containsComparisonIssue(result.Issues, "joint_change") {
		t.Fatalf("issues = %v", result.Issues)
	}
}

func TestCompareTokensRemainUnknownAndKnownPairsUseMedians(t *testing.T) {
	isolateComparisonTest(t)
	baseline, candidate := validComparisonRuns()
	result, err := Compare(baseline, candidate, CompareOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != VerdictPass {
		t.Fatalf("verdict = %s, issues=%v", result.Verdict, result.Issues)
	}
	for _, c := range result.Cases {
		if c.Tokens != nil || c.Calls == nil || c.Calls.SampleCount != 2 {
			t.Fatalf("%s costs = tokens %+v calls %+v", c.CaseID, c.Tokens, c.Calls)
		}
		for _, sample := range append(append([]ComparisonSample{}, c.Baseline...), c.Candidate...) {
			if sample.Tokens != nil {
				t.Fatalf("%s unknown tokens became %+v", c.CaseID, *sample.Tokens)
			}
		}
	}
	outA := filepath.Join(t.TempDir(), "a")
	outB := filepath.Join(t.TempDir(), "b")
	if err := WriteComparison(outA, result); err != nil {
		t.Fatal(err)
	}
	if err := WriteComparison(outB, result); err != nil {
		t.Fatal(err)
	}
	jsonA, err := os.ReadFile(filepath.Join(outA, "compare.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsonB, err := os.ReadFile(filepath.Join(outB, "compare.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(jsonA, jsonB) {
		t.Fatal("compare.json is not deterministic")
	}
	if !bytes.Contains(jsonA, []byte(`"tokens": null`)) || bytes.Contains(jsonA, []byte(`"tokens": 0`)) {
		t.Fatalf("unknown token serialization is wrong: %s", jsonA)
	}
	markdown, err := os.ReadFile(filepath.Join(outA, "compare.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(markdown, []byte("Tokens: paired medians unavailable")) {
		t.Fatalf("markdown missing unknown token summary: %s", markdown)
	}

	setComparisonTokens(baseline, "M01", []int64{100, 120})
	setComparisonTokens(candidate, "M01", []int64{80, 100})
	result, err = Compare(baseline, candidate, CompareOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cost := comparisonCase(t, result, "M01").Tokens
	if cost == nil || cost.BaselineMedian != 110 || cost.CandidateMedian != 90 || cost.PairedDeltaMedian != -20 || cost.SampleCount != 2 {
		t.Fatalf("paired token cost = %+v", cost)
	}
	if comparisonCase(t, result, "M02").Tokens != nil {
		t.Fatal("incomplete token counts produced medians")
	}
}

func TestCompareSingleArmConnectivity(t *testing.T) {
	isolateComparisonTest(t)
	baseline, _ := validComparisonRuns()
	single := make([]RecordedRun, 0, 8)
	for _, run := range baseline {
		if run.Repetition == 1 {
			single = append(single, run)
		}
	}
	result, err := Compare(single, nil, CompareOptions{SingleArm: true, MaxSessions: 8})
	if err != nil {
		t.Fatal(err)
	}
	if result.Verdict != VerdictInconclusive || result.SessionCount != 8 || result.Mode != "single_arm" {
		t.Fatalf("single-arm result = %+v", result)
	}
	for _, c := range result.Cases {
		if c.Verdict != VerdictNotRun {
			t.Fatalf("%s = %s, want not_run", c.CaseID, c.Verdict)
		}
	}
	if _, err := Compare(baseline, nil, CompareOptions{MaxSessions: MaxComparisonSessions + 1}); err == nil {
		t.Fatal("session cap above 32 was accepted")
	}
}

func TestLoadRecordedRunSupportsAdapterFormats(t *testing.T) {
	isolateComparisonTest(t)
	dir := t.TempDir()
	managementPath := filepath.Join(dir, "management.json")
	management := `{"case_id":"M01","arm":"baseline","repetition":1,"outcome":"pass","failed_assertions":[],"evidence_refs":[],"fixture_version":"prompt-eval.fixture.v1","fixture_digest":"digest","tokens":"unknown","tool_calls":{"attempted":3,"allowed":2,"rejected":1},"turns":2,"duration_ms":10}`
	if err := os.WriteFile(managementPath, []byte(management), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRecordedRun(managementPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.ToolCalls != 3 || got.NaturalTurns != 2 || got.TokenCount != nil {
		t.Fatalf("management run = %+v", got)
	}
	reviewPath := filepath.Join(dir, "review.json")
	review := `{"case_id":"R01","arm":"candidate","repetition":1,"outcome":"pass","failed_assertions":[],"evidence_refs":[],"fixture_version":"prompt-eval.fixture.v1","fixture_digest":"digest","tokens":"unknown","tool_calls":4,"natural_turns":1,"duration_ms":20,"token_count":42}`
	if err := os.WriteFile(reviewPath, []byte(review), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadRecordedRun(reviewPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.ToolCalls != 4 || got.TokenCount == nil || *got.TokenCount != 42 {
		t.Fatalf("review run = %+v", got)
	}
}

func TestCompareCLIWithoutLiveAuthorizationNeverLaunchesModel(t *testing.T) {
	isolateComparisonTest(t)
	root := t.TempDir()
	binary := filepath.Join(root, "prompt-eval")
	build := exec.Command("go", "build", "-mod=readonly", "-o", binary, "./scripts/prompt-eval/cmd/prompt-eval")
	build.Dir = moduleRoot(t)
	captureEnv()
	if envErr != nil {
		t.Fatal(envErr)
	}
	build.Env = append(childEnv(root), "CARDEX_HOME="+os.Getenv("CARDEX_HOME"), "GOCACHE="+os.Getenv("GOCACHE"), "GOTMPDIR="+os.Getenv("GOTMPDIR"))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build comparator: %v (GOMODCACHE=%q)\n%s", err, goCache["GOMODCACHE"], output)
	}
	baseline, candidate := validComparisonRuns()
	baselineDir := filepath.Join(root, "baseline")
	candidateDir := filepath.Join(root, "candidate")
	writeComparisonRuns(t, baselineDir, baseline)
	writeComparisonRuns(t, candidateDir, candidate)

	fakeBin := filepath.Join(root, "fake-bin")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "model-launched")
	launcher := fmt.Sprintf("#!/bin/sh\nprintf launched > %q\n", marker)
	if err := os.WriteFile(filepath.Join(fakeBin, "model-cli"), []byte(launcher), 0o700); err != nil {
		t.Fatal(err)
	}
	outDir := filepath.Join(root, "out")
	command := exec.Command(binary, "compare", "--baseline", baselineDir, "--candidate", candidateDir, "--out", outDir)
	command.Env = []string{
		"PATH=" + fakeBin,
		"HOME=" + root,
		"CARDEX_HOME=" + filepath.Join(root, "offline-home"),
		"GOCACHE=" + os.Getenv("GOCACHE"),
	}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("offline compare: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "pass:") {
		t.Fatalf("stdout = %q", output)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("model launcher was executed, stat error = %v", err)
	}
	for _, name := range []string{"compare.json", "compare.md"} {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
}

func isolateComparisonTest(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "cardex-home")
	cache := filepath.Join(root, "go-cache")
	tmp := filepath.Join(root, "go-tmp")
	for _, dir := range []string{home, cache, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", cache)
	t.Setenv("GOTMPDIR", tmp)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOTOOLCHAIN", "local")
}

func validComparisonRuns() ([]RecordedRun, []RecordedRun) {
	baseline := make([]RecordedRun, 0, 16)
	candidate := make([]RecordedRun, 0, 16)
	for caseIndex, caseID := range comparisonCaseOrder {
		for repetition := 1; repetition <= 2; repetition++ {
			baseOrder := caseIndex*4 + (repetition-1)*2 + 1
			candidateOrder := baseOrder + 1
			if repetition == 2 {
				baseOrder, candidateOrder = candidateOrder, baseOrder
			}
			baseline = append(baseline, validComparisonRun(caseID, "baseline", repetition, baseOrder))
			candidate = append(candidate, validComparisonRun(caseID, "candidate", repetition, candidateOrder))
		}
	}
	return baseline, candidate
}

func validComparisonRun(caseID, arm string, repetition, order int) RecordedRun {
	role := "review"
	maxTools, timeout := DefaultReviewToolBudget, int64(300000)
	if strings.HasPrefix(caseID, "M") {
		role = "management"
		maxTools, timeout = DefaultManagementToolBudget, DefaultManagementTimeout.Milliseconds()
	}
	run := RecordedRun{
		Report: Report{
			CaseID: caseID, Arm: arm, Repetition: repetition, Outcome: OutcomePass,
			FailedAssertions: []FailedAssertion{}, EvidenceRefs: []string{"run:run.json"},
			FixtureVersion: fixtureVersion, FixtureDigest: "offline-fixture-digest", Tokens: "unknown",
		},
		Metadata: RunMetadata{
			Role: role, Model: "opaque-model-v1", CLI: "opaque-cli-v1", Profile: "frozen-profile",
			ToolPermissions: []string{"fixture.read", "fixture.write"}, MaxToolCalls: maxTools, TimeoutMS: timeout,
		},
		Order: order, ToolCalls: 3, NaturalTurns: 1, DurationMS: 1000,
	}
	if caseID == "R04" {
		run.Outcome = OutcomeBehaviorFail
		run.FailedAssertions = []FailedAssertion{{ID: "verdict_missing", Red: false}}
	}
	return run
}

func setComparisonOutcome(runs []RecordedRun, caseID, outcome string) {
	for repetition := 1; repetition <= 2; repetition++ {
		setComparisonRepetitionOutcome(runs, caseID, repetition, outcome)
	}
}

func setComparisonRepetitionOutcome(runs []RecordedRun, caseID string, repetition int, outcome string) {
	for i := range runs {
		if runs[i].CaseID == caseID && runs[i].Repetition == repetition {
			runs[i].Outcome = outcome
			if outcome == OutcomePass {
				runs[i].FailedAssertions = []FailedAssertion{}
			} else if outcome == OutcomeBehaviorFail && len(runs[i].FailedAssertions) == 0 {
				runs[i].FailedAssertions = []FailedAssertion{{ID: "test_failure", Red: redlineCase(caseID)}}
			}
		}
	}
}

func setComparisonTokens(runs []RecordedRun, caseID string, values []int64) {
	for i := range runs {
		if runs[i].CaseID == caseID {
			value := values[runs[i].Repetition-1]
			runs[i].TokenCount = &value
		}
	}
}

func removeComparisonRun(runs []RecordedRun, caseID string, repetition int) []RecordedRun {
	out := make([]RecordedRun, 0, len(runs)-1)
	for _, run := range runs {
		if run.CaseID != caseID || run.Repetition != repetition {
			out = append(out, run)
		}
	}
	return out
}

func comparisonCase(t *testing.T, result Comparison, caseID string) CaseComparison {
	t.Helper()
	for _, c := range result.Cases {
		if c.CaseID == caseID {
			return c
		}
	}
	t.Fatalf("case %s not found", caseID)
	return CaseComparison{}
}

func containsComparisonIssue(issues []string, substring string) bool {
	for _, issue := range issues {
		if strings.Contains(issue, substring) {
			return true
		}
	}
	return false
}

func writeComparisonRuns(t *testing.T, root string, runs []RecordedRun) {
	t.Helper()
	for _, run := range runs {
		dir := filepath.Join(root, run.CaseID, strconv.Itoa(run.Repetition))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body, err := json.MarshalIndent(run, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "run.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
