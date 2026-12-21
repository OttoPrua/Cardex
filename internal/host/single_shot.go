package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	singleShotDeadline      = "deadline"
	singleShotCanceled      = "canceled"
	singleShotStartFailed   = "start_failed"
	singleShotHostFailure   = "host_failure"
	singleShotRunnerFailure = "runner_failure"
)

func stopUnclaimedSingleShot(ctx context.Context, db *store.Store, a model.Attempt, reason string) error {
	pctx, cancel := persistContext(ctx)
	defer cancel()
	return db.StopSingleShot(pctx, a.Card, a.ID, reason, time.Now().UTC())
}

func mismatchedSingleShotDuration(dir string, authorized time.Duration) string {
	limit, reason := attemptDeadline(dir)
	if reason != "" {
		return reason
	}
	if limit != authorized {
		return "protected spike hard duration differs from its authorization"
	}
	return ""
}

func failSingleShotStart(ctx context.Context, db *store.Store, a *model.Attempt, cause error) error {
	a.EndedAt = time.Now().UTC()
	a.ErrorClass = model.ErrorLaunchFailed
	a.ErrorExcerpt = trimExcerpt(cause.Error())
	receipt := model.SingleShotExit{Stop: singleShotStartFailed}
	pctx, cancel := persistContext(ctx)
	defer cancel()
	card, err := db.GetCard(pctx, a.Card)
	if ctx.Err() != nil || (err == nil && singleShotCanceledInStore(pctx, db, card)) {
		a.ErrorClass = model.ErrorNone
		receipt.Stop = singleShotCanceled
	}
	return db.FinishSingleShotHost(pctx, a, receipt)
}

func runSingleShot(ctx context.Context, db *store.Store, home string, approved model.SingleShot, card model.Card, a model.Attempt, attemptDir string, cmd *exec.Cmd, r runner.Runner, capture *attemptLog, logRead, logWrite *os.File, copied <-chan struct{}) error {
	closeBeforeStart := func() {
		closePipe(logWrite, logRead)
		<-copied
	}
	if reason := mismatchedSingleShotDuration(attemptDir, approved.Duration); reason != "" {
		closeBeforeStart()
		return failSingleShotStart(ctx, db, &a, errors.New(reason))
	}
	result := filepath.Join(a.Worktree, ".cardex-result.md")
	if _, err := os.Lstat(result); !errors.Is(err, os.ErrNotExist) {
		closeBeforeStart()
		if err == nil {
			err = errors.New("protected spike worktree already contains a result")
		}
		return failSingleShotStart(ctx, db, &a, err)
	}
	allowed, err := db.CheckSingleShotHost(ctx, a, time.Now())
	if err != nil || !allowed {
		closeBeforeStart()
		if err == nil {
			err = errors.New("protected spike authorization changed before executor start")
		}
		return failSingleShotStart(ctx, db, &a, err)
	}

	execCtx, stopExecution := context.WithCancel(ctx)
	defer stopExecution()
	go watchSingleShotCanceled(execCtx, db, card.ID, stopExecution)
	// A private supervisor retains custody of the process group even if
	// this host is killed. Only send the spawn gate after the authorization
	// and pre-launch audit are durable.
	report, hostErr := superviseSingleShot(execCtx, db, home, a, cmd, approved.Duration)
	_ = logWrite.Close()
	if hostErr != nil || !report.GroupGone {
		_ = logRead.Close()
	}
	drained := false
	select {
	case <-copied:
		drained = true
	case <-time.After(time.Second):
		// A process that escaped the managed group could still hold the
		// pipe. A blocked drain is not a successful execution witness.
		hostErr = errors.Join(hostErr, errors.New("protected spike output did not quiesce"))
		report.GroupGone = false
	}
	_ = logRead.Close()
	why := report.Stop
	if !report.Started && why == "" && execCtx.Err() != nil {
		why = singleShotCanceled
	}

	var output []byte
	if drained {
		output = capture.Bytes()
		hostErr = errors.Join(hostErr, capture.Close())
	}
	a.Exit = report.Exit
	a.EndedAt = time.Now().UTC()
	a.Usage = r.ParseUsage(output)
	if a.Exit != nil {
		a.ErrorClass = r.Classify(*a.Exit, output)
	}
	a.ErrorExcerpt = excerpt(output, a.ErrorClass)
	usageReceipt, runnerFailed := runner.CursorSingleShotEvidence(output, a.Usage)
	if why == singleShotStartFailed {
		a.ErrorClass = model.ErrorLaunchFailed
		a.ErrorExcerpt = trimExcerpt(stringsWithReason("protected spike executor could not start", report.Diagnostic))
	} else if why == singleShotDeadline {
		a.ErrorClass = model.ErrorTimeout
		detail := report.Diagnostic
		if detail == "" {
			detail = a.ErrorExcerpt
		}
		a.ErrorExcerpt = trimExcerpt(stringsWithReason("hard-limit timeout", detail))
	} else if why == singleShotCanceled {
		detail := report.Diagnostic
		if detail == "" {
			detail = a.ErrorExcerpt
		}
		a.ErrorExcerpt = trimExcerpt(stringsWithReason("protected spike canceled", detail))
	} else if hostErr != nil || (report.Started && !report.GroupGone) {
		why = singleShotHostFailure
		if hostErr == nil {
			hostErr = errors.New("protected spike group cleanup was not proved")
		}
		a.ErrorExcerpt = trimExcerpt(stringsWithReason(hostErr.Error(), a.ErrorExcerpt))
	} else if runnerFailed || a.ErrorClass != model.ErrorNone {
		why = singleShotRunnerFailure
		if a.ErrorExcerpt == "" {
			a.ErrorExcerpt = "Cursor reported an executor failure"
		}
	}
	// Retain the worktree and log for independent acceptance and diagnostics;
	// a protected spike never promotes or commits its worktree here.
	pctx, cancel := persistContext(ctx)
	defer cancel()
	return db.FinishSingleShotHost(pctx, &a, model.SingleShotExit{
		Started: report.Started, StartUnknown: report.StartUnknown, Exit: a.Exit, Stop: why, Elapsed: report.Elapsed,
		GroupGone: report.GroupGone, UsageReceipt: usageReceipt,
	})
}

func stringsWithReason(reason, detail string) string {
	if detail == "" {
		return reason
	}
	return reason + ": " + detail
}

func watchSingleShotCanceled(ctx context.Context, db *store.Store, cardID string, stop context.CancelFunc) {
	ticker := time.NewTicker(min(cancelPoll, 100*time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		c, err := db.GetCard(ctx, cardID)
		if err == nil && singleShotCanceledInStore(ctx, db, c) {
			// Process control precedes any diagnostic/audit write.
			stop()
			return
		}
	}
}

func singleShotCanceledInStore(ctx context.Context, db *store.Store, c model.Card) bool {
	if c.Status == model.CardCanceled {
		return true
	}
	o, err := db.GetObjective(ctx, c.Objective)
	return err == nil && o.Status == model.ObjectiveCanceled
}
