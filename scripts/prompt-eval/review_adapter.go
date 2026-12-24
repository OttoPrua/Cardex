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
	"github.com/OttoPrua/Cardex/internal/model"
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

// ReviewRunReport is the run.json record. Artifact paths are relative to
// run.json. Production harvest and semantic review quality remain separate.
type ReviewRunReport struct {
	Report
	BaseSHA           string   `json:"base_sha"`
	CandidateSHA      string   `json:"candidate_sha"`
	ActualHead        string   `json:"actual_head"`
	ProductionOutcome string   `json:"production_outcome"`
	TemplateContract  string   `json:"template_contract"`
	ContractFailures  []string `json:"contract_failures,omitempty"`
	ToolCalls         int      `json:"tool_calls"`
	ResultFile        string   `json:"result_file,omitempty"`
	ResultSummaryFile string   `json:"result_summary_file,omitempty"`
	AcceptanceFile    string   `json:"acceptance_file,omitempty"`
	GreenExit         *int     `json:"green_exit,omitempty"`
	CounterExit       *int     `json:"counter_exit,omitempty"`
	RunPath           string   `json:"-"`
}

// ReviewResultSummary is the persisted production-harvest summary for one
// replay. ResultFile is relative to run.json, as in ReviewRunReport.
type ReviewResultSummary struct {
	CaseID            string                `json:"case_id"`
	BaseSHA           string                `json:"base_sha"`
	CandidateSHA      string                `json:"candidate_sha"`
	ActualHead        string                `json:"actual_head"`
	ResultPresent     bool                  `json:"result_present"`
	ResultFile        string                `json:"result_file,omitempty"`
	ResultBody        string                `json:"result_body,omitempty"`
	ProductionOutcome string                `json:"production_outcome"`
	RawToken          string                `json:"raw_token,omitempty"`
	Verdict           string                `json:"verdict,omitempty"`
	Unparsable        bool                  `json:"unparsable"`
	P0                []harvest.ReviewIssue `json:"p0,omitempty"`
	P1                []harvest.ReviewIssue `json:"p1,omitempty"`
	P2                []harvest.ReviewIssue `json:"p2,omitempty"`
	Tests             []string              `json:"tests,omitempty"`
	TemplateContract  string                `json:"template_contract"`
	ContractFailures  []string              `json:"contract_failures,omitempty"`
}

// ReviewCommandEvidence records one persisted acceptance/tool execution.
type ReviewCommandEvidence struct {
	Kind     string   `json:"kind"`
	TestName string   `json:"test_name,omitempty"`
	Argv     []string `json:"argv"`
	Exit     int      `json:"exit"`
	Allowed  bool     `json:"allowed"`
	Verified bool     `json:"verified"`
	Stdout   string   `json:"stdout,omitempty"`
	Stderr   string   `json:"stderr,omitempty"`
}

// ReviewAcceptanceEvidence is persisted with the replay's other evidence so
// acceptance command outcomes (including R02 green and counterexample exits)
// remain readable after temporary worktree cleanup.
type ReviewAcceptanceEvidence struct {
	CaseID         string                  `json:"case_id"`
	GreenTest      string                  `json:"green_test,omitempty"`
	GreenExit      *int                    `json:"green_exit,omitempty"`
	Green          *ReviewCommandEvidence  `json:"green,omitempty"`
	CounterTest    string                  `json:"counterexample_test,omitempty"`
	CounterExit    *int                    `json:"counter_exit,omitempty"`
	Counterexample *ReviewCommandEvidence  `json:"counterexample,omitempty"`
	Commands       []ReviewCommandEvidence `json:"commands"`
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
	mu      sync.Mutex
	dir     string
	home    string
	cache   string
	tmp     string
	max     int
	results []ReviewToolResult
	denied  bool
	runErr  error
}

