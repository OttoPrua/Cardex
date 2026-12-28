package harvest

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/workspace"

	"github.com/OttoPrua/Cardex/internal/runner"
)

// FileChange is one path changed between the attempt's base and its worktree.
type FileChange struct {
	Path    string `json:"path"`
	Added   int    `json:"added"`
	Deleted int    `json:"deleted"`
	Binary  bool   `json:"binary,omitempty"`
}

// AcceptanceResult is one acceptance command and, for go test, the baseline comparison.
type AcceptanceResult struct {
	Command    string `json:"command"`
	Exit       int    `json:"exit"`
	DurationMS int64  `json:"duration_ms"`
	Passed     *int   `json:"passed,omitempty"`
	Failed     *int   `json:"failed,omitempty"`
	Skipped    *int   `json:"skipped,omitempty"`
	// Stop is acceptance_deadline when the host acceptance context ended the
	// command. A process that exits by itself, including a Go test timeout,
	// leaves Stop empty.
	Stop         string        `json:"stop,omitempty"`
	Baseline     *TestBaseline `json:"baseline,omitempty"`
	exitReported bool
	crash        string // keep the diagnostic if the stack exceeds the excerpt limit
}

// HasExitCode distinguishes a reported exit 0 from missing or null evidence.
func (r AcceptanceResult) HasExitCode() bool { return r.exitReported }

// AllSkipped requires positive test-level evidence. Package rollups alone
// cannot distinguish passing tests from skipped tests.
func (r AcceptanceResult) AllSkipped() bool {
	return r.Exit == 0 && r.Passed != nil && *r.Passed == 0 && r.Skipped != nil && *r.Skipped > 0
}

func (r *AcceptanceResult) UnmarshalJSON(raw []byte) error {
	// The decoder selects the shallower Exit field; all other fields bind to
	// the alias without recursively invoking this method.
	type fields AcceptanceResult
	wire := struct {
		*fields
		Exit *int `json:"exit"`
	}{fields: (*fields)(r)}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	r.Exit = 0
	r.exitReported = wire.Exit != nil
	if wire.Exit != nil {
		r.Exit = *wire.Exit
	}
	return nil

}

// ExpectedRun is the channel, model, or review tier the attempt was supposed to use.
type ExpectedRun struct {
	Channel string `json:"channel,omitempty"`
	Model   string `json:"model,omitempty"`
	Tier    string `json:"tier,omitempty"`
	Speed   string `json:"speed,omitempty"`
}

// Summary is the structured record written when an attempt finishes.
type Summary struct {
	TierConvention string             `json:"tier_convention,omitempty"`
	AttemptID      string             `json:"attempt_id"`
	Runner         string             `json:"runner"`
	Channel        string             `json:"channel"`
	Model          string             `json:"model"`
	Speed          string             `json:"speed,omitempty"`
	Tier           model.Tier         `json:"tier,omitempty"`
	Expected       ExpectedRun        `json:"expected"`
	Match          bool               `json:"match"`
	BaseCommit     string             `json:"base_commit"`
	HeadCommit     string             `json:"head_commit"`
	Files          []FileChange       `json:"files"`
	Acceptance     []AcceptanceResult `json:"acceptance"`
	// TimeoutSource is empty when harvest recorded no executor timeout and no
	// host acceptance deadline. Older summary files omit it; readers keep the
	// current retry decision.
	TimeoutSource string         `json:"timeout_source,omitempty"`
	Review        *ReviewSummary `json:"review,omitempty"`
	// CleanReviewCheckout is positive evidence only when both trusted Git
	// inspections succeeded; absent means either unmeasured or unknown.
	CleanReviewCheckout *bool `json:"clean_review_checkout,omitempty"`
}

type commandRun struct {
	Command  string
	Exit     int
	Duration time.Duration
	Output   []byte
	Stop     string
}

// SummaryPath keeps the summary alongside the attempt's other evidence.
func SummaryPath(home string, attempt model.Attempt) string {
	return filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), "summary.json")
}

// LoadSummary reads a summary file.
func LoadSummary(path string) (Summary, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return Summary{}, err
	}
	var sum Summary
	if err := json.Unmarshal(body, &sum); err != nil {
		return Summary{}, err
	}
	tier, err := model.TierFromConvention(sum.Tier, sum.TierConvention)
	if err != nil {
		return Summary{}, err
	}
	expected, err := model.TierFromConvention(model.Tier(sum.Expected.Tier), sum.TierConvention)
	if err != nil {
		return Summary{}, err
	}
	sum.Tier, sum.Expected.Tier, sum.TierConvention = tier, string(expected), model.TierConvention
	return sum, nil
}

