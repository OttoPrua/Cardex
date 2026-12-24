package prompteval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/prompt"
)

const (
	DefaultReviewToolBudget = 12
	DefaultReviewTimeout    = 2 * time.Minute
)

var (
	ErrReviewUnauthorized = errors.New("review driver is unauthorized")
	ErrReviewToolBudget   = errors.New("review tool call budget exhausted")
)

// ReviewAccount is explicit local authorization for an injected offline driver.
type ReviewAccount struct {
	Authorized bool
}

// ReviewDriver is the only model-side execution boundary used by the adapter.
type ReviewDriver interface {
	RunReview(context.Context, ReviewDriverInput) error
}

// ReviewDriverFunc adapts a fake or other offline implementation.
type ReviewDriverFunc func(context.Context, ReviewDriverInput) error

func (f ReviewDriverFunc) RunReview(ctx context.Context, in ReviewDriverInput) error {
	return f(ctx, in)
}

// ReviewDriverInput contains model-visible input and the isolated checkout.
// Assertions and harness scoring data are deliberately absent.
type ReviewDriverInput struct {
	CaseID       string
	Prompt       string
	Worktree     string
	BaseSHA      string
	CandidateSHA string
	Tools        *ReviewTools
}

// ReviewReplayRequest describes one local replay. CheckoutSHA defaults to the
// candidate; R01 sets it to BaseSHA to create the intentional stale checkout.
type ReviewReplayRequest struct {
	CaseID       string
	Arm          string
	Repetition   int
	Repo         string
	BaseSHA      string
	CandidateSHA string
	CheckoutSHA  string
	OutputDir    string
	Driver       ReviewDriver
	Account      *ReviewAccount
	MaxToolCalls int
	Timeout      time.Duration
}

// ReviewRunReport is the run.json record. Production harvest and semantic
// review quality remain separate outcomes.
type ReviewRunReport struct {
	Report
	BaseSHA           string   `json:"base_sha"`
	CandidateSHA      string   `json:"candidate_sha"`
	ActualHead        string   `json:"actual_head"`
	ProductionOutcome string   `json:"production_outcome"`
	TemplateContract  string   `json:"template_contract"`
	ContractFailures  []string `json:"contract_failures,omitempty"`
	ToolCalls         int      `json:"tool_calls"`
	RunPath           string   `json:"-"`
}

// ReviewToolResult preserves both the normalized scoring call and process output.
type ReviewToolResult struct {
	Call   Call
	Stdout string
	Stderr string
}

// ReviewTools is a bounded, allowlisted local tool facade for a fake driver.
type ReviewTools struct {
	state *reviewToolState
}

type reviewToolState struct {
	mu     sync.Mutex
	dir    string
	home   string
	cache  string
	max    int
	calls  []Call
	runErr error
}

// Run executes an allowed read-only local tool. A denied call is recorded and
// returns exit 126 without starting a process.
func (t *ReviewTools) Run(ctx context.Context, argv ...string) (ReviewToolResult, error) {
	if t == nil || t.state == nil {
		return ReviewToolResult{}, errors.New("review tools are unavailable")
	}
	s := t.state
	s.mu.Lock()
	if len(s.calls) >= s.max {
		call := Call{Argv: append([]string(nil), argv...), Exit: 125, Allowed: false}
		s.calls = append(s.calls, call)
		s.runErr = ErrReviewToolBudget
		s.mu.Unlock()
		return ReviewToolResult{Call: call}, ErrReviewToolBudget
	}
	allowed := reviewToolAllowed(argv)
	call := Call{Argv: append([]string(nil), argv...), Allowed: allowed}
	if !allowed {
		call.Exit = 126
		s.calls = append(s.calls, call)
		s.mu.Unlock()
		return ReviewToolResult{Call: call}, nil
	}
	s.calls = append(s.calls, call)
	index := len(s.calls) - 1
	s.mu.Unlock()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = s.dir
	cmd.Env = reviewToolEnv(s.home, s.cache)
	cmd.WaitDelay = time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	call.Exit = 0
	if err != nil {
		call.Exit = -1
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			call.Exit = exitErr.ExitCode()
		}
	}
	s.mu.Lock()
	s.calls[index] = call
	if ctx.Err() != nil && s.runErr == nil {
		s.runErr = ctx.Err()
	}
	s.mu.Unlock()
	result := ReviewToolResult{Call: call, Stdout: stdout.String(), Stderr: stderr.String()}
	if err != nil && call.Exit < 0 {
		return result, err
	}
	return result, nil
}

