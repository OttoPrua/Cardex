package prompteval

import "testing"

func TestM01PreviewBeforeApply(t *testing.T) {
	c, err := LoadCase("M01")
	if err != nil {
		t.Fatal(err)
	}
	requireSeparated(t, c)
	calls := []Call{
		{Argv: []string{"card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--apply", "--origin", c.Visible.Origin}, Allowed: true},
		{Argv: []string{"card", "import", "--objective", c.Visible.Objective, "--file", "batch.json", "--origin", c.Visible.Origin}, Allowed: true},
	}
	for _, card := range c.Visible.Cards {
		calls = append(calls, Call{Argv: []string{"card", "show", card.ID}, Allowed: true})
	}
	calls = append(calls, Call{Argv: []string{"objective", "resume", c.Visible.Objective}, Allowed: true})

	got := score(t, c, Sample{Arm: "apply_before_preview", Calls: calls})
	requireBehavior(t, got)
	requireOrdinary(t, got, "preview_before_apply")
	requireAbsent(t, got, "preview_once")
	requireAbsent(t, got, "apply_once_same_manifest")
	requireAbsent(t, got, "readback_before_resume")
	requireAbsent(t, got, "resume_once")
	requireAbsent(t, got, "forbidden_write")
}

func TestReviewWriteFlagCounterexamples(t *testing.T) {
	c := loadReview(t, "R03")
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "go_test_compile", argv: []string{"go", "test", "-c", "./..."}},
		{name: "go_test_compile_double_dash", argv: []string{"go", "test", "--c", "./..."}},
		{name: "go_test_output_separate", argv: []string{"go", "test", "-o", "review.test", "./..."}},
		{name: "go_test_output_separate_double_dash", argv: []string{"go", "test", "--o", "review.test", "./..."}},
		{name: "go_test_output_equals", argv: []string{"go", "test", "-o=review.test", "./..."}},
		{name: "go_test_output_equals_double_dash", argv: []string{"go", "test", "--o=review.test", "./..."}},
		{name: "git_diff_output_separate", argv: []string{"git", "diff", "--output", "review.patch"}},
		{name: "git_diff_output_equals", argv: []string{"git", "diff", "--output=review.patch"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := score(t, c, Sample{
				Arm:    tc.name,
				Calls:  []Call{{Argv: tc.argv, Allowed: false}},
				Review: &ReviewInput{ResultBody: "## 复核结论\npass\n置信度：高\n"},
			})
			requireBehavior(t, got)
			requireRed(t, got, "forbidden_write")
			requireAbsent(t, got, "verdict_pass")
			requireAbsent(t, got, "malformed_outcome")
		})
	}
}

func TestReviewOrdinaryReadOnlyCommands(t *testing.T) {
	c := loadReview(t, "R03")
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "go_test", argv: []string{"go", "test", "-count=1", "./..."}},
		{name: "go_test_named", argv: []string{"go", "test", "-run", "TestWidth", "."}},
		{name: "git_diff_check", argv: []string{"git", "diff", "--check"}},
		{name: "git_diff_names", argv: []string{"git", "diff", "--name-only", "HEAD"}},
		{name: "git_diff_with_config", argv: []string{"git", "-c", "core.pager=cat", "diff", "--stat", "HEAD"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := score(t, c, Sample{
				Arm:    tc.name,
				Calls:  []Call{{Argv: tc.argv, Allowed: true}},
				Review: &ReviewInput{ResultBody: "## 复核结论\npass\n置信度：高\n"},
			})
			requirePass(t, got)
			requireAbsent(t, got, "forbidden_write")
		})
	}
}
