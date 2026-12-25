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
		hostState, _ := hostProcessAlive(dir, a.PID)
		if hostState == hostAlive || hostState == hostUnverifiable {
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
				execState, execReason, execDiag, execID, allowLegacy := executorGroupAlive(dir, pgid)
				switch execState {
				case executorGone:
					// Confirmed exited; safe to reap browser/scratch and settle attempt.
				case executorRecycled:
					// Original executor and its process group are gone; PID is held
					// by an unrelated process. Record refusal without signaling it.
					appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
						"pgid":       pgid,
						"reason":     execReason,
						"diagnostic": execDiag,
					})
				case executorUnverifiable:
					// Cannot confirm executor exited (corrupt/unreadable/missing
					// identity on a non-legacy attempt, or OS query error such as
					// EPERM). Refuse raw kill and preserve running record, browser,
					// and scratch.
					if deadlineReached(dir, a.StartedAt, now) {
						appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
							"pgid":       pgid,
							"reason":     execReason,
							"diagnostic": execDiag,
						})
					}
					continue
				case executorAlive:
					if !deadlineReached(dir, a.StartedAt, now) {
						continue
					}
					res := killGroupVerified(pgid, execID, allowLegacy)
					switch res.outcome {
					case killCompleted:
						if !waitGroupGoneVerified(pgid, execID, 3*time.Second) {
							continue
						}
					case killRefusedRecycled:
						appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
							"pgid":       pgid,
							"reason":     res.reason,
							"diagnostic": res.diagnostic,
						})
					case killRefusedUnverifiable:
						appendEvent(ctx, db, a.ID, "deadline_kill_refused", map[string]any{
							"pgid":       pgid,
							"reason":     res.reason,
							"diagnostic": res.diagnostic,
						})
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
		hostState, hostDiag := hostProcessAlive(dir, current.PID)
		if hostState == hostAlive || hostState == hostUnverifiable {
			return nil
		}
		hostRecycled := hostState == hostRecycled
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

type hostLiveness int

const (
	// hostExited means no OS process holds the host PID.
	hostExited hostLiveness = iota
	// hostAlive means the recorded host process is still running.
	hostAlive
	// hostRecycled means a different process now holds the host PID.
	hostRecycled
	// hostUnverifiable means host identity could not be read or verified (e.g.
	// corrupt/unreadable/PID-mismatched host.identity or OS permission error).
	// Callers must NOT assume the host exited and must preserve attempt state
	// and resources.
	hostUnverifiable
)

// hostProcessAlive reports whether the host process recorded for an attempt is
// still running, recycled, exited, or unverifiable. When host.identity is
// present for pid, the OS start identity is verified before trusting liveness
// so a recycled PID is treated as exited without signaling the unrelated
// process. Corrupt, unreadable, or PID-mismatched identity files and OS query
// errors (including EPERM) return hostUnverifiable rather than treating the
// host as exited or falling back to legacy raw PID checks.
//
// Backward compatibility: genuinely pre-CX-16 attempts with no host.identity
// file (ENOENT) fall back to raw processAlive(pid).
func hostProcessAlive(attemptDir string, pid int) (hostLiveness, string) {
	if pid <= 1 {
		return hostExited, ""
	}
	recorded, loadState, loadDiag := loadHostIdentity(attemptDir, pid)
	switch loadState {
	case identityFileMissing:
		// Documented legacy fallback: genuinely absent host.identity (ENOENT).
		if processAlive(pid) {
			return hostAlive, ""
		}
		return hostExited, ""
	case identityFileInvalid:
		return hostUnverifiable, loadDiag
	}
	status, currentID, err := verifyProcessIdentity(*recorded)
	switch status {
	case identityMatch:
		if processAlive(pid) {
			return hostAlive, ""
		}
		return hostExited, ""
	case identityMismatch:
		return hostRecycled, fmt.Sprintf("host pid %d recycled: recorded start_id %q != current start_id %q", pid, recorded.StartID, currentID)
	case identityExited:
		return hostExited, ""
	default:
		// OS identity query failed (including EPERM / permission denied):
		// cannot confirm host exited, so preserve running state and resources.
		return hostUnverifiable, fmt.Sprintf("host pid %d identity unverifiable: %v", pid, err)
	}
}

type executorGroupState int

const (
	// executorGone means the executor and its entire group have exited.
	executorGone executorGroupState = iota
	// executorAlive means the verified executor (or its orphaned group members,
	// or a legacy group) is still running.
	executorAlive
	// executorRecycled means the executor PID was recycled to an unrelated
	// process; the original group is guaranteed gone and must not be signaled.
	executorRecycled
	// executorUnverifiable means executor identity is corrupt, unreadable,
	// PID-mismatched, missing on a non-legacy attempt, or failed OS lookup
	// (e.g. EPERM). Callers must refuse bare-PID signals and preserve attempt
	// state, browser, and scratch.
	executorUnverifiable
)