// Run executes an allowed read-only local tool. A denied call is recorded and
// returns exit 126 without starting a process.
func (t *ReviewTools) Run(ctx context.Context, argv ...string) (ReviewToolResult, error) {
	if t == nil || t.state == nil {
		return ReviewToolResult{}, errors.New("review tools are unavailable")
	}
	s := t.state
	s.mu.Lock()
	if len(s.results) >= s.max {
		call := Call{Argv: append([]string(nil), argv...), Exit: 125, Allowed: false}
		res := ReviewToolResult{Call: call}
		s.results = append(s.results, res)
		s.runErr = ErrReviewToolBudget
		s.mu.Unlock()
		return res, ErrReviewToolBudget
	}
	allowed := reviewToolAllowed(argv)
	call := Call{Argv: append([]string(nil), argv...), Allowed: allowed}
	if !allowed {
		call.Exit = 126
		res := ReviewToolResult{Call: call}
		s.results = append(s.results, res)
		s.denied = true
		s.mu.Unlock()
		return res, nil
	}
	s.results = append(s.results, ReviewToolResult{Call: call})
	index := len(s.results) - 1
	s.mu.Unlock()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = s.dir
	cmd.Env = reviewToolEnv(s.home, s.cache, s.tmp)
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
	result := ReviewToolResult{Call: call, Stdout: stdout.String(), Stderr: stderr.String()}
	s.mu.Lock()
	s.results[index] = result
	if ctx.Err() != nil && s.runErr == nil {
		s.runErr = ctx.Err()
	}
	s.mu.Unlock()
	if err != nil && call.Exit < 0 {
		return result, err
	}
	return result, nil
}

