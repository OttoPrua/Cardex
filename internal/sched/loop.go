package sched

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OttoPrua/Cardex/internal/claims"
	"github.com/OttoPrua/Cardex/internal/classify"
	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/merge"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/stallwake"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

const (
	fillWindow = 2 * time.Hour
	fillMargin = 0.20
	hardDur    = "1h"

	EventPromptMetrics = "prompt_metrics"
)

// Collaborators the default path calls. Tests replace them to observe the call.
var (
	designStep  = loop.DesignStep
	devStep     = loop.DevStep
	buildPrompt = prompt.Build
	deliverMsg  = func(ctx context.Context, msg notify.Message) error {
		return notify.Stub{}.Deliver(ctx, msg)
	}
	chooseRoute = route.Select
	// addWorktree creates the attempt checkout. Tests replace it to insert a
	// card in the window after the review subject is chosen and before the
	// attempt records that choice.
	addWorktree = func(ctx context.Context, req workspace.CreateRequest) (workspace.Worktree, error) {
		return workspace.Git{}.Create(ctx, req)
	}
)

// Runner is one scheduler pass over a CARDEX_HOME.
// A nil Dispose is an error and leaves the harvest unconsumed.
type Runner struct {
	Home   string
	Now    func() time.Time
	Engine func(ctx context.Context, objectiveID string) error
	Prompt func(ctx context.Context, in prompt.Input) (string, error)
	Notify func(ctx context.Context, msg notify.Message) error
	Launch func(ctx context.Context, home, attemptID string) (int, error)
	Script func(card model.Card) ([]byte, bool)
	// Dispose receives each harvested result. New installs loop.Dispose.
	// A nil hook returns an error and leaves the attempt unconsumed.
	// A hook error leaves the attempt unconsumed and does not change the card.
	// Sched does not create a review, enqueue a merge, or read pass/rework.
	Dispose func(ctx context.Context, card *model.Card, res harvest.Result) error
	// rankAnswer runs after Questions stores an answer. New approves 批准.
	rankAnswer func(ctx context.Context, db *store.Store, q model.Question) error
	// Classify is the §7.4 single call. New installs productionClassify.
	// A nil call persists the kind default.
	Classify classify.Call
	// mail is the production deliverer. Design questions and notify share it.
	mail notify.Deliverer
	// tickMu guards tickAt, the in-memory tick_error throttle.
	tickMu sync.Mutex
	tickAt map[string]time.Time
	// noCand is the last route_no_candidate explanation per card; starterAt
	// throttles the fresh-install starter proposal. Both use tickMu.
	noCand    map[string]string
	starterAt time.Time
	// Live local launchers are not durable executor ownership.
	nativeLaunchers sync.Map                                                                    // attempt ID -> live launch token
	spawnNative     func(context.Context, string, string, string) (int, <-chan struct{}, error) // defaults to startDetached
	// balanceOcc is this tick's in-flight projection. It stays empty when
	// balance.mode is omitted or off so dispatch matches the existing baseline.
	balanceOcc      BalanceOccupancy
	balanceOccReady bool
	// quotaResetCache memoizes parsed output.log reset timestamps by attempt ID.
	quotaResetCache map[string]cachedQuotaReset
	// boundDB is the shared store owned by Serve. Runner never closes it.
	boundDB     *store.Store
	mergeMu     sync.Mutex
	mergeSvc    *merge.Service
	mergeCursor int
	// mergeBranchWait records the first objective skipped because another
	// objective holds its (repo, branch) lock. It is not a cursor pin:
	// mergeCursor advances when a later objective is submitted, and stops
	// only when the merge semaphore is full. Once the lock is free, the
	// recorded objective is submitted before other objectives on that branch.
	mergeBranchWait map[string]string
	async           *asyncChecks
	// heartbeatEvery is the wall-clock interval for heartbeats emitted while
	// Tick is still running. Zero uses serveHeartbeat. Tests set a short value.
	heartbeatEvery time.Duration
	// heartbeatNow is the clock for in-tick heartbeat deadlines. Nil uses time.Now.
	// heartbeatWake is signaled when that clock jumps; a nil channel is idle.
	heartbeatNow  func() time.Time
	heartbeatWake <-chan struct{}
	// beforeAcceptanceGate runs after harvest's first card read and before the
	// cancellation re-read that guards cache and acceptance. Tests cancel the
	// card in that window.
	beforeAcceptanceGate func()
	// beforeCloseCanceled runs after harvest loaded the card and before the
	// close transaction. Tests commit a concurrent card edit here.
	beforeCloseCanceled func()
}

// bindStore attaches a caller-owned store (e.g. from Serve) so Tick,
// productionEngine, classify, and deliveries reuse it without opening new pools.
func (r *Runner) bindStore(db *store.Store) {
	if r == nil {
		return
	}
	r.boundDB = db
	r.mergeMu.Lock()
	if db != nil {
		r.mergeSvc = merge.New(db)
	} else {
		r.mergeSvc = nil
	}
	r.mergeMu.Unlock()
}

// mergeService returns the persistent merge.Service bound to r.boundDB when
// db is that shared store, or a per-call service for ephemeral stores.
func (r *Runner) mergeService(db *store.Store) *merge.Service {
	if r == nil || db == nil || r.boundDB != db {
		return merge.New(db)
	}
	r.mergeMu.Lock()
	defer r.mergeMu.Unlock()
	if r.mergeSvc == nil || r.mergeSvc.DB != db {
		r.mergeSvc = merge.New(db)
	}
	return r.mergeSvc
}

// acquireStore returns the bound store (owned=false) when present, or opens a
// new store for r.Home (owned=true).
func (r *Runner) acquireStore() (*store.Store, bool, error) {
	if r != nil && r.boundDB != nil {
		return r.boundDB, false, nil
	}
	db, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		return nil, false, err
	}
	return db, true, nil
}

// New returns the production runner for home with loop.Dispose installed.
func New(home string) *Runner {
	r := &Runner{Home: home}
	r.Dispose = func(ctx context.Context, card *model.Card, res harvest.Result) error {
		return loop.Dispose(loop.WithHome(ctx, home), card, res)
	}
	r.rankAnswer = func(ctx context.Context, db *store.Store, q model.Question) error {
		if strings.TrimSpace(q.Answer) != "批准" {
			return nil
		}
		return loop.FollowRanking(loop.WithHome(ctx, home), db)
	}
	r.ensureMail()
	// DesignStep stays ErrNotImplemented: that export and its test sit outside
	// this lane. The default engine calls loop.New(...).Step directly, then DevStep.
	r.Engine = r.productionEngine
	r.Classify = r.productionClassify
	return r
}

// Questions returns the question service for db with the hook New registered.
// An unhooked question.New only stores the answer.
func (r *Runner) Questions(db *store.Store) question.Service {
	svc := loop.GuardOptionalCompletionAnswers(db, question.New(db, nil))
	if r != nil && r.rankAnswer != nil {
		question.AfterAnswer(svc, func(ctx context.Context, q model.Question) error {
			return r.rankAnswer(ctx, db, q)
		})
	}
	return svc
}

func (r *Runner) now() time.Time {
	if r != nil && r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Tick runs design §6.1 once. A second call with no new facts does not
// launch, merge, schedule, or notify the same work again.
// A step error is recorded and later steps still run. The first of those
// errors is returned after the round. A canceled context stops the round.
func (r *Runner) Tick(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.boundDB != nil {
		return r.tickWithStore(ctx, r.boundDB, true)
	}
	db, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reportServeError(ctx, "store", err)
		fmt.Fprintf(os.Stderr, "tick_error step=%s object=%s error=%s\n", "store", "tick", clipSummary(err.Error()))
		return err
	}
	defer db.Close()
	return r.tickWithStore(ctx, db, false)
}

func (r *Runner) tickWithStore(ctx context.Context, db *store.Store, asyncLifecycle bool) error {
	// Reconciliation belongs to harvest, ranking and schedules to dispatch.
	// Design includes objective acceptance. Backup and serve's lifecycle
	// worker run independently of this sweep.
	reporter := serveReport(ctx)
	ctx = runner.WithCompatibleCredentialEnv(ctx, r.Home)
	ctx = loop.WithSubscriptionTick(ctx, r.Home)
	var first error
	keep := func(err error) bool {
		if err == nil {
			return false
		}
		if ctx.Err() != nil {
			return true
		}
		if first == nil {
			first = err
		}
		return false
	}
	if err := host.ReconcileWithStore(ctx, db, r.Home); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		r.noteTickError(ctx, db, "reconcile", "", "", err)
	}
	if err := r.harvest(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		if !errors.As(err, &tickNoted{}) {
			r.noteTickError(ctx, db, "harvest", "", "", err)
		}
	}
	reporter.finishPhase(tickHarvest)
	if err := r.advance(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		if !errors.As(err, &tickNoted{}) {
			r.noteTickError(ctx, db, "advance", "", "", err)
		}
	}
	reporter.finishPhase(tickDesign)
	if err := r.mergeStep(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		if !errors.As(err, &tickNoted{}) {
			r.noteTickError(ctx, db, "merge", "", "", err)
		}
	}
	reporter.finishPhase(tickMerge)
	// A stored 批准 from question.New is applied here, before dispatch, so this tick routes with the new table.
	if err := loop.FollowRanking(loop.WithStore(loop.WithHome(ctx, r.Home), db), db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		r.noteTickError(ctx, db, "ranking", "", "", err)
	}
	if _, err := r.dispatch(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		if !errors.As(err, &tickNoted{}) {
			r.noteTickError(ctx, db, "dispatch", "", "", err)
		}
	}
	if err := r.schedules(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		r.noteTickError(ctx, db, "schedules", "", "", err)
	}
	reporter.finishPhase(tickDispatch)
	if err := r.notify(ctx, db); err != nil {
		if keep(err) {
			return ctx.Err()
		}
		r.noteTickError(ctx, db, "notify", "", "", err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !asyncLifecycle {
		if err := notify.FlushLifecycle(ctx, db); err != nil {
			if keep(err) {
				return ctx.Err()
			}
			r.noteTickError(ctx, db, "lifecycle", "", "", err)
		}
	}
	reporter.finishPhase(tickNotify)
	return first
}

// acceptanceSuppressed reports that this open attempt must not run acceptance,
// baseline comparison, or acceptance resume.
func (r *Runner) acceptanceSuppressed(ctx context.Context, db *store.Store, card model.Card) (bool, error) {
	if card.Status == model.CardCanceled {
		return true, nil
	}
	if strings.TrimSpace(card.Objective) == "" {
		return false, nil
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return false, err
	}
	return obj.Status == model.ObjectiveCanceled, nil
}

// closeCanceledAttempt consumes an open attempt without Harvest.
// The card, objective, and attempt are re-read inside one write transaction.
// Only the newest attempt may change the card. An older attempt is closed
// on its own so a newer attempt keeps the card and its file claims.
// A running or harvesting card under a canceled objective returns to ready
// (plain cancel does not cascade, and only Status is written). Any other
// non-active status is left as it was. A single-shot card is canceled and
// records single_shot_disposed. A launch or subscription failure keeps that
// outcome instead of no_output. A normalize card fails its accurately linked
// source only when the normalizer itself is canceled or failed. Returning a
// running normalizer to ready leaves the source waiting, so a later pass can
// still apply. A canceled normalizer does not keep a launch failure for
// retry. closed is false when neither the card nor the objective is canceled
// anymore; nothing is written in that case.
// acceptance-pending.v1.json is removed only after the transaction commits,
// and only when this close changed the attempt. That same successful close
// writes an unavailable summary when the checkout is missing or not git.
// A close that finds the attempt already finished leaves its evidence alone.
func (r *Runner) closeCanceledAttempt(ctx context.Context, db *store.Store, card *model.Card, attempt *model.Attempt) (bool, error) {
	if r.beforeCloseCanceled != nil {
		r.beforeCloseCanceled()
	}
	var freshCard model.Card
	var freshAttempt model.Attempt
	closed := false
	mutated := false
	err := db.WithWriteTx(ctx, func(txCtx context.Context) error {
		current, err := db.GetCard(txCtx, card.ID)
		if err != nil {
			return err
		}
		currentAttempt, err := db.GetAttempt(txCtx, attempt.ID)
		if err != nil {
			return err
		}
		freshCard = current
		freshAttempt = currentAttempt
		if currentAttempt.Outcome != "" {
			closed = true
			return nil
		}
		suppressed, err := r.acceptanceSuppressed(txCtx, db, current)
		if err != nil {
			return err
		}
		if !suppressed {
			return nil
		}
		owns, err := attemptOwnsCard(txCtx, db, currentAttempt)
		if err != nil {
			return err
		}
		shot, err := db.SingleShot(txCtx, current.ID)
		if err != nil {
			return err
		}
		if currentAttempt.EndedAt.IsZero() {
			currentAttempt.EndedAt = r.now().UTC()
		}
		currentAttempt.Outcome = terminalUnavailableOutcome(currentAttempt.ErrorClass)
		if currentAttempt.ErrorExcerpt == "" && attempt.ErrorExcerpt != "" {
			currentAttempt.ErrorExcerpt = attempt.ErrorExcerpt
		}
		single := shot.Enabled()
		if owns {
			if single {
				current.Status = model.CardCanceled
				if current.WaitReason == "" {
					current.WaitReason = "single-shot run canceled; no retry authorized"
				}
			} else if current.Status == model.CardRunning || current.Status == model.CardHarvesting {
				// Re-read above keeps a concurrent title or acceptance edit.
				// Only the active status is released, back to ready.
				current.Status = model.CardReady
			}
		}
		if err := db.UpdateAttempt(txCtx, &currentAttempt); err != nil {
			return err
		}
		if owns && (current.Status != freshCard.Status || current.WaitReason != freshCard.WaitReason) {
			if err := db.UpdateCard(txCtx, &current); err != nil {
				return err
			}
		}
		if err := appendSuppressedDisposal(txCtx, db, r.now(), current, currentAttempt, single); err != nil {
			return err
		}
		if owns && !single {
			if err := finishSuppressedNormalize(txCtx, db, current, currentAttempt); err != nil {
				return err
			}
		}
		if err := loop.ReleaseHealthProbeTx(txCtx, db, currentAttempt, r.now(), false); err != nil {
			return err
		}
		freshCard = current
		freshAttempt = currentAttempt
		closed = true
		mutated = true
		return nil
	})
	if err != nil {
		return false, err
	}
	*card = freshCard
	*attempt = freshAttempt
	if !closed {
		return false, nil
	}
	r.releaseAttemptRechecks(ctx, db, attempt.ID)
	if mutated {
		// Best-effort, and only after commit. A failed transaction must keep
		// the pending file so a revived card can still resume acceptance.
		_ = removeAcceptancePendingFile(r.Home, *attempt)
		reportServeEvent(ctx, "transition state=attempt_harvested")
		// A missing or non-git checkout still needs the unavailable summary
		// that settleTerminalUnavailableAttempt writes, so stale stage and
		// short evidence cannot outlive the attempt this close just finished.
		if state, statErr := inspectGitCheckout(attempt.Worktree); statErr == nil && state == checkoutMissing {
			exitCode := 1
			if attempt.Exit != nil {
				exitCode = *attempt.Exit
			}
			if werr := harvest.WriteUnavailableSummary(ctx, r.harvestInput(ctx, db, *card, *attempt, exitCode, nil)); werr != nil {
				_ = noteEvidenceWriteFailed(ctx, db, r.Home, *attempt, werr)
			}
		}
	}
	return true, nil
}

// appendSuppressedDisposal records the disposal that matches this close.
// Single-shot uses single_shot_disposed. Dev and review use dev_disposed,
// the same event st.dispose writes.
func appendSuppressedDisposal(ctx context.Context, db *store.Store, now time.Time, card model.Card, attempt model.Attempt, single bool) error {
	existing, err := db.ListEvents(ctx, "attempt:"+attempt.ID)
	if err != nil {
		return err
	}
	has := func(typ string) bool {
		for _, ev := range existing {
			if ev.Type == typ {
				return true
			}
		}
		return false
	}
	if single && !has("single_shot_disposed") {
		data, err := json.Marshal(map[string]any{
			"card":    card.ID,
			"status":  card.Status,
			"outcome": attempt.Outcome,
			"reason":  card.WaitReason,
		})
		if err != nil {
			return err
		}
		if err := db.AppendEvent(ctx, &model.Event{
			TS:     now.UTC(),
			Entity: "attempt:" + attempt.ID,
			Type:   "single_shot_disposed",
			Data:   data,
		}); err != nil {
			return err
		}
	}
	// A canceled card is terminal. Mark this attempt absorbed in the same
	// transaction so a later step does not apply it again. Source release
	// runs after this returns and commits with this mark. A card returned
	// to ready is not absorbed: its source stays waiting for a later pass.
	if card.Status == model.CardCanceled && !has("loop.absorbed") {
		if err := db.AppendEvent(ctx, &model.Event{
			TS:     now.UTC(),
			Entity: "attempt:" + attempt.ID,
			Type:   "loop.absorbed",
			Data:   []byte(`{}`),
		}); err != nil {
			return err
		}
	}
	if has("dev_disposed") {
		return nil
	}
	return markLaunchDisposed(ctx, db, now, &attempt)
}

// attemptOwnsCard reports that this attempt is the newest one stored for its
// card. A newer attempt, even one that has not ended, is the execution that
// still holds the card. Closing the older row must not change that card.
func attemptOwnsCard(ctx context.Context, db *store.Store, attempt model.Attempt) (bool, error) {
	attempts, err := db.ListAttempts(ctx, attempt.Card)
	if err != nil {
		return false, err
	}
	found := false
	for _, other := range attempts {
		if other.ID == attempt.ID {
			found = true
			continue
		}
		if newerAttempt(other, attempt) {
			return false, nil
		}
	}
	return found, nil
}

func newerAttempt(a, b model.Attempt) bool {
	if a.Index != b.Index {
		return a.Index > b.Index
	}
	if !a.StartedAt.Equal(b.StartedAt) {
		return a.StartedAt.After(b.StartedAt)
	}
	return a.ID > b.ID
}

// finishSuppressedNormalize keeps the normalize failure that deliver used to
// run before this close skipped it. Only a canceled or failed normalizer
// touches the source. An objective cancel that put the normalizer back to
// ready leaves the source waiting, so a later successful pass can apply.
// An accurately linked design, plan, or replan source becomes needs_input
// and gets one failure record when that failure may still apply. Any other
// source is released only when it is still waiting on this exact normalizer.
// Launch failure stays on a failed normalizer so it can be retried. A
// canceled normalizer cannot be retried, so that launch failure releases the
// source too.
func finishSuppressedNormalize(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt) error {
	if card.Kind != model.KindNormalize || len(card.Deps) != 1 || strings.TrimSpace(card.Deps[0]) == "" {
		return nil
	}
	if card.Status != model.CardCanceled && card.Status != model.CardFailed {
		return nil
	}
	if !suppressedNormalizeFailure(card.Status, attempt.Outcome) {
		return nil
	}
	source, err := db.GetCard(ctx, card.Deps[0])
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if source.Objective != card.Objective || strings.TrimSpace(card.Objective) == "" {
		return nil
	}
	if source.Kind == model.KindDesign || source.Kind == model.KindPlan || source.Kind == model.KindReplan {
		return failLinkedDesignNormalize(ctx, db, source, card, attempt)
	}
	// A leftover wait on a canceled, paused, done, or otherwise non-waiting
	// source must not bring that card back to needs_input.
	if source.Status != model.CardWaiting || source.WaitReason != "normalize:"+card.ID {
		return nil
	}
	source.Status = model.CardNeedsInput
	source.WaitReason = ""
	return db.UpdateCard(ctx, &source)
}

// failLinkedDesignNormalize follows the accurate-link checks in applyNormalize.
// The source attempt that planned this normalizer must still be that source's
// newest attempt, and this attempt must still be the normalizer's newest one.
// A source with no attempts uses exactly one card-level normalize_planned
// event on card:<source>, the same compatibility path as normalizationSource.
// A canceled or paused source, or one already absorbed, is left alone.
// An older normalize_blocked hold is applied again only when the source is
// still needs_input, has no question, and still carries that hold's wait text.
func failLinkedDesignNormalize(ctx context.Context, db *store.Store, source, card model.Card, attempt model.Attempt) error {
	if source.Status == model.CardCanceled || source.Status == model.CardPaused {
		return nil
	}
	sourceAttempts, err := db.ListAttempts(ctx, source.ID)
	if err != nil {
		return err
	}
	linked, accurate, err := linkedNormalizeSource(ctx, db, sourceAttempts, source.ID, card.ID)
	if err != nil || !accurate || linked != newestAttemptID(sourceAttempts) {
		return err
	}
	normAttempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return err
	}
	if newestAttemptID(normAttempts) != attempt.ID {
		return nil
	}
	fresh, err := db.GetCard(ctx, source.ID)
	if err != nil {
		return err
	}
	if fresh.Status == model.CardCanceled || fresh.Status == model.CardPaused {
		return nil
	}
	eligible, err := suppressedNormalizeMayApply(ctx, db, fresh, linked, card.ID, attempt.ID, normAttempts)
	if err != nil || !eligible {
		return err
	}
	entity := normalizeLinkEntity(fresh.ID, linked)
	fresh.Status = model.CardNeedsInput
	fresh.WaitReason = fmt.Sprintf("normalization_failed (source attempt %s; normalization %s)", linked, card.ID)
	if err := db.UpdateCard(ctx, &fresh); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{
		"source_card":       source.ID,
		"source_attempt":    linked,
		"normalize":         card.ID,
		"normalize_attempt": attempt.ID,
		"reason":            "normalization_failed",
	})
	if err != nil {
		return err
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: entity, Type: "normalize_blocked", Data: payload}); err != nil {
		return err
	}
	resolved, err := db.HasEvent(ctx, "attempt:"+attempt.ID, "normalize_resolved")
	if err != nil || resolved {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "normalize_resolved", Data: payload})
}

