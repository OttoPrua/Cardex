package harvest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/claims"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const (
	// AcceptancePendingName is the attempt-directory record. It is not
	// stage evidence and it is not a short pack.
	AcceptancePendingName  = "acceptance-pending.v1.json"
	acceptancePendingLimit = 16 << 10
	// freezeRecheckBudget is only for the Git recheck after the acceptance
	// deadline has already fired. The parent context is expired then, so
	// this budget is what keeps the recheck from inheriting that deadline.
	freezeRecheckBudget = 5 * time.Second
)

// preserveCandidateOnTimeout reads acceptance.preserve_candidate_on_timeout.
// A missing file, an empty file, a missing key, false, or a value that is
// not a boolean all stay off. Off does not write or delete a pending record.
func preserveCandidateOnTimeout(home string) bool {
	return acceptanceFlag(home, "preserve_candidate_on_timeout")
}

// ResumePendingEnabled reads acceptance.resume_pending. The same absent,
// empty, false, null, and non-boolean values stay off. Off does not resume.
func ResumePendingEnabled(home string) bool {
	return acceptanceFlag(home, "resume_pending")
}

func acceptanceFlag(home, key string) bool {
	home = strings.TrimSpace(home)
	if home == "" || key == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(home, "config.json"))
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) != nil {
		return false
	}
	raw, ok := top["acceptance"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	value, ok := body[key]
	if !ok || len(bytes.TrimSpace(value)) == 0 {
		return false
	}
	var flag bool
	if json.Unmarshal(value, &flag) != nil {
		return false
	}
	return flag
}

// timeoutSourcePreservable is true only for an explicit acceptance source.
// A missing field (an older evidence line or summary) and executor, both,
// or unknown are not preservable. Callers then keep the current retry.
func timeoutSourcePreservable(source string, recorded bool) bool {
	return recorded && source == TimeoutSourceAcceptance
}

func explicitAcceptanceSource(res Result) bool {
	if res.TimeoutSource != TimeoutSourceAcceptance {
		return false
	}
	source, ok := TimeoutSourceFromEvidence(res.Evidence)
	return timeoutSourcePreservable(source, ok)
}

// recordAcceptancePending writes one pending record when the switch is on
// and every retention condition holds. It does not change the outcome, the
// evidence line, or the retry decision, and it does not commit or record usage.
func recordAcceptancePending(ctx context.Context, in Input, dir, frozen string, runs []commandRun, res Result, acc acceptState) error {
	if !preserveCandidateOnTimeout(in.Home) {
		return nil
	}
	if ctx.Err() == context.Canceled {
		return nil
	}
	plan, ok := planAcceptancePending(in, res, acc, runs)
	if !ok {
		return removeAcceptancePending(in)
	}
	freezeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), freezeRecheckBudget)
	defer cancel()
	if _, frozenOK := currentFrozenPaths(freezeCtx, in, dir, frozen); !frozenOK || !trustedFrozenCheckout(freezeCtx, in, dir, frozen) {
		return removeAcceptancePending(in)
	}
	plan.CandidateHead = frozen
	if !plan.Valid() || plan.CountsAsPassed() {
		return removeAcceptancePending(in)
	}
	return writeAcceptancePending(in, plan)
}

