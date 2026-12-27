// Development step. Design §5 and §6.3–§6.5.
package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"

	"github.com/OttoPrua/Cardex/internal/runner"
)

const resultMarker = "\n\n<!-- cardex-result -->\n"

// Notice is one file-adapter delivery.
// Episode distinguishes one fault from a later fault that reuses QuestionID.
type Notice struct {
	QuestionID string
	Origin     string
	Text       string
	Kind       string
	Objective  string
	Episode    string
}

// Notifier writes a development-loop notification. Tests inject a file stand-in.
type Notifier interface {
	Deliver(ctx context.Context, n Notice) error
}

// FileNotifier writes one JSON file per notice. Destination is the objective origin.
type FileNotifier struct {
	Dir string
}

// Deliver writes the notice as a file named by its question id.
func (f FileNotifier) Deliver(ctx context.Context, n Notice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.Dir == "" {
		return fmt.Errorf("notification directory is empty")
	}
	if err := os.MkdirAll(f.Dir, 0o755); err != nil {
		return err
	}
	name := n.QuestionID
	if name == "" {
		name = n.Kind
	}
	body, err := json.MarshalIndent(map[string]string{
		"adapter":     "file",
		"origin":      n.Origin,
		"destination": n.Origin,
		"objective":   n.Objective,
		"kind":        n.Kind,
		"text":        n.Text,
		"question_id": n.QuestionID,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.Dir, name+".json"), append(body, '\n'), 0o644)
}

type notifierKey struct{}

// WithNotifier returns a context that delivers DevStep notices through n.
func WithNotifier(ctx context.Context, n Notifier) context.Context {
	return context.WithValue(ctx, notifierKey{}, n)
}

type clockKey struct{}

// WithClock fixes DevStep's clock. Dispose keeps the wall clock.
func WithClock(ctx context.Context, now time.Time) context.Context {
	return context.WithValue(ctx, clockKey{}, now.UTC())
}

func clockFrom(ctx context.Context) time.Time {
	if now, ok := ctx.Value(clockKey{}).(time.Time); ok && !now.IsZero() {
		return now.UTC()
	}
	return time.Now().UTC()
}

// objectiveAcceptanceFunc runs one objective acceptance. Tests count calls.
// Production leaves it unset and DevStep uses acceptancePasses.
type objectiveAcceptanceFunc func(ctx context.Context, repo, branch string, commands []string, scratchRoot string) (bool, error)

type objectiveAcceptanceKey struct{}

// WithObjectiveAcceptance installs a runner for objective acceptance commands.
// A nil function keeps acceptancePasses.
func WithObjectiveAcceptance(ctx context.Context, fn objectiveAcceptanceFunc) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, objectiveAcceptanceKey{}, fn)
}

func notifierFrom(ctx context.Context, home string) Notifier {
	var inner Notifier
	if n, ok := ctx.Value(notifierKey{}).(Notifier); ok && n != nil {
		inner = n
	} else {
		inner = FileNotifier{Dir: filepath.Join(home, "notifications")}
	}
	db, _ := ctx.Value(disposeStoreKey).(*store.Store)
	return ackNotifier{inner: inner, home: home, db: db}
}

// ackNotifier records a successful delivery so a later DevStep does not send it again.
// When db is supplied (e.g. from Serve via WithStore), it is reused without opening a new pool.
type ackNotifier struct {
	inner Notifier
	home  string
	db    *store.Store
}