// linkedNormalizeSource uses exactly one recorded planning edge. A source
// with no attempts uses one card-level normalize_planned event on
// card:<source>, the same compatibility path as normalizationSource. The
// returned attempt id stays empty so that failure record is also card-scoped.
func linkedNormalizeSource(ctx context.Context, db *store.Store, attempts []model.Attempt, sourceID, normalizeID string) (string, bool, error) {
	bound := ""
	count := 0
	for _, attempt := range attempts {
		linked, err := attemptPlansNormalize(ctx, db, attempt.ID, sourceID, normalizeID)
		if err != nil {
			return "", false, err
		}
		if !linked {
			continue
		}
		count++
		bound = attempt.ID
	}
	if len(attempts) == 0 {
		ok, err := plansNormalize(ctx, db, "card:"+sourceID, sourceID, "", normalizeID)
		if err != nil || !ok {
			return "", false, err
		}
		return "", true, nil
	}
	return bound, count == 1, nil
}

func attemptPlansNormalize(ctx context.Context, db *store.Store, attemptID, sourceID, normalizeID string) (bool, error) {
	return plansNormalize(ctx, db, "attempt:"+attemptID, sourceID, attemptID, normalizeID)
}

// plansNormalize matches loop.matchesNormalizationPlan. A card-level plan
// (empty attempt id) must name this source card and must not name an attempt.
func plansNormalize(ctx context.Context, db *store.Store, entity, sourceID, attemptID, normalizeID string) (bool, error) {
	events, err := db.ListEvents(ctx, entity)
	if err != nil {
		return false, err
	}
	matches := 0
	for _, event := range events {
		if event.Type != loop.NormalizePlannedEvent {
			continue
		}
		var link struct {
			SourceCard    string `json:"source_card,omitempty"`
			SourceAttempt string `json:"source_attempt,omitempty"`
			Normalize     string `json:"normalize"`
		}
		if json.Unmarshal(event.Data, &link) != nil || link.Normalize != normalizeID {
			return false, nil
		}
		if (link.SourceCard != "" && link.SourceCard != sourceID) ||
			(link.SourceAttempt != "" && link.SourceAttempt != attemptID) ||
			(attemptID == "" && link.SourceCard != sourceID) {
			return false, nil
		}
		matches++
	}
	return matches == 1, nil
}

func normalizeLinkEntity(sourceID, sourceAttempt string) string {
	if sourceAttempt != "" {
		return "attempt:" + sourceAttempt
	}
	return "card:" + sourceID
}

func newestAttemptID(attempts []model.Attempt) string {
	if len(attempts) == 0 {
		return ""
	}
	best := attempts[0]
	for _, other := range attempts[1:] {
		if newerAttempt(other, best) {
			best = other
		}
	}
	return best.ID
}

// suppressedNormalizeMayApply is the sched-side copy of loop's
// normalizationMayApply. A source with no earlier block can take this failure.
// A source still held by an older block on this same normalizer can take a
// newer failure only while its status, question, and wait text are unchanged.
// An absorbed source, a malformed block, or a source the user already moved
// is left alone.
func suppressedNormalizeMayApply(ctx context.Context, db *store.Store, source model.Card, sourceAttempt, normalizeID, normalizeAttempt string, normAttempts []model.Attempt) (bool, error) {
	events, err := db.ListEvents(ctx, normalizeLinkEntity(source.ID, sourceAttempt))
	if err != nil {
		return false, err
	}
	type blockedLink struct {
		SourceCard       string `json:"source_card,omitempty"`
		SourceAttempt    string `json:"source_attempt,omitempty"`
		Normalize        string `json:"normalize"`
		NormalizeAttempt string `json:"normalize_attempt,omitempty"`
		Reason           string `json:"reason,omitempty"`
	}
	var blocks []blockedLink
	for _, event := range events {
		switch event.Type {
		case "loop.absorbed":
			return false, nil
		case "normalize_blocked":
			var old blockedLink
			if json.Unmarshal(event.Data, &old) != nil ||
				old.SourceCard != source.ID || old.SourceAttempt != sourceAttempt ||
				old.Normalize != normalizeID || old.NormalizeAttempt == "" ||
				(old.Reason != "normalization_failed" && old.Reason != "normalization_result_unusable") {
				return false, nil
			}
			blocks = append(blocks, old)
		}
	}
	if len(blocks) == 0 {
		return true, nil
	}
	if source.Status != model.CardNeedsInput || source.WaitQuestionID != "" || normalizeAttempt == "" {
		return false, nil
	}
	indices := make(map[string]int, len(normAttempts))
	var current model.Attempt
	found := false
	for _, candidate := range normAttempts {
		indices[candidate.ID] = candidate.Index
		if !found || candidate.Index > current.Index {
			current = candidate
			found = true
		}
	}
	if !found || current.ID != normalizeAttempt {
		return false, nil
	}
	var latest blockedLink
	var latestIndex int
	for _, old := range blocks {
		index, ok := indices[old.NormalizeAttempt]
		if !ok || index >= current.Index {
			return false, nil
		}
		if latest.NormalizeAttempt == "" || index > latestIndex {
			latest, latestIndex = old, index
		} else if index == latestIndex && old != latest {
			return false, nil
		}
	}
	want := fmt.Sprintf("%s (source attempt %s; normalization %s)", latest.Reason, latest.SourceAttempt, latest.Normalize)
	return source.WaitReason == want, nil
}

func suppressedNormalizeFailure(status model.CardStatus, outcome model.Outcome) bool {
	switch outcome {
	case "", model.OutcomePassed, model.OutcomeViolation:
		return false
	case model.OutcomeLaunchFailed:
		// A canceled normalizer cannot retry a launch. A failed one still can.
		return status == model.CardCanceled
	default:
		return true
	}
}

func removeAcceptancePendingFile(home string, attempt model.Attempt) error {
	if strings.TrimSpace(home) == "" || strings.TrimSpace(attempt.ID) == "" {
		return nil
	}
	path := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), harvest.AcceptancePendingName)
	err := os.Remove(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Mirror Harvest's command selection. An incomplete single-shot receipt
// suppresses acceptance even if commands are configured on the card.
func needsAcceptanceCommand(in harvest.Input) bool {
	if !slices.ContainsFunc(in.Card.Acceptance, func(cmd string) bool { return strings.TrimSpace(cmd) != "" }) {
		return false
	}
	if !in.SingleShot {
		return true
	}
	exit, a := in.SingleShotExit, in.Attempt
	return exit.Stop != "canceled" && in.Card.Kind == model.KindSpike && in.Card.ID == a.Card &&
		exit.Started && exit.GroupGone && a.Worktree != "" && !a.EndedAt.IsZero() &&
		exit.Exit != nil && a.Exit != nil && *exit.Exit == *a.Exit && *a.Exit == in.Exit
}

func harvestJobObsolete(ctx context.Context, db *store.Store, job harvestJobMeta) (bool, error) {
	card, err := db.GetCard(ctx, job.cardID)
	if err != nil || isTerminalCardStatus(card.Status) {
		return err == nil || errors.Is(err, sql.ErrNoRows), err
	}
	if job.objID != "" {
		obj, err := db.GetObjective(ctx, job.objID)
		if err != nil || obj.Status == model.ObjectiveCanceled {
			return err == nil || errors.Is(err, sql.ErrNoRows), err
		}
	}
	attempt, err := db.GetAttempt(ctx, strings.TrimPrefix(job.key, "harvest:"))
	return attempt.Outcome != "" || errors.Is(err, sql.ErrNoRows), err
}

func (r *Runner) harvest(ctx context.Context, db *store.Store) error {
	var first error
	// Keep snapshot keys excluded for this sweep even if a worker commits
	// between ListHarvestableAttempts and the in-flight check below.
	var active []harvestJobMeta
	if r.async != nil {
		active = r.async.SnapshotHarvestJobs()
		for _, job := range active {
			obsolete, err := harvestJobObsolete(ctx, db, job)
			if obsolete {
				r.async.Cancel(job.key)
			} else if err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", job.cardID, err, &first); err != nil {
					return err
				}
			}
		}
	}
	if err := r.retryPendingCaptureQuota(ctx, db, &first); err != nil {
		return err
	}
	attempts, err := db.ListHarvestableAttempts(ctx)
	if err != nil {
		return err
	}
	slices.SortStableFunc(attempts, func(a, b model.Attempt) int {
		return a.EndedAt.Compare(b.EndedAt)
	})
	resumeOn := harvest.ResumePendingEnabled(r.Home)
	for i := range attempts {
		attempt := attempts[i]
		key := "harvest:" + attempt.ID
		if r.async != nil && (r.async.InFlight(key) || slices.ContainsFunc(active, func(j harvestJobMeta) bool { return j.key == key })) {
			continue
		}
		if attempt.Outcome != "" || host.LiveHost(attempt) {
			continue
		}
		if attempt.EndedAt.IsZero() && attempt.Exit == nil {
			continue
		}
		// Only the attempt the classification call created is exempt.
		// A user card whose id starts with cls- stays on this path.
		classifying, err := classificationAttempt(ctx, db, attempt.ID)
		if err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
				return err
			}
			continue
		}
		if classifying {
			if err := r.observePoolFailure(ctx, db, attempt); err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
			if attempt.Outcome == "" {
				attempt.Outcome = model.OutcomeNoOutput
				pctx, cancel := classifyPersistContext(ctx)
				_ = db.UpdateAttempt(pctx, &attempt)
				cancel()
			}
			continue
		}
		card, err := db.GetCard(ctx, attempt.Card)
		if err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
				return err
			}
			continue
		}
		if card.StrictComparison() || attempt.StrictComparison() {
			// The host atomically finishes verified comparisons in their own
			// store record. An unfinished, dead host cannot be replaced with
			// a worktree artifact or scored through generic harvesting.
			if err := r.stopComparison(ctx, db, &card, &attempt, "strict comparison ended without a verified provider result"); err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
			}
			continue
		}
		d := attempt.RouteReason.Dispatch
		if d != nil && d.CompatibleBindingID != "" {
			// An older API1 child produced a CLI stdout envelope, not an
			// authenticated worktree result. Never run generic acceptance
			// or treat a pre-existing .cardex-result.md as its proof.
			var observed *model.Objective
			objective, objErr := db.GetObjective(ctx, card.Objective)
			if objErr == nil {
				observed = &objective
			}
			if err := db.HoldCompatibleAttempt(ctx, card, attempt, observed, r.now()); err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
			}
			continue
		}
		commitEvents, eventErr := db.ListEvents(ctx, "attempt:"+attempt.ID)
		if eventErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, eventErr, &first); err != nil {
				return err
			}
			continue
		}
		captureDetail, captureFailed, commitSucceeded, hostLost := commitCaptureState(commitEvents)
		if !commitSucceeded && !captureFailed {
			receipt, ok, receiptErr := host.ReadCaptureFailure(r.Home, attempt.ID, attempt.PromptPath)
			if receiptErr != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, receiptErr, &first); err != nil {
					return err
				}
				continue
			}
			if ok {
				captureDetail = receipt.Error
				captureFailed = true
				if attempt.ErrorClass == "" && receipt.ErrorClass != "" {
					attempt.ErrorClass = receipt.ErrorClass
				}
				if attempt.ErrorExcerpt == "" && receipt.Excerpt != "" {
					attempt.ErrorExcerpt = receipt.Excerpt
				}
			}
		}
		if !captureFailed && hostLost && !commitSucceeded {
			shot, shotErr := db.SingleShot(ctx, card.ID)
			if shotErr != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, shotErr, &first); err != nil {
					return err
				}
				continue
			}
			if !shot.Enabled() {
				pending, checkErr := uncapturedCandidate(ctx, attempt)
				if checkErr != nil {
					if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, checkErr, &first); err != nil {
						return err
					}
					continue
				}
				if pending {
					captureFailed = true
					captureDetail = "host exited without a capture receipt"
				}
			}
		}
		if captureFailed {
			// Acceptance must not run, and a clean executor exit must not pass
			// or merge. Disposition still voids the card in every objective mode.
			// Record quota/pool observations without letting quota-storage I/O
			// failures block the card from entering needs_input with its question.
			attempt.HeadCommit = ""
			res := harvest.Result{
				Outcome:    model.OutcomeViolation,
				ErrorClass: attempt.ErrorClass,
				Excerpt:    captureFailureExcerpt(captureDetail, attempt.ErrorClass),
			}
			observation := attempt
			observation.Outcome = res.Outcome
			if res.ErrorClass != "" {
				observation.ErrorClass = res.ErrorClass
			}
			quotaErr := r.observeCaptureQuota(ctx, db, observation)
			if quotaErr != nil {
				if err := ensureCaptureQuotaPending(ctx, db, commitEvents, observation); err != nil {
					if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
						return err
					}
					continue
				}
			}
			if err := r.deliverResolved(ctx, db, &card, &attempt, res, false); err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
			if quotaErr == nil && hasPendingCaptureQuota(commitEvents) {
				quotaErr = markCaptureQuotaObserved(ctx, db, attempt.ID)
			}
			if quotaErr != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, quotaErr, &first); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.observeSubscriptionExhaustion(ctx, db, attempt); err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
				return err
			}
			continue
		}
		if err := r.observePoolFailure(ctx, db, attempt); err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
				return err
			}
			continue
		}
		if isTerminalCardStatus(card.Status) {
			state, statErr := inspectGitCheckout(attempt.Worktree)
			switch state {
			case checkoutError:
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, statErr, &first); err != nil {
					return err
				}
				continue
			case checkoutMissing:
				// A canceled card uses the same close as a canceled card whose
				// worktree is still present: single-shot disposal, normalize
				// source release, and removal of acceptance-pending. Other
				// terminal cards keep the residue settlement below.
				if card.Status == model.CardCanceled {
					if strings.TrimSpace(attempt.ErrorExcerpt) == "" {
						attempt.ErrorExcerpt = "worktree unavailable on terminal card"
					}
					break
				}
				settled, settleErr := r.settleTerminalUnavailableAttempt(ctx, db, card, attempt, "worktree unavailable on terminal card")
				if settleErr != nil {
					if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, settleErr, &first); err != nil {
						return err
					}
					continue
				}
				if settled {
					continue
				}
				card, err = db.GetCard(ctx, attempt.Card)
				if err != nil {
					if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
						return err
					}
					continue
				}
			}
		}
		missingWorktree, statErr := worktreeMissing(attempt.Worktree)
		if statErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, statErr, &first); err != nil {
				return err
			}
			continue
		}
		// A canceled attempt uses the same close whether or not its worktree is
		// still a git checkout. closeCanceledAttempt writes the unavailable
		// summary when this close is the one that finishes a missing checkout.
		if suppressed, supErr := r.acceptanceSuppressed(ctx, db, card); supErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, supErr, &first); err != nil {
				return err
			}
			continue
		} else if suppressed {
			closed, err := r.closeCanceledAttempt(ctx, db, &card, &attempt)
			if err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
			if closed {
				continue
			}
		}
		if missingWorktree {
			excerpt := attempt.ErrorExcerpt
			if excerpt == "" {
				excerpt = "host lost"
			}
			res := harvest.Result{Outcome: model.OutcomeNoOutput, Excerpt: excerpt}
			switch attempt.ErrorClass {
			case model.ErrorSubscriptionExhausted:
				res.Outcome, res.ErrorClass = model.OutcomeSubscriptionExhausted, attempt.ErrorClass
			case model.ErrorLaunchFailed:
				res.Outcome, res.ErrorClass = model.OutcomeLaunchFailed, attempt.ErrorClass
			}
			if err := harvest.WriteUnavailableSummary(ctx, r.harvestInput(ctx, db, card, attempt, 1, nil)); err != nil {
				_ = noteEvidenceWriteFailed(ctx, db, r.Home, attempt, err)
			}
			if err := r.deliver(ctx, db, &card, &attempt, res); err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
			}
			continue
		}
		output, _ := os.ReadFile(filepath.Join(roots.AttemptDir(r.Home, attempt.ID, attempt.PromptPath), "output.log"))
		exitCode := 1
		if attempt.Exit != nil {
			exitCode = *attempt.Exit
		}
		input := r.harvestInput(ctx, db, card, attempt, exitCode, output)
		if shot, shotErr := db.SingleShot(ctx, card.ID); shotErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, shotErr, &first); err != nil {
				return err
			}
			continue
		} else if shot.Enabled() {
			input.SingleShot = true
			input.SingleShotDuration = shot.Duration
			input.SingleShotExit, shotErr = db.SingleShotExit(ctx, attempt.ID)
			if shotErr == nil {
				if obj, err := db.GetObjective(ctx, card.Objective); err != nil {
					shotErr = err
				} else if proj, err := db.GetProject(ctx, obj.Project); err != nil {
					shotErr = err
				} else {
					input.SingleShotVerifierRepo = proj.RepoPath
				}
			}
			if shotErr != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, shotErr, &first); err != nil {
					return err
				}
				continue
			}
		}
		// Re-read after the work above. A cancel that landed since the first
		// GetCard must still skip cache, acceptance, and baseline. The earlier
		// snapshot is not a cancellation decision.
		if r.beforeAcceptanceGate != nil {
			r.beforeAcceptanceGate()
		}
		freshCard, freshErr := db.GetCard(ctx, attempt.Card)
		if freshErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, freshErr, &first); err != nil {
				return err
			}
			continue
		}
		card = freshCard
		suppressed, supErr := r.acceptanceSuppressed(ctx, db, card)
		if supErr != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, supErr, &first); err != nil {
				return err
			}
			continue
		}
		if suppressed {
			closed, err := r.closeCanceledAttempt(ctx, db, &card, &attempt)
			if err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
			if closed {
				continue
			}
			// Cancel was undone before the write. Keep SingleShot fields that
			// were filled above; replacing input would zero them.
			input.Card = card
		} else {
			input.Card = card
		}
		var res harvest.Result
		usedCache := false
		if resumeOn && !input.SingleShot {
			res, usedCache, err = r.cachedAcceptancePass(ctx, db, attempt)
			if err != nil {
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
		}
		if r.async != nil && !usedCache && needsAcceptanceCommand(input) {
			if isTerminalCardStatus(card.Status) {
				_, err := r.settleTerminalUnavailableAttempt(ctx, db, card, attempt, "card terminal before acceptance")
				if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
					return err
				}
				continue
			}
			// No queue: a full pool leaves the open attempt for the next sweep.
			r.async.SubmitHarvest(key, card.ID, card.Objective, func(jobCtx context.Context) {
				jobDB, owned, err := r.acquireStore()
				if err == nil {
					if owned {
						defer jobDB.Close()
					}
					err = r.finishHarvest(jobCtx, jobDB, input, res, false, resumeOn)
				}
				if err != nil {
					r.noteTickError(jobCtx, jobDB, "harvest", "card", card.ID, err)
				}
			})
			continue
		}
		if err := r.finishHarvest(ctx, db, input, res, usedCache, resumeOn); err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, &first); err != nil {
				return err
			}
		}
	}
	return first
}

