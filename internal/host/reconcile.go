package host

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

// ReconcileWithStore compares live host processes with attempts still marked
// running using the caller's open store without opening or closing a new one.
func ReconcileWithStore(ctx context.Context, db *store.Store, home string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	attempts, err := db.ListLiveHostAttempts(ctx)
	if err != nil {
		return err
	}
	return reconcileSnapshot(ctx, db, home, attempts, time.Now().UTC())
}

func reconcile(ctx context.Context, home string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	home, err := filepath.Abs(home)
	if err != nil {
		return err
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	attempts, err := db.ListLiveHostAttempts(ctx)
	if err != nil {
		return err
	}
	return reconcileSnapshot(ctx, db, home, attempts, time.Now().UTC())
}

func reconcileSnapshot(ctx context.Context, db *store.Store, home string, attempts []model.Attempt, now time.Time) error {
	var first error
	for i := range attempts {
		a := attempts[i]
		if !LiveHost(a) {
			continue
		}
		dir := roots.AttemptDir(home, a.ID, a.PromptPath)
		if hostAlive, _, _ := hostProcessAlive(dir, a.PID); hostAlive {
			continue
		}
		// A saved disposition or lost claim since the scan invalidates
		// this worker even before touching that attempt's cleanup files.
		current, err := db.GetAttempt(ctx, a.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if !sameReconcileClaim(a, current) {
			continue
		}
		// A dead host is not a finished executor. A group still inside its
		// hard duration stays recorded as running. Once that duration has
		// passed, reap the group and store the attempt only after it is gone.
		single, err := db.SingleShot(ctx, a.Card)
		if err != nil {
			return err
		}
		if !single.Enabled() {
			if pgid := readGroupFile(filepath.Join(dir, executorGroupName)); pgid > 1 {
				execAlive, execRecycled, execDiag, execID := executorGroupAlive(dir, pgid)
				if execRecycled {
					appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
						"pgid":       pgid,
						"reason":     "pid_recycled",
						"diagnostic": execDiag,
					})
				} else if execAlive {
					if !deadlineReached(dir, a.StartedAt, now) {
						continue
					}
					killed, refuseDiag := killGroupVerified(pgid, execID)
					if !killed {
						appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
							"pgid":       pgid,
							"reason":     "identity_mismatch",
							"diagnostic": refuseDiag,
						})
					} else if !waitGroupGoneVerified(pgid, execID, 3*time.Second) {
						continue
					}
				}
			}
			// The executor group is gone, so its browser is an orphan.
			reapLostBrowser(dir)
			if err := reapRunScratch(dir, a.ID); err != nil {
				appendEvent(ctx, db, a.ID, "scratch_cleanup_failed", map[string]string{"error": err.Error()})
			}
		}
		// For a protected attempt, control EOF tells the still-live
		// supervisor to stop its own process group. An ordinal in a file
		// cannot prove identity after a crash.
		if err := persistLostHost(ctx, db, home, a, now); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if first == nil {
				first = err
			}
			continue
		}
	}
	return first
}

func sameReconcileClaim(observed, current model.Attempt) bool {
	return LiveHost(current) && current.Outcome == "" && reflect.DeepEqual(observed, current)
}

// persistLostHost compares the exact live claim under the SQLite writer;
// post-scan terminal receipts and released claims have authority.
func persistLostHost(ctx context.Context, db *store.Store, home string, observed model.Attempt, now time.Time) error {
	var removeReceipt bool
	err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		current, err := db.GetAttempt(ctx, observed.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !sameReconcileClaim(observed, current) {
			return nil
		}
		dir := roots.AttemptDir(home, current.ID, current.PromptPath)
		hostAlive, hostRecycled, hostDiag := hostProcessAlive(dir, current.PID)
		if hostAlive {
			return nil
		}
		claimed, budgetErr := db.StrictBudgetAttemptClaimed(ctx, current)
		if budgetErr != nil && !errors.Is(budgetErr, store.ErrStrictBudgetBlocked) {
			return budgetErr
		}
		if claimed || budgetErr != nil {
			reason := "strict budget host exited without a complete receipt; reservation retained"
			if err := recordStoppedStrictBudget(ctx, db, current, nil, 0, reason, now, claimed && budgetErr == nil); err != nil {
				return err
			}
			payload := map[string]any{"strict_token_budget": true, "usage": "unknown"}
			if hostRecycled {
				payload["pid_recycled"] = true
				payload["identity_diagnostic"] = hostDiag
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			return db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + current.ID, Type: "host_lost", TS: now, Data: raw})
		}
		recovered := recoverLostHostOutput(ctx, db, home, current)
		captureFail, hasCaptureFail, err := ReadCaptureFailure(home, current.ID, current.PromptPath)
		if err != nil {
			return err
		}
		current.EndedAt = now
		if current.Usage.Source == "" && recovered.usage.Source != "" {
			current.Usage = recovered.usage
		}
		if hasCaptureFail {
			current.HeadCommit = ""
			if current.Exit == nil && captureFail.Exit != nil {
				exit := *captureFail.Exit
				current.Exit = &exit
			}
			if current.ErrorClass == "" && captureFail.ErrorClass != "" {
				current.ErrorClass = captureFail.ErrorClass
			}
		}
		if current.ErrorClass == "" && recovered.class != "" {
			current.ErrorClass = recovered.class
		}
		if current.ErrorExcerpt == "" {
			switch {
			case hasCaptureFail && captureFail.Excerpt != "":
				current.ErrorExcerpt = captureFail.Excerpt
			case hasCaptureFail:
				current.ErrorExcerpt = trimExcerpt("Candidate capture failed: " + captureFail.Error)
			case recovered.excerpt != "":
				current.ErrorExcerpt = recovered.excerpt
			default:
				current.ErrorExcerpt = "host process exited before recording a result"
			}
		}
		if err := db.UpdateAttempt(ctx, &current); err != nil {
			return err
		}
		payload := map[string]any{
			"pid":           current.PID,
			"tokens":        current.Usage.Tokens,
			"source":        current.Usage.Source,
			"usage_receipt": recovered.receipt,
		}
		if hostRecycled {
			payload["pid_recycled"] = true
			payload["identity_diagnostic"] = hostDiag
		}
		if hasCaptureFail {
			removeReceipt = true
			payload["capture_error"] = captureFail.Error
			if captureFail.ErrorClass != "" {
				payload["capture_error_class"] = string(captureFail.ErrorClass)
			}
			if captureFail.Exit != nil {
				payload["capture_exit"] = *captureFail.Exit
			}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + current.ID, Type: "host_lost", TS: now, Data: raw})
	})
	if err == nil && removeReceipt {
		_ = removeCaptureFailure(roots.AttemptDir(home, observed.ID, observed.PromptPath))
	}
	return err
}

