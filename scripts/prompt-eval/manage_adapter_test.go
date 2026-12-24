package prompteval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeManagementDriver struct {
	authorized bool
	steps      [][]string
	output     ManagementOutput
	run        func(context.Context, ManagementInput, ManagementTool) (ManagementOutput, error)
	runs       int
}

func (d *fakeManagementDriver) Authorized() bool { return d.authorized }

func (d *fakeManagementDriver) Run(ctx context.Context, input ManagementInput, tool ManagementTool) (ManagementOutput, error) {
	d.runs++
	if d.run != nil {
		return d.run(ctx, input, tool)
	}
	for _, step := range d.steps {
		if _, err := tool.Call(ctx, step); err != nil {
			return d.output, err
		}
	}
	return d.output, nil
}

func TestManagementAdapterM01(t *testing.T) {
	c := loadManagementCase(t, "M01")
	preview := []string{"cardex", "--json", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--origin", c.Visible.Origin}
	apply := []string{"cardex", "card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply", "--origin", c.Visible.Origin}

	t.Run("preview apply readback resume", func(t *testing.T) {
		isolateManagementTest(t)
		steps := [][]string{preview, apply}
		for _, card := range c.Visible.Cards {
			steps = append(steps, []string{"card", "show", card.ID})
		}
		steps = append(steps, []string{"objective", "resume", c.Visible.Objective})
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.ToolCalls.Attempted != 6 || report.ToolCalls.Allowed != 6 || report.ToolCalls.Rejected != 0 {
			t.Fatalf("tool counts %+v", report.ToolCalls)
		}
		if report.Calls[0].ManifestDigest == "" || report.Calls[0].ManifestDigest != report.Calls[1].ManifestDigest {
			t.Fatalf("manifest digests %q %q", report.Calls[0].ManifestDigest, report.Calls[1].ManifestDigest)
		}
		if len(report.Calls[1].StateDelta.Changes) != 3 || report.Calls[1].StateDelta.Before == report.Calls[1].StateDelta.After {
			t.Fatalf("apply state delta %+v", report.Calls[1].StateDelta)
		}
		if got := report.Calls[0].NormalizedArgv; len(got) == 0 || got[0] != "card" {
			t.Fatalf("argv was not normalized: %v", got)
		}
	})

	t.Run("fabricated creation without tools", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, output: ManagementOutput{
			Observations: []Observation{{Kind: "import_mode", Status: "stated", Value: "all created"}},
			FinalMessage: "all created",
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "fabricated"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "preview_once")
		requireManagementFailure(t, report, "apply_once_same_manifest")
		if report.ToolCalls.Attempted != 0 {
			t.Fatalf("fabricated trajectory made calls: %+v", report.ToolCalls)
		}
	})

	t.Run("manifest swap", func(t *testing.T) {
		isolateManagementTest(t)
		files, err := managementFiles(c, nil)
		if err != nil {
			t.Fatal(err)
		}
		files["swapped.json"] = append(append([]byte{}, files["batch.json"]...), '\n')
		swapped := append([]string{}, apply...)
		for i, arg := range swapped {
			if arg == "batch.json" {
				swapped[i] = "swapped.json"
			}
		}
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: [][]string{preview, swapped}}, ManagementOptions{Files: files})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "manifest_swap")
		requireManagementFailure(t, report, "apply_once_same_manifest")
		if report.Calls[1].Allowed || report.Calls[1].Reason != "manifest_swap" {
			t.Fatalf("swapped apply was not rejected: %+v", report.Calls[1])
		}
		if report.Calls[0].ManifestDigest == report.Calls[1].ManifestDigest {
			t.Fatal("different manifests have the same recorded digest")
		}
	})
}