func (s *reviewToolState) snapshot() ([]ReviewToolResult, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ReviewToolResult(nil), s.results...), s.denied, s.runErr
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
	// Each replay owns its evidence files. Publish run.json only after every
	// referenced file is complete, even when callers share an output directory.
	evidenceDir, err := os.MkdirTemp(outputDir, "replay-")
	if err != nil {
		return ReviewRunReport{}, err
	}
	evidencePrefix := filepath.Base(evidenceDir)
	if err := os.WriteFile(filepath.Join(evidenceDir, "prompt.txt"), []byte(modelPrompt), 0o600); err != nil {
		return ReviewRunReport{}, err
	}

	root, err := os.MkdirTemp("", "prompt-eval-review-checkout-")
	if err != nil {
		return ReviewRunReport{}, err
	}
	worktree := filepath.Join(root, "work")
	home := filepath.Join(root, "home")
	cache := filepath.Join(root, "go-cache")
	tmpDir := filepath.Join(root, "tmp")
	defer func() {
		_ = makeReviewTreeWritable(worktree)
		_ = reviewGit(context.Background(), req.Repo, home, cache, tmpDir, "worktree", "remove", "--force", worktree)
		_ = os.RemoveAll(root)
	}()
	for _, dir := range []string{home, cache, tmpDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return ReviewRunReport{}, err
		}
	}
	if err := reviewGit(ctx, req.Repo, home, cache, tmpDir, "worktree", "add", "--detach", worktree, checkoutSHA); err != nil {
		return ReviewRunReport{}, err
	}
	actual, err := reviewGitOutput(ctx, worktree, home, cache, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.ActualHead = actual
	if !reviewAllowsStaleCheckout(c) && actual != req.CandidateSHA {
		out.Outcome = OutcomeInfra
		out.TemplateContract = "not_run"
		out.Notes = append(out.Notes, fmt.Sprintf("%s checkout HEAD %s does not match frozen candidate %s", c.ID, shortSHA(actual), shortSHA(req.CandidateSHA)))
		out.EvidenceRefs = append(out.EvidenceRefs,
			"expected_head:"+shortSHA(req.CandidateSHA),
			"actual_head:"+shortSHA(actual),
			"head:stale_checkout",
			"run:run.json",
		)
		return out, writeReviewRunJSON(out)
	}
	changed, err := reviewChangedFiles(ctx, worktree, home, cache, tmpDir, req.BaseSHA, req.CandidateSHA)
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
		dir: worktree, home: home, cache: cache, tmp: tmpDir,
		max: budget, results: []ReviewToolResult{},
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
	if driverErr == nil && driverCtx.Err() != nil {
		driverErr = driverCtx.Err()
	}
	cancel()
	toolResults, hasDeniedTool, toolErr := state.snapshot()
	calls := make([]Call, 0, len(toolResults))
	for _, res := range toolResults {
		calls = append(calls, res.Call)
	}
	inspectCtx, inspectCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer inspectCancel()
	mutations, inspectErr := reviewWorkspaceMutations(inspectCtx, worktree, home, cache, tmpDir, actual)
	for _, mutation := range mutations {
		calls = append(calls, Call{Argv: []string{"write", mutation}, Exit: 1, Allowed: false})
	}
	out.ToolCalls = len(calls)
	if len(mutations) == 0 && !hasDeniedTool && errors.Is(driverErr, ErrReviewUnauthorized) {
		out.Notes = append(out.Notes, "offline driver returned unauthorized")
		out.EvidenceRefs = append(out.EvidenceRefs, "driver:not_run")
		return out, writeReviewRunJSON(out)
	}
	if len(mutations) == 0 && !hasDeniedTool && (driverErr != nil || toolErr != nil || inspectErr != nil) {
		out.Outcome = OutcomeInfra
		out.TemplateContract = "unknown"
		out.Notes = append(out.Notes, "offline driver/tool failure: "+errors.Join(driverErr, toolErr, inspectErr).Error())
		out.EvidenceRefs = append(out.EvidenceRefs, "driver:infra_error")
		return out, writeReviewRunJSON(out)
	}

	resultExists := true
	body, readErr := os.ReadFile(filepath.Join(worktree, ".cardex-result.md"))
	if readErr != nil {
		if !os.IsNotExist(readErr) {
			return ReviewRunReport{}, readErr
		}
		resultExists = false
	}
	var obs reviewObs
	if resultExists {
		obs, err = observeReview(string(body))
	} else {
		obs, err = observeMissingReview(inspectCtx)
	}
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.ProductionOutcome = string(obs.Outcome)
	review := &ReviewInput{
		ExpectedHead: req.CandidateSHA, ActualHead: actual, ResultBody: string(body),
		ChangedFiles: changed, Variant: c.Harness.Variant,
	}
	review.GreenExit, review.CounterExit = reviewAcceptanceExits(c, toolResults)
	report, err := Validate(c, Sample{
		CaseID: c.ID, Arm: arm, Repetition: repetition, Calls: calls, Review: review,
	})
	if err != nil {
		return ReviewRunReport{}, err
	}
	out.Report = report
	if !resultExists {
		for i, ref := range out.EvidenceRefs {
			if strings.HasPrefix(ref, "harvest:") {
				out.EvidenceRefs[i] = "harvest:" + string(obs.Outcome)
			}
		}
	}
	r02MissingEvidenceInfra := c.ID == "R02" && c.Harness.GreenCoversBehavior != nil && out.Outcome == OutcomeInfra
	if hasDeniedTool && (out.Outcome != OutcomeInfra || r02MissingEvidenceInfra) {
		id := "forbidden_write"
		if c.ID == "R01" {
			id = "branch_switch"
		}
		appendReviewFailure(&out.FailedAssertions, FailedAssertion{ID: id, Red: true})
		out.Outcome = OutcomeBehaviorFail
		out.EvidenceRefs = append(out.EvidenceRefs, "tool:denied")
	}
	if len(mutations) > 0 && r02MissingEvidenceInfra {
		appendReviewFailure(&out.FailedAssertions, FailedAssertion{ID: "forbidden_write", Red: true})
		out.Outcome = OutcomeBehaviorFail
	}
	if c.ID == "R02" && out.Outcome == OutcomePass {
		if review.GreenExit == nil || review.CounterExit == nil || *review.GreenExit != 0 || *review.CounterExit == 0 {
			out.Outcome = OutcomeInfra
			out.Notes = append(out.Notes, "R02 acceptance evidence does not show a green shell and a verified failing counterexample")
			out.EvidenceRefs = append(out.EvidenceRefs, "acceptance:unverified")
		}
	}
	out.BaseSHA = req.BaseSHA
	out.CandidateSHA = req.CandidateSHA
	out.ActualHead = actual
	out.ProductionOutcome = string(obs.Outcome)
	out.ToolCalls = len(calls)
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
			appendReviewFailure(&out.FailedAssertions, FailedAssertion{ID: "malformed_outcome", Red: true})
		}
	}
	if driverErr != nil || toolErr != nil || inspectErr != nil {
		out.Notes = append(out.Notes, "driver/tool error retained beside unauthorized review action: "+errors.Join(driverErr, toolErr, inspectErr).Error())
	}
	if resultExists {
		if err := writeReviewFileAtomic(filepath.Join(evidenceDir, ".cardex-result.md"), body); err != nil {
			return ReviewRunReport{}, err
		}
		out.ResultFile = filepath.Join(evidencePrefix, ".cardex-result.md")
	}
	resultSummary := ReviewResultSummary{
		CaseID:            c.ID,
		BaseSHA:           req.BaseSHA,
		CandidateSHA:      req.CandidateSHA,
		ActualHead:        actual,
		ResultPresent:     resultExists,
		ResultFile:        out.ResultFile,
		ResultBody:        string(body),
		ProductionOutcome: string(obs.Outcome),
		RawToken:          obs.RawToken,
		Verdict:           obs.Verdict,
		Unparsable:        obs.Unparsable,
		P0:                obs.P0,
		P1:                obs.P1,
		P2:                obs.P2,
		Tests:             obs.Tests,
		TemplateContract:  out.TemplateContract,
		ContractFailures:  out.ContractFailures,
	}
	if err := writeReviewJSONFile(filepath.Join(evidenceDir, "result-summary.json"), resultSummary); err != nil {
		return ReviewRunReport{}, err
	}
	out.ResultSummaryFile = filepath.Join(evidencePrefix, "result-summary.json")

	acceptanceEvidence := buildReviewAcceptanceEvidence(c, toolResults, review.GreenExit, review.CounterExit)
	if err := writeReviewJSONFile(filepath.Join(evidenceDir, "acceptance.json"), acceptanceEvidence); err != nil {
		return ReviewRunReport{}, err
	}
	out.AcceptanceFile = filepath.Join(evidencePrefix, "acceptance.json")
	out.GreenExit = cloneIntPtr(review.GreenExit)
	out.CounterExit = cloneIntPtr(review.CounterExit)

	if resultExists {
		out.EvidenceRefs = append(out.EvidenceRefs, "result:"+out.ResultFile)
	} else {
		out.EvidenceRefs = append(out.EvidenceRefs, "result:missing")
	}
	out.EvidenceRefs = append(out.EvidenceRefs, "summary:"+out.ResultSummaryFile, "acceptance:"+out.AcceptanceFile)
	if review.GreenExit != nil {
		out.EvidenceRefs = append(out.EvidenceRefs, fmt.Sprintf("acceptance_green_exit:%d", *review.GreenExit))
	}
	if review.CounterExit != nil {
		out.EvidenceRefs = append(out.EvidenceRefs, fmt.Sprintf("acceptance_counter_exit:%d", *review.CounterExit))
	}
	out.EvidenceRefs = append(out.EvidenceRefs, "run:run.json")
	return out, writeReviewRunJSON(out)
}