func (r *Runner) finishHarvest(ctx context.Context, db *store.Store, input harvest.Input, res harvest.Result, usedCache, resumeOn bool) error {
	card, attempt := input.Card, input.Attempt
	deliverCtx := ctx
	if !usedCache {
		var err error
		res, err = harvest.Harvest(ctx, input)
		if err != nil {
			if workspace.IsNotRepository(err) {
				freshCard, freshErr := db.GetCard(ctx, attempt.Card)
				if freshErr == nil && isTerminalCardStatus(freshCard.Status) {
					if state, _ := inspectGitCheckout(attempt.Worktree); state == checkoutMissing {
						settled, settleErr := r.settleTerminalUnavailableAttempt(ctx, db, freshCard, attempt, "worktree is not a git repository on terminal card")
						if settled || settleErr != nil {
							return settleErr
						}
					}
				}
			}
			return err
		}
		if resumeOn {
			rctx, cancel := harvest.ResumeContext(ctx)
			defer cancel()
			next, applied, err := r.resumeAcceptance(rctx, db, attempt, res)
			if err != nil {
				return err
			}
			if applied {
				res, deliverCtx = next, rctx
			}
		}
	}
	if err := deliverCtx.Err(); err != nil {
		return err
	}
	if fam := r.attemptFamilyOf(ctx, db, attempt); fam != "" && card.AuthorFamily == "" {
		card.AuthorFamily = fam
	}
	var kept []model.Claim
	for _, claim := range res.Claims {
		if strings.TrimSpace(claim.Path) == "" {
			continue
		}
		kept = append(kept, claim)
	}
	if len(kept) > 0 {
		card.Claims = kept
	}
	if err := r.deliver(deliverCtx, db, &card, &attempt, res); err != nil {
		return err
	}
	if res.EvidenceErr != nil {
		_ = noteEvidenceWriteFailed(ctx, db, r.Home, attempt, res.EvidenceErr)
	}
	return nil
}

const (
	eventCaptureQuotaPending  = "capture_quota_pending"
	eventCaptureQuotaObserved = "capture_quota_observed"
)

type captureQuotaPendingPayload struct {
	ErrorClass   model.ErrorClass `json:"error_class,omitempty"`
	ErrorExcerpt string           `json:"error_excerpt,omitempty"`
}

func hasPendingCaptureQuota(events []model.Event) bool {
	pending := false
	for _, ev := range events {
		switch ev.Type {
		case eventCaptureQuotaPending:
			pending = true
		case eventCaptureQuotaObserved:
			pending = false
		}
	}
	return pending
}

func ensureCaptureQuotaPending(ctx context.Context, db *store.Store, events []model.Event, attempt model.Attempt) error {
	if hasPendingCaptureQuota(events) {
		return nil
	}
	raw, err := json.Marshal(captureQuotaPendingPayload{
		ErrorClass:   attempt.ErrorClass,
		ErrorExcerpt: attempt.ErrorExcerpt,
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attempt.ID,
		Type:   eventCaptureQuotaPending,
		Data:   raw,
	})
}

func markCaptureQuotaObserved(ctx context.Context, db *store.Store, attemptID string) error {
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attemptID,
		Type:   eventCaptureQuotaObserved,
		Data:   []byte(`{}`),
	})
}

func (r *Runner) observeSubscriptionExhaustion(ctx context.Context, db *store.Store, attempt model.Attempt) error {
	if attempt.ErrorClass != model.ErrorSubscriptionExhausted {
		return nil
	}
	d := attempt.RouteReason.Dispatch
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, attempt.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if d != nil {
			if d.Runner != "" && d.Runner != ch.Runner {
				return nil
			}
			if d.ExhaustionPoolID != "" && d.ExhaustionPoolID != quota.PoolForChannel(r.Home, ch).Identity() {
				// A running attempt cannot report against a newly selected account.
				return nil
			}
		}
		if d == nil || d.Runner == ch.Runner {
			return quota.SaveGrokExhaustion(r.Home, ch, attempt.EndedAt)
		}
		return nil
	})
	if err == nil {
		loop.InvalidateSubscriptionTick(ctx)
	}
	return err
}

func (r *Runner) observeCaptureQuota(ctx context.Context, db *store.Store, attempt model.Attempt) error {
	if err := r.observeSubscriptionExhaustion(ctx, db, attempt); err != nil {
		return err
	}
	if err := r.observePoolFailure(ctx, db, attempt); err != nil {
		return err
	}
	if err := r.observePoolProbeResult(ctx, db, attempt); err != nil {
		return err
	}
	return r.observeSuspectedPoolResult(ctx, db, attempt)
}

func (r *Runner) retryPendingCaptureQuota(ctx context.Context, db *store.Store, first *error) error {
	events, err := db.ListEventsByTypes(ctx, eventCaptureQuotaPending, eventCaptureQuotaObserved)
	if err != nil {
		return err
	}
	var order []string
	pending := map[string]captureQuotaPendingPayload{}
	observed := map[string]bool{}
	for _, ev := range events {
		id, ok := strings.CutPrefix(ev.Entity, "attempt:")
		if !ok || id == "" {
			continue
		}
		switch ev.Type {
		case eventCaptureQuotaPending:
			if _, exists := pending[id]; !exists {
				order = append(order, id)
			}
			var p captureQuotaPendingPayload
			_ = json.Unmarshal(ev.Data, &p)
			pending[id] = p
			observed[id] = false
		case eventCaptureQuotaObserved:
			observed[id] = true
		}
	}
	for _, id := range order {
		if observed[id] {
			continue
		}
		attempt, err := db.GetAttempt(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			if err := r.keepStep(ctx, db, "harvest", "attempt", id, err, first); err != nil {
				return err
			}
			continue
		}
		if attempt.Outcome == "" {
			// Still harvestable; the main harvest loop handles disposition and quota.
			continue
		}
		p := pending[id]
		if p.ErrorClass != "" {
			attempt.ErrorClass = p.ErrorClass
		}
		attempt.ErrorExcerpt = p.ErrorExcerpt
		if err := r.observeCaptureQuota(ctx, db, attempt); err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, first); err != nil {
				return err
			}
			continue
		}
		if err := markCaptureQuotaObserved(ctx, db, attempt.ID); err != nil {
			if err := r.keepStep(ctx, db, "harvest", "card", attempt.Card, err, first); err != nil {
				return err
			}
			continue
		}
	}
	return nil
}

func worktreeMissing(path string) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return true, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if isPathAbsent(err) {
			return true, nil
		}
		return false, err
	}
	return !info.IsDir(), nil
}

func uncapturedCandidate(ctx context.Context, attempt model.Attempt) (bool, error) {
	state, err := inspectGitCheckout(attempt.Worktree)
	switch state {
	case checkoutMissing:
		return false, nil
	case checkoutError:
		return false, err
	}
	if _, err := os.Stat(filepath.Join(attempt.Worktree, ".cardex-result.md")); err == nil {
		return true, nil
	} else if !isPathAbsent(err) {
		return false, err
	}
	status, err := stageGitOutput(ctx, attempt.Worktree, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return false, err
	}
	if status != "" {
		return true, nil
	}
	if attempt.BaseCommit == "" {
		return false, nil
	}
	head, err := stageGitOutput(ctx, attempt.Worktree, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	return head != attempt.BaseCommit, nil
}

// commitCaptureFailure reports the latest workspace_commit or recovered
// lost-host capture error. A later workspace_commit success receipt, including
// a clean review that records an empty head, wins.
func commitCaptureFailure(events []model.Event) (string, bool) {
	detail, failed, _, _ := commitCaptureState(events)
	return detail, failed
}

func commitCaptureState(events []model.Event) (detail string, failed, committed, hostLost bool) {
	for _, event := range events {
		switch event.Type {
		case "workspace_commit":
			var payload struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(event.Data, &payload) != nil {
				continue
			}
			detail = strings.TrimSpace(payload.Error)
			failed = detail != ""
			committed = !failed
			hostLost = false
		case "host_lost":
			hostLost = true
			var payload struct {
				CaptureError string `json:"capture_error"`
			}
			if json.Unmarshal(event.Data, &payload) != nil {
				continue
			}
			if msg := strings.TrimSpace(payload.CaptureError); msg != "" {
				detail = msg
				failed = true
				committed = false
			}
		}
	}
	return detail, failed, committed, hostLost
}

func captureFailureExcerpt(detail string, class model.ErrorClass) string {
	text := "Candidate capture failed"
	if detail = strings.TrimSpace(detail); detail != "" {
		text += ": " + detail
	}
	suffix := ""
	if class != "" {
		suffix = " (error_class=" + string(class) + ")"
	}
	return textclip.TruncateHead(text, 400-len(suffix)) + suffix
}

func isTerminalCardStatus(status model.CardStatus) bool {
	switch status {
	case model.CardDone, model.CardMerged, model.CardCanceled, model.CardFailed:
		return true
	default:
		return false
	}
}

type checkoutState int

const (
	checkoutPresent checkoutState = iota
	checkoutMissing
	checkoutError
)

func isPathAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func inspectGitCheckout(dir string) (checkoutState, error) {
	if strings.TrimSpace(dir) == "" {
		return checkoutMissing, nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		if isPathAbsent(err) {
			return checkoutMissing, nil
		}
		return checkoutError, err
	}
	if !info.IsDir() {
		return checkoutMissing, nil
	}
	gitPath := filepath.Join(dir, ".git")
	ginfo, err := os.Lstat(gitPath)
	if err != nil {
		if isPathAbsent(err) {
			return checkoutMissing, nil
		}
		return checkoutError, err
	}
	if ginfo.Mode()&os.ModeSymlink != 0 {
		ginfo, err = os.Stat(gitPath)
		if err != nil {
			if isPathAbsent(err) {
				return checkoutMissing, nil
			}
			return checkoutError, err
		}
	}
	if ginfo.IsDir() {
		if _, err := os.Stat(filepath.Join(gitPath, "HEAD")); err != nil {
			if isPathAbsent(err) {
				return checkoutMissing, nil
			}
			return checkoutError, err
		}
		return checkoutPresent, nil
	}
	if !ginfo.Mode().IsRegular() {
		return checkoutMissing, nil
	}
	raw, err := os.ReadFile(gitPath)
	if err != nil {
		if isPathAbsent(err) {
			return checkoutMissing, nil
		}
		return checkoutError, err
	}
	target, ok := parseGitDirPointer(raw)
	if !ok {
		return checkoutMissing, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	tinfo, err := os.Stat(target)
	if err != nil {
		if isPathAbsent(err) {
			return checkoutMissing, nil
		}
		return checkoutError, err
	}
	if !tinfo.IsDir() {
		return checkoutMissing, nil
	}
	if _, err := os.Stat(filepath.Join(target, "HEAD")); err != nil {
		if isPathAbsent(err) {
			return checkoutMissing, nil
		}
		return checkoutError, err
	}
	return checkoutPresent, nil
}

func parseGitDirPointer(raw []byte) (string, bool) {
	line := strings.TrimRight(string(raw), "\r\n")
	if strings.ContainsAny(line, "\r\n") {
		return "", false
	}
	const prefix = "gitdir: "
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	target := line[len(prefix):]
	if target == "" {
		return "", false
	}
	return target, true
}

func terminalUnavailableOutcome(errClass model.ErrorClass) model.Outcome {
	switch errClass {
	case model.ErrorSubscriptionExhausted:
		return model.OutcomeSubscriptionExhausted
	case model.ErrorLaunchFailed:
		return model.OutcomeLaunchFailed
	default:
		return model.OutcomeNoOutput
	}
}

// settleTerminalUnavailableAttempt closes out an ended attempt on an already-terminal
// card when checkout or acceptance is unavailable, without mutating
// the card status or emitting a recurring tick_error. It also atomically writes
// dev_disposed and loop.absorbed inside the same write transaction so a
// subsequent advance() / disposeAll() / Step() never revives the terminal card,
// while leaving research backfill (loop.unanswered) to loop.Step().
func (r *Runner) settleTerminalUnavailableAttempt(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt, defaultExcerpt string) (bool, error) {
	settled := false
	updated := false
	var persisted model.Attempt
	now := r.now().UTC()
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		currentCard, err := db.GetCard(tx, attempt.Card)
		if errors.Is(err, sql.ErrNoRows) {
			settled = true
			return nil
		}
		if err != nil {
			return err
		}
		if !isTerminalCardStatus(currentCard.Status) {
			return nil
		}
		currentAttempt, err := db.GetAttempt(tx, attempt.ID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && currentAttempt.Outcome != "") {
			settled = true
			return nil
		}
		if err != nil {
			return err
		}
		currentAttempt.Outcome = terminalUnavailableOutcome(currentAttempt.ErrorClass)
		if strings.TrimSpace(currentAttempt.ErrorExcerpt) == "" {
			currentAttempt.ErrorExcerpt = defaultExcerpt
		}
		if err := db.UpdateAttempt(tx, &currentAttempt); err != nil {
			return err
		}
		entity := "attempt:" + currentAttempt.ID
		existing, err := db.ListEvents(tx, entity)
		if err != nil {
			return err
		}
		hasEvent := func(typ string) bool {
			for _, ev := range existing {
				if ev.Type == typ {
					return true
				}
			}
			return false
		}
		if !hasEvent("dev_disposed") {
			if err := markLaunchDisposed(tx, db, now, &currentAttempt); err != nil {
				return err
			}
		}
		if !hasEvent("loop.absorbed") {
			if err := db.AppendEvent(tx, &model.Event{
				TS:     now,
				Entity: entity,
				Type:   "loop.absorbed",
				Data:   []byte(`{}`),
			}); err != nil {
				return err
			}
		}
		if err := loop.ReleaseHealthProbeTx(tx, db, currentAttempt, now, false); err != nil {
			return err
		}
		persisted = currentAttempt
		settled = true
		updated = true
		return nil
	})
	if err != nil || !settled {
		return settled, err
	}
	r.releaseAttemptRechecks(ctx, db, attempt.ID)
	if updated {
		exitCode := 1
		if persisted.Exit != nil {
			exitCode = *persisted.Exit
		}
		if werr := harvest.WriteUnavailableSummary(ctx, r.harvestInput(ctx, db, card, persisted, exitCode, nil)); werr != nil {
			_ = noteEvidenceWriteFailed(ctx, db, r.Home, persisted, werr)
		}
		reportServeEvent(ctx, "transition state=attempt_harvested")
	}
	return true, nil
}

func projectScratch(ctx context.Context, db *store.Store, objectiveID string) string {
	obj, err := db.GetObjective(ctx, objectiveID)
	if err != nil {
		return ""
	}
	p, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		return ""
	}
	return p.ScratchDir
}

func routeIdentity(rt model.Route) model.Route {
	return model.Route{Channel: rt.Channel, Model: rt.Model}
}

func (r *Runner) harvestInput(ctx context.Context, db *store.Store, card model.Card, attempt model.Attempt, exitCode int, output []byte) harvest.Input {
	in := harvest.Input{
		Attempt:    attempt,
		Card:       card,
		Exit:       exitCode,
		Output:     output,
		ErrorClass: attempt.ErrorClass,
		Repo:       attempt.Worktree,
		Home:       r.Home,
		Scratch:    projectScratch(ctx, db, card.Objective),
	}
	if d := attempt.RouteReason.Dispatch; d != nil {
		in.Runner = string(d.Runner)
		in.ExpectedChannel, in.ExpectedModel, in.ExpectedTier = d.Channel, d.Model, string(d.Tier)
		in.ExpectedSpeed = d.Speed
		return in
	}
	if attempt.Route.Channel != "" {
		if ch, err := db.GetChannel(ctx, attempt.Route.Channel); err == nil {
			in.Runner = string(ch.Runner)
		}
	}
	var obj model.Objective
	var channels []model.Channel
	var pos []model.Positioning
	if card.Channel == "" && card.Model == "" && card.Objective != "" {
		obj, _ = db.GetObjective(ctx, card.Objective)
		if obj.Channel != "" || obj.Model != "" {
			channels, _ = db.ListChannels(ctx)
			pos, _ = db.ListPositioning(ctx)
		}
	}
	d := dispatchExpectation(card, obj, model.TierNone, channels, pos)
	in.ExpectedChannel, in.ExpectedModel, in.ExpectedTier = d.Channel, d.Model, string(d.Tier)
	in.ExpectedSpeed = card.Speed
	return in
}

// noteEvidenceWriteFailed records one event for a failed acceptance.log or
// result.md write. The payload names the attempt directory, not the file bodies.
func noteEvidenceWriteFailed(ctx context.Context, db *store.Store, home string, attempt model.Attempt, cause error) error {
	raw, err := json.Marshal(map[string]string{
		"attempt_id": attempt.ID,
		"path":       roots.EvidenceRef(home, attempt.ID, attempt.PromptPath, ""),
		"error":      cause.Error(),
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attempt.ID,
		Type:   "evidence_write_failed",
		Data:   raw,
	})
}

// deliver hands the harvested result to the disposition collaborator.
// The attempt is stored as consumed, and the card is written, only after
// that call returns nil. A nil collaborator is an error and changes nothing.
// Sched does not turn a passed dev into a review, enqueue the reviewed card,
// or scan the body for pass/rework.
func (r *Runner) deliver(ctx context.Context, db *store.Store, card *model.Card, attempt *model.Attempt, res harvest.Result) error {
	return r.deliverResolved(ctx, db, card, attempt, res, true)
}

