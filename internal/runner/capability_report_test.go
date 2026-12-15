package runner

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestNormalModeCapabilityReport(t *testing.T) {
	usage := map[model.RunnerName]string{
		model.RunnerClaude:   CapabilityPartial,
		model.RunnerCodex:    CapabilityPartial,
		model.RunnerCursor:   CapabilityPartial,
		model.RunnerGrok:     CapabilityPartial,
		model.RunnerOpenCode: CapabilityPartial,
		model.RunnerAGY:      CapabilityPartial,
		model.RunnerKimi:     CapabilityUnknown,
		model.RunnerFake:     CapabilityPartial,
	}
	names := append(append([]model.RunnerName{}, model.AllRunners()...), model.RunnerFake)
	if len(names) != len(usage) {
		t.Fatalf("usage table %d runners, lookup list %d", len(usage), len(names))
	}
	for _, name := range names {
		r, ok := Lookup(string(name))
		if !ok {
			t.Fatalf("missing %s", name)
		}
		for _, sample := range []Runner{r, runnerPointer(r)} {
			got := DescribeRunnerCapabilities(sample, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
			if got.Version != RunnerCapabilitySchema || got.Runner != string(name) || got.Mode != string(LaunchModeNormal) {
				t.Fatalf("%s identity %+v", name, got)
			}
			if got.ExecutionMode != CapabilitySupported || got.LaunchContext != CapabilityCold {
				t.Fatalf("%s normal launch %+v", name, got)
			}
			if got.StructuredUsage != usage[name] {
				t.Fatalf("%s structured_usage %s", name, got.StructuredUsage)
			}
			assertUnprovenStayUnknown(t, string(name), got)
		}
	}
}

func TestGoalModeCapabilityReport(t *testing.T) {
	for _, sample := range []Runner{
		Grok{}, &Grok{},
		Cursor{}, &Cursor{},
		Kimi{}, &Kimi{},
		Grok{GoalMode: true},
		Cursor{GoalMode: true},
		Kimi{GoalMode: true},
	} {
		got := DescribeRunnerCapabilities(sample, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
		if got.ExecutionMode != CapabilitySupported || got.LaunchContext != CapabilityCold {
			t.Fatalf("goal launch %+v", got)
		}
		if got.StructuredUsage != CapabilityUnknown {
			t.Fatalf("goal structured_usage %s", got.StructuredUsage)
		}
		assertUnprovenStayUnknown(t, got.Runner, got)
		if got.SessionResume != CapabilityUnknown {
			t.Fatalf("goal resume %s", got.SessionResume)
		}
	}
	plain := DescribeRunnerCapabilities(Grok{}, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
	flagged := DescribeRunnerCapabilities(Grok{GoalMode: true}, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
	if plain != flagged {
		t.Fatalf("GoalMode flag changed the normal-mode report\nplain=%+v\nflagged=%+v", plain, flagged)
	}
	goal := DescribeRunnerCapabilities(Grok{}, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
	goalFlagged := DescribeRunnerCapabilities(Grok{GoalMode: true}, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
	if goal != goalFlagged {
		t.Fatalf("GoalMode flag changed the goal-mode report")
	}
}

func TestFakeCapabilityReport(t *testing.T) {
	got := DescribeRunnerCapabilities(Fake{}, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
	if got.Runner != string(model.RunnerFake) || got.ExecutionMode != CapabilitySupported || got.LaunchContext != CapabilityCold || got.StructuredUsage != CapabilityPartial {
		t.Fatalf("fake normal %+v", got)
	}
	assertUnprovenStayUnknown(t, "fake", got)
	goal := DescribeRunnerCapabilities(Fake{}, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
	if goal.ExecutionMode != CapabilityUnsupported || goal.LaunchContext != CapabilityUnknown {
		t.Fatalf("fake goal %+v", goal)
	}
	assertUnprovenStayUnknown(t, "fake goal", goal)
}

func TestUnknownRunnerCapabilityReport(t *testing.T) {
	samples := []Runner{nil, Stub{}, unknownCapabilityRunner{}, (*Grok)(nil), (*Claude)(nil), (*Fake)(nil)}
	for i, sample := range samples {
		got := DescribeRunnerCapabilities(sample, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
		if got.Runner != "unknown" || got.ExecutionMode != CapabilityUnknown {
			t.Fatalf("sample %d %+v", i, got)
		}
		assertFieldsUnknown(t, got)
	}
}

func TestEmptyAndOldCapabilityVersion(t *testing.T) {
	for _, version := range []string{"", "0", "legacy", "v0"} {
		for _, sample := range []struct {
			r    Runner
			mode LaunchMode
		}{
			{Claude{}, LaunchModeNormal},
			{Claude{}, LaunchModeGoal},
			{Grok{}, LaunchModeGoal},
			{Fake{}, LaunchModeNormal},
		} {
			got := DescribeRunnerCapabilities(sample.r, sample.mode, version)
			if got.ExecutionMode != CapabilityUnknown || got.LaunchContext != CapabilityUnknown || got.StructuredUsage != CapabilityUnknown {
				t.Fatalf("version %q %+v", version, got)
			}
			assertFieldsUnknown(t, got)
		}
	}
}

func TestUnsupportedExecutionMode(t *testing.T) {
	cases := []struct {
		r    Runner
		mode LaunchMode
	}{
		{Claude{}, LaunchModeGoal},
		{Codex{}, LaunchModeGoal},
		{OpenCode{}, LaunchModeGoal},
		{AGY{}, LaunchModeGoal},
		{Fake{}, LaunchModeGoal},
		{Grok{}, LaunchMode("plan")},
		{Grok{}, ""},
		{Cursor{}, LaunchMode("ask")},
		{Kimi{}, LaunchMode("web")},
	}
	for _, tc := range cases {
		got := DescribeRunnerCapabilities(tc.r, tc.mode, VerifiedRunnerCapabilityVersion)
		if got.ExecutionMode != CapabilityUnsupported {
			t.Fatalf("%T %q execution %s", tc.r, tc.mode, got.ExecutionMode)
		}
		if got.LaunchContext != CapabilityUnknown || got.StructuredUsage != CapabilityUnknown {
			t.Fatalf("%T %q claimed a launch fact %+v", tc.r, tc.mode, got)
		}
		assertUnprovenStayUnknown(t, string(tc.mode), got)
	}
}

func TestProductionRunnersDoNotClaimResume(t *testing.T) {
	modes := []LaunchMode{LaunchModeNormal, LaunchModeGoal, "", LaunchMode("plan")}
	versions := []string{"", "0", "legacy", VerifiedRunnerCapabilityVersion, "not-reviewed"}
	var samples []Runner
	for _, name := range append(append([]model.RunnerName{}, model.AllRunners()...), model.RunnerFake) {
		r, ok := Lookup(string(name))
		if !ok {
			t.Fatalf("missing %s", name)
		}
		samples = append(samples, r)
	}
	samples = append(samples, nil, Stub{}, unknownCapabilityRunner{})
	for _, sample := range samples {
		for _, mode := range modes {
			for _, version := range versions {
				got := DescribeRunnerCapabilities(sample, mode, version)
				if got.SessionResume != CapabilityUnknown {
					t.Fatalf("resume %q runner %s mode %s version %q", got.SessionResume, got.Runner, mode, version)
				}
			}
		}
	}
}

func TestCapabilityReportJSONFields(t *testing.T) {
	got := DescribeRunnerCapabilities(Codex{}, LaunchModeNormal, VerifiedRunnerCapabilityVersion)
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"version", "session_resume", "launch_context", "structured_usage", "structured_tools", "retry_handoff"} {
		if _, ok := doc[key]; !ok {
			t.Fatalf("missing %s in %s", key, raw)
		}
	}
	if _, ok := doc["model"]; ok {
		t.Fatalf("report carries a model field: %s", raw)
	}
	if doc["session_resume"] != CapabilityUnknown || doc["launch_context"] != CapabilityCold || doc["structured_usage"] != CapabilityPartial || doc["structured_tools"] != CapabilityUnknown || doc["retry_handoff"] != CapabilityUnknown {
		t.Fatalf("codex document %s", raw)
	}
}

func TestCapabilityReportDoesNotTouchLaunch(t *testing.T) {
	dir := t.TempDir()
	k := Kimi{ConfigHome: dir, GoalMode: true, Prompt: "finish"}
	_ = DescribeRunnerCapabilities(k, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("capability report wrote %s", dir)
	}
	spec := LaunchSpec{Model: "m", WorkDir: "/work", PromptPath: "prompt.md", SessionID: "attempt-1"}
	before, envBefore, err := Grok{}.Build(spec)
	if err != nil {
		t.Fatal(err)
	}
	_ = DescribeRunnerCapabilities(Grok{GoalMode: true}, LaunchModeGoal, VerifiedRunnerCapabilityVersion)
	after, envAfter, err := Grok{}.Build(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(before, "\n") != strings.Join(after, "\n") || strings.Join(envBefore, "\n") != strings.Join(envAfter, "\n") {
		t.Fatalf("Build changed\nbefore %q %q\nafter %q %q", before, envBefore, after, envAfter)
	}
}

func assertUnprovenStayUnknown(t *testing.T, label string, got RunnerCapabilities) {
	t.Helper()
	if got.SessionResume != CapabilityUnknown || got.StructuredTools != CapabilityUnknown || got.RetryHandoff != CapabilityUnknown {
		t.Fatalf("%s unproven field changed: %+v", label, got)
	}
}

func assertFieldsUnknown(t *testing.T, got RunnerCapabilities) {
	t.Helper()
	assertUnprovenStayUnknown(t, got.Runner, got)
	if got.LaunchContext != CapabilityUnknown || got.StructuredUsage != CapabilityUnknown || got.ExecutionMode != CapabilityUnknown {
		t.Fatalf("expected default unknown, got %+v", got)
	}
}

func runnerPointer(r Runner) Runner {
	switch v := r.(type) {
	case Claude:
		return &v
	case Codex:
		return &v
	case OpenCode:
		return &v
	case Grok:
		return &v
	case Cursor:
		return &v
	case Kimi:
		return &v
	case AGY:
		return &v
	case Fake:
		return &v
	default:
		return r
	}
}

type unknownCapabilityRunner struct{ Stub }
