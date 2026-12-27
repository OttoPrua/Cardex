package harvest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/claims"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/strongcustody"
	"github.com/OttoPrua/Cardex/internal/textclip"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const defaultAcceptanceTimeout = 10 * time.Minute

type acceptanceBudgetKey struct{}

// WithAcceptanceBudget bounds the host acceptance deadline for this context.
// A missing or non-positive value keeps the ten-minute default. A parent
// deadline still wins when it is sooner. Production ticks do not set it.
func WithAcceptanceBudget(ctx context.Context, d time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, acceptanceBudgetKey{}, d)
}

func acceptanceBudget(ctx context.Context) time.Duration {
	if ctx != nil {
		if d, ok := ctx.Value(acceptanceBudgetKey{}).(time.Duration); ok && d > 0 {
			return d
		}
	}
	return defaultAcceptanceTimeout
}

// ResumeContext is the context for one acceptance resume. A parent whose
// deadline already fired does not poison the resume; cancellation still does.
// A live parent is returned unchanged.
func ResumeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != context.DeadlineExceeded {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), acceptanceBudget(ctx))
}

// Harvest reads the exit code, the event stream, the diff, acceptance, and the result file.
func Harvest(ctx context.Context, in Input) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if in.Card.StrictComparison() || in.Attempt.StrictComparison() {
		return Result{Outcome: model.OutcomeUnavailable, Excerpt: "strict comparison excludes generic harvest"}, nil
	}
	if d := in.Attempt.RouteReason.Dispatch; d != nil && d.CompatibleBindingID != "" {
		// An old API1 child had no authority to create workflow evidence.
		// Refuse it even through callers outside the ordinary scheduler sweep.
		return Result{Outcome: model.OutcomeNoOutput, Excerpt: model.CompatibleRuntimeHold}, nil
	}
	var raw string
	var result resultState
	var complete *strongcustody.Result
	if in.CaptureStrongResult != nil {
		if in.SingleShot || in.Card.ID != in.Attempt.Card {
			return Result{}, model.ErrStrongArtifact
		}
		var err error
		complete, err = in.CaptureStrongResult.Seal(ctx, in.Attempt)
		if err != nil {
			return Result{}, err
		}
		result = resultMissing
		if complete != nil {
			raw = string(complete.Record().Body)
			result = resultValid
		}
	}
	if err := invalidateStageEvidence(in); err != nil {
		return Result{}, err
	}
	dir := strings.TrimSpace(in.Attempt.Worktree)
	if dir == "" {
		dir = strings.TrimSpace(in.Repo)
	}
	if dir == "" {
		return Result{}, fmt.Errorf("harvest: worktree is required")
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, in.Home)
	ctx = workspace.WithGitEvidence(ctx, in.Card.ID, in.Attempt.ID, dir)
	if in.Card.UsesStrictReviewObjects(in.Attempt) {
		ctx = proc.WithExactGitObjects(ctx)
	}
	events, truncated := readEvents(in.Output)
	base := strings.TrimSpace(in.Attempt.BaseCommit)
	if base == "" {
		out, err := gitOut(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return Result{}, err
		}
		base = out
	}
	changed, err := claims.WorktreeSymbols(ctx, dir, base)
	if err != nil {
		return Result{}, claimGitFailure(ctx, dir, err)
	}
	var cleanReviewCheckout *bool
	if in.Card.Kind == model.KindReview && in.Attempt.HeadCommit == "" && strings.TrimSpace(in.Attempt.BaseCommit) != "" {
		cleanReviewCheckout = checkReviewCheckout(ctx, dir, base)
	}
	frozenCandidate := stageCandidate(ctx, in, dir)
	path := filepath.Join(dir, ".cardex-result.md")
	var priorRaw string
	var priorState resultState
	read := readResult
	if in.SingleShot {
		read = readSingleShotResult
		var readErr error
		priorRaw, priorState, readErr = read(path)
		if readErr != nil {
			return Result{}, readErr
		}
	}
	commands := in.Card.Acceptance
	if in.SingleShot && (!singleShotProcessEnded(in) || in.SingleShotExit.Stop == "canceled") {
		commands = nil
	}
	acceptRan := hasAcceptance(commands)
	env := proc.AcceptanceEnv(proc.CompatibleChildEnv(ctx, os.Environ()))
	if proc.ExactGitObjects(ctx) {
		env = proc.GitObjectScopeEnv(env)
	}
	var scratchRoot string
	if acceptRan && !in.SingleShot {
		scratchRoot = roots.Load(in.Home).EffectiveScratch(in.Scratch)
	}
	scratchDir, cleanup, err := roots.PrepareAttemptScratch(scratchRoot, in.Attempt.ID)
	if err != nil {
		return Result{}, err
	}
	var acc acceptState
	var accOut string
	var accLog []byte
	var runs []commandRun
	if in.SingleShot && acceptRan {
		acc, accOut, accLog, runs, err = runSingleShotAcceptance(ctx, in, env, commands)
	} else {
		acc, accOut, accLog, runs, err = runAcceptance(ctx, dir, commands, roots.ApplyTempEnv(env, scratchDir))
	}
	// Scratch can be inside the candidate worktree, so clean it before the summary diff.
	_ = cleanup()
	if err != nil {
		if !in.SingleShot || ctx.Err() != nil {
			return Result{}, err
		}
		acc, accOut = acceptFailed, err.Error()
		accLog = []byte("verifier error: " + accOut + "\n")
	}
	if cleanReviewCheckout != nil && *cleanReviewCheckout {
		cleanReviewCheckout = checkReviewCheckout(ctx, dir, base)
	}
	if in.CaptureStrongResult == nil {
		raw, result, err = read(path)
		if err != nil {
			return Result{}, err
		}
	}
	if in.SingleShot {
		if priorState != result || priorRaw != raw {
			result = resultUnparsable
		} else if result == resultValid && !hasSingleShotConclusion(raw) {
			result = resultUnparsable
		}
	}
	f := facts{
		ProducesCode: producesCode(in.Card.Kind),
		HasChanges:   len(changed) > 0,
		Acceptance:   acc,
		AcceptRan:    acceptRan,
		Result:       result,
		Class:        in.ErrorClass,
		Exit:         in.Exit,
	}
	acceptance := acceptanceResults(ctx, in.Home, dir, base, runs, env, scratchRoot, !in.SingleShot)
	outcome, acc, accOut := decideAcceptance(in, f, acceptance, accOut)
	spikeDiagnostic := ""
	if !in.SingleShot && in.Card.Kind == model.KindSpike && (outcome == model.OutcomePassed || outcome == model.OutcomeResultUnparsable) {
		report := ParseSpikeResult(raw)
		switch {
		case report.Blocked != "" && (in.Exit == 0 || in.ErrorClass == model.ErrorPermissionDenied):
			outcome, spikeDiagnostic = model.OutcomePermissionDenied, report.Blocked
		case in.Exit != 0 || runnerClass(in.ErrorClass):
			if classified, ok := runnerOutcome(in.ErrorClass); ok {
				outcome = classified
			} else {
				outcome = model.OutcomeNoOutput
			}
		case report.Conclusion == "" || report.Evidence == "":
			outcome = model.OutcomeNoOutput
		}
	}
	// Source is recorded beside the outcome. decide still chooses the retry.
	timeoutSource := recordedTimeoutSource(in.ErrorClass == model.ErrorTimeout, acc == acceptTimeout, outcome)
	res := Result{
		Outcome:       outcome,
		ErrorClass:    in.ErrorClass,
		TimeoutSource: timeoutSource,
		Excerpt:       excerptFor(outcome, acc, accOut, in.Output),
		Claims:        mergeClaims(in.Card.ID, in.Card.Claims, changed),
		ResultText:    raw,
		Evidence:      evidenceLine(in.Exit, events, truncated, len(changed) > 0, acceptLabel(acc), resultLabel(result), in.ErrorClass, timeoutSource),
	}
	if spikeDiagnostic != "" {
		res.Excerpt = spikeDiagnostic
		res.ErrorClass = model.ErrorPermissionDenied
	}
	if in.SingleShot {
		exitText := "unreported"
		if in.SingleShotExit.Exit != nil {
			exitText = strconv.Itoa(*in.SingleShotExit.Exit)
		}
		acceptanceText := "not_run"
		if len(runs) != 0 {
			acceptanceText = acceptLabel(acc)
		} else if len(accLog) != 0 {
			acceptanceText = "verifier_error"
		}
		res.Evidence = fmt.Sprintf("exit=%s stop=%q events=%d truncated=%t changes=%t acceptance=%s result=%s class=%s",
			exitText, in.SingleShotExit.Stop, events, truncated, len(changed) > 0, acceptanceText, resultLabel(result), in.ErrorClass)
	}
	if complete != nil && !in.SingleShot && in.Exit == 0 && outcome == model.OutcomePassed {
		res.StrongResult = complete
	}
	if outcome == model.OutcomeViolation {
		res.ErrorClass = model.ErrorViolation
	}
	if outcome == model.OutcomeTimeout && acc == acceptTimeout && !runnerClass(in.ErrorClass) {
		res.ErrorClass = model.ErrorTimeout
	}
	if werr := writeEvidence(in.Home, in.Attempt.ID, in.Attempt.PromptPath, accLog, result != resultMissing, []byte(raw)); werr != nil {
		res.EvidenceErr = werr
	}
	sum := buildSummary(ctx, in, dir, base, acceptance, raw, result != resultMissing)
	sum.TimeoutSource = timeoutSource
	sum.CleanReviewCheckout = cleanReviewCheckout
	if werr := writeSummary(in.Home, in.Attempt, sum); werr != nil {
		res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
	}
	if frozenCandidate != "" && !in.SingleShot && (outcome == model.OutcomePassed || outcome == model.OutcomeTestsFailed) {
		// One frozen snapshot feeds both projections. Skipping it leaves both
		// artifacts absent, which readers treat as unknown rather than stale.
		if paths, ok := currentFrozenPaths(ctx, in, dir, frozenCandidate); ok {
			if werr := saveStageEvidence(in, frozenCandidate, paths, outcome, runs, sum); werr != nil {
				res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
			}
			if werr := saveShortEvidence(in, frozenCandidate, paths, outcome, runs, sum); werr != nil {
				res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
			}
		}
	}
	if werr := recordAcceptancePending(ctx, in, dir, frozenCandidate, runs, res, acc); werr != nil {
		res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
	}
	if in.SingleShot {
		if outcome == model.OutcomePassed && (res.EvidenceErr != nil || strings.TrimSpace(in.Home) == "" || in.Attempt.ID == "") {
			res.Outcome, res.Excerpt = model.OutcomeNoOutput, "single-shot acceptance evidence could not be retained"
		}
		if res.Outcome == model.OutcomePassed {
			a := in.Attempt
			res.singleShotPass = &singleShotPass{
				attempt: a.ID, card: a.Card, route: a.Route, ended: a.EndedAt,
				worktree: a.Worktree, base: a.BaseCommit, prompt: a.PromptPath,
				acceptance: append([]string(nil), in.Card.Acceptance...),
			}
		}
	}
	return res, nil
}