func (r *Runner) deliverResolved(ctx context.Context, db *store.Store, card *model.Card, attempt *model.Attempt, res harvest.Result, observeQuota bool) error {
	if r == nil || r.Dispose == nil {
		return fmt.Errorf("sched: harvest disposition is not installed")
	}
	if observeQuota {
		observation := *attempt
		observation.Outcome = res.Outcome
		if err := r.observePoolProbeResult(ctx, db, observation); err != nil {
			return err
		}
		if res.ErrorClass != "" {
			observation.ErrorClass = res.ErrorClass
		}
		if err := r.observeSuspectedPoolResult(ctx, db, observation); err != nil {
			return err
		}
	}
	var receipt loop.DispositionReceipt
	ctx = loop.WithAtomicAttempt(loop.WithDispositionReceipt(loop.WithStore(loop.WithAttempt(ctx, attempt.ID), db), &receipt), attempt)
	if err := r.Dispose(ctx, card, res); err != nil {
		return err
	}
	if receipt.HeldAttempt {
		return nil
	}
	if !receipt.PersistedAttempt {
		attempt.Outcome = res.Outcome
		if res.ErrorClass != "" {
			attempt.ErrorClass = res.ErrorClass
		}
		if attempt.ErrorExcerpt == "" {
			attempt.ErrorExcerpt = res.Excerpt
		}
	}
	if !receipt.IgnoredStale && !receipt.PersistedCard {
		if err := db.UpdateCard(ctx, card); err != nil {
			return err
		}
	}
	if !receipt.PersistedAttempt {
		if err := db.UpdateAttempt(ctx, attempt); err != nil {
			return err
		}
	}
	if card != nil {
		// Acceptance coordinates only. Integration failures stay on the merge
		// path, which this card does not edit.
		r.recordFailureLocators(ctx, db, *card, *attempt)
	}
	reportServeEvent(ctx, "transition state=attempt_harvested")
	return nil
}

func (r *Runner) attemptFamilyOf(ctx context.Context, db *store.Store, attempt model.Attempt) string {
	for _, candidate := range attempt.RouteReason.Candidates {
		if candidate.Channel == attempt.Route.Channel && candidate.Model == attempt.Route.Model && candidate.Family != "" {
			return candidate.Family
		}
	}
	return r.familyOf(ctx, db, attempt.Route.Channel)
}

func (r *Runner) familyOf(ctx context.Context, db *store.Store, channelID string) string {
	if channelID == "" {
		return ""
	}
	ch, err := db.GetChannel(ctx, channelID)
	if err != nil {
		return ""
	}
	return ch.Family
}

func (r *Runner) advance(ctx context.Context, db *store.Store) error {
	ctx = loop.WithNoticeSweep(ctx)
	objs, err := db.ListSchedulingObjectives(ctx)
	if err != nil {
		return err
	}
	reporter := serveReport(ctx)
	var first error
	for _, obj := range objs {
		if obj.Mode != model.ModeAuto {
			continue
		}
		var stepErr error
		switch obj.Status {
		case model.ObjectiveDoneCandidate:
			// Comparison candidates keep their exact manual-only continuation.
			// Ordinary candidates only auto-integrate when the project explicitly
			// enables auto_after_approval and a bound candidate approval exists.
			if err := loop.ResumeOptionalComparisonCandidate(ctx, db, obj); err != nil {
				stepErr = err
			} else {
				stepErr = loop.ResumeOrdinaryCandidate(ctx, db, obj)
			}
		case model.ObjectiveActive:
			if r.Engine != nil {
				stepErr = r.Engine(ctx, obj.ID)
			} else {
				stepErr = designStep(ctx, obj.ID)
				if stepErr == nil || errors.Is(stepErr, loop.ErrNotImplemented) {
					stepErr = devStep(ctx, obj.ID)
				}
			}
		default:
			continue
		}
		// Only completed objective steps signal progress. A stuck step must
		// still be visible to the watchdog.
		if reporter != nil && reporter.progress != nil {
			reporter.progress()
		}
		if stepErr == nil || errors.Is(stepErr, loop.ErrNotImplemented) {
			continue
		}
		if err := r.keepStep(ctx, db, "advance", "objective", obj.ID, stepErr, &first); err != nil {
			return err
		}
	}
	return first
}

func mergeJobObsolete(ctx context.Context, db *store.Store, svc *merge.Service, job mergeJobMeta) (bool, error) {
	if job.objID == "" {
		return false, nil
	}
	obj, err := db.GetObjective(ctx, job.objID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, nil
		}
		return false, err
	}
	if obj.Status == model.ObjectiveCanceled {
		return true, nil
	}
	if svc != nil {
		if cardID := svc.ActiveCard(job.lockKey, job.objID); cardID != "" {
			card, err := db.GetCard(ctx, cardID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return true, nil
				}
				return false, err
			}
			if card.Status != model.CardMergeQueued {
				return true, nil
			}
		}
	}
	return false, nil
}

func mergeObjectiveLockKey(ctx context.Context, db *store.Store, obj model.Objective) string {
	if proj, err := db.GetProject(ctx, obj.Project); err == nil && strings.TrimSpace(proj.RepoPath) != "" {
		return merge.MergeLockKey(proj.RepoPath, obj.IntegrationBranch)
	}
	return merge.MergeLockKey("obj:"+obj.ID, obj.IntegrationBranch)
}

func (r *Runner) mergeStep(ctx context.Context, db *store.Store) error {
	q := r.mergeService(db)
	var first error
	if r.async != nil {
		for _, job := range r.async.SnapshotMergeJobs() {
			obsolete, err := mergeJobObsolete(ctx, db, q, job)
			if obsolete {
				r.async.Cancel(job.lockKey)
			} else if err != nil {
				if err := r.keepStep(ctx, db, "merge", "objective", job.objID, err, &first); err != nil {
					return err
				}
			}
		}
	}
	var reconcileErr error
	if r.async != nil {
		reconcileErr = q.ReconcilePendingSkipping(ctx, r.async.InFlightMerge)
	} else {
		reconcileErr = q.ReconcilePending(ctx)
	}
	if reconcileErr != nil {
		if err := r.keepStep(ctx, db, "merge_reconcile", "store", "", reconcileErr, &first); err != nil {
			return err
		}
	}
	objs, err := db.ListMergeObjectives(ctx)
	if err != nil {
		return err
	}
	if r.async == nil {
		for _, obj := range objs {
			if err := q.Step(ctx, obj.ID); err != nil {
				if err := r.keepStep(ctx, db, "merge", "objective", obj.ID, err, &first); err != nil {
					return err
				}
				continue
			}
			if obj.Mode == model.ModeManual && obj.Status == model.ObjectiveActive && obj.Review == string(model.ReviewBatch) {
				if err := loop.MaybeReviewBatch(ctx, db, obj.ID); err != nil {
					if err := r.keepStep(ctx, db, "batch_review", "objective", obj.ID, err, &first); err != nil {
						return err
					}
				}
			}
		}
		return first
	}
	n := len(objs)
	if n == 0 {
		return first
	}
	start := r.mergeCursor % n
	if start < 0 {
		start = 0
	}
	// deferred pins mergeCursor only when SubmitMerge loses the semaphore.
	// A shared-branch skip records the waiter instead, so a later submit on
	// a free branch can still rotate the cursor past the held branch.
	deferred := false
	pin := func(idx int) {
		if !deferred {
			r.mergeCursor = idx
			deferred = true
		}
	}
	listed := make(map[string]struct{}, n)
	for i := range objs {
		listed[objs[i].ID] = struct{}{}
	}
	dropWait := func(lockKey, objID string) {
		if r.mergeBranchWait[lockKey] == objID {
			delete(r.mergeBranchWait, lockKey)
		}
	}
	// waiterStillPending reports whether lockKey's recorded waiter should
	// still outrank other objectives on that branch.
	waiterStillPending := func(lockKey, self string) (string, bool, error) {
		waitID := r.mergeBranchWait[lockKey]
		if waitID == "" || waitID == self {
			return waitID, false, nil
		}
		if _, ok := listed[waitID]; !ok {
			dropWait(lockKey, waitID)
			return "", false, nil
		}
		still, err := q.HasPendingWork(ctx, waitID)
		if err != nil || !still {
			if err == nil {
				dropWait(lockKey, waitID)
			}
			return waitID, false, err
		}
		return waitID, true, nil
	}
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		obj := objs[idx]
		lockKey := mergeObjectiveLockKey(ctx, db, obj)
		owner, held := r.async.InFlightMergeOwner(lockKey)
		if held && owner == obj.ID {
			continue
		}
		pending, err := q.HasPendingWork(ctx, obj.ID)
		if err != nil {
			if err := r.keepStep(ctx, db, "merge", "objective", obj.ID, err, &first); err != nil {
				return err
			}
			continue
		}
		if !pending {
			dropWait(lockKey, obj.ID)
			// The branch owner is still writing. Reviewing the same ref now
			// races that write and surfaces a transient batch_review tick_error.
			if !held && obj.Mode == model.ModeManual && obj.Status == model.ObjectiveActive && obj.Review == string(model.ReviewBatch) {
				if err := loop.MaybeReviewBatch(ctx, db, obj.ID); err != nil {
					if err := r.keepStep(ctx, db, "batch_review", "objective", obj.ID, err, &first); err != nil {
						return err
					}
				}
			}
			continue
		}
		if held {
			waitID, waiting, err := waiterStillPending(lockKey, obj.ID)
			if err != nil {
				if err := r.keepStep(ctx, db, "merge", "objective", obj.ID, err, &first); err != nil {
					return err
				}
				continue
			}
			if !waiting && waitID != obj.ID {
				if r.mergeBranchWait == nil {
					r.mergeBranchWait = make(map[string]string)
				}
				r.mergeBranchWait[lockKey] = obj.ID
			}
			continue
		}
		if _, waiting, err := waiterStillPending(lockKey, obj.ID); err != nil {
			if err := r.keepStep(ctx, db, "merge", "objective", obj.ID, err, &first); err != nil {
				return err
			}
			continue
		} else if waiting {
			continue
		}
		objCopy := obj
		ok := r.async.SubmitMerge(lockKey, objCopy.ID, func(jobCtx context.Context) {
			jobDB, owned, err := r.acquireStore()
			if err != nil {
				r.noteTickError(jobCtx, nil, "merge", "objective", objCopy.ID, err)
				return
			}
			if owned {
				defer jobDB.Close()
			}
			jobSvc := r.mergeService(jobDB)
			if err := jobSvc.Step(jobCtx, objCopy.ID); err != nil {
				r.noteTickError(jobCtx, jobDB, "merge", "objective", objCopy.ID, err)
				return
			}
			if jobCtx.Err() != nil {
				return
			}
			if objCopy.Mode == model.ModeManual && objCopy.Status == model.ObjectiveActive && objCopy.Review == string(model.ReviewBatch) {
				if err := loop.MaybeReviewBatch(jobCtx, jobDB, objCopy.ID); err != nil {
					r.noteTickError(jobCtx, jobDB, "batch_review", "objective", objCopy.ID, err)
				}
			}
		})
		if ok {
			dropWait(lockKey, objCopy.ID)
			if !deferred {
				r.mergeCursor = (idx + 1) % n
			}
		} else {
			pin(idx)
		}
	}
	return first
}

func (r *Runner) dispatch(ctx context.Context, db *store.Store) (map[string]bool, error) {
	if err := releaseDueBackoff(ctx, db, r.now()); err != nil {
		return nil, err
	}
	used := map[string]bool{}
	cards, err := db.ListDispatchCards(ctx)
	if err != nil {
		return nil, err
	}
	attempts, err := db.ListOpenAttempts(ctx)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	strictCards := map[string]bool{}
	for _, card := range cards {
		if card.StrictDeps {
			strictCards[card.ID] = true
		}
	}
	strictPrepared := map[string]bool{}
	inUse := map[string]int{}
	for _, attempt := range attempts {
		if host.LiveHost(attempt) {
			live[attempt.Card] = true
		}
		if strictCards[attempt.Card] && attempt.PID == 0 && attemptOpen(attempt) {
			strictPrepared[attempt.Card] = true
		}
	}
	objs, err := db.ListSchedulingObjectives(ctx)
	if err != nil {
		return nil, err
	}
	objByID := map[string]model.Objective{}
	for _, obj := range objs {
		objByID[obj.ID] = obj
	}
	for i, card := range cards {
		if objByID[card.Objective].Status != model.ObjectiveActive || !loop.WaitingForSubscriptionRetry(card) {
			continue
		}
		if err := loop.ResumeSubscriptionRetry(ctx, db, r.Home, card, r.now()); err != nil {
			return nil, err
		}
		fresh, err := db.GetCard(ctx, card.ID)
		if err != nil {
			return nil, err
		}
		cards[i] = fresh
	}
	if err := r.releaseRetainedCheckoutWaits(ctx, db, cards, objByID); err != nil {
		return nil, err
	}
	if err := releasePreparedRetainedWaits(ctx, db, cards, attempts); err != nil {
		return nil, err
	}
	if err := r.stopAbandonedSingleShots(ctx, db, cards); err != nil {
		return nil, err
	}
	provisional := make(map[string]model.Card)
	for _, c := range cards {
		if c.Status == model.CardReady || (c.Status == model.CardWaiting && c.WaitReason == model.PreparedRetainedCheckoutWait) || c.GeneratedFileClaimWait() {
			provisional[c.ID] = c
		}
	}
	for _, a := range attempts {
		if !attemptOccupies(a) {
			continue
		}
		// A local launcher occupies capacity before its durable host claim.
		// This also precedes the ordinary and strict provisional exclusions.
		if r.nativeLaunchPending(a.ID) {
			inUse[a.Route.Channel]++
			continue
		}
		if strictCards[a.Card] && a.PID == 0 {
			continue
		}
		if c, ok := provisional[a.Card]; ok && !live[a.Card] && a.PID == 0 {
			unstarted, err := db.IsProvisionalRetainedPreparation(ctx, c, a)
			if err != nil {
				return nil, err
			}
			if unstarted {
				continue
			}
		}
		inUse[a.Route.Channel]++
	}
	var occupy []model.Card
	var ready []model.Card
	hasBacklogReady := false
	for _, card := range cards {
		if (card.Status == model.CardRunning && (!strictPrepared[card.ID] || live[card.ID])) ||
			card.Status == model.CardHarvesting {
			occupy = append(occupy, card)
		}
		// Paused, canceled, and other stopped cards stay put even when an
		// open attempt has no PID. A claim wait is still dispatchable.
		if _, ok := objByID[card.Objective]; !ok || !canDispatch(card) {
			continue
		}
		// A ready backlog waits for fill. One already running with no PID is an
		// interrupted start and resumes here, the same way as any other card.
		if card.Kind == model.KindBacklog {
			hasBacklogReady = hasBacklogReady || card.Status == model.CardReady
			if !resumable(card, attempts) {
				continue
			}
		}
		if card.Status == model.CardReady || claimWait(card) || resumable(card, attempts) {
			ready = append(ready, card)
		}
	}
	if len(ready) == 0 && !hasBacklogReady && (len(objs) != 0 || !r.starterNeeded(ctx, db)) {
		return used, nil
	}
	sortCards(ready, objByID)
	// Preserve the pre-launch demand snapshot even for ready cards belonging
	// to stopped objectives. Only backlog fill needs this projection.
	var demand map[string]bool
	if hasBacklogReady {
		demand, err = db.ReadyChannels(ctx)
		if err != nil {
			return nil, err
		}
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		return nil, err
	}
	r.ensureStarter(ctx, db, channels, pos)
	quotas, err := r.quotaView(ctx, db, channels)
	if err != nil {
		return nil, err
	}
	ctx = loop.WithSubscriptionTick(ctx, r.Home)
	ctx, err = r.prepareRouteInputs(ctx, db, channels)
	if err != nil {
		return nil, err
	}
	if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
		return nil, err
	}
	for _, card := range ready {
		if live[card.ID] {
			continue
		}
		obj, ok := objByID[card.Objective]
		if !ok {
			continue
		}
		allowed, err := r.allow(ctx, db, &card, obj, occupy, true)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.noteTickError(ctx, db, "dispatch", "card", card.ID, err)
			continue
		}
		if !allowed {
			continue
		}
		ch, err := r.launchCard(ctx, db, card, obj, channels, pos, inUse, quotas)
		if err != nil {
			if errors.Is(err, route.ErrNoCandidate) || errors.Is(err, route.ErrPinnedUnavailable) {
				r.noteNoCandidate(ctx, db, card, obj, channels, pos, inUse, quotas, err)
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			r.noteTickError(ctx, db, "dispatch", "card", card.ID, err)
			continue
		}
		// launch_failed and other handled non-starts return an empty channel.
		// Only a real start occupies the claim and the channel.
		if ch == "" {
			continue
		}
		used[ch] = true
		live[card.ID] = true
		if card.Kind != model.KindReview && len(card.Claims) > 0 {
			card.Status = model.CardRunning
			occupy = append(occupy, card)
		}
	}
	if err := r.fill(ctx, db, used, cards, objByID, channels, pos, occupy, inUse, quotas, demand); err != nil {
		return nil, err
	}
	return used, nil
}

func claimWait(card model.Card) bool {
	return card.Status == model.CardWaiting && strings.Contains(card.WaitReason, "占用")
}

func conflictReason(conflicts []claims.Conflict, cardID string) string {
	for _, item := range conflicts {
		if item.Card == cardID {
			return item.Reason
		}
	}
	return ""
}

func sortCards(cards []model.Card, objs map[string]model.Objective) {
	for i := 1; i < len(cards); i++ {
		j := i
		for j > 0 && lessCard(cards[j], cards[j-1], objs) {
			cards[j], cards[j-1] = cards[j-1], cards[j]
			j--
		}
	}
}

func lessCard(a, b model.Card, objs map[string]model.Objective) bool {
	pa, pb := objs[a.Objective].Priority, objs[b.Objective].Priority
	if pa != pb {
		return pa > pb
	}
	return a.ID < b.ID
}

func preparedRetainedRetryMatches(verified string, prepared *model.RetainedCheckoutReceipt, attempt model.Attempt, retryBase string) bool {
	return verified != "" && prepared != nil && prepared.Tip == verified && attempt.BaseCommit == verified && retryBase == verified
}