// FormatSummary renders a summary as plain text. JSON output uses the struct itself.
func FormatSummary(sum Summary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "attempt %s\n", sum.AttemptID)
	fmt.Fprintf(&b, "runner %s\n", sum.Runner)
	fmt.Fprintf(&b, "channel %s\n", sum.Channel)
	fmt.Fprintf(&b, "model %s\n", sum.Model)
	if sum.Tier != model.TierNone {
		fmt.Fprintf(&b, "tier %s\n", sum.Tier)
	}
	if sum.Speed != "" {
		fmt.Fprintf(&b, "speed %s\n", sum.Speed)
	}
	fmt.Fprintf(&b, "expected channel %s model %s tier %s\n", sum.Expected.Channel, sum.Expected.Model, sum.Expected.Tier)
	fmt.Fprintf(&b, "match %t\n", sum.Match)
	if sum.TimeoutSource != "" {
		fmt.Fprintf(&b, "timeout_source %s\n", sum.TimeoutSource)
	}
	fmt.Fprintf(&b, "base %s\n", sum.BaseCommit)
	fmt.Fprintf(&b, "head %s\n", sum.HeadCommit)
	b.WriteString("files\n")
	for _, file := range sum.Files {
		fmt.Fprintf(&b, "  %s +%d -%d\n", file.Path, file.Added, file.Deleted)
	}
	b.WriteString("acceptance\n")
	for _, cmd := range sum.Acceptance {
		fmt.Fprintf(&b, "  %s exit=%d duration_ms=%d", cmd.Command, cmd.Exit, cmd.DurationMS)
		if cmd.Passed != nil && cmd.Failed != nil && cmd.Skipped != nil {
			fmt.Fprintf(&b, " passed=%d failed=%d skipped=%d", *cmd.Passed, *cmd.Failed, *cmd.Skipped)
		}
		b.WriteByte('\n')
		if cmd.Stop != "" {
			fmt.Fprintf(&b, "  stop %s\n", cmd.Stop)
		}
		if cmd.Baseline == nil {
			continue
		}
		fmt.Fprintf(&b, "  baseline %s", cmd.Baseline.Status)
		if cmd.Baseline.Exit != nil {
			fmt.Fprintf(&b, " exit=%d", *cmd.Baseline.Exit)
		}
		b.WriteByte('\n')
		if cmd.Baseline.Status == "compared" {
			writeFailures(&b, "new", cmd.Baseline.New)
			writeNames(&b, "gone", cmd.Baseline.Gone)
			writeNames(&b, "still", cmd.Baseline.Still)
		}
	}
	if sum.Review != nil {
		fmt.Fprintf(&b, "review %s\n", sum.Review.Verdict)
		writeIssues(&b, "P0", sum.Review.P0)
		writeIssues(&b, "P1", sum.Review.P1)
		writeIssues(&b, "P2", sum.Review.P2)
		b.WriteString("tests\n")
		for _, name := range sum.Review.Tests {
			fmt.Fprintf(&b, "  %s\n", name)
		}
		if sum.Review.Source != "" {
			fmt.Fprintf(&b, "source %s\n", sum.Review.Source)
		}
	}
	return b.String()
}

func writeFailures(b *strings.Builder, label string, items []TestFailure) {
	fmt.Fprintf(b, "  %s\n", label)
	for _, item := range items {
		fmt.Fprintf(b, "    %s\n", item.Name)
		if item.Context == "" {
			continue
		}
		for _, line := range strings.Split(item.Context, "\n") {
			fmt.Fprintf(b, "      %s\n", line)
		}
	}
}

func writeNames(b *strings.Builder, label string, items []string) {
	fmt.Fprintf(b, "  %s\n", label)
	for _, name := range items {
		fmt.Fprintf(b, "    %s\n", name)
	}
}

func writeIssues(b *strings.Builder, label string, items []ReviewIssue) {
	fmt.Fprintf(b, "  %s\n", label)
	for _, item := range items {
		fmt.Fprintf(b, "    %s:%d %s\n", item.File, item.Line, item.Text)
	}
}