func (a ackNotifier) Deliver(ctx context.Context, n Notice) error {
	if err := a.inner.Deliver(ctx, n); err != nil {
		return err
	}
	if !redeliverableKind(n.Kind) || n.QuestionID == "" || a.home == "" {
		return nil
	}
	if a.db != nil {
		return markNoticeDelivered(ctx, a.db, n)
	}
	db, err := store.Open(filepath.Join(a.home, "cardex.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	return markNoticeDelivered(ctx, db, n)
}

func markNoticeDelivered(ctx context.Context, db *store.Store, n Notice) error {
	events, err := db.ListEvents(ctx, "notice:"+n.QuestionID)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.Type == "notice_delivered" && eventEpisode(event) == n.Episode {
			return nil
		}
	}
	raw, err := json.Marshal(map[string]string{"kind": n.Kind, "episode": n.Episode})
	if err != nil {
		return err
	}
	event := model.Event{Entity: "notice:" + n.QuestionID, Type: "notice_delivered", Data: raw}
	return db.AppendEvent(ctx, &event)
}

func redeliverableKind(kind string) bool {
	switch kind {
	case "auth_failed", "budget_reminder",
		string(model.QuestionBreaker), string(model.QuestionBudget), string(model.QuestionDone),
		objectiveAcceptanceBackoffEvent:
		return true
	default:
		return false
	}
}

// RestoreQuota replays quota_block events into ledger through quota.ObserveLimit.
func RestoreQuota(ctx context.Context, led *quota.Ledger, events []model.Event) error {
	if led == nil {
		return fmt.Errorf("nil ledger")
	}
	for _, event := range events {
		if event.Type != "quota_block" {
			continue
		}
		var data struct {
			Channel string `json:"channel"`
			Scope   string `json:"scope"`
			Reset   string `json:"reset"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil || data.Scope != "" && data.Scope != "*" {
			continue
		}
		reset, err := time.Parse(time.RFC3339Nano, data.Reset)
		if err != nil {
			continue
		}
		if err := led.ObserveLimit(ctx, data.Channel, reset); err != nil {
			return err
		}
	}
	return nil
}

type noticeSweepKey struct{}

// WithNoticeSweep shares only the completion of the global redelivery pass
// within one serial advance. Each new tick starts with a fresh SQLite read.
func WithNoticeSweep(ctx context.Context) context.Context {
	return context.WithValue(ctx, noticeSweepKey{}, new(bool))
}

func devStep(ctx context.Context, objectiveID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if objectiveID == "" {
		return fmt.Errorf("objective id required")
	}
	home := HomeFrom(ctx)
	if home == "" {
		return fmt.Errorf("CARDEX_HOME is not set")
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, home)
	db, owned, err := disposeStore(ctx, home)
	if err != nil {
		return err
	}
	if owned {
		defer db.Close()
	}
	cfg := LoadConfig(home)
	var notices []Notice
	var batch batchHistory
	swept, _ := ctx.Value(noticeSweepKey{}).(*bool)
	runOrdinary := func(ctx context.Context, s *snap, diffs map[string]preparedAttemptDiff, candidates map[string]preparedReviewCandidate) error {
		st := &step{
			ctx:              ctx,
			db:               db,
			home:             home,
			cfg:              cfg,
			snap:             s,
			now:              clockFrom(ctx),
			diffs:            diffs,
			reviewCandidates: candidates,
		}
		if err := st.warn(); err != nil {
			return err
		}
		if err := st.fillCardBudgets(); err != nil {
			return err
		}
		if err := st.releaseBackoff(); err != nil {
			return err
		}
		if err := st.retrySubscriptionRoutes(); err != nil {
			return err
		}
		if err := st.disposeAll(); err != nil {
			return err
		}
		if err := st.advance(); err != nil {
			return err
		}
		if err := st.budgetLines(); err != nil {
			return err
		}
		var err error
		batch, err = st.pendingBatch(false)
		if err != nil {
			return err
		}
		if swept == nil || !*swept {
			if err := st.queueRedelivery(); err != nil {
				return err
			}
		}
		notices = append(notices, st.notices...)
		return nil
	}
	var candidate, diagnostic model.Objective
	loadOrdinary := func(ctx context.Context) (*snap, bool, error) {
		s, err := loadStepSnap(ctx, db, objectiveID)
		if err != nil {
			return nil, false, err
		}
		_, marked := s.comparisonCompletionReceipt()
		if marked && s.obj.Status == model.ObjectiveDoneCandidate {
			candidate = s.obj
			return nil, true, nil
		}
		if marked && s.comparisonNeedsReconciliation(ctx, db) {
			diagnostic = s.obj
			return nil, true, nil
		}
		return s, false, nil
	}
	var (
		planned    *snap
		candCoords map[string]reviewCandidateCoord
	)
	err = db.WithWriteTx(ctx, func(ctx context.Context) error {
		s, handled, err := loadOrdinary(ctx)
		if err != nil || handled {
			return err
		}
		coords, err := reviewCandidateCoordsForSnap(ctx, db, home, s, cfg, "")
		if err != nil {
			return err
		}
		if reviewDiffsNeedGit(reviewDiffAttempts(s, cfg, "")) || len(coords) > 0 {
			planned = s
			candCoords = coords
			return nil
		}
		return runOrdinary(ctx, s, nil, nil)
	})
	if err != nil {
		return err
	}
	if candidate.ID != "" {
		// Marked completion exclusively owns its dedicated writer. No
		// ordinary budget, disposition or delivery can roll back its fence.
		return runOptionalComparisonCandidate(ctx, db, candidate, false)
	}
	if diagnostic.ID != "" {
		return comparisonResumeDiagnostic(diagnostic)
	}
	reloadPlan := func() error {
		var err error
		planned, err = loadSnap(ctx, db, objectiveID)
		if err != nil {
			return err
		}
		candCoords, err = reviewCandidateCoordsForSnap(ctx, db, home, planned, cfg, "")
		return err
	}
	const maxGitPrepAttempts = 3
	for attempt := 0; planned != nil; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt >= maxGitPrepAttempts {
			return errReviewCandidateStale
		}
		diffs := prepareAttemptDiffs(ctx, planned, home, cfg, "")
		candidates := prepareReviewCandidates(ctx, candCoords)
		if err := ctx.Err(); err != nil {
			return err
		}
		if !preparedReviewCandidatesCurrent(ctx, candidates) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if attempt+1 >= maxGitPrepAttempts {
				return errReviewCandidateStale
			}
			if err := reloadPlan(); err != nil {
				return err
			}
			continue
		}
		planned = nil
		candCoords = nil
		candidate, diagnostic = model.Objective{}, model.Objective{}
		notices = nil
		err = db.WithWriteTx(ctx, func(ctx context.Context) error {
			s, handled, err := loadOrdinary(ctx)
			if err != nil || handled {
				return err
			}
			curCoords, err := reviewCandidateCoordsForSnap(ctx, db, home, s, cfg, "")
			if err != nil {
				return err
			}
			curDiffs := reviewDiffAttempts(s, cfg, "")
			if !preparedReviewCandidatesCover(curCoords, candidates) || !preparedAttemptDiffsCover(s.project, curDiffs, diffs) {
				planned = s
				candCoords = curCoords
				return nil
			}
			return runOrdinary(ctx, s, diffs, candidates)
		})
		if errors.Is(err, errReviewCandidateStale) || errors.Is(err, errPreparedAttemptDiffStale) {
			if attempt+1 >= maxGitPrepAttempts {
				return err
			}
			if err := reloadPlan(); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if candidate.ID != "" {
			return runOptionalComparisonCandidate(ctx, db, candidate, false)
		}
		if diagnostic.ID != "" {
			return comparisonResumeDiagnostic(diagnostic)
		}
	}
	var batchErr, noticeErr error
	if batch.open == "" && batch.base != "" {
		_, batchErr = batch.triggerBatchReview(ctx, db, cfg, false)
	}
	n := notifierFrom(ctx, home)
	for _, notice := range notices {
		if err := n.Deliver(ctx, notice); err != nil {
			label := notice.QuestionID
			if label == "" {
				label = notice.Kind
			}
			noticeErr = errors.Join(noticeErr, fmt.Errorf("deliver notice %s: %w", label, err))
		}
	}
	if swept != nil && noticeErr == nil {
		*swept = true
	}
	if batchErr != nil {
		return errors.Join(batchErr, noticeErr)
	}
	completionErr := evaluateObjectiveCompletion(ctx, db, home, objectiveID, cfg, clockFrom(ctx))
	return errors.Join(noticeErr, completionErr)
}

// ResumeOrdinaryCandidate is the scheduler-only continuation for an ordinary
// done_candidate objective. It integrates ONLY when the project explicitly
// enables auto_after_approval and an exact bound candidate approval exists.
// Old un-bound approvals never auto-integrate.
func ResumeOrdinaryCandidate(ctx context.Context, db *store.Store, obj model.Objective) error {
	if obj.Mode != model.ModeAuto || obj.Status != model.ObjectiveDoneCandidate {
		return nil
	}
	home := db.Home()
	cfg := LoadConfig(home)
	current, err := db.GetObjective(ctx, obj.ID)
	if err != nil {
		return err
	}
	if cfg.ObjectiveCompletionFor(current.Project).Integration != CompletionIntegrationAutoAfterApproval {
		return nil
	}
	return resumeOrdinaryCandidate(ctx, db, home, obj.ID, cfg, true, clockFrom(ctx))
}

func evaluateObjectiveCompletion(ctx context.Context, db *store.Store, home, objectiveID string, cfg Config, now time.Time) error {
	ready, err := db.MayComplete(ctx, objectiveID, comparisonGitUnknown, EventObjectiveCompletionCardDisposition)
	if err != nil || !ready {
		return err
	}
	s, err := loadSnap(ctx, db, objectiveID)
	if err != nil {
		return err
	}
	obj := s.obj
	if obj.Status == model.ObjectiveDone || s.hasEvent("objective:"+obj.ID, EventObjectiveMergedLocal) ||
		s.hasEvent("objective:"+obj.ID, model.EventOptionalManualIntegration) ||
		s.hasEvent("objective:"+obj.ID, model.EventOptionalManualNoChange) {
		return nil
	}
	if s.comparisonNeedsReconciliation(ctx, db) {
		return comparisonResumeDiagnostic(obj)
	}
	previous, alreadyGated := s.comparisonCompletionReceipt()
	if alreadyGated && obj.Status == model.ObjectiveDoneCandidate {
		return runOptionalComparisonCandidate(ctx, db, obj, false)
	}
	if obj.Status == model.ObjectiveDoneCandidate {
		return resumeOrdinaryCandidate(ctx, db, home, obj.ID, cfg, false, now)
	}
	if obj.Status != model.ObjectiveActive {
		return nil
	}
	st := &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: now}
	if !st.allFrozen() {
		return nil
	}
	unfinished, excluded, err := st.anyUnfinished()
	if err != nil || unfinished {
		return err
	}
	if alreadyGated && previous.Question == "" {
		return nil
	}
	custody, known := s.comparisonCustodyReceipt(previous)
	if !known {
		return nil
	}
	safe, err := st.comparisonCardsSafe(custody)
	if err != nil || !safe {
		return err
	}
	// Comparison lane: run testComparisonAcceptance OUTSIDE any SQLite write tx.
	if len(excluded) != 0 || alreadyGated {
		if alreadyGated {
			var lateObserved bool
			err := db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
				fresh, err := loadSnap(tx, db, objectiveID)
				if err != nil {
					return err
				}
				fst := &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: now, completionReserved: true}
				fPrev, fGated := fresh.comparisonCompletionReceipt()
				if !fGated || fresh.obj.Status != model.ObjectiveActive {
					return nil
				}
				fCustody, fKnown := fresh.comparisonCustodyReceipt(fPrev)
				if !fKnown {
					return nil
				}
				fUnfin, fExcl, err := fst.anyUnfinished()
				if err != nil || fUnfin {
					return err
				}
				lateObserved, err = fst.observeLateComparisonExemptions(fCustody, fExcl)
				return err
			})
			if err != nil || lateObserved {
				return err
			}
			// Reload after potential observation.
			s, err = loadSnap(ctx, db, objectiveID)
			if err != nil {
				return err
			}
			st = &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: now}
			previous, alreadyGated = s.comparisonCompletionReceipt()
			custody, known = s.comparisonCustodyReceipt(previous)
			if !known || !s.comparisonNewSubjectsPresent(previous, custody) {
				return nil
			}
			unfinished, excluded, err = st.anyUnfinished()
			if err != nil || unfinished {
				return err
			}
		}
		scope, err := st.storedComparisonScope()
		if err != nil {
			return err
		}
		pin, state := st.currentComparisonAcceptance(scope)
		if state != comparisonRefExact {
			return nil
		}
		if covered, err := st.batchCovered(pin.OID); err != nil || !covered {
			return err
		}
		seqBefore, err := db.OptionalCompletionEventSequence(ctx, obj.ID)
		if err != nil {
			return err
		}
		projCfg := cfg.ObjectiveCompletionFor(obj.Project)
		disps := s.activeCompletionDispositions()
		scopeBefore := completionScopeDigest(s, scope.Ref, st.acceptanceScratch(), disps, projCfg)
		// Run strict isolated acceptance checkout OUTSIDE SQLite writer.
		accCtx, cancel := context.WithTimeout(ctx, projCfg.AcceptanceTimeout)
		st.ctx = accCtx
		outcome, err := st.testComparisonAcceptance(pin)
		cancel()
		st.ctx = ctx
		if err != nil || outcome != comparisonQualificationPassed {
			return err
		}
		// Re-observe the exact Git ref before acquiring the completion writer.
		if current, state := st.currentComparisonAcceptance(scope); state != comparisonRefExact || current != pin {
			return nil
		}
		// Short write tx: re-verify sequence, graph, cards, deps and scope.
		var notices []Notice
		err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
			fresh, err := loadSnap(tx, db, objectiveID)
			if err != nil {
				return err
			}
			if fresh.obj.Status != model.ObjectiveActive {
				return nil
			}
			seqAfter, err := db.OptionalCompletionEventSequence(tx, obj.ID)
			if err != nil {
				return err
			}
			if !comparisonEventSequencesEqual(seqBefore, seqAfter) {
				return nil
			}
			fst := &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: now, completionReserved: true}
			if !fst.allFrozen() {
				return nil
			}
			fPrev, fGated := fresh.comparisonCompletionReceipt()
			fCustody, fKnown := fresh.comparisonCustodyReceipt(fPrev)
			if !fKnown || (fGated && fPrev.Question == "") {
				return nil
			}
			fSafe, err := fst.comparisonCardsSafe(fCustody)
			if err != nil || !fSafe {
				return err
			}
			fUnfin, fExcl, err := fst.anyUnfinished()
			if err != nil || fUnfin {
				return err
			}
			fDisps := fresh.activeCompletionDispositions()
			fScopeDigest := completionScopeDigest(fresh, scope.Ref, fst.acceptanceScratch(), fDisps, projCfg)
			if fScopeDigest != scopeBefore {
				return nil
			}
			fScope, err := fst.storedComparisonScope()
			if err != nil {
				return err
			}
			if fScope != scope {
				return nil
			}
			if err := fst.recordComparisonCandidate(pin, fExcl, fCustody); err != nil {
				return err
			}
			notices = append(notices, fst.notices...)
			return nil
		})
		if err != nil {
			return err
		}
		n := notifierFrom(ctx, home)
		for _, notice := range notices {
			if err := n.Deliver(ctx, notice); err != nil {
				return err
			}
		}
		return nil
	}

	// Ordinary completion lane (Decision #3 & #7).
	projCfg := cfg.ObjectiveCompletionFor(obj.Project)
	scratch := st.acceptanceScratch()
	integrationRef := model.ComparisonIntegrationRef(obj.IntegrationBranch)
	integrationSHA, hasSHA := st.completionHead()
	if covered, err := st.batchCovered(integrationSHA); err != nil || !covered {
		return err
	}
	if !hasSHA && len(obj.Acceptance.Commands) > 0 {
		// Cannot verify acceptance without a valid integration branch SHA.
		return nil
	}
	disps := s.activeCompletionDispositions()
	scopeDigest := completionScopeDigest(s, integrationRef, scratch, disps, projCfg)
	acceptanceDigest := acceptanceContractDigest(obj.Acceptance)
	key := acceptanceBackoffKey{
		oid:      integrationSHA,
		contract: acceptanceDigest,
		env:      acceptanceEnvDigest(scratch),
		scope:    scopeDigest,
	}
	if st.objectiveAcceptanceHeldWithKey(obj, key) {
		return nil
	}

	// Capture primary branch starting point when repo exists.
	primaryRef, primaryBefore := "", ""
	if s.project.RepoPath != "" {
		if pref, err := resolvePrimaryRef(ctx, s.project.RepoPath, projCfg.PrimaryBranch); err == nil {
			primaryRef = pref
			if out, err := acceptGit(ctx, s.project.RepoPath, "rev-parse", "--verify", "--quiet", primaryRef); err == nil {
				primaryBefore = strings.TrimSpace(out)
			}
		}
	}

	// Run acceptance OUTSIDE any SQLite write transaction with timeout + process-group cleanup.
	// Pin acceptance to the exact commit OID (not the movable branch name) and exact Git objects.
	acceptTarget := obj.IntegrationBranch
	if hasSHA {
		acceptTarget = integrationSHA
	}
	accCtx, cancel := context.WithTimeout(proc.WithExactGitObjects(ctx), projCfg.AcceptanceTimeout)
	st.ctx = accCtx
	ok, err := st.runObjectiveAcceptance(s.project.RepoPath, acceptTarget, obj.Acceptance.Commands, scratch)
	cancel()
	st.ctx = ctx
	endedAt := clockFrom(ctx).UTC()
	if err != nil {
		return err
	}

	// Re-check integration SHA unchanged after acceptance finished.
	if hasSHA {
		afterSHA, stillThere := st.completionHead()
		if !stillThere || afterSHA != integrationSHA {
			// Integration branch moved while acceptance ran; discard without backoff or candidate.
			return nil
		}
	}

	// Short TopLevelWriteTx: re-check status, frozen, unfinished, and ScopeDigest.
	var notices []Notice
	err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		fresh, err := loadSnap(tx, db, objectiveID)
		if err != nil {
			return err
		}
		if fresh.obj.Status != model.ObjectiveActive {
			return nil
		}
		if fresh.hasEvent("objective:"+fresh.obj.ID, EventObjectiveMergedLocal) ||
			fresh.hasEvent("objective:"+fresh.obj.ID, model.EventOptionalManualNoChange) {
			return nil
		}
		fst := &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: now, completionReserved: true}
		if !fst.allFrozen() {
			return nil
		}
		fUnfin, fExcl, err := fst.anyUnfinished()
		if err != nil || fUnfin || len(fExcl) != 0 {
			return err
		}
		fSafe, err := fst.comparisonCardsSafe(comparisonExemption{})
		if err != nil || !fSafe {
			return err
		}
		fDisps := fresh.activeCompletionDispositions()
		fScopeDigest := completionScopeDigest(fresh, model.ComparisonIntegrationRef(fresh.obj.IntegrationBranch), scratch, fDisps, projCfg)
		if fScopeDigest != scopeDigest {
			// Scope changed while acceptance ran: invalidate old acceptance without counting as failure.
			return nil
		}
		if covered, err := fst.batchCovered(integrationSHA); err != nil || !covered {
			return err
		}
		if !ok {
			if err := fst.noteObjectiveAcceptanceFailureWithKey(fresh.obj, key, endedAt); err != nil {
				return err
			}
			notices = append(notices, fst.notices...)
			return nil
		}
		if err := fst.clearObjectiveAcceptanceBackoff(); err != nil {
			return err
		}
		fresh.obj.Status = model.ObjectiveDoneCandidate
		fst.snap = fresh
		if err := fst.saveObjective(); err != nil {
			return err
		}
		candID := randomHexID("cand-")
		text := fmt.Sprintf("objective is a done candidate for %s; approve to merge the integration branch locally (%s)", integrationSHA, projCfg.Integration)
		if fresh.obj.Mode == model.ModeAuto {
			text += fst.doneReport()
		}
		qID, err := fst.openFreshQuestion(model.QuestionDone, fresh.obj.ID, "objective", text, true)
		if err != nil {
			return err
		}
		cand := CompletionCandidate{
			Version:          1,
			CandidateID:      candID,
			QuestionID:       qID,
			ObjectiveID:      fresh.obj.ID,
			IntegrationRef:   integrationRef,
			IntegrationSHA:   integrationSHA,
			PrimaryRef:       primaryRef,
			PrimaryBefore:    primaryBefore,
			ScopeDigest:      scopeDigest,
			AcceptanceDigest: acceptanceDigest,
			IntegrationMode:  projCfg.Integration,
		}
		if err := fst.event("objective:"+fresh.obj.ID, EventObjectiveCompletionCandidate, cand); err != nil {
			return err
		}
		notices = append(notices, fst.notices...)
		return nil
	})
	if err != nil {
		return err
	}
	n := notifierFrom(ctx, home)
	for _, notice := range notices {
		if err := n.Deliver(ctx, notice); err != nil {
			return err
		}
	}
	return nil
}

func resumeOrdinaryCandidate(ctx context.Context, db *store.Store, home, objectiveID string, cfg Config, automatic bool, now time.Time) error {
	s, err := loadSnap(ctx, db, objectiveID)
	if err != nil {
		return err
	}
	if s.obj.Status != model.ObjectiveDoneCandidate {
		return nil
	}
	if _, marked := s.comparisonCompletionReceipt(); marked {
		if automatic {
			// Comparison candidates are handled exclusively by ResumeOptionalComparisonCandidate.
			return nil
		}
		return runOptionalComparisonCandidate(ctx, db, s.obj, automatic)
	}
	projCfg := cfg.ObjectiveCompletionFor(s.obj.Project)
	if projCfg.Integration != CompletionIntegrationAutoAfterApproval {
		// Default manual mode: never auto-integrate.
		return nil
	}
	if automatic && s.obj.Mode != model.ModeAuto {
		return nil
	}
	cand, ok := s.latestCompletionCandidate()
	if !ok || cand.IntegrationMode != CompletionIntegrationAutoAfterApproval {
		// Old un-bound approvals never auto-integrate.
		return nil
	}
	var approvedQ model.Question
	foundQ := false
	for _, q := range s.questions {
		if q.ID == cand.QuestionID && q.Kind == model.QuestionDone && q.Objective == s.obj.ID {
			approvedQ = q
			foundQ = true
			break
		}
	}
	if !foundQ || !approved(approvedQ.Answer) {
		return nil
	}
	if s.project.RepoPath == "" || cand.IntegrationSHA == "" {
		return nil
	}
	// Verify card safety, scope digest, and integration SHA unchanged (outside write tx).
	st := &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: now}
	if !st.allFrozen() {
		return nil
	}
	unfinished, excluded, err := st.anyUnfinished()
	if err != nil || unfinished || len(excluded) != 0 {
		return err
	}
	safe, err := st.comparisonCardsSafe(comparisonExemption{})
	if err != nil || !safe {
		return err
	}
	scratch := st.acceptanceScratch()
	disps := s.activeCompletionDispositions()
	curScope := completionScopeDigest(s, cand.IntegrationRef, scratch, disps, projCfg)
	if curScope != cand.ScopeDigest {
		return nil
	}
	curSHA, hasSHA := st.integrationOID(s.obj.IntegrationBranch)
	if !hasSHA || curSHA != cand.IntegrationSHA {
		return nil
	}
	primaryRef := cand.PrimaryRef
	if primaryRef == "" {
		primaryRef, err = resolvePrimaryRef(ctx, s.project.RepoPath, projCfg.PrimaryBranch)
		if err != nil {
			return err
		}
	}
	// D-15: primary branch checked out in any worktree -> refuse update-ref, stay done_candidate.
	exactCtx := proc.WithExactGitObjects(ctx)
	checkedOut, err := primaryBranchCheckedOut(exactCtx, s.project.RepoPath, primaryRef)
	if err != nil {
		return err
	}
	if checkedOut {
		return recordIntegrationDiagnostic(ctx, db, s.obj.ID, cand.CandidateID, "primary_checked_out", primaryRef, now)
	}
	primaryOut, err := acceptGit(exactCtx, s.project.RepoPath, "rev-parse", "--verify", "--quiet", primaryRef)
	if err != nil {
		return recordIntegrationDiagnostic(ctx, db, s.obj.ID, cand.CandidateID, "primary_ref_missing", primaryRef, now)
	}
	primaryBefore := cand.PrimaryBefore
	if primaryBefore == "" {
		primaryBefore = strings.TrimSpace(primaryOut)
	}
	currentPrimary := strings.TrimSpace(primaryOut)
	if currentPrimary != primaryBefore {
		return recordIntegrationDiagnostic(ctx, db, s.obj.ID, cand.CandidateID, "primary_advanced", currentPrimary, now)
	}
	// D-14: fast-forward only.
	isFF, err := isGitAncestor(exactCtx, s.project.RepoPath, primaryBefore, cand.IntegrationSHA)
	if err != nil {
		return err
	}
	if !isFF {
		return recordIntegrationDiagnostic(ctx, db, s.obj.ID, cand.CandidateID, "non_ff", primaryBefore, now)
	}

	// Commit objective_integration_intent BEFORE writing ref.
	opID := randomHexID("int-")
	committedIntent := false
	err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		fresh, err := loadSnap(tx, db, objectiveID)
		if err != nil {
			return err
		}
		if fresh.obj.Status != model.ObjectiveDoneCandidate {
			return nil
		}
		latest, ok := fresh.latestCompletionCandidate()
		if !ok || latest.CandidateID != cand.CandidateID || latest.IntegrationMode != CompletionIntegrationAutoAfterApproval {
			return nil
		}
		stillApproved := false
		for _, q := range fresh.questions {
			if q.ID == cand.QuestionID && q.Kind == model.QuestionDone && q.Objective == fresh.obj.ID && approved(q.Answer) {
				stillApproved = true
				break
			}
		}
		if !stillApproved {
			return nil
		}
		fst := &step{ctx: tx, db: db, home: home, cfg: cfg, snap: fresh, now: now}
		fScope := completionScopeDigest(fresh, cand.IntegrationRef, scratch, fresh.activeCompletionDispositions(), projCfg)
		if fScope != cand.ScopeDigest {
			return nil
		}
		intent := ObjectiveIntegrationIntent{
			Version:        1,
			OperationID:    opID,
			CandidateID:    cand.CandidateID,
			QuestionID:     cand.QuestionID,
			IntegrationSHA: cand.IntegrationSHA,
			PrimaryRef:     primaryRef,
			PrimaryBefore:  primaryBefore,
			ScopeDigest:    cand.ScopeDigest,
		}
		if err := fst.event("objective:"+fresh.obj.ID, EventObjectiveIntegrationIntent, intent); err != nil {
			return err
		}
		committedIntent = true
		return nil
	})
	if err != nil || !committedIntent {
		return err
	}

	// Single atomic CAS ref update OUTSIDE SQLite write tx.
	if err := updateRefCAS(ctx, s.project.RepoPath, primaryRef, cand.IntegrationSHA, primaryBefore); err != nil {
		return recordIntegrationDiagnostic(ctx, db, s.obj.ID, cand.CandidateID, "update_ref_failed", err.Error(), now)
	}

	// Finalize objective state in short TopLevelWriteTx.
	// Re-check all business preconditions so concurrent cancel/pause/revoke is never overwritten.
	return db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		fresh, err := loadSnap(tx, db, objectiveID)
		if err != nil {
			return err
		}
		if fresh.obj.Status == model.ObjectiveDone {
			return nil
		}
		reconcile := func(detail string) error {
			raw, err := json.Marshal(map[string]string{
				"candidate_id":    cand.CandidateID,
				"operation_id":    opID,
				"integration_sha": cand.IntegrationSHA,
				"primary_ref":     primaryRef,
				"reason":          "reconciliation_required",
				"detail":          detail,
			})
			if err != nil {
				return err
			}
			return db.AppendEvent(tx, &model.Event{
				Entity: "objective:" + fresh.obj.ID,
				Type:   EventObjectiveIntegrationDiagnostic,
				Data:   raw,
				TS:     now.UTC(),
			})
		}
		if fresh.obj.Status != model.ObjectiveDoneCandidate {
			return reconcile("objective status changed to " + string(fresh.obj.Status))
		}
		if _, marked := fresh.comparisonCompletionReceipt(); marked {
			return reconcile("objective entered comparison completion mode")
		}
		latest, ok := fresh.latestCompletionCandidate()
		if !ok || latest.CandidateID != cand.CandidateID || latest.IntegrationMode != CompletionIntegrationAutoAfterApproval {
			return reconcile("completion candidate changed")
		}
		stillApproved := false
		for _, q := range fresh.questions {
			if q.ID == cand.QuestionID && q.Kind == model.QuestionDone && q.Objective == fresh.obj.ID && approved(q.Answer) {
				stillApproved = true
				break
			}
		}
		if !stillApproved {
			return reconcile("done approval question is no longer approved")
		}
		if !fresh.hasIntegrationIntent(opID, cand.CandidateID) {
			return reconcile("committed integration intent missing")
		}
		freshCfg := LoadConfig(home)
		freshProjCfg := freshCfg.ObjectiveCompletionFor(fresh.obj.Project)
		fst := &step{ctx: tx, db: db, home: home, cfg: freshCfg, snap: fresh, now: now}
		if !fst.allFrozen() {
			return reconcile("nodes are no longer all frozen")
		}
		fUnfin, fExcl, err := fst.anyUnfinished()
		if err != nil {
			return err
		}
		if fUnfin || len(fExcl) != 0 {
			return reconcile("cards are no longer all complete/disposed")
		}
		fSafe, err := fst.comparisonCardsSafe(comparisonExemption{})
		if err != nil {
			return err
		}
		if !fSafe {
			return reconcile("comparison cards are no longer safe")
		}
		fRef := model.ComparisonIntegrationRef(fresh.obj.IntegrationBranch)
		if cand.IntegrationRef != "" && fRef != cand.IntegrationRef {
			return reconcile("integration ref changed after update-ref")
		}
		fScratch := fst.acceptanceScratch()
		fScope := completionScopeDigest(fresh, fRef, fScratch, fresh.activeCompletionDispositions(), freshProjCfg)
		if fScope != cand.ScopeDigest {
			return reconcile("scope digest changed after update-ref")
		}
		fresh.obj.Status = model.ObjectiveDone
		if err := db.UpdateObjective(tx, &fresh.obj); err != nil {
			return err
		}
		receipt := map[string]any{
			"branch":          fresh.obj.IntegrationBranch,
			"repo":            fresh.project.RepoPath,
			"candidate_id":    cand.CandidateID,
			"operation_id":    opID,
			"integration_sha": cand.IntegrationSHA,
			"primary_ref":     primaryRef,
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		return db.AppendEvent(tx, &model.Event{
			Entity: "objective:" + fresh.obj.ID,
			Type:   EventObjectiveMergedLocal,
			Data:   raw,
			TS:     now.UTC(),
		})
	})
}

func recordIntegrationDiagnostic(ctx context.Context, db *store.Store, objectiveID, candidateID, reason, detail string, now time.Time) error {
	return db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		raw, err := json.Marshal(map[string]string{
			"candidate_id": candidateID,
			"reason":       reason,
			"detail":       detail,
		})
		if err != nil {
			return err
		}
		return db.AppendEvent(tx, &model.Event{
			Entity: "objective:" + objectiveID,
			Type:   EventObjectiveIntegrationDiagnostic,
			Data:   raw,
			TS:     now.UTC(),
		})
	})
}

func comparisonEventSequencesEqual(a, b []model.Event) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Type != b[i].Type {
			return false
		}
	}
	return true
}

func comparisonResumeDiagnostic(obj model.Objective) error {
	if obj.Status == model.ObjectiveActive && obj.Mode == model.ModeAuto {
		return errPendingComparisonGitEntry
	}
	return nil
}

type step struct {
	ctx                   context.Context
	db                    *store.Store
	home                  string
	cfg                   Config
	snap                  *snap
	notices               []Notice
	now                   time.Time
	completionReserved    bool
	comparisonDiagnostic  error
	pendingComparisonTest **pendingComparisonRequalification
	diffs                 map[string]preparedAttemptDiff
	reviewCandidates      map[string]preparedReviewCandidate
}

type pendingComparisonRequalification struct {
	approvalID string
	pin        comparisonAcceptancePin
	custody    comparisonExemption
	excluded   []string
}

type snap struct {
	obj         model.Objective
	project     model.Project
	nodes       []model.DesignNode
	cards       []model.Card
	attempts    map[string][]model.Attempt
	questions   []model.Question
	channels    []model.Channel
	events      []model.Event
	eventIdx    snapEventIndex
	needNotices bool
	needStalls  bool
	receipts    []model.Event // optional completion history in database append order
	positioning []model.Positioning
}

func loadObjectiveState(ctx context.Context, db *store.Store, objectiveID string, projected bool) (*snap, error) {
	obj, err := db.GetObjective(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	s := &snap{obj: obj, attempts: map[string][]model.Attempt{}}
	if obj.Project != "" {
		project, err := db.GetProject(ctx, obj.Project)
		if err != nil {
			return nil, err
		}
		s.project = project
	}
	s.nodes, err = db.ListNodes(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	cards, attempts, questions := db.ListCards, db.ListAttemptsForObjective, db.ListQuestions
	if projected {
		cards, attempts, questions = db.ListStepCards, db.ListStepAttempts, db.ListStepQuestions
	}
	s.cards, err = cards(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	allAttempts, err := attempts(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	for _, attempt := range allAttempts {
		s.attempts[attempt.Card] = append(s.attempts[attempt.Card], attempt)
	}
	for _, card := range s.cards {
		if _, ok := s.attempts[card.ID]; !ok {
			s.attempts[card.ID] = []model.Attempt{}
		}
	}
	s.questions, err = questions(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Under the ordinary step's writer, first read only the fields used by
// budgets, backoff, breakers, batch checks and notices. Disposition and
// rerouting can rewrite complete cards, so upgrade before either can run.
// Omitted attempt route evidence can only cause an extra upgrade here.
func loadStepSnap(ctx context.Context, db *store.Store, objectiveID string) (*snap, error) {
	s, err := loadObjectiveState(ctx, db, objectiveID, true)
	if err != nil {
		return nil, err
	}
	s.events, err = db.ListStepEvents(ctx, objectiveID, dispositionEvents)
	if err != nil {
		return nil, err
	}
	s.needNotices, s.needStalls = true, true
	if s.hasEvent("objective:"+objectiveID, model.EventOptionalComparisonCompletion) {
		return loadSnap(ctx, db, objectiveID)
	}
	for _, c := range s.cards {
		if WaitingForSubscriptionRetry(c) {
			return loadSnap(ctx, db, objectiveID)
		}
		for _, a := range s.attempts[c.ID] {
			if s.pendingDisposition(c, a) {
				return loadSnap(ctx, db, objectiveID)
			}
		}
	}
	return s, nil
}

func loadSnap(ctx context.Context, db *store.Store, objectiveID string) (*snap, error) {
	s, err := loadObjectiveState(ctx, db, objectiveID, false)
	if err != nil {
		return nil, err
	}
	s.channels, err = db.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	s.positioning, err = db.ListPositioning(ctx)
	if err != nil {
		return nil, err
	}
	s.events, err = db.ListObjectiveEvents(ctx, objectiveID)
	if err != nil {
		return nil, err
	}
	if s.hasEvent("objective:"+objectiveID, model.EventOptionalComparisonCompletion) {
		s.receipts, err = db.OptionalCompletionEventSequence(ctx, objectiveID)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *snap) card(id string) (model.Card, bool) {
	for _, card := range s.cards {
		if card.ID == id {
			return card, true
		}
	}
	return model.Card{}, false
}

func (s *snap) putCard(card model.Card) {
	for i := range s.cards {
		if s.cards[i].ID == card.ID {
			s.cards[i] = card
			return
		}
	}
	s.cards = append(s.cards, card)
}

func (s *snap) dropCard(id string) {
	next := s.cards[:0]
	for _, card := range s.cards {
		if card.ID != id {
			next = append(next, card)
		}
	}
	s.cards = next
}

func (s *snap) node(id string) (model.DesignNode, bool) {
	for _, node := range s.nodes {
		if node.ID == id {
			return node, true
		}
	}
	return model.DesignNode{}, false
}

func (s *snap) putNode(node model.DesignNode) {
	for i := range s.nodes {
		if s.nodes[i].ID == node.ID {
			s.nodes[i] = node
			return
		}
	}
	s.nodes = append(s.nodes, node)
}

func (s *snap) channel(id string) (model.Channel, bool) {
	for _, ch := range s.channels {
		if ch.ID == id {
			return ch, true
		}
	}
	return model.Channel{}, false
}

func (s *snap) putChannel(ch model.Channel) {
	for i := range s.channels {
		if s.channels[i].ID == ch.ID {
			s.channels[i] = ch
			return
		}
	}
	s.channels = append(s.channels, ch)
}

var dispositionEvents = [...]string{
	model.EventStrictBudgetStopped, model.EventLegacyClaudeBuildHeld,
	model.EventCompatibleAttemptHeld, model.EventCompatibleRefusedNoWire,
	"dev_disposed", staleDesignAttemptEvent,
}

func (s *snap) disposed(attemptID string) bool {
	for _, typ := range dispositionEvents {
		if s.hasEvent(attemptKey(attemptID), typ) {
			return true
		}
	}
	return false
}

func (s *snap) pendingDisposition(c model.Card, a model.Attempt) bool {
	return !c.StrictComparison() && !a.StrictComparison() && a.Outcome != "" && !a.HistoricalCompatibleHoldQuarantine() && !s.disposed(a.ID)
}

func (s *snap) spend() int64 {
	var n int64
	for _, list := range s.attempts {
		for _, attempt := range list {
			if attempt.Usage.Tokens > 0 {
				n += attempt.Usage.Tokens
			}
		}
	}
	return n
}

func (st *step) event(entity, typ string, data any) error {
	return st.eventAt(entity, typ, data, st.now)
}

func (st *step) eventAt(entity, typ string, data any, ts time.Time) error {
	raw := []byte(`{}`)
	if data != nil {
		encoded, err := json.Marshal(data)
		if err != nil {
			return err
		}
		raw = encoded
	}
	event := model.Event{Entity: entity, Type: typ, Data: raw, TS: ts}
	if err := st.db.AppendEvent(st.ctx, &event); err != nil {
		return err
	}
	st.snap.events = append(st.snap.events, event)
	if entity == "objective:"+st.snap.obj.ID && typ == model.EventOptionalComparisonCompletion {
		st.snap.receipts = append(st.snap.receipts, event)
	}
	return nil
}

func (st *step) warn() error {
	if len(st.cfg.Warnings) == 0 || st.snap.hasEvent("objective:"+st.snap.obj.ID, "config_warning") {
		return nil
	}
	return st.event("objective:"+st.snap.obj.ID, "config_warning", map[string]any{"warnings": st.cfg.Warnings})
}

func (st *step) fillBudget(card *model.Card) {
	if card.Budget.SoftTokens == 0 && card.Budget.HardTokens == 0 {
		card.Budget = st.cfg.BudgetFor(card.Kind)
	}
}

func (st *step) fillCardBudgets() error {
	for _, card := range append([]model.Card{}, st.snap.cards...) {
		if card.Budget.SoftTokens != 0 || card.Budget.HardTokens != 0 {
			continue
		}
		budget := st.cfg.BudgetFor(card.Kind)
		changed, err := st.db.FillEmptyCardBudget(st.ctx, card.ID, card.Status, budget)
		if err != nil {
			return err
		}
		if changed {
			card.Budget = budget
			st.snap.putCard(card)
			continue
		}
		fresh, err := st.db.GetCard(st.ctx, card.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		st.snap.putCard(fresh)
	}
	return nil
}

func (st *step) saveCard(card model.Card) error {
	if err := st.db.UpdateCard(st.ctx, &card); err != nil {
		return err
	}
	st.snap.putCard(card)
	return nil
}

// depCard finds a dependency card. A review may live in another objective
// than the card it reviews, so a card missing from this objective's snapshot
// is read from the store; foreign reports that case.
func (st *step) depCard(id string) (card model.Card, foreign, ok bool) {
	if card, ok := st.snap.card(id); ok {
		return card, false, true
	}
	card, err := st.db.GetCard(st.ctx, id)
	if err != nil || card.ID == "" {
		return model.Card{}, false, false
	}
	return card, true, true
}

// saveDep saves a card found by depCard. A foreign card is written to the
// store only, so it never joins this objective's snapshot.
func (st *step) saveDep(card model.Card, foreign bool) error {
	if !foreign {
		return st.saveCard(card)
	}
	return st.db.UpdateCard(st.ctx, &card)
}

func (st *step) createCard(card model.Card) (model.Card, error) {
	st.fillBudget(&card)
	if err := st.db.CreateCard(st.ctx, &card); err != nil {
		return model.Card{}, err
	}
	st.snap.putCard(card)
	return card, nil
}

func (st *step) saveObjective() error {
	return st.db.UpdateObjective(st.ctx, &st.snap.obj)
}

func (st *step) dispose(attempt model.Attempt) error {
	return st.event("attempt:"+attempt.ID, "dev_disposed", map[string]string{
		"outcome": string(attempt.Outcome),
		"card":    attempt.Card,
	})
}