// planAcceptancePending checks the non-Git retention conditions.
// The executor must have finished, without an executor timeout, a violation,
// or a budget stop. The card must still be the attempt's card, and the
// commands that ran must still be that card's acceptance contract.
func planAcceptancePending(in Input, res Result, acc acceptState, runs []commandRun) (model.AcceptancePending, bool) {
	if !explicitAcceptanceSource(res) || acc != acceptTimeout || res.Outcome != model.OutcomeTimeout || in.Exit != 0 {
		return model.AcceptancePending{}, false
	}
	switch in.ErrorClass {
	case model.ErrorTimeout, model.ErrorViolation, model.ErrorBudgetLimited:
		return model.AcceptancePending{}, false
	}
	if _, blocked := runnerOutcome(in.ErrorClass); blocked {
		return model.AcceptancePending{}, false
	}
	if in.Card.Status == model.CardCanceled || in.Card.ID == "" || in.Card.ID != in.Attempt.Card {
		return model.AcceptancePending{}, false
	}
	index, ok := acceptanceDeadlineIndex(in.Card.Acceptance, runs)
	if !ok {
		return model.AcceptancePending{}, false
	}
	digest := model.AcceptanceContractDigest(in.Card.Acceptance)
	if digest == "" || !IsCommitID(in.Attempt.BaseCommit) {
		return model.AcceptancePending{}, false
	}
	return model.AcceptancePending{
		Version:          model.AcceptancePendingVersion,
		AttemptID:        in.Attempt.ID,
		CardID:           in.Card.ID,
		Phase:            model.AcceptancePendingPhase,
		State:            model.AcceptancePendingState,
		BaseCommit:       in.Attempt.BaseCommit,
		AcceptanceDigest: digest,
		CheckIndex:       index,
		Reason:           model.AcceptancePendingReasonDeadline,
	}, true
}

// acceptanceDeadlineIndex is the command the host deadline stopped.
// A command list that does not match what ran has been replaced.
func acceptanceDeadlineIndex(commands []string, runs []commandRun) (int, bool) {
	var want []string
	for _, command := range commands {
		if command = strings.TrimSpace(command); command != "" {
			want = append(want, command)
		}
	}
	if len(want) == 0 || len(runs) == 0 || len(runs) > len(want) {
		return 0, false
	}
	index := -1
	for i, run := range runs {
		if run.Command != want[i] {
			return 0, false
		}
		if run.Stop != acceptanceDeadlineStop {
			continue
		}
		if index >= 0 {
			return 0, false
		}
		index = i
	}
	if index < 0 {
		return 0, false
	}
	return index, true
}

func writeAcceptancePending(in Input, record model.AcceptancePending) error {
	if strings.TrimSpace(in.Home) == "" || !safeAttemptID(in.Attempt.ID) {
		return nil
	}
	body, err := json.Marshal(record)
	if err != nil || len(body) > acceptancePendingLimit || !record.Valid() {
		return err
	}
	outDir := roots.AttemptDir(in.Home, in.Attempt.ID, in.Attempt.PromptPath)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return WriteStageJSON(outDir, AcceptancePendingName, append(body, '\n'))
}

func removeAcceptancePending(in Input) error {
	if strings.TrimSpace(in.Home) == "" || !safeAttemptID(in.Attempt.ID) {
		return nil
	}
	path := filepath.Join(roots.AttemptDir(in.Home, in.Attempt.ID, in.Attempt.PromptPath), AcceptancePendingName)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmtPending(err)
	}
	return nil
}

func fmtPending(err error) error {
	return errors.Join(errors.New("harvest: acceptance pending"), err)
}