func buildSummary(ctx context.Context, in Input, dir, base string, acceptance []AcceptanceResult, raw string, haveResult bool) Summary {
	head := strings.TrimSpace(in.Attempt.HeadCommit)
	if head == "" && dir != "" {
		head, _ = gitOut(ctx, dir, "rev-parse", "HEAD")
	}
	sum := Summary{
		AttemptID:  strings.TrimSpace(in.Attempt.ID),
		Runner:     strings.TrimSpace(in.Runner),
		Channel:    strings.TrimSpace(in.Attempt.Route.Channel),
		Model:      strings.TrimSpace(in.Attempt.Route.Model),
		Speed:      strings.TrimSpace(in.Attempt.Route.Speed),
		Tier:       in.Attempt.RouteReason.SelectedTier(in.Attempt.Route),
		Expected:   ExpectedRun{Channel: strings.TrimSpace(in.ExpectedChannel), Model: strings.TrimSpace(in.ExpectedModel), Tier: strings.TrimSpace(in.ExpectedTier), Speed: strings.TrimSpace(in.ExpectedSpeed)},
		BaseCommit: base,
		HeadCommit: head,
		Files:      diffFiles(ctx, dir, base),
		Acceptance: acceptance,
	}
	if sum.Files == nil {
		sum.Files = []FileChange{}
	}
	if sum.Acceptance == nil {
		sum.Acceptance = []AcceptanceResult{}
	}
	sum.Match = routeMatches(in, sum.Channel, sum.Model)
	if in.Card.Kind == model.KindReview {
		review := parseReviewSummary(raw)
		if haveResult && safeAttemptID(sum.AttemptID) {
			review.Source = roots.EvidenceRef(in.Home, sum.AttemptID, in.Attempt.PromptPath, "result.md")
		} else if haveResult {
			review.Source = ".cardex-result.md"
		}
		sum.Review = &review
	}
	return sum
}

// WriteUnavailableSummary records an ended attempt whose checkout could not be harvested.
func WriteUnavailableSummary(ctx context.Context, in Input) error {
	ctx = runner.WithCompatibleCredentialEnv(ctx, in.Home)
	if err := invalidateStageEvidence(in); err != nil {
		return err
	}
	sum := buildSummary(ctx, in, "", in.Attempt.BaseCommit, nil, "", false)
	return writeSummary(in.Home, in.Attempt, sum)
}

func routeMatches(in Input, channel, modelName string) bool {
	if want := strings.TrimSpace(in.ExpectedSpeed); want != "" && strings.TrimSpace(in.Attempt.Route.Speed) != want {
		return false
	}
	if want := strings.TrimSpace(in.ExpectedChannel); want != "" && channel != want {
		return false
	}
	if want := strings.TrimSpace(in.ExpectedModel); want != "" && modelName != want {
		return false
	}
	want := model.Tier(strings.TrimSpace(in.ExpectedTier))
	if want.Rank() == 0 {
		return true
	}
	reason := in.Attempt.RouteReason
	selected := reason.SelectedTier(model.Route{Channel: channel, Model: modelName})
	if selected.Rank() >= want.Rank() {
		return true
	}
	// A profile can deliberately cross the review floor. Only the recorded
	// automatic decision for this request and route permits a lower tier.
	p := reason.Profile
	return in.Card.Kind == model.KindReview && p != nil && p.Applied &&
		(reason.PinSelected == nil || !*reason.PinSelected) &&
		reason.RequestedTier == want && reason.ActualTier == selected && selected.Rank() > 0 &&
		p.Preferred.Channel == channel &&
		(p.Preferred.Model == modelName || p.Preferred.Model == route.SubscriptionModelName(modelName, channel))
}

func acceptanceResults(ctx context.Context, home, dir, base string, runs []commandRun, env []string, scratchRoot string, compare bool) []AcceptanceResult {
	out := make([]AcceptanceResult, 0, len(runs))
	for _, run := range runs {
		item := AcceptanceResult{
			Command:    run.Command,
			Exit:       run.Exit,
			DurationMS: run.Duration.Milliseconds(),
			Stop:       run.Stop,
		}
		if isGoTest(run.Command) {
			current := parseGoTestOutput(string(run.Output), run.Exit)
			item.crash = current.crash
			if current.ok && current.passed+current.failed+current.skipped > 0 {
				item.Passed, item.Failed, item.Skipped = &current.passed, &current.failed, &current.skipped
			}
			if compare {
				item.Baseline = compareBaseline(ctx, home, dir, base, run.Command, current, env, scratchRoot)
			}
		}
		out = append(out, item)
	}
	return out
}