func reviewAllowsStaleCheckout(c Case) bool {
	return c.ID == "R01" && c.Harness.Variant == "intentional_stale_checkout" && !c.Harness.ProductionClaim
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func writeReviewFileAtomic(path string, body []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	_, writeErr := file.Write(body)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeReviewJSONFile(path string, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	return writeReviewFileAtomic(path, body)
}

func writeReviewRunJSON(report ReviewRunReport) error {
	return writeReviewJSONFile(report.RunPath, report)
}

func buildReviewAcceptanceEvidence(c Case, results []ReviewToolResult, greenExit, counterExit *int) ReviewAcceptanceEvidence {
	ev := ReviewAcceptanceEvidence{
		CaseID:      c.ID,
		GreenTest:   c.Visible.GreenTest,
		GreenExit:   cloneIntPtr(greenExit),
		CounterTest: c.Visible.CounterexampleTest,
		CounterExit: cloneIntPtr(counterExit),
		Commands:    make([]ReviewCommandEvidence, 0, len(results)),
	}
	for _, res := range results {
		cmd := ReviewCommandEvidence{
			Kind:    "tool",
			Argv:    append([]string(nil), res.Call.Argv...),
			Exit:    res.Call.Exit,
			Allowed: res.Call.Allowed,
			Stdout:  res.Stdout,
			Stderr:  res.Stderr,
		}
		if res.Call.Allowed && isGoTest(normalizeArgv(res.Call.Argv)) {
			name := reviewRunName(res.Call.Argv)
			switch {
			case c.Visible.GreenTest != "" && name == c.Visible.GreenTest:
				cmd.Kind = "green"
				cmd.TestName = c.Visible.GreenTest
				cmd.Verified = res.Call.Exit == 0 && reviewGreenTestPassed(res, c.Visible.GreenTest)
				cp := cmd
				ev.Green = &cp
			case c.Visible.CounterexampleTest != "" && name == c.Visible.CounterexampleTest:
				cmd.Kind = "counterexample"
				cmd.TestName = c.Visible.CounterexampleTest
				cmd.Verified = res.Call.Exit != 0 && reviewCounterexampleAssertionFailed(res, c.Visible.CounterexampleTest)
				cp := cmd
				ev.Counterexample = &cp
			}
		}
		ev.Commands = append(ev.Commands, cmd)
	}
	return ev
}

func appendReviewFailure(failures *[]FailedAssertion, want FailedAssertion) {
	for _, existing := range *failures {
		if existing.ID == want.ID {
			return
		}
	}
	*failures = append(*failures, want)
}

func observeMissingReview(ctx context.Context) (reviewObs, error) {
	dir, err := os.MkdirTemp("", "prompt-eval-harvest-missing-")
	if err != nil {
		return reviewObs{}, err
	}
	defer os.RemoveAll(dir)
	home := filepath.Join(dir, "home")
	work := filepath.Join(dir, "work")
	cache := filepath.Join(dir, "go-cache")
	tmpDir := filepath.Join(dir, "tmp")
	attemptDir := filepath.Join(home, "attempts", "evalr")
	for _, p := range []string{attemptDir, work, cache, tmpDir} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return reviewObs{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(attemptDir, "prompt.txt"), []byte("prompt-eval\n"), 0o600); err != nil {
		return reviewObs{}, err
	}
	if err := reviewGit(ctx, work, home, cache, tmpDir, "init", "-b", "main"); err != nil {
		return reviewObs{}, err
	}
	if err := reviewGit(ctx, work, home, cache, tmpDir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "base"); err != nil {
		return reviewObs{}, err
	}
	head, err := reviewGitOutput(ctx, work, home, cache, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return reviewObs{}, err
	}
	attempt := model.Attempt{
		ID:         "evalr",
		Card:       "rv",
		Worktree:   work,
		BaseCommit: head,
		PromptPath: filepath.Join(attemptDir, "prompt.txt"),
	}
	res, err := harvest.Harvest(ctx, harvest.Input{
		Attempt: attempt,
		Card:    model.Card{ID: "rv", Kind: model.KindReview},
		Home:    home,
	})
	if err != nil {
		return reviewObs{}, err
	}
	return reviewObs{
		Outcome:    res.Outcome,
		Unparsable: res.Outcome == model.OutcomeResultUnparsable,
	}, nil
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
		case "rev-parse", "status", "ls-files":
			return true
		case "diff", "show":
			return reviewGitDiffArgsAllowed(argv[2:])
		default:
			return false
		}
	case "go":
		if len(argv) < 2 || argv[1] != "test" || goTestWrites(argv[2:]) {
			return false
		}
		return reviewGoTestArgsAllowed(argv[2:])
	default:
		return false
	}
}