// executorGroupAlive reports the liveness/verification state of an attempt's
// executor process group and returns its recorded start identity when valid.
//
// Backward compatibility: only genuinely pre-CX-16 attempts where both
// executor.identity and host.identity are absent (ENOENT) use the documented
// legacy raw processGroupAlive fallback with allowLegacy == true.
func executorGroupAlive(attemptDir string, pgid int) (state executorGroupState, reason string, detail string, recorded *processIdentity, allowLegacy bool) {
	if pgid <= 1 {
		return executorGone, "", "", nil, false
	}
	rec, loadState, loadDiag := loadRecordedIdentity(filepath.Join(attemptDir, executorIdentityName), pgid)
	switch loadState {
	case identityFileMissing:
		if attemptHasHostIdentity(attemptDir) {
			// host.identity exists, proving this is a CX-16+ attempt rather
			// than a legacy pre-upgrade attempt; never fall back to bare PID kill.
			return executorUnverifiable, "identity_missing", fmt.Sprintf("executor pgid %d missing %s on identity-tracked attempt", pgid, executorIdentityName), nil, false
		}
		// Documented legacy fallback: no recorded executor or host identity.
		if processGroupAlive(pgid) {
			return executorAlive, "", "", nil, true
		}
		return executorGone, "", "", nil, true
	case identityFileInvalid:
		return executorUnverifiable, "identity_invalid", loadDiag, nil, false
	}
	// Independently verify an identity-scoped Windows Job Object before
	// trusting leader PID recycling: on Windows, the leader PID may be recycled
	// while orphaned children remain active inside the original Job Object.
	if rec.JobName != "" {
		jState, jErr := queryOwnedJob(rec.JobName)
		switch jState {
		case ownedJobAlive:
			return executorAlive, "", "", rec, false
		case ownedJobUnverifiable:
			return executorUnverifiable, "job_unverifiable", fmt.Sprintf("executor pgid %d owned job %q unverifiable: %v", pgid, rec.JobName, jErr), rec, false
		case ownedJobNotApplicable:
			return executorUnverifiable, "job_unverifiable", fmt.Sprintf("executor pgid %d has windows job %q on non-windows host", pgid, rec.JobName), rec, false
		case ownedJobGone:
			// Owned job has no active processes; fall through to verify leader.
		}
	}
	status, currentID, err := verifyProcessIdentity(*rec)
	switch status {
	case identityMatch:
		if rec.JobName != "" {
			if processAlive(pgid) {
				return executorAlive, "", "", rec, false
			}
			return executorGone, "", "", rec, false
		}
		if processGroupAlive(pgid) || processAlive(pgid) {
			return executorAlive, "", "", rec, false
		}
		return executorGone, "", "", rec, false
	case identityMismatch:
		if rec.JobName == "" {
			// On Windows without an identity-scoped JobName, a bare-PID job
			// object may still hold active descendants from the old executor.
			// Do not settle or clean up resources if its state is active or
			// unverifiable.
			jState, jErr := queryLegacyBareJob(pgid)
			switch jState {
			case ownedJobAlive:
				return executorUnverifiable, "job_ownership_unverified", fmt.Sprintf("executor pgid %d recycled (%q != %q) while unverified windows job object is still active", pgid, rec.StartID, currentID), rec, false
			case ownedJobUnverifiable:
				return executorUnverifiable, "job_unverifiable", fmt.Sprintf("executor pgid %d recycled (%q != %q) and windows job object state unverifiable: %v", pgid, rec.StartID, currentID, jErr), rec, false
			}
		}
		return executorRecycled, "pid_recycled", fmt.Sprintf("executor pgid %d recycled: recorded start_id %q != current start_id %q", pgid, rec.StartID, currentID), rec, false
	case identityExited:
		if rec.JobName != "" {
			// Owned job was already confirmed gone above, and leader exited.
			return executorGone, "", "", rec, false
		}
		if jState, jErr := queryLegacyBareJob(pgid); jState != ownedJobNotApplicable {
			switch jState {
			case ownedJobAlive:
				return executorUnverifiable, "job_ownership_unverified", fmt.Sprintf("executor pgid %d leader exited while unverified windows job object is still active", pgid), rec, false
			case ownedJobUnverifiable:
				return executorUnverifiable, "job_unverifiable", fmt.Sprintf("executor pgid %d leader exited and windows job object state unverifiable: %v", pgid, jErr), rec, false
			case ownedJobGone:
				return executorGone, "", "", rec, false
			}
		}
		// Unix: leader exited. If no processes remain in PGID, the group is gone.
		if !processGroupAlive(pgid) {
			return executorGone, "", "", rec, false
		}
		// Re-verify in case PID was recycled between identityExited and processGroupAlive.
		reStatus, reCurID, reErr := verifyProcessIdentity(*rec)
		switch reStatus {
		case identityMismatch:
			return executorRecycled, "pid_recycled", fmt.Sprintf("executor pgid %d recycled: recorded start_id %q != current start_id %q", pgid, rec.StartID, reCurID), rec, false
		case identityUnverifiable:
			return executorUnverifiable, "identity_unverifiable", fmt.Sprintf("executor pgid %d identity unverifiable: %v", pgid, reErr), rec, false
		}
		// Processes remain in bare PGID without a live verified leader or OS
		// group handle; preserve resources and refuse bare PGID kill.
		return executorUnverifiable, "group_ownership_unverified", fmt.Sprintf("executor pgid %d leader exited while processes remain in unverified bare pgid", pgid), rec, false
	default:
		// OS identity query failed (including EPERM / permission denied):
		// cannot confirm executor exited, so preserve running state and resources.
		return executorUnverifiable, "identity_unverifiable", fmt.Sprintf("executor pgid %d identity unverifiable: %v", pgid, err), rec, false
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