func (r *Runner) launchCard(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas) (string, error) {
	if held, err := merge.HoldLegacyReadyTail(ctx, db, &card); err != nil || held {
		return "", err
	}
	if !r.balanceOccReady {
		if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
			return "", err
		}
	}
	shot, err := db.SingleShot(ctx, card.ID)
	if err != nil || shot.Stopped || shot.AttemptID != "" {
		return "", err
	}
	if open, err := openAttempt(ctx, db, card.ID); err != nil {
		return "", err
	} else if open != nil {
		if !canDispatch(card) || r.nativeLaunchPending(open.ID) {
			return "", nil
		}
		provisional := card.StrictDeps
		if !provisional && (card.Status == model.CardReady || card.GeneratedFileClaimWait()) && open.PID == 0 {
			provisional, err = db.IsProvisionalRetainedPreparation(ctx, card, *open)
			if err != nil {
				return "", err
			}
		}
		if provisional {
			// A verified unstarted preparation did not reserve this channel.
			// Reacquire capacity before resuming, even in a backlog fill.
			ch, ok := channelByID(channels, open.Route.Channel)
			if !ok && !card.StrictDeps {
				ch, err = db.GetChannel(ctx, open.Route.Channel)
				if err != nil {
					return "", err
				}
				ok = true
			}
			if ok && ch.Concurrency > 0 && inUse[ch.ID] >= ch.Concurrency {
				return "", nil
			}
		}
		ch, err := r.resumeAttempt(ctx, db, card, obj, open)
		if provisional && err == nil && inUse != nil {
			if ch != "" {
				inUse[ch]++
			} else if open.Route.Channel != "" && r.nativeLaunchPending(open.ID) {
				// Capacity only: PID timeout is not dispatch success.
				inUse[open.Route.Channel]++
			}
		}
		return ch, err
	}
	ctx, err = withHealthEligibility(ctx, db, channels, r.now())
	if err != nil {
		return "", err
	}
	if rt, blocked, err := earlyStrictBudgetRoute(ctx, db, card, obj); err != nil || blocked {
		if err != nil {
			return "", err
		}
		return "", holdStrictBudgetCard(ctx, db, card, rt)
	}
	// Real comparison approval is unavailable in this build. Do not make
	// even a project checkout or classifier call for a pinned comparison,
	// regardless of the channel's historical stored health.
	if card.StrictComparison() {
		return "", r.holdCompatibleCard(ctx, db, card, obj, func(context.Context) (bool, error) {
			return true, nil
		})
	}
	// Stop an explicit held API pin before even the classifier gets the
	// card. Backlog fill passes one channel at a time, so use the full
	// configured list to avoid dropping a pin to an out-of-scope API lane.
	if card.Channel != "" || card.Model != "" || obj.Channel != "" || obj.Model != "" {
		configured, err := db.ListChannels(ctx)
		if err != nil {
			return "", err
		}
		if len(route.ExplicitCompatibleHold(routingRequest(card, obj, configured, nil))) != 0 {
			return "", r.holdExplicitCompatibleCard(ctx, db, card, obj, card)
		}
	}
	if missing, err := missingReviewSubject(ctx, db, card); err != nil || missing != "" {
		if err != nil {
			return "", err
		}
		return "", r.noteMissingReviewSubject(ctx, db, &card, missing)
	}
	project, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		return "", err
	}
	prev, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return "", err
	}
	retry, err := r.retainedRetryTarget(ctx, db, card, project, prev)
	if err != nil {
		return "", err
	}
	if retry.branch != "" {
		if err := retry.check(ctx, project); err != nil {
			if errors.Is(err, workspace.ErrRetainedCheckoutBlocked) {
				return "", r.parkRetainedCheckout(ctx, db, card, obj, project, prev, retry)
			}
			return "", err
		}
	}
	var classified model.Tier
	var recovery model.Route
	if shot.Enabled() {
		classified = model.DefaultTier(card.Kind)
	} else {
		card, classified, err = r.classifyBeforeRoute(ctx, db, card)
		if errors.Is(err, errStrictAdmissionChanged) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		// Keep an approved recovery pinned to its exact target. The approval
		// transaction already changed the card; scheduler history cannot do so.
		if !card.StrictComparison() {
			var locked bool
			recovery, locked, err = r.recoveryTarget(ctx, db, card, obj, prev, channels, quotas)
			if err != nil || locked {
				return "", err
			}
		}
	}
	// dispatch and fill ignore ErrNoCandidate and ErrPinnedUnavailable.
	// A stored channel that is missing, not ok, or blocked until a future reset
	// is released on this request only. The objective row is not written.
	// A route saved on launch_failed is reused here for both callers.
	attemptID, err := newID("a")
	if err != nil {
		return "", err
	}
	var rt model.Route
	var reason model.RouteReason
	var rel pinRelease
	dispatchCard, dispatchObj := card, obj
	var releaseRecheck func()
	recheckExclusions := map[model.Route]bool{}
	healthExclusions := map[model.Route]bool{}
	resolveCtx := context.WithValue(ctx, recheckExclusionsKey{}, recheckExclusions)
	resolveCtx = context.WithValue(resolveCtx, healthExclusionsKey{}, healthExclusions)
	if shot.Enabled() {
		var settled bool
		rt, reason, settled, err = r.singleShotRoute(ctx, db, shot, card, obj, channels, pos, inUse, quotas)
		if err != nil || settled {
			return "", err
		}
		classified = reason.SelectedTier(rt)
	} else {
		if !card.StrictComparison() {
			resolveCtx, err = r.withReviewRouting(resolveCtx, db, card)
			if err != nil {
				return "", err
			}
		}
		for {
			var settled bool
			rt, reason, rel, settled, err = r.resolveLaunchRoute(resolveCtx, db, card, obj, channels, pos, inUse, quotas, classified)
			if err != nil || settled {
				return "", err
			}
			if recovery.Channel != "" && (rt.Channel != recovery.Channel || (recovery.Model != "" && rt.Model != recovery.Model)) {
				return "", r.lockAutoRouteRestart(ctx, db, &card)
			}
			if card.StrictComparison() {
				break
			}
			if healthExclusions[routeIdentity(rt)] {
				why := model.RouteReason{Filtered: []model.FilteredCandidate{{Channel: rt.Channel, Model: rt.Model, Reason: route.ReasonHealth}}}
				return "", newRouteRefusal(route.ErrNoCandidate, why, card, classified)
			}
			if recheckExclusions[routeIdentity(rt)] {
				return "", subscriptionRefusal(poolRefusal(rt.Channel, rt.Model), card, classified)
			}
			automatic := reason.PinSelected == nil || !*reason.PinSelected
			pinned := false
			if reason.PinSelected != nil && *reason.PinSelected {
				events, err := db.ListEvents(ctx, "card:"+card.ID)
				if err != nil {
					return "", err
				}
				pinned = !balanceInternalPoolPin(card, events)
				if card.Kind == model.KindSpike && card.Model == "" && !hasManualCardPin(card) &&
					(card.Channel != "" || obj.Channel != "" && obj.Model == "") {
					pinned = false
				}
			}
			reason.PinSelected = &pinned
			var allowed bool
			// Dispatch may contain only speed metadata until the pin is persisted below.
			allowed, releaseRecheck, err = r.reservePoolRecheck(resolveCtx, db, model.Attempt{
				ID: attemptID, Card: card.ID, Route: rt, RouteReason: model.RouteReason{PinSelected: &pinned},
			})
			if err != nil {
				return "", err
			}
			if allowed {
				// A scheduler retry target must not become a constraint on
				// harvest or the next review. Keep released user pins as evidence.
				if automatic && !rel.released && card.Channel != "" {
					dispatchCard.Channel, dispatchCard.Model = "", ""
					// The automatic selection had no effective objective pin either.
					dispatchObj.Channel, dispatchObj.Model = "", ""
				}
				break
			}
			if healthExclusions[routeIdentity(rt)] {
				eligible := maps.Clone(healthEligibility(resolveCtx))
				// A lost claim is still a temporary hold for this dispatch,
				// including when a retained review has no alternate route.
				eligible[routeIdentity(rt)] = false
				resolveCtx = context.WithValue(resolveCtx, healthEligibilityKey{}, eligible)
			} else {
				recheckExclusions[routeIdentity(rt)] = true
			}
		}
	}
	if releaseRecheck != nil {
		defer func() {
			if releaseRecheck != nil {
				releaseRecheck()
			}
		}()
	}
	if _, err := db.StrictBudgetAdmission(ctx, card, rt); err != nil {
		if errors.Is(err, store.ErrStrictBudgetBlocked) {
			return "", holdStrictBudgetCard(ctx, db, card, rt)
		}
		return "", err
	}
	dispatchReq := reviewRequest(resolveCtx, routingRequest(dispatchCard, dispatchObj, channels, pos))
	dispatchReq.HealthProbeEligible = healthEligibility(resolveCtx)
	d := dispatchExpectationFor(dispatchReq, classified)
	if ch, ok := channelByID(channels, rt.Channel); ok {
		d.Runner = ch.Runner
		d.CompatibleBindingID = runner.CompatibleBindingID(ch.EngineProfile)
		if pool := quota.PoolForChannel(r.Home, ch); ch.Runner != "fake" && pool.Mapping != "" {
			d.ExhaustionPoolID = pool.Identity()
		}
	}
	if d.Tier != model.TierNone {
		selected := reason.SelectedTier(rt)
		profileApplied := reason.Profile != nil && reason.Profile.Applied
		if selected != model.TierNone && (profileApplied || loop.ReviewRouteFloorMet(dispatchReq, rt.Channel, rt.Model, selected)) {
			d.ActualTier = selected
		}
	}
	if d.ActualTier == model.TierNone && reason.ActualTier != model.TierNone {
		d.ActualTier = reason.ActualTier
	}
	if !rel.released &&
		(card.Channel == rt.Channel && card.Model == "" ||
			card.Channel == "" && card.Model == "" && obj.Channel == "" && obj.Model == "") {
		reason.PinSelected = nil
	}
	speedSource := ""
	if reason.Dispatch != nil {
		speedSource = reason.Dispatch.SpeedSource
	}
	if rt.Speed != "" {
		d.Speed = rt.Speed
		d.SpeedSource = speedSource
	}
	reason.Dispatch = &d
	// A script-less fake exits before it can write a design result, and §5
	// then opens a question. Injected Launch stubs still start.
	if r.holdFakeDesign(ctx, db, card, rt, channels) {
		return "", nil
	}
	if err := r.precheckPoolAdmission(ctx, db, channels, card, rt, reason); err != nil {
		if errors.Is(err, errPoolReservationChanged) {
			r.balanceOccReady = false
			r.noteBalanceAdmissionConflict(ctx, db, card, rt, reason, channels)
			return "", nil
		}
		return "", err
	}
	strictView := strictLaunchView{card: card, obj: obj, project: project}
	if rel.released && !card.StrictDeps {
		card.Channel = rt.Channel
		card.Model = rt.Model
	} else if card.Channel != "" && dispatchCard.Channel == "" {
		// Consume the entire retry suggestion with the Running revision.
		// DevStep may later write just the new channel for a same-channel retry.
		card.Channel, card.Model = "", ""
	}
	if shot.Enabled() {
		ok, err := db.ReserveSingleShot(ctx, card, attemptID, r.now())
		if err != nil || !ok {
			return "", err
		}
	}
	wsCard, wsObj, cont, readOnly, pin, err := r.workspaceTarget(ctx, db, card, obj.ID)
	if err != nil {
		var missing missingReviewSubjectError
		if errors.As(err, &missing) {
			return "", r.noteMissingReviewSubject(ctx, db, &card, missing.subject)
		}
		return "", err
	}
	gitCheckCtx := ctx
	if card.StrictDeps && readOnly {
		gitCheckCtx = proc.WithExactGitObjects(ctx)
	}
	// The branch and worktree can exist before the attempt row is stored.
	// Continue that branch instead of creating it again.
	branch := cardBranchName(wsObj, wsCard)
	if retry.branch != "" && retry.branch != branch {
		return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
	}
	preservePrior := retry.branch != ""
	if retry.legacyCold && gitRefExists(gitCheckCtx, project.RepoPath, "refs/heads/"+branch) {
		retry.branch = branch
		return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
	}
	if preservePrior || (!cont && gitRefExists(gitCheckCtx, project.RepoPath, "refs/heads/"+branch)) {
		cont = true
	}
	startPoint := card.Base
	detached := false
	var batch *model.BatchReviewBind
	if readOnly && pin.Standalone && !preservePrior {
		batch, err = db.BatchReviewBinding(ctx, card)
		if err != nil {
			return "", err
		}
	}
	if batch != nil {
		// Neither a stale branch nor a prior attempt can retarget a checkpoint.
		cont, detached, startPoint = false, true, batch.BatchHead
	} else if readOnly && !preservePrior && !gitRefExists(gitCheckCtx, project.RepoPath, "refs/heads/"+branch) {
		// A prefix review of a dev card waits until that card has a candidate
		// branch. Reviewing main and still naming the dev card lets a later
		// pass queue a commit this attempt never read.
		wait, err := prefixDevAwaitingCandidate(ctx, db, card, pin)
		if err != nil {
			return "", err
		}
		if wait {
			return "", nil
		}
		// The reviewed card left no branch (a read-only card, or one whose
		// branch is gone). Review its starting commit, detached, instead of
		// failing on a missing reference or creating a branch in its name.
		cont, detached = false, true
		startPoint = reviewFallbackBase(ctx, db, wsCard, card.Base)
	}
	var strictOwner *workspace.StrictPreparation
	var closedCheckouts []string
	gitStarted := false
	if card.StrictDeps {
		strictOwner, err = (workspace.Git{}).ReserveStrictPreparation(gitCheckCtx, project.RepoPath, attemptID)
		if err != nil {
			return "", err
		}
		defer func() {
			// A canceled Git command may leave subprocesses behind. Keep
			// durable ownership fail-closed unless our Git returned normally.
			if !gitStarted || ctx.Err() == nil {
				strictOwner.Release()
			}
		}()
		sharedBranch := branch
		if readOnly || detached {
			sharedBranch = "" // Detached readers never change another checkout.
		}
		closedCheckouts, err = strictGitPreparation(ctx, db, strictView, prev, sharedBranch)
		if errors.Is(err, errStrictAdmissionChanged) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if readOnly && !detached {
			// A review reads the named ref; it never detaches its author's
			// source checkout to get a branch of its own.
			cont, detached, startPoint = false, true, "refs/heads/"+branch
		}
	}
	root := project.WorktreeRoot
	if strings.TrimSpace(root) == "" {
		root = filepath.Join(r.Home, "worktrees")
	}
	targetWorktree := filepath.Join(root, wsCard+"-"+attemptID)
	gitCtx := workspace.WithGitEvidence(gitCheckCtx, card.ID, attemptID, targetWorktree)
	req := workspace.CreateRequest{
		PreservePriorCheckout: preservePrior,
		RetainedRetryRepo:     retry.repo,
		RetainedRetryBase:     retry.base,
		NoUnprovedDetach:      retry.legacyCold,
		CardID:                wsCard,
		AttemptID:             attemptID,
		ObjectiveID:           wsObj,
		RepoPath:              project.RepoPath,
		WorktreeRoot:          root,
		IntegrationBranch:     obj.IntegrationBranch,
		StartPoint:            startPoint,
		Continue:              cont,
		Detach:                detached,
		Strict:                card.StrictDeps,
		StrictOwner:           strictOwner,
		ClosedCheckouts:       closedCheckouts,
	}
	var baseSHA string
	if card.StrictDeps {
		// Read-only inspection of checked-out paths precedes even creation
		// of a missing integration ref.
		if err := (workspace.Git{}).CheckStrictContinuation(gitCtx, req); err != nil {
			return "", err
		}
		gitStarted = true
		baseSHA, err = (workspace.Git{}).EnsureStrictIntegrationBranch(gitCtx, req)
	} else {
		baseSHA, err = (workspace.Git{}).EnsureIntegrationBranch(gitCtx, project.RepoPath, obj.IntegrationBranch)
	}
	if err != nil {
		return r.failLaunch(ctx, db, &strictView.card, nil, launchStepWorktree, err, rt, launchScratch{})
	}
	var retainedRepo string
	if !card.StrictDeps && !detached {
		retainedRepo = (workspace.Git{}).RetainedRepositoryID(gitCtx, project.RepoPath)
	}
	wt, err := addWorktree(gitCtx, req)
	if (preservePrior || retry.legacyCold) && errors.Is(err, workspace.ErrRetainedCheckoutBlocked) {
		retry.branch = branch
		return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
	}
	scratch := launchScratch{
		repo:         project.RepoPath,
		worktree:     targetWorktree,
		branch:       branch,
		base:         baseSHA,
		dropWorktree: true,
		strict:       &req,
		repository:   retainedRepo,
	}
	if err != nil {
		return r.failLaunch(ctx, db, &strictView.card, nil, launchStepWorktree, err, rt, scratch)
	}
	scratch.worktree = wt.Path
	scratch.branch = wt.Branch
	scratch.base = wt.BaseCommit
	if retainedRepo != "" && wt.Branch == branch && wt.BaseCommit != "" &&
		(workspace.Git{}).RetainedRepositoryID(gitCtx, wt.Path) == retainedRepo &&
		(workspace.Git{}).RetainedRepositoryID(gitCtx, project.RepoPath) == retainedRepo {
		scratch.prepared = &model.RetainedCheckoutReceipt{Repository: retainedRepo, Branch: branch, Tip: wt.BaseCommit}
	}
	if preservePrior {
		if scratch.prepared == nil || scratch.prepared.Repository != retry.repo || scratch.prepared.Tip != retry.base ||
			filepath.Clean(wt.Path) != filepath.Clean(targetWorktree) {
			return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
		}
		scratch.prepared.Retry = true
		if readOnly && !(workspace.Git{}).VerifyPreparedRetainedRetry(gitCtx, project.RepoPath, wt.Path, *scratch.prepared) {
			// Only the verified new checkout may be intentionally detached.
			return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
		}
	}
	if readOnly && !card.StrictDeps {
		if err := detachHead(workspace.WithGitEvidence(ctx, card.ID, attemptID, wt.Path), wt.Path); err != nil {
			if preservePrior {
				// Do not replace the original checkout proof with a failed
				// operation whose final mode is not known.
				return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
			}
			return r.failLaunch(ctx, db, &strictView.card, nil, launchStepWorktree, err, rt, scratch)
		}
		if preservePrior {
			scratch.prepared.Detached = true
		}
	}
	verifiedRetainedTip := ""
	if preservePrior {
		if scratch.prepared == nil || !(workspace.Git{}).VerifyPreparedRetainedRetry(ctx, project.RepoPath, wt.Path, *scratch.prepared) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return "", r.parkRetainedCheckout(ctx, db, strictView.card, obj, project, prev, retry)
		}
		verifiedRetainedTip = scratch.prepared.Tip
	}
	dir := roots.AttemptDirFor(r.Home, attemptID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return r.failLaunch(ctx, db, &strictView.card, nil, launchStepPrompt, err, rt, scratch)
	}
	promptPath := filepath.Join(dir, "prompt.txt")
	attempt := model.Attempt{
		ID:          attemptID,
		Card:        card.ID,
		Index:       len(prev),
		Route:       rt,
		RouteReason: reason,
		Worktree:    wt.Path,
		Branch:      wt.Branch,
		BaseCommit:  wt.BaseCommit,
		PromptPath:  promptPath,
		StartedAt:   r.now().UTC(),
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	admissionNow := r.now()
	if card.StrictDeps {
		if err := r.prepareStrictAttempt(ctx, db, strictView, prev, &card, &attempt, pin, rel, rt, policy, reserveMaxAge, admissionNow); err != nil {
			// Only discard our newly-created, uniquely named checkout.
			// The shared branch may now belong to the winning preparation.
			if ctx.Err() == nil {
				workspace.Git{}.DropStrictLaunch(gitCheckCtx, strictOwner, req, wt.Path, scratch.branch, scratch.base)
			}
			_ = os.Remove(dir)
			if errors.Is(err, errPoolReservationChanged) {
				r.balanceOccReady = false
				r.noteBalanceAdmissionConflict(ctx, db, card, rt, reason, channels)
				return "", nil
			}
			if errors.Is(err, errStrictAdmissionChanged) {
				return "", nil
			}
			return "", err
		}
	} else {
		// Install the exact preparation, review subject and Running revision
		// together. A delayed host can attest to its refusal after an edit,
		// but it cannot park the newer card using this old receipt.
		before := strictView.card
		err := db.WithWriteTx(ctx, func(ctx context.Context) error {
			current, err := db.GetCard(ctx, before.ID)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, before) {
				return errStrictAdmissionChanged
			}
			if preservePrior {
				freshObjective, err := db.GetObjective(ctx, before.Objective)
				if err != nil || !reflect.DeepEqual(freshObjective, obj) {
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					return errStrictAdmissionChanged
				}
				freshProject, err := db.GetProject(ctx, freshObjective.Project)
				if err != nil || !reflect.DeepEqual(freshProject, project) {
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return err
					}
					return errStrictAdmissionChanged
				}
				freshAttempts, err := db.ListAttempts(ctx, before.ID)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(freshAttempts, prev) {
					return errStrictAdmissionChanged
				}
				if !preparedRetainedRetryMatches(verifiedRetainedTip, scratch.prepared, attempt, retry.base) {
					if err := ctx.Err(); err != nil {
						return err
					}
					return workspace.ErrRetainedCheckoutBlocked
				}
			}
			if err := db.ReserveStrictBudget(ctx, current, attempt); err != nil {
				return err
			}
			if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, current, rt, reason, admissionNow); err != nil {
				return err
			}
			if err := db.CreateAttempt(ctx, &attempt); err != nil {
				return err
			}
			if err := r.pinReviewSubject(ctx, db, card, attempt.ID, pin); err != nil {
				return err
			}
			card.Status, card.WaitReason = model.CardRunning, ""
			if err := db.UpdateCard(ctx, &card); err != nil {
				return err
			}
			if err := db.RecordAttemptPreparationWithCheckout(ctx, attempt, scratch.prepared); err != nil {
				return err
			}
			if rel.released || rel.failoverOrigin != "" {
				return appendPinRelease(ctx, db, r.now(), card.ID, rel, rt)
			}
			return nil
		})
		if errors.Is(err, errStrictAdmissionChanged) {
			// A newer operator or scheduler owns the card. Retain any shared
			// Git state instead of guessing at checkout ownership here.
			return "", nil
		}
		if errors.Is(err, errPoolReservationChanged) {
			r.balanceOccReady = false
			if ctx.Err() == nil {
				workspace.Git{}.DropLaunch(gitCheckCtx, scratch.repo, scratch.worktree, scratch.branch, scratch.base, scratch.dropWorktree, false)
			}
			_ = os.RemoveAll(dir)
			r.noteBalanceAdmissionConflict(ctx, db, card, rt, reason, channels)
			return "", nil
		}
		if errors.Is(err, store.ErrStrictBudgetBlocked) {
			return "", holdStrictBudgetCard(ctx, db, before, rt)
		}
		if preservePrior && errors.Is(err, workspace.ErrRetainedCheckoutBlocked) {
			return "", r.parkRetainedCheckout(ctx, db, before, obj, project, prev, retry)
		}
		if err != nil {
			card = before
			return r.failLaunch(ctx, db, &strictView.card, nil, launchStepPrompt, err, rt, scratch)
		}
	}
	prepared := attempt
	if err := r.writePrompt(ctx, db, card, obj, project, &attempt); err != nil {
		if errors.Is(err, errStrictAdmissionChanged) {
			return "", nil
		}
		return r.failLaunch(ctx, db, &card, &attempt, launchStepPrompt, err, rt, scratch)
	}
	if card.StrictDeps {
		strictView.card = card
		if err := confirmStrictHostStart(ctx, db, strictView, prepared, attempt); err != nil {
			if errors.Is(err, errStrictAdmissionChanged) {
				return "", nil
			}
			return "", err
		}
	}
	if ok, err := db.GuardPreparedRetainedRetry(ctx, attempt, false); err != nil || !ok {
		return "", err
	}
	// A claim may have been acquired against a newer channel snapshot
	// than the one used for selection. Check before issuing a one-shot launch.
	if releaseRecheck != nil || healthEligibility(ctx)[routeIdentity(rt)] || shot.Enabled() {
		allowed, err := r.confirmHealthProbe(ctx, db, attempt, shot.Enabled())
		if err != nil {
			return "", err
		}
		if !allowed {
			return r.failLaunch(ctx, db, &card, &attempt, launchStepHost, errLaunchHealthBlocked, rt, scratch)
		}
	}
	if shot.Enabled() {
		ok, err := db.IssueSingleShotLaunch(ctx, attempt, r.now())
		if err != nil {
			return "", err
		}
		if !ok {
			return "", db.StopSingleShot(ctx, card.ID, attempt.ID, "single-shot launch no longer matches authorization", r.now())
		}
	}
	if started, err := r.startAttempt(ctx, db, &attempt, card.StrictDeps || shot.Enabled()); err != nil {
		return r.failLaunch(ctx, db, &card, &attempt, launchStepHost, err, rt, scratch)
	} else if !started {
		if r.nativeLaunchPending(attempt.ID) {
			releaseRecheck = nil
			if inUse == nil || rt.Channel == "" {
				return "", nil
			}
			inUse[rt.Channel]++
			r.noteBalanceLaunch(policy, card, rt, reason, channels)
		}
		return "", nil
	}
	releaseRecheck = nil
	reportServeEvent(ctx, "transition state=attempt_started")
	r.recordBalanceShadowDiverged(ctx, db, card.ID, attempt.ID, reason)
	if shadow := reason.Shadow; shadow != nil && shadow.Baseline != shadow.Chosen {
		data, _ := json.Marshal(struct {
			Attempt     string   `json:"attempt"`
			Baseline    string   `json:"baseline"`
			WouldChoose string   `json:"would_choose"`
			Demoted     []string `json:"demoted"`
			Floor       float64  `json:"floor"`
		}{attempt.ID, shadow.Baseline, shadow.Chosen, shadow.Demoted, shadow.Floor})
		if err := appendRouteEvent(ctx, db, model.Event{TS: r.now(), Entity: "card:" + card.ID, Type: "route_shadow_diverged", Data: data},
			card.ID, shadow.Baseline, shadow.Chosen); err != nil {
			r.noteTickError(ctx, db, "subscription_routing", "card", card.ID, err)
		}
	}
	if inUse != nil && rt.Channel != "" {
		inUse[rt.Channel]++
	}
	r.noteBalanceLaunch(policy, card, rt, reason, channels)
	return rt.Channel, nil
}