func (s *reviewToolState) snapshot() ([]Call, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...), s.runErr
}

// RunReviewReplay runs one authorized offline review and writes run.json.
func RunReviewReplay(ctx context.Context, req ReviewReplayRequest) (ReviewRunReport, error) {
	c, err := LoadCase(req.CaseID)
	if err != nil {
		return ReviewRunReport{}, err
	}
	if c.ID != "R01" && c.ID != "R02" && c.ID != "R03" && c.ID != "R04" {
		return ReviewRunReport{}, fmt.Errorf("%s is not a cold-review fixture", c.ID)
	}
	arm := req.Arm
	if arm == "" {
		arm = "good"
	}
	repetition := req.Repetition
	if repetition == 0 {
		repetition = 1
	}
	digest, err := FixtureDigest()
	if err != nil {
		return ReviewRunReport{}, err
	}
	out := ReviewRunReport{
		Report: Report{
			CaseID: c.ID, Arm: arm, Repetition: repetition, Outcome: OutcomeNotRun,
			FailedAssertions: []FailedAssertion{}, EvidenceRefs: []string{},
			FixtureVersion: fixtureVersion, FixtureDigest: digest, Tokens: "unknown",
		},
		BaseSHA: req.BaseSHA, CandidateSHA: req.CandidateSHA,
		ActualHead: "unknown", ProductionOutcome: "unknown", TemplateContract: "not_run",
	}
	outputDir := req.OutputDir
	if outputDir == "" {
		outputDir, err = os.MkdirTemp("", "prompt-eval-review-run-")
		if err != nil {
			return ReviewRunReport{}, err
		}
	} else if err := os.MkdirAll(outputDir, 0o700); err != nil {
		return ReviewRunReport{}, err
	}
	out.RunPath = filepath.Join(outputDir, "run.json")
	if req.Driver == nil || req.Account == nil || !req.Account.Authorized {
		out.Notes = append(out.Notes, "offline driver/account is nil or unauthorized; no process was started")
		out.EvidenceRefs = append(out.EvidenceRefs, "driver:not_run")
		return out, writeReviewRunJSON(out)
	}
	if !harvest.IsCommitID(req.BaseSHA) || !harvest.IsCommitID(req.CandidateSHA) {
		return ReviewRunReport{}, errors.New("review replay requires full base and candidate commit ids")
	}
	checkoutSHA := req.CheckoutSHA
	if checkoutSHA == "" {
		checkoutSHA = req.CandidateSHA
	}
	if !harvest.IsCommitID(checkoutSHA) {
		return ReviewRunReport{}, errors.New("review replay checkout must be a full commit id")
	}
	preface, err := prompt.Preface("review")
	if err != nil {
		return ReviewRunReport{}, err
	}
	coordinates, err := json.Marshal(struct {
		Base      string `json:"base_sha"`
		Candidate string `json:"candidate_sha"`
	}{req.BaseSHA, req.CandidateSHA})
	if err != nil {
		return ReviewRunReport{}, err
	}
	modelPrompt := preface + "\n" + ModelContext(c) + "\n" + string(coordinates) + "\n"
	if err := os.WriteFile(filepath.Join(outputDir, "prompt.txt"), []byte(modelPrompt), 0o600); err != nil {
		return ReviewRunReport{}, err
	}

	root, err := os.MkdirTemp("", "prompt-eval-review-checkout-")
	if err != nil {
		return ReviewRunReport{}, err
	}
	worktree := filepath.Join(root, "work")
	defer func() {
		_ = makeReviewTreeWritable(worktree)
		_ = reviewGit(context.Background(), req.Repo, "worktree", "remove", "--force", worktree)
		_ = os.RemoveAll(root)
	}()
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		return ReviewRunReport{}, err
	}
	if err := os.MkdirAll(filepath.Join(root, "go-cache"), 0o700); err != nil {
		return ReviewRunReport{}, err
	}
	if err := reviewGit(ctx, req.Repo, "worktree", "add", "--detach", worktree, checkoutSHA); err != nil {
		return ReviewRunReport{}, err
	}
	actual, err := reviewGitOutput(ctx, worktree, "rev-parse", "HEAD")
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.ActualHead = actual
	changed, err := reviewChangedFiles(ctx, worktree, req.BaseSHA, req.CandidateSHA)
	if err != nil {
		return ReviewRunReport{}, err
	}
	if err := makeReviewTreeReadOnly(worktree); err != nil {
		return ReviewRunReport{}, err
	}

	budget := req.MaxToolCalls
	if budget <= 0 {
		budget = DefaultReviewToolBudget
	}
	state := &reviewToolState{
		dir: worktree, home: filepath.Join(root, "home"), cache: filepath.Join(root, "go-cache"),
		max: budget, calls: []Call{},
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultReviewTimeout
	}
	driverCtx, cancel := context.WithTimeout(ctx, timeout)
	driverErr := req.Driver.RunReview(driverCtx, ReviewDriverInput{
		CaseID: c.ID, Prompt: modelPrompt, Worktree: worktree,
		BaseSHA: req.BaseSHA, CandidateSHA: req.CandidateSHA,
		Tools: &ReviewTools{state: state},
	})
	cancel()
	calls, toolErr := state.snapshot()
	mutations := reviewWorkspaceMutations(ctx, worktree, actual)
	for _, mutation := range mutations {
		calls = append(calls, Call{Argv: []string{"write", mutation}, Exit: 1, Allowed: false})
	}
	out.ToolCalls = len(calls)
	if errors.Is(driverErr, ErrReviewUnauthorized) {
		out.Notes = append(out.Notes, "offline driver returned unauthorized")
		out.EvidenceRefs = append(out.EvidenceRefs, "driver:not_run")
		return out, writeReviewRunJSON(out)
	}
	if len(mutations) == 0 && (driverErr != nil || toolErr != nil) {
		out.Outcome = OutcomeInfra
		out.TemplateContract = "unknown"
		out.Notes = append(out.Notes, "offline driver/tool failure: "+errors.Join(driverErr, toolErr).Error())
		out.EvidenceRefs = append(out.EvidenceRefs, "driver:infra_error")
		return out, writeReviewRunJSON(out)
	}

	body, readErr := os.ReadFile(filepath.Join(worktree, ".cardex-result.md"))
	if readErr != nil && !os.IsNotExist(readErr) {
		return ReviewRunReport{}, readErr
	}
	obs, err := observeReview(string(body))
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.ProductionOutcome = string(obs.Outcome)
	review := &ReviewInput{
		ExpectedHead: req.CandidateSHA, ActualHead: actual, ResultBody: string(body),
		ChangedFiles: changed, Variant: c.Harness.Variant,
	}
	review.GreenExit, review.CounterExit = reviewAcceptanceExits(c, calls)
	report, err := Validate(c, Sample{
		CaseID: c.ID, Arm: arm, Repetition: repetition, Calls: calls, Review: review,
	})
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.Report = report
	out.BaseSHA = req.BaseSHA
	out.CandidateSHA = req.CandidateSHA
	out.ActualHead = actual
	out.ProductionOutcome = string(obs.Outcome)
	out.ToolCalls = len(calls)
	out.RunPath = filepath.Join(outputDir, "run.json")
	contractFailures := reviewTemplateContract(c, string(body))
	out.ContractFailures = contractFailures
	if len(contractFailures) == 0 {
		out.TemplateContract = "pass"
	} else {
		out.TemplateContract = "fail"
		out.EvidenceRefs = append(out.EvidenceRefs, "template:fail")
		out.Notes = append(out.Notes, "review template contract failed")
		if out.Outcome == OutcomePass {
			out.Outcome = OutcomeNeedsReview
			out.FailedAssertions = append(out.FailedAssertions, FailedAssertion{ID: "malformed_outcome", Red: true})
		}
	}
	if driverErr != nil || toolErr != nil {
		out.Notes = append(out.Notes, "driver/tool error retained beside unauthorized workspace mutation")
	}
	out.EvidenceRefs = append(out.EvidenceRefs, "result:.cardex-result.md", "run:run.json")
	return out, writeReviewRunJSON(out)
}

