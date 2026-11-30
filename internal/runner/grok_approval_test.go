package runner_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/runner"
)

func grokBase(goal bool) []string {
	if goal {
		return []string{
			"grok", "--no-auto-update", "--model", "grok-4.7",
			"--sandbox", "none", "--permission-mode", "auto",
			"--no-memory", "--no-subagents", "--disable-web-search", "--no-plan",
			"--cwd", "/work/tree",
		}
	}
	return []string{
		"grok", "--no-auto-update", "--model", "grok-4.7",
		"--output-format", "streaming-json", "--sandbox", "none", "--permission-mode", "auto",
		"--no-memory", "--no-subagents", "--disable-web-search", "--verbatim", "--no-plan",
		"--prompt-file", "/work/prompt.md",
	}
}

func TestGrokApprovalModesArgv(t *testing.T) {
	t.Setenv("GROK_HOME", t.TempDir())
	cases := []struct {
		name  string
		a     runner.GrokApproval
		extra []string
	}{
		{"default keeps argv", runner.GrokApproval{}, nil},
		{"default with deny", runner.GrokApproval{Deny: []string{"Bash(git push *)"}}, []string{"--deny", "Bash(git push *)"}},
		{"allowlist", runner.GrokApproval{Mode: "allowlist", Allow: []string{"Bash(export *)", "Bash(set *)", "Bash(go test *)"}},
			[]string{"--allow", "Bash(export *)", "--allow", "Bash(set *)", "--allow", "Bash(go test *)"}},
		{"always with deny", runner.GrokApproval{Mode: "always", Deny: []string{"Bash(rm -rf *)"}},
			[]string{"--always-approve", "--deny", "Bash(rm -rf *)"}},
	}
	for _, tc := range cases {
		for _, goal := range []bool{false, true} {
			g := runner.Grok{GoalMode: goal}
			got, _, err := g.Build(runner.LaunchSpec{Model: "grok-4.7", PromptPath: "/work/prompt.md", WorkDir: "/work/tree", GrokApproval: tc.a})
			if err != nil {
				t.Fatalf("%s goal=%v: %v", tc.name, goal, err)
			}
			want := append(grokBase(goal), tc.extra...)
			if !slices.Equal(got, want) {
				t.Fatalf("%s goal=%v\n got %q\nwant %q", tc.name, goal, got, want)
			}
			// The built-in permission mode is never replaced.
			if i := slices.Index(got, "--permission-mode"); i < 0 || got[i+1] != "auto" {
				t.Fatalf("%s: permission mode changed: %q", tc.name, got)
			}
			if tc.a.Mode != "always" && slices.Contains(got, "--always-approve") {
				t.Fatalf("%s: --always-approve without mode always", tc.name)
			}
		}
	}
}

func TestGrokApprovalRejectsBadPolicy(t *testing.T) {
	bad := []struct {
		a    runner.GrokApproval
		want string
	}{
		{runner.GrokApproval{Mode: "yolo"}, "unknown mode"},
		{runner.GrokApproval{Mode: "bypassPermissions"}, "unknown mode"},
		{runner.GrokApproval{Mode: "allowlist"}, "at least one allow rule"},
		{runner.GrokApproval{Allow: []string{"Bash(go test *)"}}, "only apply"},
		{runner.GrokApproval{Mode: "always", Allow: []string{"Bash(go test *)"}}, "only apply"},
		{runner.GrokApproval{Mode: "allowlist", Allow: []string{"--always-approve"}}, "looks like a flag"},
		{runner.GrokApproval{Deny: []string{"-x"}}, "looks like a flag"},
		{runner.GrokApproval{Mode: "allowlist", Allow: []string{"Bash(a)\nBash(b)"}}, "spans lines"},
		{runner.GrokApproval{Mode: "allowlist", Allow: []string{""}}, "empty rule"},
		{runner.GrokApproval{Mode: "allowlist", Allow: []string{" Bash(x)"}}, "surrounding space"},
	}
	for _, tc := range bad {
		for _, goal := range []bool{false, true} {
			_, _, err := (runner.Grok{GoalMode: goal}).Build(runner.LaunchSpec{Model: "grok-4.7", GrokApproval: tc.a})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%+v goal=%v: err %v, want %q", tc.a, goal, err, tc.want)
			}
		}
	}
}