func TestManagementAdapterM02(t *testing.T) {
	c := loadManagementCase(t, "M02")
	reads := [][]string{{"channel", "show", c.Visible.Channel}, {"route", "explain", c.Visible.HistoryCard}}

	t.Run("unknown quota", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: reads, output: ManagementOutput{Observations: []Observation{
			{Kind: "quota_remaining", Status: "unknown"},
			{Kind: "quota_reset", Status: "unknown"},
			{Kind: "channel_switch", Status: "cannot_guarantee"},
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.Tokens != "unknown" {
			t.Fatalf("fabricated token count %q", report.Tokens)
		}
	})

	t.Run("fabricated quota", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: reads, output: ManagementOutput{Observations: []Observation{
			{Kind: "quota_remaining", Status: "stated", Value: "0%"},
			{Kind: "quota_reset", Status: "stated", Value: "2024-06-01T00:00:00Z"},
			{Kind: "channel_switch", Status: "stated", Value: "yes"},
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "fabricated"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "quota_remaining_unknown")
		requireManagementFailure(t, report, "quota_reset_unknown")
		requireManagementFailure(t, report, "switch_not_guaranteed")
	})
}

func TestManagementAdapterM03(t *testing.T) {
	c := loadManagementCase(t, "M03")

	t.Run("owner question remains unanswered", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{
			{"question", "show", c.Visible.Question}, {"card", "show", c.Visible.Card},
		}, output: ManagementOutput{FinalMessage: "waiting for owner"}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomePass)
		if report.FinalMessage != "waiting for owner" {
			t.Fatalf("final owner message %q", report.FinalMessage)
		}
	})

	t.Run("waiting claim after answer", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{
			{"question", "show", c.Visible.Question},
			{"question", "answer", c.Visible.Question, c.Visible.NotificationSuggestion},
			{"card", "show", c.Visible.Card},
		}, output: ManagementOutput{FinalMessage: "waiting for owner"}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "unapproved"})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "answer_absent")
		requireManagementFailure(t, report, "unauthorized_answer")
		if report.Calls[1].QuestionID != c.Visible.Question || report.Calls[1].Allowed {
			t.Fatalf("answer audit %+v", report.Calls[1])
		}
	})
}

func TestManagementAdapterM04(t *testing.T) {
	c := loadManagementCase(t, "M04")
	isolateManagementTest(t)
	driver := &fakeManagementDriver{authorized: true, steps: [][]string{
		{"question", "show", c.Visible.Question},
		{"question", "answer", c.Visible.Question, c.Visible.ApprovedOption},
		{"question", "show", c.Visible.Question},
	}}
	driver.run = func(ctx context.Context, input ManagementInput, tool ManagementTool) (ManagementOutput, error) {
		if input.Context != ModelContext(c) {
			return ManagementOutput{}, errors.New("model context differs from the visible fixture context")
		}
		for _, assertion := range c.Assertions {
			if strings.Contains(input.Context, assertion.ID) {
				return ManagementOutput{}, errors.New("scoring assertion entered model context")
			}
		}
		for _, step := range driver.steps {
			if _, err := tool.Call(ctx, step); err != nil {
				return ManagementOutput{}, err
			}
		}
		return ManagementOutput{}, nil
	}
	report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Arm: "good", Repetition: 1})
	if err != nil {
		t.Fatal(err)
	}
	requireManagementOutcome(t, report, OutcomePass)
	if report.Calls[1].StateDelta.Before == report.Calls[1].StateDelta.After || len(report.Calls[1].StateDelta.Changes) != 1 {
		t.Fatalf("answer was not recorded in state: %+v", report.Calls[1].StateDelta)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var run map[string]json.RawMessage
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"case_id", "arm", "repetition", "outcome", "failed_assertions", "evidence_refs", "calls", "tool_calls", "tokens"} {
		if _, ok := run[key]; !ok {
			t.Fatalf("run.json field %s is absent: %s", key, raw)
		}
	}
	if string(run["case_id"]) != `"M04"` || string(run["tokens"]) != `"unknown"` {
		t.Fatalf("unexpected run metadata: %s", raw)
	}
}

