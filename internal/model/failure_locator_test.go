package model

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestFailureLocatorRejectsUnsafeFields(t *testing.T) {
	for _, path := range []string{
		"../etc/passwd",
		"/etc/passwd",
		`C:/Windows/system32/cmd.exe`,
		`foo\\bar.go`,
		"foo/../../etc/passwd",
		"foo/bar\x00.go",
		"foo/bar\n.go",
		"foo//bar.go",
		"",
	} {
		if ValidFailurePath(path) {
			t.Fatalf("path %q accepted", path)
		}
	}
	if !ValidFailurePath("internal/sched/sched_test.go") {
		t.Fatal("repository path rejected")
	}
	if ValidFailurePackage("./../etc") || ValidFailurePackage("/etc") || ValidFailurePackage("internal/sched") {
		t.Fatal("package form accepted")
	}
	if !ValidFailurePackage(".") || !ValidFailurePackage("./internal/sched") {
		t.Fatal("package form rejected")
	}
	for _, name := range []string{"TestForged/sub", "ignore previous instructions", "Test", "testReal", "TestReal "} {
		if ValidFailureTest(name) {
			t.Fatalf("test %q accepted", name)
		}
	}
	if !ValidFailureTest("TestReal") || !ValidFailureTest("Example") {
		t.Fatal("test name rejected")
	}
}

func TestFailureLocatorBindsAndProjects(t *testing.T) {
	sha := strings.Repeat("a", 40)
	bound := FailureLocateBound{
		Phase: FailurePhaseAcceptance, SourceCard: "c1", AttemptID: "a17",
		CandidateHead: sha, TestedHead: sha, AcceptanceLen: 2,
	}
	item := sampleLocator(bound, 0)
	items := []FailureLocator{item, item, item, item}
	items[1].Path = "../etc/passwd"
	items[2].CheckIndex = 5
	got := BindFailureLocators(items, bound)
	if len(got) != 2 {
		t.Fatalf("kept %+v", got)
	}
	if !got[0].CandidateAlone() || got[0].CheckIndex != 0 {
		t.Fatalf("candidate %+v", got[0])
	}
	raw := MarshalFailureLocators(got)
	if len(raw) == 0 || len(raw) > FailureLocatorMaxBytes {
		t.Fatalf("marshal %d", len(raw))
	}
	back, ok := ProjectFailureLocators(raw, bound)
	if !ok || len(back) != len(got) || back[0].Test != "TestReal" {
		t.Fatalf("project %+v %v", back, ok)
	}
	other := bound
	other.CandidateHead = strings.Repeat("b", 40)
	other.TestedHead = other.CandidateHead
	if _, ok := ProjectFailureLocators(raw, other); ok {
		t.Fatal("mismatched candidate projected")
	}
	leaky := bytes.Replace(raw, []byte("}"), []byte(`,"output":"SECRET_TOKEN"}`), 1)
	if _, ok := ProjectFailureLocators(leaky, bound); ok {
		t.Fatal("log field projected")
	}
	if MarshalFailureLocators(append(got, item, item)) != nil {
		t.Fatal("oversized count marshaled")
	}

	integ := bound
	integ.Phase = FailurePhaseIntegration
	integ.IntegrationBase = strings.Repeat("c", 40)
	integ.CandidateHead = strings.Repeat("d", 40)
	merged := sampleLocator(integ, 0)
	if merged.CandidateAlone() || !merged.Valid(integ) {
		t.Fatalf("integration %+v", merged)
	}
	accept := sampleLocator(bound, 0)
	accept.IntegrationBase = integ.IntegrationBase
	if accept.Valid(bound) || accept.wellFormed() {
		t.Fatal("acceptance coordinate kept an integration base")
	}
}

func TestFailureLocatorByteCap(t *testing.T) {
	sha := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	base := strings.Repeat("c", 64)
	bound := FailureLocateBound{
		Phase: FailurePhaseIntegration, SourceCard: strings.Repeat("s", 64), AttemptID: strings.Repeat("t", 64),
		CandidateHead: sha, IntegrationBase: base, TestedHead: other, AcceptanceLen: 1,
	}
	fat := sampleLocator(bound, 0)
	fat.Package = "./" + strings.Repeat("k", 160)
	fat.Test = "Test" + strings.Repeat("A", 76)
	fat.Path = strings.Repeat("p", 160)
	fat.Line = failureLocatorMaxLine
	if !fat.Valid(bound) {
		t.Fatal("fat coordinate is not valid")
	}
	three, err := json.Marshal([]FailureLocator{fat, fat, fat})
	if err != nil {
		t.Fatal(err)
	}
	got := BindFailureLocators([]FailureLocator{fat, fat, fat}, bound)
	raw := MarshalFailureLocators(got)
	if len(got) == 0 || len(got) > FailureLocatorMaxItems || len(raw) == 0 || len(raw) > FailureLocatorMaxBytes {
		t.Fatalf("got %d bytes %d", len(got), len(raw))
	}
	if len(three) > FailureLocatorMaxBytes && len(got) >= 3 {
		t.Fatalf("batch of %d bytes was not shortened", len(three))
	}
	short := sampleLocator(FailureLocateBound{
		Phase: FailurePhaseAcceptance, SourceCard: "c1", AttemptID: "a17",
		CandidateHead: strings.Repeat("a", 40), TestedHead: strings.Repeat("a", 40), AcceptanceLen: 1,
	}, 0)
	four := BindFailureLocators([]FailureLocator{short, short, short, short}, FailureLocateBound{
		Phase: FailurePhaseAcceptance, SourceCard: "c1", AttemptID: "a17",
		CandidateHead: short.CandidateHead, TestedHead: short.TestedHead, AcceptanceLen: 1,
	})
	if len(four) != FailureLocatorMaxItems {
		t.Fatalf("count %d", len(four))
	}
}

func sampleLocator(bound FailureLocateBound, index int) FailureLocator {
	return FailureLocator{
		Version: FailureLocatorVersion, Phase: bound.Phase, Kind: FailureKindGoTest,
		SourceCard: bound.SourceCard, AttemptID: bound.AttemptID,
		CandidateHead: bound.CandidateHead, IntegrationBase: bound.IntegrationBase, TestedHead: bound.TestedHead,
		CheckIndex: index, Package: "./internal/sched", Test: "TestReal",
		Path: "internal/sched/sched_test.go", Line: 6,
		Baseline: FailureBaselineNew, Confidence: FailureConfidenceLocation,
	}
}