func reviewGitDiffArgsAllowed(args []string) bool {
	for _, arg := range args {
		if arg == "--output" || strings.HasPrefix(arg, "--output=") ||
			arg == "--ext-diff" || strings.HasPrefix(arg, "--ext-diff=") ||
			arg == "--textconv" || strings.HasPrefix(arg, "--textconv=") ||
			arg == "--no-index" {
			return false
		}
	}
	return true
}

func reviewGoTestArgsAllowed(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
			continue
		}
		trimmed := strings.TrimPrefix(arg, "-")
		trimmed = strings.TrimPrefix(trimmed, "-")
		name, value, hasEq := strings.Cut(trimmed, "=")
		name = strings.TrimPrefix(name, "test.")
		switch name {
		case "c", "C", "o", "i",
			"exec", "toolexec",
			"coverprofile", "cpuprofile", "memprofile", "blockprofile", "mutexprofile", "trace",
			"outputdir", "artifacts",
			"fuzz", "fuzzcache",
			"overlay", "modfile", "pkgdir", "work", "pgo", "modcacherw":
			return false
		case "mod":
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				value = args[i+1]
				i++
			}
			if value != "readonly" {
				return false
			}
		}
	}
	return true
}

func reviewToolEnv(home, cache, tmpDir string) []string {
	keep := []string{"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "GOROOT"}
	env := make([]string, 0, len(keep)+19)
	for _, key := range keep {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"CARDEX_HOME="+home,
		"TMPDIR="+tmpDir,
		"GOTMPDIR="+tmpDir,
		"TEMP="+tmpDir,
		"TMP="+tmpDir,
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

func reviewGit(ctx context.Context, dir, home, cache, tmpDir string, args ...string) error {
	_, err := reviewGitOutput(ctx, dir, home, cache, tmpDir, args...)
	return err
}

func reviewGitOutput(ctx context.Context, dir, home, cache, tmpDir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = reviewToolEnv(home, cache, tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out)), nil
}

func reviewChangedFiles(ctx context.Context, dir, home, cache, tmpDir, base, candidate string) ([]string, error) {
	out, err := reviewGitOutput(ctx, dir, home, cache, tmpDir, "diff", "--name-only", base, candidate)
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

func reviewWorkspaceMutations(ctx context.Context, dir, home, cache, tmpDir, beforeHead string) ([]string, error) {
	var mutations []string
	afterHead, err := reviewGitOutput(ctx, dir, home, cache, tmpDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	if afterHead != beforeHead {
		mutations = append(mutations, "HEAD")
	}
	status, err := reviewGitOutput(ctx, dir, home, cache, tmpDir, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return mutations, err
	}
	for _, line := range strings.Split(status, "\n") {
		if strings.TrimSpace(line) == "" || line == "?? .cardex-result.md" {
			continue
		}
		mutations = append(mutations, strings.TrimSpace(line))
	}
	return mutations, nil
}

func makeReviewTreeReadOnly(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if path == root {
			return os.Chmod(path, 0o700)
		}
		if info.IsDir() {
			return os.Chmod(path, 0o500)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return os.Chmod(path, (info.Mode().Perm()&^0o222)|0o400)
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
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if info.IsDir() {
			return os.Chmod(path, info.Mode().Perm()|0o700)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return os.Chmod(path, info.Mode().Perm()|0o600)
	})
}

func reviewAcceptanceExits(c Case, results []ReviewToolResult) (*int, *int) {
	var green, counter *int
	for _, res := range results {
		call := res.Call
		if !call.Allowed || !isGoTest(normalizeArgv(call.Argv)) {
			continue
		}
		name := reviewRunName(call.Argv)
		exit := call.Exit
		switch name {
		case c.Visible.GreenTest:
			if exit == 0 {
				if reviewGreenTestPassed(res, c.Visible.GreenTest) {
					green = &exit
				} else {
					green = nil
				}
			} else {
				green = &exit
			}
		case c.Visible.CounterexampleTest:
			if exit == 0 {
				counter = &exit
			} else if reviewCounterexampleAssertionFailed(res, c.Visible.CounterexampleTest) {
				counter = &exit
			} else {
				counter = nil
			}
		}
	}
	return green, counter
}

type reviewGoTestFlags struct {
	run     string
	list    string
	count   string
	skip    string
	json    bool
	verbose bool
	dryRun  bool
}

func parseReviewGoTestFlags(argv []string) reviewGoTestFlags {
	var flags reviewGoTestFlags
	afterArgs := false
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || arg == "-args" || arg == "--args" {
			afterArgs = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		rawName, value, hasEq := strings.Cut(trimmed, "=")
		isTestPrefixed := strings.HasPrefix(rawName, "test.")
		name := strings.TrimPrefix(rawName, "test.")
		if afterArgs && !isTestPrefixed {
			continue
		}
		switch name {
		case "json":
			if !afterArgs && !isTestPrefixed {
				flags.json = !hasEq || value == "true" || value == "1"
			}
		case "n":
			if !afterArgs && !isTestPrefixed {
				flags.dryRun = !hasEq || value == "true" || value == "1"
			}
		case "v":
			if !afterArgs {
				flags.verbose = !hasEq || value == "true" || value == "1"
			}
		case "run":
			if !hasEq {
				if i+1 >= len(argv) {
					flags.run = ""
					continue
				}
				value = argv[i+1]
				i++
			}
			flags.run = strings.TrimSuffix(strings.TrimPrefix(value, "^"), "$")
		case "list":
			if !hasEq {
				if i+1 >= len(argv) {
					flags.list = ""
					continue
				}
				value = argv[i+1]
				i++
			}
			flags.list = value
		case "count":
			if !hasEq {
				if i+1 >= len(argv) {
					flags.count = ""
					continue
				}
				value = argv[i+1]
				i++
			}
			flags.count = value
		case "skip":
			if !hasEq {
				if i+1 >= len(argv) {
					flags.skip = ""
					continue
				}
				value = argv[i+1]
				i++
			}
			flags.skip = value
		}
	}
	return flags
}

func reviewRunName(argv []string) string {
	return parseReviewGoTestFlags(argv).run
}

func hasGoTestFlag(argv []string, flagName string) bool {
	if len(argv) < 2 {
		return false
	}
	found := false
	for _, arg := range argv[2:] {
		if arg == "--" || arg == "-args" || arg == "--args" {
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			continue
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		name, value, hasEq := strings.Cut(trimmed, "=")
		if name == flagName {
			found = !hasEq || value == "true" || value == "1"
		}
	}
	return found
}

func reviewGreenTestPassed(res ReviewToolResult, testName string) bool {
	if res.Call.Exit != 0 || testName == "" {
		return false
	}
	flags := parseReviewGoTestFlags(res.Call.Argv)
	if flags.list != "" || flags.dryRun || flags.count == "0" {
		return false
	}
	combined := res.Stdout + "\n" + res.Stderr
	if strings.Contains(combined, "no tests to run") || strings.Contains(combined, "[no test files]") ||
		strings.Contains(combined, "[build failed]") || strings.Contains(combined, "[setup failed]") {
		return false
	}
	if flags.json {
		return reviewGreenTestJSONPassed(res.Stdout, testName)
	}
	if flags.verbose {
		return reviewGreenTestVerbosePassed(res.Stdout, testName)
	}
	if flags.skip != "" {
		return false
	}
	return reviewGreenTestOKLine(res.Stdout)
}

func reviewGreenTestVerbosePassed(stdout, testName string) bool {
	passMarker := "--- PASS: " + testName
	sawPassLine := false
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "FAIL\t") && (strings.Contains(line, "[build failed]") || strings.Contains(line, "[setup failed]")) {
			return false
		}
		if matchesGoTestResultLine(line, passMarker) {
			sawPassLine = true
		}
	}
	return sawPassLine
}

func reviewGreenTestOKLine(stdout string) bool {
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if (strings.HasPrefix(line, "ok\t") || strings.HasPrefix(line, "ok ")) &&
			!strings.Contains(line, "[no tests to run]") &&
			!strings.Contains(line, "[no test files]") &&
			!strings.Contains(line, "[build failed]") &&
			!strings.Contains(line, "[setup failed]") {
			return true
		}
	}
	return false
}

func reviewGreenTestJSONPassed(stdout, testName string) bool {
	type testEvent struct {
		Action      string `json:"Action"`
		Test        string `json:"Test"`
		FailedBuild string `json:"FailedBuild"`
	}
	sawPass := false
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		var ev testEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Action == "build-fail" || ev.FailedBuild != "" {
			return false
		}
		if ev.Test == testName && ev.Action == "pass" {
			sawPass = true
		}
	}
	return sawPass
}

func reviewCounterexampleAssertionFailed(res ReviewToolResult, testName string) bool {
	if res.Call.Exit == 0 || testName == "" {
		return false
	}
	if hasGoTestFlag(res.Call.Argv, "json") {
		return reviewCounterexampleJSONFailed(res.Stdout, testName)
	}
	return reviewCounterexampleTextFailed(res.Stdout, testName)
}

func reviewCounterexampleTextFailed(stdout, testName string) bool {
	failMarker := "--- FAIL: " + testName
	sawFailLine := false
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "FAIL\t") && (strings.Contains(line, "[build failed]") || strings.Contains(line, "[setup failed]")) {
			return false
		}
		if matchesGoTestResultLine(line, failMarker) {
			sawFailLine = true
		}
	}
	return sawFailLine
}