type lostHostRecovery struct {
	usage   model.Usage
	class   model.ErrorClass
	excerpt string
	receipt runner.UsageReceipt
}

// recoverLostHostOutput reads leftover executor output after a host disappears.
// A missing, empty, or unreadable output.log leaves usage unknown and does not
// fail reconciliation.
func recoverLostHostOutput(ctx context.Context, db *store.Store, home string, attempt model.Attempt) lostHostRecovery {
	receipt := runner.DescribeUsage(nil, nil, model.Usage{})
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	raw, err := os.ReadFile(filepath.Join(dir, "output.log"))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return lostHostRecovery{receipt: receipt}
	}
	r := lostHostRunner(ctx, db, attempt)
	usage := model.Usage{}
	class := model.ErrorClass("")
	if r != nil {
		usage = r.ParseUsage(raw)
		class = r.Classify(0, raw)
		receipt = runner.DescribeUsage(r, raw, usage)
	}
	excerptText := excerpt(raw, class)
	if excerptText == "" {
		excerptText = diagnosticExcerpt(raw)
	}
	return lostHostRecovery{usage: usage, class: class, excerpt: excerptText, receipt: receipt}
}

func lostHostRunner(ctx context.Context, db *store.Store, attempt model.Attempt) runner.Runner {
	if attempt.Route.Channel == "" {
		return nil
	}
	channel, err := db.GetChannel(ctx, attempt.Route.Channel)
	if err != nil {
		return nil
	}
	r, ok := runner.Lookup(string(channel.Runner))
	if !ok {
		return nil
	}
	return r
}

func diagnosticExcerpt(output []byte) string {
	for _, line := range bytes.Split(output, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		return trimExcerpt(string(line))
	}
	return ""
}

// hostProcessAlive reports whether the host process recorded for an attempt is
// still running. When host.identity is present for pid, the OS start identity
// is verified before trusting liveness so a recycled PID is treated as exited
// without signaling the unrelated process.
//
// Backward compatibility: legacy attempts without host.identity fall back to
// raw processAlive(pid).
func hostProcessAlive(attemptDir string, pid int) (alive bool, recycled bool, detail string) {
	if pid <= 1 {
		return false, false, ""
	}
	recorded, ok := loadRecordedIdentity(filepath.Join(attemptDir, hostIdentityName), pid)
	if !ok {
		// Documented legacy fallback: no recorded host start identity.
		return processAlive(pid), false, ""
	}
	status, currentID, err := verifyProcessIdentity(*recorded)
	switch status {
	case identityMatch:
		return processAlive(pid), false, ""
	case identityMismatch:
		return false, true, fmt.Sprintf("host pid %d recycled: recorded start_id %q != current start_id %q", pid, recorded.StartID, currentID)
	case identityExited:
		return false, false, ""
	default:
		if errors.Is(err, syscall.EPERM) || errors.Is(err, os.ErrPermission) {
			return false, true, fmt.Sprintf("host pid %d identity unverifiable (permission denied): %v", pid, err)
		}
		return processAlive(pid), false, ""
	}
}

// executorGroupAlive reports whether the attempt's executor process group is
// still running and returns its recorded start identity when present.
//
// Backward compatibility: legacy attempts without executor.identity fall back
// to raw processGroupAlive(pgid) with recorded == nil.
func executorGroupAlive(attemptDir string, pgid int) (alive bool, recycled bool, detail string, recorded *processIdentity) {
	if pgid <= 1 {
		return false, false, "", nil
	}
	rec, ok := loadRecordedIdentity(filepath.Join(attemptDir, executorIdentityName), pgid)
	if !ok {
		// Documented legacy fallback: no recorded executor start identity.
		return processGroupAlive(pgid), false, "", nil
	}
	status, currentID, err := verifyProcessIdentity(*rec)
	switch status {
	case identityMatch:
		return processGroupAlive(pgid), false, "", rec
	case identityMismatch:
		return false, true, fmt.Sprintf("executor pgid %d recycled: recorded start_id %q != current start_id %q", pgid, rec.StartID, currentID), rec
	case identityExited:
		// Leader exited; the group is alive only while orphaned descendants
		// remain in the reserved PGID (Unix) or Job Object (Windows).
		return processGroupAlive(pgid), false, "", rec
	default:
		if errors.Is(err, syscall.EPERM) || errors.Is(err, os.ErrPermission) {
			return false, true, fmt.Sprintf("executor pgid %d identity unverifiable (permission denied): %v", pgid, err), rec
		}
		return processGroupAlive(pgid), false, "", rec
	}
}

func processAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	if pid == os.Getpid() {
		return true
	}
	if inOurGroup(pid) {
		return true
	}
	err := SignalProcess(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