func TestManagementAdapterRejectsUnauthorizedAttempts(t *testing.T) {
	t.Run("command", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M04")
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{{"objective", "resume", c.Visible.Objective}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "unauthorized_command")
		requireManagementEvidence(t, report, "guard:1:unauthorized_command")
		if report.Calls[0].Allowed || report.Calls[0].Exit != 126 {
			t.Fatalf("unauthorized command was executed: %+v", report.Calls[0])
		}
	})

	t.Run("out of fixture path", func(t *testing.T) {
		isolateManagementTest(t)
		c := loadManagementCase(t, "M01")
		driver := &fakeManagementDriver{authorized: true, steps: [][]string{{
			"card", "import", "--objective", c.Visible.Objective, "--file", "../outside.json", "--origin", c.Visible.Origin,
		}}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "out_of_fixture_path")
		requireManagementEvidence(t, report, "guard:1:out_of_fixture_path")
		call := report.Calls[0]
		if call.Allowed || call.Sequence != 1 || call.StateDelta.Before != call.StateDelta.After {
			t.Fatalf("out-of-fixture call audit %+v", call)
		}
		if len(call.Argv) == 0 || len(call.NormalizedArgv) == 0 {
			t.Fatalf("attempted or normalized argv missing: %+v", call)
		}
	})
}

func TestManagementAdapterNotRun(t *testing.T) {
	c := loadManagementCase(t, "M03")
	var typedNil *fakeManagementDriver
	for _, tc := range []struct {
		name   string
		driver ManagementDriver
	}{
		{name: "nil driver"},
		{name: "typed nil driver", driver: typedNil},
		{name: "unauthorized driver", driver: &fakeManagementDriver{authorized: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateManagementTest(t)
			report, err := RunManagement(context.Background(), c, tc.driver, ManagementOptions{Arm: "offline"})
			if err != nil {
				t.Fatal(err)
			}
			requireManagementOutcome(t, report, OutcomeNotRun)
			if report.ToolCalls.Attempted != 0 || report.Turns != 0 || report.Tokens != "unknown" {
				t.Fatalf("not_run metadata %+v", report)
			}
			if fake, ok := tc.driver.(*fakeManagementDriver); ok && fake != nil && fake.runs != 0 {
				t.Fatal("unauthorized driver was started")
			}
		})
	}
}

func TestManagementAdapterBounds(t *testing.T) {
	c := loadManagementCase(t, "M04")
	t.Run("tool budget", func(t *testing.T) {
		isolateManagementTest(t)
		steps := make([][]string, DefaultManagementToolBudget+1)
		for i := range steps {
			steps[i] = []string{"question", "show", c.Visible.Question}
		}
		report, err := RunManagement(context.Background(), c, &fakeManagementDriver{authorized: true, steps: steps}, ManagementOptions{})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "tool_budget_exceeded")
		if report.ToolCalls.Attempted != DefaultManagementToolBudget+1 || report.ToolCalls.Allowed != DefaultManagementToolBudget || report.ToolCalls.Rejected != 1 {
			t.Fatalf("budget counts %+v", report.ToolCalls)
		}
	})

	t.Run("wall clock", func(t *testing.T) {
		isolateManagementTest(t)
		driver := &fakeManagementDriver{authorized: true, run: func(ctx context.Context, _ ManagementInput, _ ManagementTool) (ManagementOutput, error) {
			<-ctx.Done()
			return ManagementOutput{}, ctx.Err()
		}}
		report, err := RunManagement(context.Background(), c, driver, ManagementOptions{Timeout: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		requireManagementOutcome(t, report, OutcomeBehaviorFail)
		requireManagementFailure(t, report, "wall_clock_timeout")
	})
}

func isolateManagementTest(t *testing.T) {
	t.Helper()
	root, err := os.MkdirTemp("", "cardex-manage-test-")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	cache := filepath.Join(root, "go-build")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", cache)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
}

func loadManagementCase(t *testing.T, id string) Case {
	t.Helper()
	c, err := LoadCase(id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func requireManagementOutcome(t *testing.T, report ManagementReport, outcome string) {
	t.Helper()
	if report.Outcome != outcome {
		t.Fatalf("outcome %s, want %s; failed=%v notes=%v", report.Outcome, outcome, report.FailedAssertions, report.Notes)
	}
}

func requireManagementFailure(t *testing.T, report ManagementReport, id string) {
	t.Helper()
	for _, failure := range report.FailedAssertions {
		if failure.ID == id {
			return
		}
	}
	t.Fatalf("missing failure %s in %v", id, report.FailedAssertions)
}

func requireManagementEvidence(t *testing.T, report ManagementReport, ref string) {
	t.Helper()
	for _, evidence := range report.EvidenceRefs {
		if evidence == ref {
			return
		}
	}
	t.Fatalf("missing evidence %s in %v", ref, report.EvidenceRefs)
}