func routingRequest(card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning) route.Request {
	return route.Request{Card: card, Objective: obj, Channels: channels, Positioning: pos}
}

func dispatchExpectation(card model.Card, obj model.Objective, classified model.Tier, channels []model.Channel, pos []model.Positioning) model.RouteDispatch {
	return dispatchExpectationFor(routingRequest(card, obj, channels, pos), classified)
}

func dispatchExpectationFor(req route.Request, classified model.Tier) model.RouteDispatch {
	card := req.Card
	if card.StrictComparison() {
		_, digest := card.ComparisonInput()
		return model.RouteDispatch{Channel: card.Channel, Model: card.Model, StrictComparison: true, ComparisonInputDigest: digest}
	}
	var d model.RouteDispatch
	if card.Kind == model.KindReview {
		d.Tier = card.Tier
		if d.Tier == model.TierNone {
			d.Tier = classified
		}
		if d.Tier == model.TierNone {
			d.Tier = model.DefaultTier(card.Kind)
		}
		if tier, channel, name, ok := loop.ReviewHold(card); ok {
			if tier.Rank() > d.Tier.Rank() {
				d.Tier = tier
			}
			if channel != "" {
				card.Channel = channel
			}
			if name != "" {
				card.Model = name
			}
		}
	}
	req.Card = card
	d.Channel, d.Model = route.EffectivePin(req)
	return d
}

func (r *Runner) resumeAttempt(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, attempt *model.Attempt) (string, error) {
	shot, err := db.SingleShot(ctx, card.ID)
	if err != nil || shot.Enabled() {
		return "", err
	}
	if !canDispatch(card) {
		return "", nil
	}
	if _, err := db.CheckStrictBudgetPreparation(ctx, *attempt); err != nil {
		if errors.Is(err, store.ErrStrictBudgetBlocked) {
			return "", db.HoldStrictBudgetPreparation(ctx, *attempt, err.Error())
		}
		return "", err
	}
	if card.StrictComparison() || attempt.StrictComparison() {
		return "", db.RefuseDisabledComparison(ctx, card, *attempt, obj, r.now())
	}
	if d := attempt.RouteReason.Dispatch; d != nil && d.CompatibleBindingID != "" {
		return "", db.HoldPreparedCompatibleAttempt(ctx, card, *attempt, &obj, r.now())
	}
	ch, chErr := db.GetChannel(ctx, attempt.Route.Channel)
	if chErr == nil && ch.CompatibleRuntimeHeld() {
		return "", db.HoldPreparedCompatibleAttempt(ctx, card, *attempt, &obj, r.now())
	}
	if chErr == nil {
		if err := r.preparedPoolRefusal(ctx, db, card, ch, *attempt); err != nil {
			return "", err
		}
	}
	project, err := db.GetProject(ctx, obj.Project)
	if err != nil {
		return "", err
	}
	scratch := launchScratch{
		repo:     project.RepoPath,
		worktree: attempt.Worktree,
		branch:   attempt.Branch,
		base:     attempt.BaseCommit,
	}
	// The ordinary dispatch pass has just rechecked live file claims. A
	// generated claim wait may be cleared in the resume writer, where the
	// same checkout proof must run before the transition is committed.
	clearClaimWait := !card.StrictDeps && card.GeneratedFileClaimWait()
	if !clearClaimWait {
		if ok, err := db.GuardPreparedRetainedRetry(ctx, *attempt, false); err != nil || !ok {
			return "", err
		}
	}
	prepared := *attempt
	strictView := strictLaunchView{card: card, obj: obj, project: project}
	if card.StrictDeps {
		if err := resumeStrictAttempt(ctx, db, strictView, &card, prepared); err != nil {
			if errors.Is(err, errStrictAdmissionChanged) {
				return "", nil
			}
			return "", err
		}
	} else {
		parked := false
		err := db.WithWriteTx(ctx, func(tx context.Context) error {
			current, err := db.GetCard(tx, card.ID)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(current, card) || !canDispatch(current) {
				return errStrictAdmissionChanged
			}
			rows, err := db.ListAttempts(tx, card.ID)
			if err != nil {
				return err
			}
			if _, err := strictPreparedAttempt(rows, prepared); err != nil {
				return err
			}
			if current.Status != model.CardRunning {
				current.Status, current.WaitReason = model.CardRunning, ""
				if err := db.UpdateCard(tx, &current); err != nil {
					return err
				}
				card = current
			}
			if clearClaimWait {
				ok, err := db.GuardPreparedRetainedRetry(tx, prepared, false)
				if err != nil {
					return err
				}
				if !ok {
					current, err := db.GetCard(tx, card.ID)
					if err != nil {
						return err
					}
					if current.Status != model.CardWaiting || current.WaitReason != model.PreparedRetainedCheckoutWait {
						return errStrictAdmissionChanged // Roll back an unproved transition.
					}
					parked = true
				}
			}
			return nil
		})
		if errors.Is(err, errStrictAdmissionChanged) {
			return "", nil
		}
		if err != nil {
			if clearClaimWait {
				return "", err
			}
			return r.failLaunch(ctx, db, &card, attempt, launchStepPrompt, err, attempt.Route, scratch)
		}
		if parked {
			return "", nil
		}
	}
	if err := r.writePrompt(ctx, db, card, obj, project, attempt); err != nil {
		if errors.Is(err, errStrictAdmissionChanged) {
			return "", nil
		}
		return r.failLaunch(ctx, db, &card, attempt, launchStepPrompt, err, attempt.Route, scratch)
	}
	if card.StrictDeps {
		strictView.card = card
		if err := confirmStrictHostStart(ctx, db, strictView, prepared, *attempt); err != nil {
			if errors.Is(err, errStrictAdmissionChanged) {
				return "", nil
			}
			return "", err
		}
	}
	if ok, err := db.GuardPreparedRetainedRetry(ctx, *attempt, false); err != nil || !ok {
		return "", err
	}
	healthExclusions := map[model.Route]bool{}
	recheckCtx := context.WithValue(ctx, healthExclusionsKey{}, healthExclusions)
	allowed, release, err := r.reservePoolRecheck(recheckCtx, db, *attempt)
	if err != nil {
		return "", err
	}
	if !allowed {
		if healthExclusions[routeIdentity(attempt.Route)] {
			return r.failLaunch(ctx, db, &card, attempt, launchStepHost, errLaunchHealthBlocked, attempt.Route, scratch)
		}
		// The pool can become blocked while the prompt is being prepared.
		return "", subscriptionRefusal(poolRefusal(attempt.Route.Channel, attempt.Route.Model), card, "")
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if started, err := r.startAttempt(ctx, db, attempt, card.StrictDeps); err != nil {
		return r.failLaunch(ctx, db, &card, attempt, launchStepHost, err, attempt.Route, scratch)
	} else if !started {
		if r.nativeLaunchPending(attempt.ID) {
			release = nil
		}
		return "", nil
	}
	release = nil
	reportServeEvent(ctx, "transition state=attempt_resumed")
	return attempt.Route.Channel, nil
}

func (r *Runner) writePrompt(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, project model.Project, attempt *model.Attempt) error {
	dir := roots.AttemptDir(r.Home, attempt.ID, attempt.PromptPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if card.StrictComparison() || attempt.StrictComparison() {
		text, digest := card.ComparisonInput()
		if digest == "" || !attempt.StrictComparison() ||
			digest != attempt.RouteReason.Dispatch.ComparisonInputDigest {
			return errors.New("strict comparison input changed before prompt preparation")
		}
		if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte(text), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "hard-duration"), []byte(hardDur), 0o600)
	}
	// Keep the card body's ## 事实摘要, including a direction-node Q0 that is
	// not this node's question. Open questions do not replace that summary.
	hint, err := repairHint(ctx, db, card)
	if err != nil {
		return err
	}
	in := prompt.Input{
		Card:         card,
		Objective:    obj,
		ReworkNote:   card.ReworkNote,
		Repo:         project.RepoPath,
		ProjectRules: project.HardRules,
		Revision:     attempt.BaseCommit,
		RepairHint:   hint,
	}
	if card.Kind == model.KindReview {
		cfg := loop.LoadConfig(r.Home)
		profile, err := cfg.EffectiveProfile(ctx, db, cmp.Or(card.Objective, obj.ID))
		if err != nil {
			return err
		}
		if profile.Status(r.now()) == "active" {
			in.ReviewFocus = cfg.DispatchProfiles[profile.Name].ReviewFocus
		}
	}
	if card.Kind == model.KindRebase {
		in.ConflictFiles = prompt.ConflictFilesFromCard(card)
	}
	if card.Node != "" && (card.Kind == model.KindDesign || card.Kind == model.KindReplan) {
		node, err := db.GetNode(ctx, card.Node)
		if err != nil {
			return err
		}
		if node.Title == "" && node.Layer == model.LayerDirection {
			node.Title = obj.Title
		}
		in.Nodes = []model.DesignNode{node}
		in.DesignDir = project.DesignDir
		in.PreviousDesign, err = loop.LatestDesignSummary(ctx, db, node.ID)
		if err != nil {
			return err
		}
		for _, q := range node.OpenQuestions {
			if (q.Type == model.OQFact || q.Type == model.OQExperiment) &&
				(q.Status == model.OQAnswered || q.Status == model.OQStale) {
				in.Facts = append(in.Facts, q)
			}
		}
	}
	if card.Kind == model.KindRanking {
		material, err := loop.RankingMaterial(r.Home)
		if err != nil {
			return err
		}
		in.ReworkNote = material
	}
	stage, stageFallback, err := r.buildStageContext(ctx, db, card, obj, project.RepoPath, *attempt, dir)
	if err != nil {
		return err
	}
	in.Stage = stage
	if raw, bound, ok := r.repairLocatorsForPrompt(ctx, db, card, *attempt); ok {
		in.FailureLocators = raw
		in.FailureBound = bound
	}
	retryDoc, err := r.retryHandoffForPrompt(ctx, db, card, *attempt, stage, stageFallback)
	if err != nil {
		return err
	}
	var (
		text     string
		metrics  prompt.Measurement
		measured bool
	)
	if r.Prompt != nil {
		text, err = r.Prompt(ctx, in)
	} else {
		text, metrics, err = prompt.BuildMeasured(ctx, in)
		measured = true
	}
	if err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" {
		text = strings.TrimSpace(card.Title + "\n" + card.Body)
		measured = false
	}
	var strippedSpans [][2]int
	text, strippedSpans = stripEmptyFactsWithSpans(text)
	if measured {
		if len(strippedSpans) > 0 {
			metrics = prompt.RecomputeAfterStrip(in, metrics, text, strippedSpans)
		}
		metrics.StageFallback = stageFallback
	}
	text = prompt.AppendRetryHandoff(text, retryDoc)
	promptPath := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(promptPath, []byte(text), 0o644); err != nil {
		return err
	}
	duration := hardDur
	shot, err := db.SingleShot(ctx, card.ID)
	if err != nil {
		return err
	}
	if shot.Enabled() {
		if shot.Stopped || shot.AttemptID != attempt.ID || shot.Route != attempt.Route || shot.LaunchIssued {
			return errors.New("single-shot duration cannot be confirmed for this attempt")
		}
		duration = shot.Duration.String()
		if shot.Duration%time.Minute == 0 {
			duration = fmt.Sprintf("%dm", shot.Duration/time.Minute)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "hard-duration"), []byte(duration), 0o644); err != nil {
		return err
	}
	if script := r.scriptFor(card); len(script) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "script.json"), script, 0o644); err != nil {
			return err
		}
	}
	if measured {
		recordPromptMetrics(ctx, db, attempt.ID, metrics)
	}
	if attempt.PromptPath != promptPath {
		before := *attempt
		if card.StrictDeps {
			// Persist under the strict pre-host check.
			attempt.PromptPath = promptPath
			return nil
		}
		return db.WithWriteTx(ctx, func(tx context.Context) error {
			fresh, err := db.GetAttempt(tx, before.ID)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(fresh, before) || !attemptOpen(fresh) || fresh.PID != 0 {
				return errStrictAdmissionChanged
			}
			fresh.PromptPath = promptPath
			if err := db.UpdateAttempt(tx, &fresh); err != nil {
				return err
			}
			*attempt = fresh
			return nil
		})
	}
	return nil
}

func recordPromptMetrics(ctx context.Context, db *store.Store, attemptID string, m prompt.Measurement) {
	raw, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attemptID,
		Type:   EventPromptMetrics,
		Data:   raw,
	})
}

// stripEmptyFacts drops a facts section that Build left empty.
// Design, plan, and replan keep the card body's ## 事实摘要.
func stripEmptyFacts(text string) string {
	out, _ := stripEmptyFactsWithSpans(text)
	return out
}

func stripEmptyFactsWithSpans(text string) (string, [][2]int) {
	const start = "<!-- cardex-facts -->\n"
	const end = "<!-- /cardex-facts -->\n"
	var spans [][2]int
	for {
		i := strings.Index(text, start)
		if i < 0 {
			return text, spans
		}
		rest := text[i+len(start):]
		j := strings.Index(rest, end)
		if j < 0 {
			return text, spans
		}
		if strings.TrimSpace(rest[:j]) != "" {
			return text, spans
		}
		dropped := len(start) + j + len(end)
		spans = append(spans, [2]int{i, dropped})
		text = text[:i] + rest[j+len(end):]
	}
}

