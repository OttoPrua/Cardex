package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

// runStrictBudget is deliberately not a generic transport wrapper. Only the
// compiled Fake fixture can supply a pre-send bound and exact validated receipt.
func runStrictBudget(ctx context.Context, db *store.Store, home string, a model.Attempt, card model.Card) error {
	hold := func(reason string) error {
		pctx, cancel := persistContext(ctx)
		defer cancel()
		return db.HoldStrictBudgetPreparation(pctx, a, reason)
	}
	if a.PID != 0 || a.Exit != nil || !a.EndedAt.IsZero() || a.Outcome != "" {
		return nil
	}
	res, err := db.CheckStrictBudgetPreparation(ctx, a)
	if errors.Is(err, store.ErrStrictBudgetBlocked) {
		return hold(err.Error())
	}
	if err != nil {
		return err
	}
	if res == nil {
		return hold("strict token policy or reservation changed")
	}
	if a.StrictComparison() {
		return hold(store.BudgetUnsupportedRoute)
	}
	if a.Worktree == "" {
		return hold("strict synthetic worktree is unavailable")
	}
	attemptDir := roots.AttemptDir(home, a.ID, a.PromptPath)
	limit, why := attemptDeadline(attemptDir)
	if why != "" {
		return hold(why)
	}
	requests, err := runner.ReadBudgetFakeFixture(filepath.Join(attemptDir, "script.json"))
	if err != nil {
		return hold("strict synthetic fixture is unavailable or invalid")
	}
	exe, err := os.Executable()
	if err != nil {
		return hold("strict synthetic executor is unavailable")
	}
	if ok, err := db.GuardPreparedRetainedRetry(ctx, a, false); err != nil || !ok {
		return err
	}

	claimed := false
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		fresh, err := db.GetAttempt(tx, a.ID)
		if err != nil || !reflect.DeepEqual(fresh, a) || fresh.PID != 0 {
			return err
		}
		current, err := db.CheckStrictBudgetPreparation(tx, a)
		if err != nil {
			return err
		}
		if current == nil || !reflect.DeepEqual(current, res) {
			return store.ErrStrictBudgetBlocked
		}
		if ok, err := db.GuardPreparedRetainedRetry(tx, a, false); err != nil || !ok {
			return err
		}
		if ok, err := allowHostHealthTx(tx, db, fresh); err != nil || !ok {
			return err
		}
		if err := db.ClaimStrictBudgetPreparation(tx, a); err != nil {
			return err
		}
		if err := os.MkdirAll(attemptDir, 0o755); err != nil {
			return err
		}
		if err := persistHostIdentity(attemptDir, os.Getpid()); err != nil {
			return err
		}
		a.PID = os.Getpid()
		if a.StartedAt.IsZero() {
			a.StartedAt = time.Now().UTC()
		}
		if err := db.UpdateAttempt(tx, &a); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if errors.Is(err, store.ErrStrictBudgetBlocked) {
		return hold(err.Error())
	}
	if err != nil || !claimed {
		return err
	}

	var spent int64
	stop := func(reason string, known bool) error {
		var charge *int64
		if known {
			charge = &spent
		}
		return finishStoppedStrictBudget(ctx, db, a, charge, spent, reason)
	}
	// A prepared strict attempt must not overwrite unrelated/prior audit
	// evidence and must not follow a pre-existing output-log symlink.
	logFile, err := os.OpenFile(filepath.Join(attemptDir, "output.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return stop("strict synthetic attempt log is unavailable", true)
	}
	capture := &attemptLog{f: logFile}
	defer capture.Close()
	logKind := func(kind string, data any) {
		raw, _ := json.Marshal(data)
		fmt.Fprintf(capture, "%s %s\n", kind, raw)
	}

	cmd := &exec.Cmd{
		Path: exe,
		Args: []string{exe, runner.StrictBudgetFake},
		Dir:  a.Worktree,
		// Do not copy provider credentials, script environment, proxy, prompt,
		// or any normal runner configuration into the compiled local fixture.
		Env: []string{"CARDEX_FAKE_CHILD=1", proc.ManagedExecutorEnv + "=1"},
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return stop("strict synthetic request pipe is unavailable", true)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return stop("strict synthetic receipt pipe is unavailable", true)
	}
	defer stdout.Close()
	proc.NewGroup(cmd)
	suspendExecutorStart(cmd)
	if err := cmd.Start(); err != nil {
		return stop("strict synthetic executor did not start", true)
	}
	pid := cmd.Process.Pid
	executor, err := persistExecutorGroup(attemptDir, pid)
	if err != nil {
		groupUnconfirmed := executor.abortStart(cmd.Process, err)
		_ = cmd.Wait()
		if groupUnconfirmed {
			return err
		}
		return stop("strict synthetic executor group could not be recorded", true)
	}
	if err := resumeExecutor(pid); err != nil {
		groupUnconfirmed := executor.abortStart(cmd.Process, err)
		_ = cmd.Wait()
		if groupUnconfirmed {
			return err
		}
		return stop("strict synthetic executor could not resume: "+err.Error(), true)
	}
	execCtx, cancelExec := context.WithCancel(ctx)
	defer cancelExec()
	go watchCardCanceled(execCtx, db, card.ID, a.ID, cancelExec)
	disarm, killed, fired := executor.arm(execCtx, pid, limit, func() {
		_ = stdin.Close()
		_ = stdout.Close()
	})
	appendEvent(ctx, db, a.ID, "host_start", map[string]any{"runner": "fake", "transport": runner.StrictBudgetFake})
	appendEvent(ctx, db, a.ID, "executor_pgid", map[string]any{"pgid": pid})
	known := true
	reason := ""
	transport := &budgetRequestPipe{w: stdin}
	enc := json.NewEncoder(transport)
	receipts := runner.BudgetFakeScanner(stdout)
	for index, req := range requests {
		if execCtx.Err() != nil || fired.Load() {
			reason = "strict synthetic executor canceled or timed out"
			break
		}
		sequence := int64(index + 1)
		bound, err := req.Bound()
		if err != nil || bound > res.Limit-spent {
			reason = "strict token budget blocked the next request before send"
			if err != nil {
				reason = "strict token budget could not verify the next request bound"
			}
			logKind("strict_budget_no_send", map[string]any{"sequence": sequence, "remaining": res.Limit - spent, "reason": reason})
			break
		}
		logKind("strict_budget_admitted_request", map[string]any{"sequence": sequence, "bound": bound})
		// The strict helper owns the only logger; no concurrent writes.
		if capture.err != nil {
			reason = "strict synthetic attempt log could not be persisted"
			break
		}
		// Any bytes that crossed the pipe make an incomplete send ambiguous.
		// A failed write that transmitted zero bytes is a proved no-send.
		transport.written = 0
		if err := enc.Encode(req); err != nil {
			known = transport.written == 0
			reason = "strict synthetic request transport failed"
			break
		}
		known = false
		if err := runner.BudgetFakeReadReceipt(receipts, sequence, bound); err != nil {
			reason = err.Error()
			break
		}
		spent += bound
		known = true
		logKind("strict_budget_receipt", runner.BudgetFakeReceipt{Sequence: sequence, Tokens: bound})
		if spent == res.Limit {
			reason = "strict non-cache token budget reached"
			break
		}
	}
	terminate := func() {
		if res := killGroupWithIdentity(pid, executor.identity, false, true); res.outcome != killCompleted {
			recordDeadlineKillRefusal(attemptDir, pid, res.diagnostic)
		}
	}
	if reason != "" {
		terminate()
	}
	_ = stdin.Close()
	if reason == "" && (receipts.Scan() || receipts.Err() != nil) {
		reason = "strict synthetic stream had unexpected trailing data"
		known = false
		terminate()
	}
	waitErr, _ := osWaitExecutor(cmd.Wait, pid, func() waitCopyResult {
		return executor.waitCopy(nil, disarm, killed, pid)
	})
	if reason == "" && (waitErr != nil || fired.Load() || execCtx.Err() != nil) {
		reason = "strict synthetic executor did not finish cleanly"
		known = false
	}
	if reason == "" {
		fmt.Fprintf(capture, "tokens=%d\n", spent)
	} else {
		logKind("strict_budget_stop", map[string]any{"reason": reason, "verified_tokens": spent, "exact": known})
	}
	if err := capture.Close(); err != nil {
		return stop("strict synthetic attempt log could not be persisted", known)
	}
	if reason != "" {
		return stop(reason, known)
	}
	return finishWithStrictBudget(ctx, db, attemptDir, &a, card, capture.Bytes(), 0, runner.Fake{}, nil, nil, false, "", &spent)
}

func finishWithStrictBudget(ctx context.Context, db *store.Store, attemptDir string, attempt *model.Attempt, card model.Card, output []byte, code int, r runner.Runner, prior, driveErr error, timedOut bool, goalStatus string, strictCharge *int64) error {
	if err := finish(ctx, db, attemptDir, attempt, card, output, code, r, prior, driveErr, timedOut, goalStatus, false); err != nil {
		return err
	}
	return settleClaimedStrictBudget(ctx, db, *attempt, strictCharge)
}

func settleClaimedStrictBudget(ctx context.Context, db *store.Store, attempt model.Attempt, known *int64) error {
	claimed, err := db.StrictBudgetAttemptClaimed(ctx, attempt)
	if err != nil || !claimed {
		return err
	}
	if known == nil {
		receipt := runner.DescribeUsage(nil, nil, attempt.Usage)
		if ch, chErr := db.GetChannel(ctx, attempt.Route.Channel); chErr == nil {
			if r, ok := runner.Lookup(string(ch.Runner)); ok {
				receipt = runner.DescribeUsage(r, nil, attempt.Usage)
			}
		}
		known = runner.NonCacheFromReceipt(receipt)
	}
	pctx, cancel := persistContext(ctx)
	defer cancel()
	return db.WithWriteTx(pctx, func(tx context.Context) error {
		return db.SettleStrictBudget(tx, attempt, known)
	})
}

type budgetRequestPipe struct {
	w       io.Writer
	written int
}

func (p *budgetRequestPipe) Write(data []byte) (int, error) {
	n, err := p.w.Write(data)
	p.written += n
	return n, err
}

func finishStoppedStrictBudget(ctx context.Context, db *store.Store, a model.Attempt, charge *int64, spent int64, reason string) error {
	pctx, cancel := persistContext(ctx)
	defer cancel()
	return db.WithWriteTx(pctx, func(tx context.Context) error {
		fresh, err := db.GetAttempt(tx, a.ID)
		if err != nil || fresh.PID != a.PID || fresh.Exit != nil || !fresh.EndedAt.IsZero() || fresh.Outcome != "" {
			return err
		}
		return recordStoppedStrictBudget(tx, db, fresh, charge, spent, reason, time.Now().UTC(), true)
	})
}

// recordStoppedStrictBudget writes a strict terminal receipt in a caller-owned
// writer. Recovery can fence a damaged strict binding without crediting it.
func recordStoppedStrictBudget(tx context.Context, db *store.Store, fresh model.Attempt, charge *int64, spent int64, reason string, ended time.Time, settle bool) error {
	code := 1
	fresh.Exit = &code
	fresh.EndedAt = ended
	fresh.ErrorClass = model.ErrorBudgetLimited
	fresh.ErrorExcerpt = trimExcerpt(reason)
	fresh.Outcome = model.OutcomeBudgetLimited
	fresh.Usage = model.Usage{}
	if charge != nil {
		fresh.Usage = runner.Fake{}.ParseUsage([]byte(fmt.Sprintf("tokens=%d\n", *charge)))
	}
	if settle {
		if err := db.SettleStrictBudget(tx, fresh, charge); err != nil {
			return err
		}
	}
	if err := db.UpdateAttempt(tx, &fresh); err != nil {
		return err
	}
	latest, err := db.GetCard(tx, fresh.Card)
	if err != nil {
		return err
	}
	if latest.Status == model.CardRunning || latest.Status == model.CardReady {
		latest.Status = model.CardNeedsInput
		latest.WaitReason = reason
		if err := db.UpdateCard(tx, &latest); err != nil {
			return err
		}
	}
	receipt := runner.DescribeUsage(runner.Fake{}, nil, fresh.Usage)
	data, err := json.Marshal(map[string]any{"stop": "strict_token_budget", "reason": reason, "verified_tokens": spent, "exact": charge != nil, "exit": code, "usage_receipt": receipt, "non_cache": charge})
	if err != nil {
		return err
	}
	entity := "attempt:" + fresh.ID
	if err := db.AppendEvent(tx, &model.Event{Entity: entity, Type: model.EventStrictBudgetStopped, Data: data}); err != nil {
		return err
	}
	return db.AppendEvent(tx, &model.Event{Entity: entity, Type: "host_finish", Data: data})
}