// claims.WorktreeSymbols can fail on a Git invocation or on local file I/O.
func claimGitFailure(ctx context.Context, dir string, err error) error {
	for _, command := range []string{"diff", "ls-files", "show"} {
		if strings.HasPrefix(err.Error(), "git "+command+" ") {
			return workspace.GitFailure(ctx, dir, []string{command}, err, nil)
		}
	}
	return err
}

func hasAcceptance(commands []string) bool {
	for _, c := range commands {
		if strings.TrimSpace(c) != "" {
			return true
		}
	}
	return false
}

func runnerClass(class model.ErrorClass) bool {
	_, ok := runnerOutcome(class)
	return ok
}

func mergeClaims(card string, declared, actual []model.Claim) []model.Claim {
	type key struct{ path, symbol string }
	seen := map[key]bool{}
	var out []model.Claim
	add := func(c model.Claim) {
		if strings.TrimSpace(c.Path) == "" {
			return
		}
		c.Card = card
		c.ID = ""
		k := key{c.Path, c.Symbol}
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, c)
	}
	for _, c := range declared {
		add(c)
	}
	for _, c := range actual {
		add(c)
	}
	return out
}

func runAcceptance(ctx context.Context, dir string, commands []string, env []string) (acceptState, string, []byte, []commandRun, error) {
	var cmds []string
	for _, c := range commands {
		if c = strings.TrimSpace(c); c != "" {
			cmds = append(cmds, c)
		}
	}
	if len(cmds) == 0 {
		return acceptOK, "", nil, nil, nil
	}
	if err := model.ValidateAcceptance(cmds); err != nil {
		msg := err.Error()
		return acceptFailed, msg, []byte(msg + "\n"), nil, nil
	}
	timeout := acceptanceBudget(ctx)
	if dl, ok := ctx.Deadline(); ok {
		if remain := time.Until(dl); remain < timeout {
			timeout = remain
		}
	}
	if timeout < 0 {
		timeout = 0
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var all strings.Builder
	var log bytes.Buffer
	var runs []commandRun
	state := acceptOK
	for _, command := range cmds {
		run, err := runAcceptanceCommand(actx, dir, command, env)
		// A process that exits, including one that prints its own timeout, is
		// not a host deadline. Only the acceptance context's deadline is.
		if err != nil && actx.Err() == context.DeadlineExceeded {
			run.Stop = acceptanceDeadlineStop
		}
		runs = append(runs, run)
		// A later header starts on its own line. The separator is not part of the raw output.
		if log.Len() > 0 && log.Bytes()[log.Len()-1] != '\n' {
			log.WriteByte('\n')
		}
		fmt.Fprintf(&log, "command=%s exit=%d duration=%s", strconv.Quote(command), run.Exit, run.Duration)
		if run.Stop != "" {
			fmt.Fprintf(&log, " stop=%s", run.Stop)
		}
		log.WriteByte('\n')
		log.Write(run.Output)
		if state == acceptOK || err != nil {
			all.Write(run.Output)
		}
		if err == nil {
			continue
		}
		if ctx.Err() == context.Canceled && actx.Err() != context.DeadlineExceeded {
			return acceptOK, "", nil, runs, ctx.Err()
		}
		if actx.Err() == context.DeadlineExceeded {
			return acceptTimeout, tail(all.String()), log.Bytes(), runs, nil
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if model.IsMissingFirstCommand127(command, dir, run.Exit, run.Output) {
				first := model.FirstAcceptanceToken(command)
				msg := fmt.Sprintf("%s %q: command %q not found (exit 127); fix acceptance command or move description to checklist\n%s",
					model.InvalidAcceptanceMarker, command, first, strings.TrimSpace(string(run.Output)))
				return acceptFailed, tail(msg), log.Bytes(), runs, nil
			}
			state = acceptFailed
			continue
		}
		return acceptOK, "", nil, runs, err
	}
	return state, tail(all.String()), log.Bytes(), runs, nil
}

func runAcceptanceCommand(ctx context.Context, dir, command string, env []string) (commandRun, error) {
	cmd := proc.Shell(ctx, command)
	cmd.Dir = dir
	cmd.Env = proc.CompatibleChildEnv(ctx, append(append([]string{}, env...), "GIT_TERMINAL_PROMPT=0"))
	if proc.ExactGitObjects(ctx) {
		// Apply fixed non-secret controls at the final executable boundary.
		// The baseline and the candidate use this same runner.
		cmd.Env = append(proc.GitObjectScopeEnv(cmd.Env), "GIT_TERMINAL_PROMPT=0")
	}
	proc.NewGroup(cmd)
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return host.SignalGroup(cmd.Process.Pid, syscall.SIGKILL)
	}
	start := time.Now()
	var out bytes.Buffer
	err := host.RunAcceptanceCommand(cmd, &out)
	return commandRun{Command: command, Exit: exitCode(err), Duration: time.Since(start), Output: out.Bytes()}, err
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func excerptFor(outcome model.Outcome, acc acceptState, accOut string, output []byte) string {
	switch outcome {
	case model.OutcomeTestsFailed, model.OutcomeTimeout:
		if acc == acceptTimeout && accOut == "" {
			return "acceptance timed out"
		}
		if accOut != "" {
			return accOut
		}
		return tail(string(output))
	case model.OutcomeResultUnparsable:
		return "result unparsable"
	default:
		if diag := runner.LastErrorDiagnostic(output); diag != "" {
			return tail(diag)
		}
		return tail(string(output))
	}
}

func tail(s string) string {
	const max = 2000
	s = strings.TrimSpace(s)
	return textclip.TruncateTail(s, max)
}

func acceptLabel(s acceptState) string {
	switch s {
	case acceptFailed:
		return "failed"
	case acceptTimeout:
		return "timeout"
	default:
		return "ok"
	}
}

func resultLabel(s resultState) string {
	switch s {
	case resultValid:
		return "valid"
	case resultUnparsable:
		return "unparsable"
	default:
		return "missing"
	}
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := gitExec(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