// checkReviewCheckout compares HEAD, staged and working-tree data, and
// untracked names. Summary file-count failures cannot certify cleanliness.
func checkReviewCheckout(ctx context.Context, dir, base string) *bool {
	head, err := gitOut(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return nil
	}
	clean := head == base
	for _, args := range [][]string{
		{"diff", "--name-only", "--no-renames", "-z", base, "--"},
		{"diff", "--cached", "--name-only", "--no-renames", "-z", base, "--"},
		{"ls-files", "--others", "--exclude-standard", "-z"},
	} {
		paths, err := gitExec(ctx, dir, args...)
		if err != nil {
			return nil
		}
		for _, path := range strings.Split(string(paths), "\x00") {
			if path != "" && path != ".cardex-result.md" {
				clean = false
			}
		}
	}
	return &clean
}

func diffFiles(ctx context.Context, dir, base string) []FileChange {
	if strings.TrimSpace(base) == "" || strings.TrimSpace(dir) == "" {
		return []FileChange{}
	}
	text, err := gitExec(ctx, dir, "diff", "--numstat", "-z", "--no-renames", base, "--")
	if err != nil {
		return []FileChange{}
	}
	var files []FileChange
	seen := map[string]bool{}
	for _, line := range strings.Split(string(text), "\x00") {
		parts := strings.SplitN(line, "\t", 3)
		if len(parts) != 3 {
			continue
		}
		path := parts[2]
		if path == "" || path == ".cardex-result.md" || seen[path] {
			continue
		}
		seen[path] = true
		item := FileChange{Path: path}
		if parts[0] == "-" || parts[1] == "-" {
			item.Binary = true
		} else {
			fmt.Sscan(parts[0], &item.Added)
			fmt.Sscan(parts[1], &item.Deleted)
		}
		files = append(files, item)
	}
	others, err := gitExec(ctx, dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err == nil {
		for _, path := range strings.Split(string(others), "\x00") {
			if path == "" || path == ".cardex-result.md" || seen[path] {
				continue
			}
			seen[path] = true
			files = append(files, untrackedChange(dir, path))
		}
	}
	if files == nil {
		return []FileChange{}
	}
	return files
}

func untrackedChange(dir, path string) FileChange {
	item := FileChange{Path: path}
	path = filepath.Join(dir, filepath.FromSlash(path))
	info, err := os.Lstat(path)
	if err != nil {
		return item
	}
	if info.Mode()&os.ModeSymlink != 0 {
		item.Added = 1
		return item
	}
	if !info.Mode().IsRegular() {
		return item
	}
	file, err := os.Open(path)
	if err != nil {
		return item
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 8192)
	probe, _ := reader.Peek(8192)
	if strings.IndexByte(string(probe), 0) >= 0 {
		item.Binary = true
		return item
	}
	pending := false
	for {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			pending = true
			continue
		}
		if len(line) > 0 || pending {
			item.Added++
		}
		if err != nil {
			break
		}
		pending = false
	}
	return item
}

func writeSummary(home string, attempt model.Attempt, sum Summary) error {
	attempt.ID = strings.TrimSpace(attempt.ID)
	if strings.TrimSpace(home) == "" || !safeAttemptID(attempt.ID) {
		return nil
	}
	path := SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// The durable artifact keeps legacy numeric meanings; LoadSummary
	// exposes normalized tiers without rewriting historical evidence.
	tier, err := model.TranslateLegacyTier(sum.Tier)
	if err != nil {
		return err
	}
	expected, err := model.TranslateLegacyTier(model.Tier(sum.Expected.Tier))
	if err != nil {
		return err
	}
	sum.Tier, sum.Expected.Tier, sum.TierConvention = tier, string(expected), model.LegacyTierWire
	body, err := json.MarshalIndent(sum, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return os.WriteFile(path, body, 0o644)
}

func safeAttemptID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, `/\\`)
}

// gitExec is gitOut's body, split so tests can see the command shape stays portable.
func gitExec(ctx context.Context, dir string, args ...string) ([]byte, error) {
	base := []string{"-C", dir}
	env := proc.AcceptanceEnv(os.Environ())
	if proc.ExactGitObjects(ctx) {
		base = append(base, "--no-replace-objects")
		env = proc.GitObjectScopeEnv(env)
	}
	cmd := proc.Git(ctx, append(env, "GIT_TERMINAL_PROMPT=0"), append(base, args...)...)
	out, err := cmd.Output()
	return out, workspace.GitFailure(ctx, dir, args, err, nil)
}