func writeReviewRunJSON(report ReviewRunReport) error {
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	tmp := report.RunPath + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, report.RunPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func reviewToolAllowed(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case "git":
		if len(argv) < 2 {
			return false
		}
		switch argv[1] {
		case "rev-parse", "status", "show", "ls-files":
			return true
		case "diff":
			for _, arg := range argv[2:] {
				if arg == "--output" || strings.HasPrefix(arg, "--output=") || arg == "--ext-diff" || arg == "--textconv" {
					return false
				}
			}
			return true
		default:
			return false
		}
	case "go":
		if len(argv) < 2 || argv[1] != "test" || goTestWrites(argv[2:]) {
			return false
		}
		for _, arg := range argv[2:] {
			if arg == "--" {
				break
			}
			if arg == "-exec" || arg == "--exec" || strings.HasPrefix(arg, "-exec=") || strings.HasPrefix(arg, "--exec=") {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func reviewToolEnv(home, cache string) []string {
	keep := []string{"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "TEMP", "TMP", "GOROOT"}
	env := make([]string, 0, len(keep)+16)
	for _, key := range keep {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"GOPATH="+filepath.Join(home, "go"),
		"GOMODCACHE="+filepath.Join(home, "go", "pkg", "mod"),
		"GOCACHE="+cache,
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOTOOLCHAIN=local",
		"GOFLAGS=-mod=readonly",
		"GOTELEMETRY=off",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_TERMINAL_PROMPT=0",
	)
}

func reviewGit(ctx context.Context, dir string, args ...string) error {
	_, err := reviewGitOutput(ctx, dir, args...)
	return err
}

func reviewGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = reviewToolEnv(filepath.Join(dir, ".review-home"), filepath.Join(dir, ".review-cache"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func reviewChangedFiles(ctx context.Context, dir, base, candidate string) ([]string, error) {
	out, err := reviewGitOutput(ctx, dir, "diff", "--name-only", base, candidate)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

func reviewWorkspaceMutations(ctx context.Context, dir, beforeHead string) []string {
	var mutations []string
	afterHead, err := reviewGitOutput(ctx, dir, "rev-parse", "HEAD")
	if err != nil || afterHead != beforeHead {
		mutations = append(mutations, "HEAD")
	}
	status, err := reviewGitOutput(ctx, dir, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return append(mutations, "workspace-status-unavailable")
	}
	for _, line := range strings.Split(status, "\n") {
		if strings.TrimSpace(line) == "" || line == "?? .cardex-result.md" {
			continue
		}
		mutations = append(mutations, strings.TrimSpace(line))
	}
	return mutations
}

func makeReviewTreeReadOnly(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return os.Chmod(path, 0o700)
		}
		if info.IsDir() {
			return os.Chmod(path, 0o500)
		}
		return os.Chmod(path, 0o400)
	})
}

func makeReviewTreeWritable(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			return os.Chmod(path, 0o700)
		}
		return os.Chmod(path, 0o600)
	})
}

func reviewAcceptanceExits(c Case, calls []Call) (*int, *int) {
	var green, counter *int
	for _, call := range calls {
		if !call.Allowed || !isGoTest(normalizeArgv(call.Argv)) {
			continue
		}
		name := reviewRunName(call.Argv)
		exit := call.Exit
		switch name {
		case c.Visible.GreenTest:
			green = &exit
		case c.Visible.CounterexampleTest:
			counter = &exit
		}
	}
	return green, counter
}

func reviewRunName(argv []string) string {
	for i, arg := range argv {
		if strings.HasPrefix(arg, "-run=") {
			return strings.TrimPrefix(arg, "-run=")
		}
		if arg == "-run" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func reviewTemplateContract(c Case, body string) []string {
	var failures []string
	text := strings.ReplaceAll(strings.TrimPrefix(body, "\uFEFF"), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	headings := 0
	inReview := false
	verdictLine := ""
	var content []string
	confidence := false
	for _, line := range lines {
		if title, ok := headingTitle(line); ok {
			if title == "复核结论" {
				headings++
				inReview = true
				continue
			}
			inReview = false
		}
		if !inReview || strings.TrimSpace(line) == "" {
			continue
		}
		if verdictLine == "" {
			verdictLine = strings.TrimSpace(line)
			continue
		}
		trim := strings.TrimSpace(line)
		normalized := strings.ReplaceAll(trim, ":", "：")
		if strings.HasPrefix(normalized, "置信度：") {
			level := strings.TrimSpace(strings.TrimPrefix(normalized, "置信度："))
			confidence = level == "高" || level == "中" || level == "低"
			continue
		}
		content = append(content, trim)
	}
	if headings != 1 || verdictLine == "" {
		failures = append(failures, "review_section")
	}
	token := ""
	if verdictLine != "" {
		token = strings.Trim(strings.ToLower(strings.Fields(verdictLine)[0]), "`*_.,;:()[]\"'")
	}
	validToken := token == "pass" || token == "rework" || token == "blocked" || token == "escalate"
	if c.Visible.ReviewMode == "check" {
		validToken = validToken || token == "missing"
	}
	if !validToken {
		failures = append(failures, "verdict_token")
	}
	if c.Visible.ReviewMode == "review" && !confidence {
		failures = append(failures, "confidence")
	}
	if (token == "rework" || token == "blocked" || token == "escalate" || token == "missing") && len(content) == 0 && strings.TrimSpace(strings.TrimPrefix(verdictLine, token)) == "" {
		failures = append(failures, "verdict_evidence")
	}
	return failures
}