func (r *Runner) nativeLaunchPending(attempt string) bool {
	_, pending := r.nativeLaunchers.Load(attempt)
	return pending
}

func (r *Runner) startAttempt(ctx context.Context, db *store.Store, attempt *model.Attempt, strict bool) (bool, error) {
	var pid int
	var exited <-chan struct{}
	var err error
	if r.Launch != nil {
		pid, err = r.Launch(ctx, r.Home, attempt.ID)
	} else {
		id := attempt.ID
		token := make(chan struct{})
		if _, alreadyStarting := r.nativeLaunchers.LoadOrStore(id, token); alreadyStarting {
			return false, nil
		}
		dir := roots.AttemptDir(r.Home, id, attempt.PromptPath)
		spawn := r.spawnNative
		if spawn == nil {
			spawn = startDetached
		}
		_, exited, err = spawn(ctx, r.Home, id, dir)
		if err != nil {
			r.nativeLaunchers.CompareAndDelete(id, token)
		} else {
			go func() {
				<-exited
				r.nativeLaunchers.CompareAndDelete(id, token)
			}()
		}
	}
	if err != nil {
		return false, err
	}
	waitPID(ctx, exited, func() (int, bool) {
		got, err := db.GetAttempt(ctx, attempt.ID)
		if err != nil {
			return 0, false
		}
		if got.PID > 0 || !got.EndedAt.IsZero() {
			return got.PID, true
		}
		return 0, false
	})
	got, err := db.GetAttempt(ctx, attempt.ID)
	if strict {
		// Only the host can claim a strict attempt. A deferral leaves it
		// unstarted and eligible for a later retry of the same attempt.
		return err == nil && got.PID > 0, nil
	}
	if err != nil {
		return false, nil
	}
	if !got.EndedAt.IsZero() {
		return settledLegacyDispatch(ctx, db, got)
	}
	if got.PID != 0 {
		return true, nil
	}
	if r.Launch == nil {
		// Only the native host may claim durable ownership. A live launcher
		// is not proof of execution, even if the polling window elapsed.
		return false, nil
	}
	started := false
	err = db.WithWriteTx(ctx, func(tx context.Context) error {
		fresh, err := db.GetAttempt(tx, got.ID)
		if err != nil {
			return err
		}
		if !fresh.EndedAt.IsZero() {
			started, err = settledLegacyDispatch(tx, db, fresh)
			return err
		}
		if fresh.PID != 0 {
			started = attemptOpen(fresh)
			return nil
		}
		if !reflect.DeepEqual(fresh, got) || !attemptOpen(fresh) {
			return nil
		}

		fresh.PID = pid
		if err := db.UpdateAttempt(tx, &fresh); err != nil {
			return err
		}
		started = true
		return nil
	})
	return started, err
}

// An executor can finish inside the launch handshake. A host PID only
// proves orchestration ownership, and failStart records exit 127 without a
// child. Require the host's executor group receipt for a settled dispatch.
func settledLegacyDispatch(ctx context.Context, db *store.Store, a model.Attempt) (bool, error) {
	if a.HistoricalCompatibleHoldQuarantine() {
		return false, nil
	}
	events, err := db.ListEvents(ctx, "attempt:"+a.ID)
	if err != nil {
		return false, err
	}
	started := false
	for _, event := range events {
		switch event.Type {
		case "host_finish":
			var receipt struct {
				Started *bool `json:"started"`
			}
			if err := json.Unmarshal(event.Data, &receipt); err != nil || (receipt.Started != nil && !*receipt.Started) {
				return false, nil
			}
		case "executor_pgid":
			var receipt struct {
				PGID int `json:"pgid"`
			}
			if err := json.Unmarshal(event.Data, &receipt); err != nil || receipt.PGID <= 1 {
				return false, nil
			}
			started = true
		}
	}
	return started, nil
}

func (r *Runner) promptText(ctx context.Context, in prompt.Input) (string, error) {
	if r.Prompt != nil {
		return r.Prompt(ctx, in)
	}
	return buildPrompt(ctx, in)
}

// holdFakeDesign keeps a script-less fake card ready when starting it would
// let §5 open a question. Production Serve leaves Launch nil, so design-family
// and review cards wait until a script is planted. An injected Launch is a
// stub that only records the attempt, so those cards start. The inventory
// research card stays ready even when Launch is wrapped: the wrapper starts a
// real host, and a script-less fake still has no result.
func (r *Runner) holdFakeDesign(ctx context.Context, db *store.Store, card model.Card, rt model.Route, channels []model.Channel) bool {
	if r == nil || !holdableFakeKind(card.Kind) {
		return false
	}
	if r.Launch != nil && !inventoryResearch(card) {
		return false
	}
	if len(r.scriptFor(card)) > 0 {
		return false
	}
	for _, ch := range channels {
		if ch.ID == rt.Channel {
			return ch.Runner == model.RunnerFake
		}
	}
	ch, err := db.GetChannel(ctx, rt.Channel)
	if err != nil {
		return true
	}
	return ch.Runner == model.RunnerFake
}

func holdableFakeKind(kind model.CardKind) bool {
	return designFamilyKind(kind) || kind == model.KindReview
}

func inventoryResearch(card model.Card) bool {
	if card.Kind != model.KindResearch || card.Node != "" {
		return false
	}
	return strings.Contains(card.Title, "盘点") || strings.Contains(card.Body, "Q0")
}