// LoadAcceptancePending reads a pending record bound to this attempt.
// A passed state, an unknown field, or a file that is not a regular file
// is rejected. The record never counts as a pass.
func LoadAcceptancePending(home string, attempt model.Attempt) (model.AcceptancePending, error) {
	if !safeAttemptID(attempt.ID) {
		return model.AcceptancePending{}, errors.New("invalid acceptance pending attempt")
	}
	filePath := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), AcceptancePendingName)
	st, err := os.Lstat(filePath)
	if err != nil {
		return model.AcceptancePending{}, err
	}
	if !st.Mode().IsRegular() || st.Size() > acceptancePendingLimit+1 {
		return model.AcceptancePending{}, errors.New("invalid acceptance pending file")
	}
	file, err := os.Open(filePath)
	if err != nil {
		return model.AcceptancePending{}, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, acceptancePendingLimit+2))
	if err != nil {
		return model.AcceptancePending{}, err
	}
	if len(data) > acceptancePendingLimit+1 {
		return model.AcceptancePending{}, errors.New("acceptance pending is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var record model.AcceptancePending
	if err := dec.Decode(&record); err != nil {
		return model.AcceptancePending{}, errors.New("cannot decode acceptance pending")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return model.AcceptancePending{}, errors.New("cannot decode acceptance pending")
	}
	if !record.Valid() || record.CountsAsPassed() || record.AttemptID != attempt.ID || record.CardID != attempt.Card ||
		record.BaseCommit != attempt.BaseCommit || (attempt.HeadCommit != "" && record.CandidateHead != attempt.HeadCommit) {
		return model.AcceptancePending{}, errors.New("acceptance pending is not bound to this attempt")
	}
	return record, nil
}

const (
	// ResumeReasonIdentity means the pending record is not this attempt.
	ResumeReasonIdentity = "identity"
	// ResumeReasonCandidateChanged means HEAD is no longer the frozen candidate.
	ResumeReasonCandidateChanged = "candidate_changed"
	// ResumeReasonContractChanged means the card acceptance commands changed.
	ResumeReasonContractChanged = "contract_changed"
	// ResumeReasonCanceled means the card or the objective is canceled.
	ResumeReasonCanceled = "canceled"
	// ResumeReasonCheckoutUntrusted means the worktree is not this attempt's checkout.
	ResumeReasonCheckoutUntrusted = "checkout_untrusted"
)

// AcceptanceResumeBlock reports why this pending record must not be resumed.
// An empty reason means the candidate, contract, checkout, and cancellation
// checks all passed. Cancellation is reported before a contract or candidate
// change so the reason stays put when more than one check fails.
func AcceptanceResumeBlock(ctx context.Context, in Input, pending model.AcceptancePending, objectiveStatus model.ObjectiveStatus) string {
	if !pending.Valid() || pending.CountsAsPassed() ||
		pending.AttemptID != in.Attempt.ID || pending.CardID != in.Card.ID || pending.CardID != in.Attempt.Card ||
		pending.BaseCommit != in.Attempt.BaseCommit {
		return ResumeReasonIdentity
	}
	if head := strings.TrimSpace(in.Attempt.HeadCommit); head != "" && head != pending.CandidateHead {
		return ResumeReasonCandidateChanged
	}
	if in.Card.Status == model.CardCanceled || objectiveStatus == model.ObjectiveCanceled {
		return ResumeReasonCanceled
	}
	if model.AcceptanceContractDigest(in.Card.Acceptance) != pending.AcceptanceDigest {
		return ResumeReasonContractChanged
	}
	dir := strings.TrimSpace(in.Attempt.Worktree)
	if dir == "" {
		dir = strings.TrimSpace(in.Repo)
	}
	// The scheduler validates before ExecuteAcceptanceResume enables the
	// exact-object scope, so a strict review applies it here as harvest does.
	if in.Card.UsesStrictReviewObjects(in.Attempt) {
		ctx = proc.WithExactGitObjects(ctx)
	}
	if stageCandidate(ctx, in, dir) != pending.CandidateHead {
		return ResumeReasonCandidateChanged
	}
	if !trustedFrozenCheckout(ctx, in, dir, pending.CandidateHead) {
		return ResumeReasonCheckoutUntrusted
	}
	return ""
}

// ExecuteAcceptanceResume reruns the card's acceptance commands and writes
// this run's evidence. It does not call Harvest, invalidate stage evidence,
// commit, or change the pending record.
func ExecuteAcceptanceResume(ctx context.Context, in Input, pending model.AcceptancePending) (Result, error) {
	if err := ctx.Err(); err != nil {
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
	changed, err := claims.WorktreeSymbols(ctx, dir, strings.TrimSpace(in.Attempt.BaseCommit))
	if err != nil {
		return Result{}, claimGitFailure(ctx, dir, err)
	}
	var cleanReviewCheckout *bool
	if in.Card.Kind == model.KindReview && in.Attempt.HeadCommit == "" && strings.TrimSpace(in.Attempt.BaseCommit) != "" {
		cleanReviewCheckout = checkReviewCheckout(ctx, dir, strings.TrimSpace(in.Attempt.BaseCommit))
	}
	env := proc.AcceptanceEnv(proc.CompatibleChildEnv(ctx, os.Environ()))
	if proc.ExactGitObjects(ctx) {
		env = proc.GitObjectScopeEnv(env)
	}
	scratchRoot := roots.Load(in.Home).EffectiveScratch(in.Scratch)
	scratchDir, cleanup, err := roots.PrepareAttemptScratch(scratchRoot, in.Attempt.ID)
	if err != nil {
		return Result{}, err
	}
	acc, accOut, accLog, runs, err := runAcceptance(ctx, dir, in.Card.Acceptance, roots.ApplyTempEnv(env, scratchDir))
	_ = cleanup()
	if err != nil {
		return Result{}, err
	}
	if cleanReviewCheckout != nil && *cleanReviewCheckout {
		cleanReviewCheckout = checkReviewCheckout(ctx, dir, strings.TrimSpace(in.Attempt.BaseCommit))
	}
	raw, result, err := readResult(filepath.Join(dir, ".cardex-result.md"))
	if err != nil {
		return Result{}, err
	}
	acceptance := acceptanceResults(ctx, in.Home, dir, in.Attempt.BaseCommit, runs, env, scratchRoot, true)
	outcome, acc, accOut := decideAcceptance(in, facts{
		ProducesCode: producesCode(in.Card.Kind),
		HasChanges:   len(changed) > 0,
		Acceptance:   acc,
		AcceptRan:    true,
		Result:       result,
		Exit:         in.Exit,
	}, acceptance, accOut)
	timeoutSource := recordedTimeoutSource(false, acc == acceptTimeout, outcome)
	events, truncated := readEvents(in.Output)
	res := Result{
		Outcome:       outcome,
		TimeoutSource: timeoutSource,
		Excerpt:       excerptFor(outcome, acc, accOut, in.Output),
		Claims:        mergeClaims(in.Card.ID, in.Card.Claims, changed),
		ResultText:    raw,
		Evidence:      evidenceLine(in.Exit, events, truncated, len(changed) > 0, acceptLabel(acc), resultLabel(result), "", timeoutSource),
	}
	if outcome == model.OutcomeTimeout && acc == acceptTimeout {
		res.ErrorClass = model.ErrorTimeout
	}
	if outcome == model.OutcomeTestsFailed {
		res.ErrorClass = model.ErrorTestsFailed
	}
	if werr := writeEvidence(in.Home, in.Attempt.ID, in.Attempt.PromptPath, accLog, result != resultMissing, []byte(raw)); werr != nil {
		res.EvidenceErr = werr
	}
	sum := buildSummary(ctx, in, dir, in.Attempt.BaseCommit, acceptance, raw, result != resultMissing)
	sum.TimeoutSource = timeoutSource
	// The replacement summary keeps the clean checkout proof that verify
	// requires for a passing review whose attempt head is empty.
	sum.CleanReviewCheckout = cleanReviewCheckout
	if werr := writeSummary(in.Home, in.Attempt, sum); werr != nil {
		res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
	}
	if paths, ok := currentFrozenPaths(ctx, in, dir, pending.CandidateHead); ok {
		if werr := saveStageEvidence(in, pending.CandidateHead, paths, outcome, runs, sum); werr != nil {
			res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
		}
		if werr := saveShortEvidence(in, pending.CandidateHead, paths, outcome, runs, sum); werr != nil {
			res.EvidenceErr = errors.Join(res.EvidenceErr, werr)
		}
	}
	return res, nil
}