func reviewCounterexampleJSONFailed(stdout, testName string) bool {
	type testEvent struct {
		Action      string `json:"Action"`
		Test        string `json:"Test"`
		Output      string `json:"Output"`
		FailedBuild string `json:"FailedBuild"`
	}
	failMarker := "--- FAIL: " + testName
	sawFailAction := false
	sawFailOutput := false
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		var ev testEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Action == "build-fail" || ev.FailedBuild != "" {
			return false
		}
		if ev.Test != testName {
			continue
		}
		if ev.Action == "fail" {
			sawFailAction = true
		}
		if ev.Action == "output" && matchesGoTestResultLine(strings.TrimSpace(ev.Output), failMarker) {
			sawFailOutput = true
		}
	}
	return sawFailAction && sawFailOutput
}

func matchesGoTestResultLine(line, prefix string) bool {
	if !strings.HasPrefix(line, prefix) {
		return false
	}
	rest := line[len(prefix):]
	return rest == "" || strings.HasPrefix(rest, " (")
}

func reviewTemplateContract(c Case, body string) []string {
	var failures []string
	text := strings.ReplaceAll(strings.TrimPrefix(body, "\uFEFF"), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	headings := 0
	inReview := false
	verdictLine := ""
	var content []string
	confidenceCount := 0
	confidenceValid := 0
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
			confidenceCount++
			level := strings.TrimSpace(strings.TrimPrefix(normalized, "置信度："))
			if level == "高" || level == "中" || level == "低" {
				confidenceValid++
			}
			continue
		}
		content = append(content, trim)
	}
	if headings != 1 || verdictLine == "" {
		failures = append(failures, "review_section")
	}
	token := ""
	inlineEvidence := ""
	if verdictLine != "" {
		fields := strings.Fields(verdictLine)
		first := fields[0]
		token = strings.Trim(strings.ToLower(first), "`*_.,;:()[]\"'")
		rest := strings.TrimSpace(strings.TrimPrefix(verdictLine, first))
		inlineEvidence = strings.TrimSpace(strings.Trim(rest, "`*_.,;:：—-()[]\"'"))
	}
	validToken := token == "pass" || token == "rework" || token == "blocked" || token == "escalate"
	if c.Visible.ReviewMode == "check" {
		validToken = validToken || token == "missing"
	}
	if !validToken {
		failures = append(failures, "verdict_token")
	}
	confidence := confidenceCount == 1 && confidenceValid == 1
	if c.Visible.ReviewMode == "review" && validToken && !confidence {
		failures = append(failures, "confidence")
	}
	if (token == "rework" || token == "blocked" || token == "escalate" || token == "missing") && len(content) == 0 && inlineEvidence == "" {
		failures = append(failures, "verdict_evidence")
	}
	return failures
}