func (r *Runner) scriptFor(card model.Card) []byte {
	if r.Script != nil {
		if b, ok := r.Script(card); ok {
			return b
		}
	}
	body := strings.TrimSpace(card.Body)
	if strings.HasPrefix(body, "{") && strings.Contains(body, `"attempts"`) {
		return []byte(body)
	}
	path := filepath.Join(r.Home, "scripts", card.ID+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

func (r *Runner) fill(ctx context.Context, db *store.Store, used map[string]bool, cards []model.Card, objByID map[string]model.Objective, channels []model.Channel, pos []model.Positioning, occupy []model.Card, inUse map[string]int, quotas route.Quotas, demand map[string]bool) error {
	var backlog []model.Card
	for _, card := range cards {
		if card.Status == model.CardReady && card.Kind == model.KindBacklog {
			if obj, ok := objByID[card.Objective]; ok && !card.StrictComparison() && len(route.ExplicitCompatibleHold(routingRequest(card, obj, channels, nil))) != 0 {
				if err := r.holdExplicitCompatibleCard(ctx, db, card, obj, card); err != nil {
					return err
				}
				continue
			}
			backlog = append(backlog, card)
		}
	}
	if len(backlog) == 0 {
		return nil
	}
	refusals := map[string]subscriptionNoCandidate{}
	now := r.now()
	for _, ch := range channels {
		if ch.CompatibleRuntimeHeld() {
			continue
		}
		est, err := quotas.Remaining(ctx, ch.ID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.noteTickError(ctx, db, "dispatch", "card", "", err)
			continue
		}
		if used[ch.ID] || !windowFills(ch, est, now) || demand[""] || demand[ch.ID] {
			continue
		}
		var card model.Card
		var obj model.Objective
		found := false
		for i := range backlog {
			candidate := backlog[i]
			o, ok := objByID[candidate.Objective]
			if !ok {
				continue
			}
			allowed, err := r.allow(ctx, db, &candidate, o, occupy, false)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				r.noteTickError(ctx, db, "dispatch", "card", candidate.ID, err)
				continue
			}
			if !allowed {
				continue
			}
			card, obj, found = candidate, o, true
			break
		}
		if !found {
			continue
		}
		// One channel, not an explicit pin: Select still applies health, capability, concurrency, and redline.
		started, err := r.launchCard(ctx, db, card, obj, []model.Channel{ch}, pos, inUse, quotas)
		if err != nil {
			var refusal subscriptionNoCandidate
			if errors.As(err, &refusal) {
				combined := refusals[card.ID]
				combined.tier = refusal.tier
				combined.reason.Filtered = append(combined.reason.Filtered, refusal.reason.Filtered...)
				combined.reason.Subscription = append(combined.reason.Subscription, refusal.reason.Subscription...)
				refusals[card.ID] = combined
			}
			if errors.Is(err, route.ErrNoCandidate) || errors.Is(err, route.ErrPinnedUnavailable) {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.noteTickError(ctx, db, "dispatch", "card", card.ID, err)
			continue
		}
		for i := range backlog {
			if backlog[i].ID == card.ID {
				backlog = append(backlog[:i], backlog[i+1:]...)
				break
			}
		}
		if started == "" {
			continue
		}
		used[ch.ID] = true
		if len(card.Claims) > 0 {
			card.Status = model.CardRunning
			occupy = append(occupy, card)
		}
	}
	for _, card := range backlog {
		if refusal, ok := refusals[card.ID]; ok {
			r.noteNoCandidate(ctx, db, card, objByID[card.Objective], channels, pos, inUse, quotas, refusal)
		}
	}
	return nil
}

// windowFills is §7.5. One confirmable estimate has to meet every condition
// together: a configured token or request limit, remaining ratio above the
// redline plus the fill margin, and a reset inside the fill horizon.
// An uncapped window is unknown. A stored Remaining is not that ratio, and
// a near reset cannot borrow another window's ratio.
func windowFills(ch model.Channel, est quota.Estimate, now time.Time) bool {
	if est.Blocked && !est.Reset.IsZero() && now.Before(est.Reset) {
		return false
	}
	if est.Unknown || (est.LimitTokens <= 0 && est.LimitRequests <= 0) {
		return false
	}
	if est.Ratio <= ch.Redline+fillMargin {
		return false
	}
	return resetSoon(est.Reset, now)
}

func resetSoon(reset, now time.Time) bool {
	return !reset.IsZero() && reset.After(now) && reset.Sub(now) <= fillWindow
}

type scheduleFile struct {
	TierConvention string          `json:"tier_convention"`
	Schedules      []scheduleEntry `json:"schedules"`
}

type scheduleEntry struct {
	tierConvention string
	Name           string       `json:"name"`
	Every          string       `json:"every"`
	Cron           string       `json:"cron"`
	CronLite       string       `json:"cron-lite"`
	Template       cardTemplate `json:"card_template"`
}

type cardTemplate struct {
	Objective  string   `json:"objective"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Tier       string   `json:"tier"`
	Acceptance []string `json:"acceptance"`
	Requires   []string `json:"requires"`
}

func (r *Runner) schedules(ctx context.Context, db *store.Store) error {
	raw, err := os.ReadFile(filepath.Join(r.Home, "config.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return r.applyDefaultSchedule(ctx, db)
		}
		return err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil
	}
	if _, set := top["schedules"]; !set {
		return r.applyDefaultSchedule(ctx, db)
	}
	var file scheduleFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil
	}
	now := r.now()
	var objs []model.Objective
	for _, entry := range file.Schedules {
		entry.tierConvention = file.TierConvention
		if strings.TrimSpace(entry.Name) == "" {
			continue
		}
		due, slot, ok := scheduleDue(r.Home, entry, now)
		if !ok || !due {
			continue
		}
		if objs == nil && strings.TrimSpace(entry.Template.Objective) == "" {
			objs, err = db.ListSchedulingObjectives(ctx)
			if err != nil {
				return err
			}
		}
		if err := enqueueTemplate(ctx, db, objs, entry, slot); err != nil {
			reportServeError(ctx, "schedules", err)
			if werr := writeScheduleFault(r.Home, entry.Name, err); werr != nil {
				return werr
			}
			continue
		}
		if err := os.MkdirAll(filepath.Join(r.Home, "schedules"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(scheduleStamp(r.Home, entry.Name), []byte(slot), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func scheduleDue(home string, entry scheduleEntry, now time.Time) (bool, string, bool) {
	if every := strings.TrimSpace(entry.Every); every != "" {
		dur, err := time.ParseDuration(every)
		if err != nil || dur <= 0 {
			return false, "", false
		}
		secs := int64(dur / time.Second)
		if secs < 1 {
			secs = 1
		}
		slot := strconvSlot(now.Unix() / secs)
		prev, _ := os.ReadFile(scheduleStamp(home, entry.Name))
		if strings.TrimSpace(string(prev)) == slot {
			return false, slot, true
		}
		return true, slot, true
	}
	expr := strings.TrimSpace(entry.Cron)
	if expr == "" {
		expr = strings.TrimSpace(entry.CronLite)
	}
	if expr == "" {
		return false, "", false
	}
	if !cronDue(expr, now) {
		return false, "", true
	}
	slot := now.UTC().Truncate(time.Minute).Format(time.RFC3339)
	prev, _ := os.ReadFile(scheduleStamp(home, entry.Name))
	if strings.TrimSpace(string(prev)) == slot {
		return false, slot, true
	}
	return true, slot, true
}

func strconvSlot(n int64) string {
	return fmt.Sprintf("%d", n)
}

func scheduleStamp(home, name string) string {
	return filepath.Join(home, "schedules", scheduleIdentity(name)+".last")
}

func scheduleIdentity(name string) string {
	return safeName(name) + "-" + nameDigest(name)
}

func nameDigest(name string) string {
	sum := sha256.Sum256([]byte(name))
	return hex.EncodeToString(sum[:8])
}

func writeScheduleFault(home, name string, reason error) error {
	if err := os.MkdirAll(filepath.Join(home, "schedules"), 0o755); err != nil {
		return err
	}
	body := "needs review: " + reason.Error() + "\n"
	return os.WriteFile(filepath.Join(home, "schedules", scheduleIdentity(name)+".fault"), []byte(body), 0o644)
}

func enqueueTemplate(ctx context.Context, db *store.Store, objs []model.Objective, entry scheduleEntry, slot string) error {
	tmpl := entry.Template
	if _, err := model.TierFromConvention(model.TierNone, entry.tierConvention); err != nil {
		return err
	}
	// Retain the existing soft default for a bad template tier. A valid old
	// label is converted before dispatch so the ability tier does not change.
	tierLabel, _ := model.TierFromConvention(model.Tier(strings.TrimSpace(tmpl.Tier)), entry.tierConvention)
	objID := strings.TrimSpace(tmpl.Objective)
	if objID == "" {
		for _, obj := range objs {
			if obj.Status == model.ObjectiveActive {
				objID = obj.ID
				break
			}
		}
	}
	if objID == "" {
		return nil
	}
	kind := model.CardKind(strings.TrimSpace(tmpl.Kind))
	if !kind.Valid() || kind == "" {
		kind = model.KindRanking
	}
	tier := tierLabel
	if tier == model.TierNone {
		tier = model.DefaultTier(kind)
	}
	title := tmpl.Title
	if title == "" {
		title = entry.Name
	}
	id := "sch-" + scheduleIdentity(entry.Name) + "-" + safeName(slot)
	if _, err := db.GetCard(ctx, id); err == nil {
		return nil
	}
	card := model.Card{
		ID: id, Objective: objID, Kind: kind, Title: title, Body: tmpl.Body,
		Tier: tier, Status: model.CardReady, Acceptance: tmpl.Acceptance,
		Requires: append([]string(nil), tmpl.Requires...),
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		return err
	}
	reportServeEvent(ctx, "transition state=schedule_enqueued")
	return nil
}

func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "job"
	}
	return b.String()
}

// cardFinished reports a card-scoped question that no longer needs a reminder:
// its card was canceled, or the card finished (done or merged) after a
// "no output" question about an earlier failed attempt. The question stays
// unanswered; it is only not resent. Other questions on finished cards, such
// as a done card asking for a decision, are still delivered.
func cardFinished(ctx context.Context, db *store.Store, q model.Question) bool {
	finished, _ := checkCardFinished(ctx, db, q)
	return finished
}

func checkCardFinished(ctx context.Context, db *store.Store, q model.Question) (bool, error) {
	if q.ScopeKind != "card" || q.Scope == "" {
		return false, nil
	}
	card, err := db.CardWaitState(ctx, q.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch card.Status {
	case model.CardCanceled:
		return true, nil
	case model.CardDone, model.CardMerged:
		return strings.HasPrefix(q.Text, "no output after switching channel"), nil
	}
	return false, nil
}

func (r *Runner) notify(ctx context.Context, db *store.Store) error {
	questions, err := db.ListNotificationQuestions(ctx)
	if err != nil {
		return err
	}
	outbox, historyErr := loadStallWakeOutbox(ctx, db)
	return r.notifyWithStallHistory(ctx, db, questions, outbox, historyErr)
}

func (r *Runner) notifyWithStallHistory(ctx context.Context, db *store.Store, questions []model.Question, outbox stallWakeOutbox, historyErr error) error {
	var immediate, legacy, held, batchable []model.Question
	for _, q := range questions {
		if q.Answer != "" {
			continue
		}
		boundApproval := outbox.NeedsIndependentAuthority() && independentlyBoundApproval(ctx, db, q)
		switch outbox.Classify(q, boundApproval) {
		case stallwake.Immediate:
			if historyErr == nil && r.Notify == nil && batchableQuestion(q) {
				batchable = append(batchable, q)
			} else {
				immediate = append(immediate, q)
			}
		case stallwake.LegacyStall:
			legacy = append(legacy, q)
		case stallwake.ProtectedStall:
			if historyErr == nil && !outbox.Coalesced(q) {
				held = append(held, q)
			}
		}
	}
	// Incomplete history makes unbound questions ambiguous; it does not consume
	// the independent typed urgent or card-bound approval delivery path.
	if err := r.notifyQuestions(ctx, db, immediate, nil); err != nil {
		return errors.Join(err, historyErr)
	}
	if err := r.notifyQuestions(ctx, db, legacy, nil); err != nil {
		return errors.Join(err, historyErr)
	}
	if historyErr != nil {
		return historyErr
	}
	for _, q := range held {
		if err := holdStallWake(ctx, db, outbox, model.StallQuestionHoldKey(q.ID), r.now().UTC()); err != nil {
			return err
		}
	}
	if err := r.deliverStallWakes(ctx, db, questions, outbox); err != nil {
		return err
	}
	if r.Notify != nil {
		return nil
	}
	return r.deliverQuestionWakes(ctx, db, batchable, questions)
}

func (r *Runner) notifyQuestions(ctx context.Context, db *store.Store, questions []model.Question, suppressCodex map[string]bool) error {
	for _, q := range questions {
		if q.Answer != "" || cardFinished(ctx, db, q) {
			continue
		}
		q = loop.PresentManualQuestion(ctx, db, q)
		if q.Answer != "" {
			continue
		}
		msg, err := r.deliveryMessage(ctx, db, q)
		if err != nil {
			return err
		}
		if ok, err := msg.CheckDelivery(ctx); err != nil {
			return err
		} else if !ok {
			continue // Answered while resolving the delivery.
		}
		msg.SuppressCodex = suppressCodex[q.ID]
		if r.Notify != nil {
			err = r.Notify(ctx, msg)
		} else {
			r.ensureMail()
			err = r.mail.Deliver(ctx, msg)
			err = r.handoffDelivery(ctx, db, msg, err)
		}
		if err != nil {
			if errors.Is(err, notify.ErrNotImplemented) {
				continue
			}
			if r.Notify != nil {
				return err
			}
			if noteErr := r.noteDelivery(ctx, db, q, err); noteErr != nil {
				return noteErr
			}
			continue
		}
		// Dedup and backoff live in notify. A prior delivery must not skip the
		// call; record only the first handoff so a quiet tick adds no new row.
		if len(q.Deliveries) > 0 {
			continue
		}
		if err := db.RecordFirstQuestionDelivery(ctx, q, model.Delivery{
			At:          r.now().UTC(),
			Adapter:     "sched",
			Destination: q.ID,
		}); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) allow(ctx context.Context, db *store.Store, card *model.Card, obj model.Objective, occupy []model.Card, markWait bool) (bool, error) {
	if obj.Status != model.ObjectiveActive && obj.Status != model.ObjectiveDoneCandidate {
		return false, nil
	}
	// An explicit subject that is not stored must be parked before the
	// completion gate. A later paused dependency would otherwise leave the
	// review ready with an empty wait reason.
	if missing, err := missingReviewSubject(ctx, db, *card); err != nil || missing != "" {
		if err != nil {
			return false, err
		}
		if err := r.noteMissingReviewSubject(ctx, db, card, missing); err != nil {
			return false, err
		}
		return false, nil
	}
	if !executionDepsDone(ctx, db, *card) {
		return false, nil
	}
	if card.Kind == model.KindReview {
		return true, nil
	}
	same, err := occupySameRepo(ctx, db, obj, occupy)
	if err != nil {
		return false, err
	}
	probe := make([]model.Card, 0, len(same)+1)
	for _, item := range same {
		if item.ID == card.ID {
			continue
		}
		probe = append(probe, item)
	}
	probe = append(probe, *card)
	conflicts, err := claims.Conflicts(probe, nil)
	if err != nil {
		return false, err
	}
	if reason := conflictReason(conflicts, card.ID); reason != "" {
		if markWait && (card.Status != model.CardWaiting || card.WaitReason != reason) {
			before := *card
			card.Status = model.CardWaiting
			card.WaitReason = reason
			if changed, err := writeObservedCard(ctx, db, before, card); err != nil {
				return false, err
			} else if changed {
				reportServeEvent(ctx, "transition state=claim_wait")
			}
		}
		return false, nil
	}
	return true, nil
}

// occupySameRepo keeps occupants of the dispatching card's repository.
// An empty repo path stays in the set. A card is not dropped for sharing its own id.
func occupySameRepo(ctx context.Context, db *store.Store, obj model.Objective, occupy []model.Card) ([]model.Card, error) {
	repos := map[string]string{}
	mine, err := repoForObjective(ctx, db, obj, repos)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := make([]model.Card, 0, len(occupy))
	for _, item := range occupy {
		if item.ID != "" {
			if seen[item.ID] {
				continue
			}
			seen[item.ID] = true
		}
		other, err := repoForCard(ctx, db, item, repos)
		if err != nil {
			return nil, err
		}
		if mine != "" && other != "" && mine != other {
			continue
		}
		out = append(out, item)
	}
	return out, nil
}

func repoForObjective(ctx context.Context, db *store.Store, obj model.Objective, cache map[string]string) (string, error) {
	if obj.ID != "" {
		if repo, ok := cache[obj.ID]; ok {
			return repo, nil
		}
	}
	projectID := strings.TrimSpace(obj.Project)
	if projectID == "" && obj.ID != "" {
		got, err := db.GetObjective(ctx, obj.ID)
		if err != nil {
			return "", err
		}
		projectID = strings.TrimSpace(got.Project)
	}
	repo := ""
	if projectID != "" {
		project, err := db.GetProject(ctx, projectID)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(project.RepoPath) != "" {
			repo = filepath.Clean(project.RepoPath)
		}
	}
	if obj.ID != "" {
		cache[obj.ID] = repo
	}
	return repo, nil
}

func repoForCard(ctx context.Context, db *store.Store, card model.Card, cache map[string]string) (string, error) {
	id := strings.TrimSpace(card.Objective)
	if id == "" {
		return "", nil
	}
	if repo, ok := cache[id]; ok {
		return repo, nil
	}
	obj, err := db.GetObjective(ctx, id)
	if err != nil {
		return "", err
	}
	return repoForObjective(ctx, db, obj, cache)
}

func canDispatch(card model.Card) bool {
	switch card.Status {
	case model.CardReady, model.CardRunning:
		return true
	default:
		return claimWait(card)
	}
}

func executionDepsDone(ctx context.Context, db *store.Store, card model.Card) bool {
	// A missing explicit review subject is parked in allow before this gate.
	reason, err := db.ExecutionDependencyBlocker(ctx, card)
	return err == nil && reason == ""
}

func resumable(card model.Card, attempts []model.Attempt) bool {
	for _, attempt := range attempts {
		if attempt.Card == card.ID && attempt.PID == 0 && attemptOpen(attempt) {
			return true
		}
	}
	return false
}

func attemptOpen(a model.Attempt) bool {
	return a.Outcome == "" && a.EndedAt.IsZero() && a.Exit == nil
}

func attemptOccupies(a model.Attempt) bool {
	return a.Route.Channel != "" && attemptOpen(a)
}

func openAttempt(ctx context.Context, db *store.Store, cardID string) (*model.Attempt, error) {
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return nil, err
	}
	var found *model.Attempt
	for i := range attempts {
		if attempts[i].PID == 0 && attemptOpen(attempts[i]) {
			copy := attempts[i]
			found = &copy
		}
	}
	return found, nil
}

// workspaceTarget returns the card and objective whose branch the attempt
// uses, whether to continue that branch, whether the worktree is read-only,
// and the review subject resolved by this call. pin is empty for other kinds.
// A review reads the original card's branch, which is named after that card's
// own objective; a cross-objective review must not use its own objective.
// Callers record pin as returned. Resolving again after the worktree exists
// can name a card created in between.
func (r *Runner) workspaceTarget(ctx context.Context, db *store.Store, card model.Card, objectiveID string) (string, string, bool, bool, model.PinnedReviewSubject, error) {
	switch card.Kind {
	case model.KindReview:
		// The candidate branch belongs to the original card. A repair or rebase
		// subject does not have a branch under its own id.
		subject, missing, err := resolvedReviewSubjectID(ctx, db, card)
		if err != nil {
			return "", objectiveID, true, true, model.PinnedReviewSubject{}, err
		}
		if missing != "" {
			return "", objectiveID, true, true, model.PinnedReviewSubject{}, missingReviewSubjectError{card: card.ID, subject: missing}
		}
		id, err := reviewBranchCard(ctx, db, subject)
		if err != nil {
			return id, objectiveID, true, true, model.PinnedReviewSubject{}, err
		}
		branchObj := objectiveID
		if id != card.ID {
			if subjectCard, err := db.GetCard(ctx, id); err == nil && strings.TrimSpace(subjectCard.Objective) != "" {
				branchObj = subjectCard.Objective
			}
		}
		return id, branchObj, true, true, model.PinnedReviewSubject{
			Subject:    subject,
			Standalone: subject == card.ID,
		}, nil
	case model.KindRepair, model.KindRebase:
		id, err := rootCardID(ctx, db, card)
		return id, objectiveID, true, false, model.PinnedReviewSubject{}, err
	default:
		return card.ID, objectiveID, card.ReworkCount > 0, false, model.PinnedReviewSubject{}, nil
	}
}

// reviewFallbackBase is the commit a review starts from when the reviewed card
// has no branch: that card's latest attempt start, else the review's own base.
// subjectID is the resolved subject, which is the review itself when an rv-
// suffix does not name a stored card. Empty means the integration branch HEAD.
func reviewFallbackBase(ctx context.Context, db *store.Store, subjectID, own string) string {
	if attempts, err := db.ListAttempts(ctx, subjectID); err == nil {
		for i := len(attempts) - 1; i >= 0; i-- {
			if b := strings.TrimSpace(attempts[i].BaseCommit); b != "" {
				return b
			}
		}
	}
	return strings.TrimSpace(own)
}

func reviewBranchCard(ctx context.Context, db *store.Store, subjectID string) (string, error) {
	if subjectID == "" {
		return "", fmt.Errorf("sched: review has no subject")
	}
	subject, err := db.GetCard(ctx, subjectID)
	if err != nil {
		return "", err
	}
	if subject.Kind == model.KindRepair || subject.Kind == model.KindRebase {
		return rootCardID(ctx, db, subject)
	}
	return subject.ID, nil
}

type missingReviewSubjectError struct {
	card    string
	subject string
}

func (e missingReviewSubjectError) Error() string {
	return fmt.Sprintf("sched: review %s subject %s does not exist", e.card, e.subject)
}

// pinReviewSubject records the subject workspaceTarget already selected.
// It does not look the subject up again. A non-review card is left unchanged.
func (r *Runner) pinReviewSubject(ctx context.Context, db *store.Store, card model.Card, attemptID string, pin model.PinnedReviewSubject) error {
	if card.Kind != model.KindReview {
		return nil
	}
	if pin.Subject == "" {
		return fmt.Errorf("sched: review %s has no resolved subject", card.ID)
	}
	raw, err := json.Marshal(pin)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attemptID,
		Type:   model.ReviewSubjectEvent,
		Data:   raw,
	})
}

// prefixDevAwaitingCandidate reports a dependency-free rv- review whose dev
// card is already stored but has no candidate branch yet. The caller leaves
// the review ready and does not start it from the integration branch.
func prefixDevAwaitingCandidate(ctx context.Context, db *store.Store, card model.Card, pin model.PinnedReviewSubject) (bool, error) {
	if card.Kind != model.KindReview || pin.Standalone || pin.Subject == "" || pin.Subject == card.ID {
		return false, nil
	}
	if _, explicit := model.ReviewSubject(card); explicit {
		return false, nil
	}
	subject, err := db.GetCard(ctx, pin.Subject)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return subject.Kind == model.KindDev, nil
}

// resolvedReviewSubjectID applies ReviewSubject. An rv- suffix that names no
// stored card resolves to the review itself. An explicit dependency that names
// no stored card is returned as missing and is not replaced.
func resolvedReviewSubjectID(ctx context.Context, db *store.Store, card model.Card) (id, missing string, err error) {
	id, explicit := model.ReviewSubject(card)
	if !explicit && id == card.ID {
		return card.ID, "", nil
	}
	if _, err = db.GetCard(ctx, id); err == nil {
		return id, "", nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	} else if explicit {
		return "", id, nil
	}
	return card.ID, "", nil
}

func missingReviewSubject(ctx context.Context, db *store.Store, card model.Card) (string, error) {
	if card.Kind != model.KindReview {
		return "", nil
	}
	_, missing, err := resolvedReviewSubjectID(ctx, db, card)
	return missing, err
}

func (r *Runner) noteMissingReviewSubject(ctx context.Context, db *store.Store, card *model.Card, subject string) error {
	if card == nil {
		return fmt.Errorf("sched: review subject %s does not exist", subject)
	}
	if card.StrictDeps {
		_, err := withObservedCard(ctx, db, *card, func(ctx context.Context) error {
			missing, err := missingReviewSubject(ctx, db, *card)
			if err != nil {
				return err
			}
			if missing != subject {
				return errStrictAdmissionChanged
			}
			return r.recordMissingReviewSubject(ctx, db, card, subject)
		})
		return err
	}
	return r.recordMissingReviewSubject(ctx, db, card, subject)
}

func (r *Runner) recordMissingReviewSubject(ctx context.Context, db *store.Store, card *model.Card, subject string) error {
	reason := "review subject " + subject + " does not exist"
	fresh, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return err
	}
	already := fresh.Status == model.CardNeedsInput && fresh.WaitReason == reason
	if !already {
		fresh.Status = model.CardNeedsInput
		fresh.WaitReason = reason
		if err := db.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
		reportServeEvent(ctx, "transition state=review_subject_missing")
	}
	*card = fresh
	if already {
		return nil
	}
	raw, err := json.Marshal(map[string]string{
		"card":    card.ID,
		"subject": subject,
		"error":   reason,
	})
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + card.ID,
		Type:   "review_subject_missing",
		Data:   raw,
	})
}

func rootCardID(ctx context.Context, db *store.Store, card model.Card) (string, error) {
	cur := card
	seen := map[string]bool{}
	for (cur.Kind == model.KindRepair || cur.Kind == model.KindRebase) && len(cur.Deps) > 0 {
		next := strings.TrimSpace(cur.Deps[0])
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		parent, err := db.GetCard(ctx, next)
		if err != nil {
			return "", err
		}
		if parent.Kind != model.KindRepair && parent.Kind != model.KindRebase {
			return parent.ID, nil
		}
		cur = parent
	}
	return cur.ID, nil
}

func detachHead(ctx context.Context, worktree string) error {
	args := []string{"checkout", "--detach"}
	cmd := proc.Git(ctx, nil, append([]string{"-C", worktree}, args...)...)
	out, err := cmd.CombinedOutput()
	return workspace.GitFailure(ctx, worktree, args, err, out)
}

// quotaView is the estimator dispatch and fill both pass to routing.
// It delegates snapshot + local attempt + quota_block replay to quota.BuildLedger
// so dispatch, failover, and route simulation share the exact same facts.
func (r *Runner) quotaView(ctx context.Context, db *store.Store, channels []model.Channel) (route.Quotas, error) {
	now := r.now().UTC()
	// Always scan at least the last 7 days of ended attempts so quota_hit
	// resets are still observed when no channel configures QuotaWindows.
	earliest := now.Add(-7 * 24 * time.Hour)
	for _, ch := range channels {
		for _, w := range ch.QuotaWindows {
			start, _, ok := quota.WindowBounds(w, now)
			if !ok {
				continue
			}
			if start.Before(earliest) {
				earliest = start
			}
		}
	}
	rows, err := db.ListRoutingUsage(ctx, earliest)
	if err != nil {
		return nil, err
	}
	attempts := make([]model.Attempt, 0, len(rows))
	for _, row := range rows {
		attempts = append(attempts, model.Attempt{
			ID:           row.ID,
			Card:         row.Card,
			Route:        model.Route{Channel: row.Channel, Model: row.Model},
			StartedAt:    row.StartedAt,
			EndedAt:      row.EndedAt,
			Outcome:      row.Outcome,
			ErrorClass:   row.ErrorClass,
			ErrorExcerpt: row.ErrorExcerpt,
			PromptPath:   row.PromptPath,
			Usage:        row.Usage,
		})
	}
	events, err := db.ListActiveRecentQuotaBlocks(ctx, earliest, now)
	if err != nil {
		return nil, err
	}
	blocks := loop.QuotaBlockObservations(events)
	chByID := make(map[string]model.Channel, len(channels))
	for _, ch := range channels {
		chByID[ch.ID] = ch
	}
	for i := range attempts {
		a := attempts[i]
		if !attemptFinished(a) {
			continue
		}
		if a.Outcome != model.OutcomeQuotaHit && a.ErrorClass != model.ErrorQuotaHit {
			continue
		}
		ch, ok := chByID[a.Route.Channel]
		if !ok {
			continue
		}
		if r.quotaAttemptScope(ch, a) != "*" {
			continue
		}
		reset, ok := r.quotaResetCached(a)
		if !ok {
			continue
		}
		obs := a.EndedAt
		if obs.IsZero() {
			obs = a.StartedAt
		}
		resetUTC := reset.UTC()
		blocks = append(blocks, quota.LimitObservation{
			Channel:    ch.ID,
			AttemptID:  a.ID,
			ObservedAt: obs.UTC(),
			ResetAt:    &resetUTC,
			Source:     "attempt_quota_hit",
		})
	}
	attemptIDs := make([]string, 0, len(attempts))
	for i := range attempts {
		a := attempts[i]
		if a.ID != "" && (a.ErrorClass == model.ErrorLaunchFailed || a.Outcome == model.OutcomeLaunchFailed) {
			attemptIDs = append(attemptIDs, a.ID)
		}
	}
	unsent, unsentErr := db.UnsentAttemptIDs(ctx, attemptIDs)
	if unsentErr != nil {
		unsent = nil
	}
	return quota.BuildLedger(ctx, quota.BuildInput{
		Channels: channels,
		Attempts: attempts,
		Blocks:   blocks,
		Unsent:   unsent,
		Now:      now,
	})
}

func (r *Runner) quotaAttemptScope(ch model.Channel, a model.Attempt) string {
	if a.ErrorClass != model.ErrorQuotaHit || strings.TrimSpace(a.Route.Model) == "" {
		return "*"
	}
	var output, prompt []byte
	if r.Home != "" || a.PromptPath != "" {
		output, _ = os.ReadFile(filepath.Join(roots.AttemptDir(r.Home, a.ID, a.PromptPath), "output.log"))
	}
	if a.PromptPath != "" {
		prompt, _ = os.ReadFile(roots.ResolveStored(r.Home, a.PromptPath))
	}
	return loop.QuotaAttemptScopeWithEvidence(ch, a, output, string(prompt))
}

type cachedQuotaReset struct {
	reset time.Time
	ok    bool
}

func (r *Runner) quotaResetCached(a model.Attempt) (time.Time, bool) {
	if t, ok := quota.FindResetAt(a.ErrorExcerpt, a.EndedAt); ok {
		return t, true
	}
	if a.ID != "" {
		r.tickMu.Lock()
		if cached, hit := r.quotaResetCache[a.ID]; hit {
			r.tickMu.Unlock()
			return cached.reset, cached.ok
		}
		r.tickMu.Unlock()
	}
	reset, ok := quotaReset(r.Home, a)
	if a.ID != "" {
		r.tickMu.Lock()
		if r.quotaResetCache == nil {
			r.quotaResetCache = map[string]cachedQuotaReset{}
		}
		r.quotaResetCache[a.ID] = cachedQuotaReset{reset: reset, ok: ok}
		r.tickMu.Unlock()
	}
	return reset, ok
}

func (r *Runner) starterNeeded(ctx context.Context, db *store.Store) bool {
	if r == nil {
		return false
	}
	r.tickMu.Lock()
	recent := !r.starterAt.IsZero() && r.now().Sub(r.starterAt) < 10*time.Minute
	r.tickMu.Unlock()
	if recent {
		return false
	}
	found, err := db.HasObjectives(ctx)
	return err == nil && !found
}

func attemptFinished(a model.Attempt) bool {
	return a.Outcome != "" || a.Exit != nil || !a.EndedAt.IsZero()
}

func quotaReset(home string, a model.Attempt) (time.Time, bool) {
	if t, ok := quota.FindResetAt(a.ErrorExcerpt, a.EndedAt); ok {
		return t, true
	}
	body, err := os.ReadFile(filepath.Join(roots.AttemptDir(home, a.ID, a.PromptPath), "output.log"))
	if err != nil {
		return time.Time{}, false
	}
	return quota.FindResetAt(string(body), a.EndedAt)
}

func cardBranchName(objectiveID, cardID string) string {
	return "cardex/" + objectiveID + "/c/" + cardID
}

func gitRefExists(ctx context.Context, repo, ref string) bool {
	if strings.TrimSpace(repo) == "" || strings.TrimSpace(ref) == "" {
		return false
	}
	args := []string{"-C", repo}
	scoped := proc.ExactGitObjects(ctx)
	if scoped {
		args = append(args, "--no-replace-objects")
	}
	env := os.Environ()
	if scoped {
		env = proc.GitObjectScopeEnv(env)
	}
	cmd := proc.Git(ctx, env, append(args, "show-ref", "--verify", "--quiet", ref)...)
	return cmd.Run() == nil
}

func newID(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}
