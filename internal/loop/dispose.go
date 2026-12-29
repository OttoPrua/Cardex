package loop

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"

	"github.com/OttoPrua/Cardex/internal/runner"
)

type disposeKey int

const (
	disposeHomeKey disposeKey = iota
	disposeAttemptKey
	disposeStoreKey
	disposeReceiptKey
	disposeAtomicAttemptKey
	designIssueBoundKey
)

// designIssueBinding is the harvest payload for this Dispose call.
// An empty payload is still bound: it must not fall through to some other attempt.
type designIssueBinding struct {
	text string
}

func withBoundDesignIssue(ctx context.Context, text string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, designIssueBoundKey, designIssueBinding{text: text})
}

func boundDesignIssue(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	b, ok := ctx.Value(designIssueBoundKey).(designIssueBinding)
	return b.text, ok
}

// WithHome tells Dispose which CARDEX_HOME holds cardex.db.
func WithHome(ctx context.Context, home string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disposeHomeKey, home)
}

// HomeFrom returns the CARDEX_HOME attached via WithHome, falling back to the
// CARDEX_HOME environment variable when unset.
func HomeFrom(ctx context.Context) string {
	if ctx != nil {
		if home, ok := ctx.Value(disposeHomeKey).(string); ok && strings.TrimSpace(home) != "" {
			return strings.TrimSpace(home)
		}
	}
	return strings.TrimSpace(os.Getenv("CARDEX_HOME"))
}

// WithAttempt tells Dispose which harvested attempt to apply.
func WithAttempt(ctx context.Context, attemptID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disposeAttemptKey, attemptID)
}

// WithStore tells Dispose to use an already open store. The caller keeps it open.
func WithStore(ctx context.Context, db *store.Store) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disposeStoreKey, db)
}

// DispositionReceipt tells the synchronous caller whether to skip card or
// attempt writeback because the transaction persisted them or ignored a stale result.
type DispositionReceipt struct {
	IgnoredStale     bool
	PersistedCard    bool
	PersistedAttempt bool
	HeldAttempt      bool
}

// WithAtomicAttempt attaches the caller's attempt record so Dispose persists
// its Outcome/ErrorClass/ErrorExcerpt inside the same write transaction as the
// disposition and sets DispositionReceipt.PersistedAttempt = true.
func WithAtomicAttempt(ctx context.Context, attempt *model.Attempt) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disposeAtomicAttemptKey, attempt)
}

// WithDispositionReceipt attaches an optional sink for the current Dispose call.
func WithDispositionReceipt(ctx context.Context, receipt *DispositionReceipt) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, disposeReceiptKey, receipt)
}

// Dispose applies one harvested result. Dev, review, and normalize cards use
// decideHarvest, the same decision as disposeAll. Design, research, plan,
// replan, and spike failures use that same decision, then any design-side
// cleanup. A passing plan or replan applies its card list and absorbs design
// output through that decision. Other design-family passes use absorbAttempt.
// The attempt outcome is left for the caller to store after nil.
func Dispose(ctx context.Context, card *model.Card, res harvest.Result) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if card == nil || strings.TrimSpace(card.ID) == "" {
		return fmt.Errorf("loop: Dispose: card required")
	}
	home := HomeFrom(ctx)
	if home == "" {
		return fmt.Errorf("CARDEX_HOME is not set")
	}
	if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
		*receipt = DispositionReceipt{}
	}
	ctx = runner.WithCompatibleCredentialEnv(ctx, home)
	db, owned, err := disposeStore(ctx, home)
	if err != nil {
		return err
	}
	if owned {
		defer db.Close()
	}
	var notices []Notice
	receipt, _ := ctx.Value(disposeReceiptKey).(*DispositionReceipt)
	atomicAttempt, _ := ctx.Value(disposeAtomicAttemptKey).(*model.Attempt)
	// An internal disposition can own attempt writeback even when the
	// caller did not request a receipt.
	if atomicAttempt != nil && receipt == nil {
		receipt = &DispositionReceipt{}
		ctx = WithDispositionReceipt(ctx, receipt)
	}
	const maxDisposeGitPrepAttempts = 3
	for prepAttempt := 0; prepAttempt < maxDisposeGitPrepAttempts; prepAttempt++ {
		if receipt != nil {
			*receipt = DispositionReceipt{}
		}
		diffs, err := prepareDisposeAttemptDiffs(ctx, db, home, card, res)
		if err != nil {
			return err
		}
		candidates, err := prepareDisposeReviewCandidates(ctx, db, home, card, res)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !preparedReviewCandidatesCurrent(ctx, candidates) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if prepAttempt+1 >= maxDisposeGitPrepAttempts {
				return errReviewCandidateStale
			}
			continue
		}
		txCtx := withPreparedReviewCandidates(withPreparedAttemptDiffs(ctx, diffs), candidates)
		err = db.WithWriteTx(txCtx, func(ctx context.Context) error {
			var n []Notice
			var callErr error
			n, callErr = disposeTx(ctx, db, home, card, res)
			if callErr != nil {
				return callErr
			}
			notices = n
			if atomicAttempt != nil && !receipt.HeldAttempt {
				atomicAttempt.Outcome = res.Outcome
				if res.ErrorClass != "" {
					atomicAttempt.ErrorClass = res.ErrorClass
				}
				if atomicAttempt.ErrorExcerpt == "" {
					atomicAttempt.ErrorExcerpt = res.Excerpt
				}
				if err := db.UpdateAttempt(ctx, atomicAttempt); err != nil {
					return err
				}
				receipt.PersistedAttempt = true
			}
			return nil
		})
		if (errors.Is(err, errReviewCandidateStale) || errors.Is(err, errPreparedAttemptDiffStale)) && prepAttempt+1 < maxDisposeGitPrepAttempts {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	n := notifierFrom(ctx, home)
	for _, notice := range notices {
		if err := n.Deliver(ctx, notice); err != nil {
			// The disposition, card, attempt outcome, and notice_due event are
			// already committed; log delivery failure so harvest is not re-run.
			log.Printf("loop: Dispose notice delivery failed for card %s: %v", card.ID, err)
		}
	}
	return nil
}

func prepareDisposeAttemptDiffs(ctx context.Context, db *store.Store, home string, card *model.Card, res harvest.Result) (map[string]preparedAttemptDiff, error) {
	if card.StrictComparison() || strings.TrimSpace(card.Objective) == "" {
		return make(map[string]preparedAttemptDiff), nil
	}
	cfg := LoadConfig(home)
	if Decide(*card, res.Outcome, res.Excerpt, cfg.ReworkLimit, cfg.TransportRetries, true, History{}).Action != ActionReview {
		return make(map[string]preparedAttemptDiff), nil
	}
	attemptID, _ := ctx.Value(disposeAttemptKey).(string)
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		found, err := openHarvestAttempt(ctx, db, card.ID)
		if err != nil {
			return nil, err
		}
		attemptID = found
	}
	if attemptID == "" {
		return make(map[string]preparedAttemptDiff), nil
	}
	s, err := loadSnap(ctx, db, card.Objective)
	if errors.Is(err, sql.ErrNoRows) {
		return make(map[string]preparedAttemptDiff), nil
	}
	if err != nil {
		return nil, err
	}
	for _, attempt := range s.attempts[card.ID] {
		if attempt.ID != attemptID {
			continue
		}
		attempt.Outcome = res.Outcome
		attempt.ErrorClass = res.ErrorClass
		attempt.ErrorExcerpt = res.Excerpt
		putAttempt(s, attempt)
		break
	}
	return prepareAttemptDiffs(ctx, s, home, cfg, attemptID), nil
}

func prepareDisposeReviewCandidates(ctx context.Context, db *store.Store, home string, card *model.Card, res harvest.Result) (map[string]preparedReviewCandidate, error) {
	if card.StrictComparison() || strings.TrimSpace(card.Objective) == "" || card.Kind != model.KindReview {
		return make(map[string]preparedReviewCandidate), nil
	}
	cfg := LoadConfig(home)
	if Decide(*card, res.Outcome, res.Excerpt, cfg.ReworkLimit, cfg.TransportRetries, true, History{}).Action != ActionAbsorb {
		return make(map[string]preparedReviewCandidate), nil
	}
	attemptID, _ := ctx.Value(disposeAttemptKey).(string)
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		found, err := openHarvestAttempt(ctx, db, card.ID)
		if err != nil {
			return nil, err
		}
		attemptID = found
	}
	if attemptID == "" {
		return make(map[string]preparedReviewCandidate), nil
	}
	s, err := loadSnap(ctx, db, card.Objective)
	if errors.Is(err, sql.ErrNoRows) {
		return make(map[string]preparedReviewCandidate), nil
	}
	if err != nil {
		return nil, err
	}
	for _, attempt := range s.attempts[card.ID] {
		if attempt.ID != attemptID {
			continue
		}
		attempt.Outcome = res.Outcome
		attempt.ErrorClass = res.ErrorClass
		attempt.ErrorExcerpt = res.Excerpt
		putAttempt(s, attempt)
		break
	}
	coords, err := reviewCandidateCoordsForSnap(ctx, db, home, s, cfg, attemptID)
	if err != nil {
		return nil, err
	}
	return prepareReviewCandidates(ctx, coords), nil
}

func disposeStore(ctx context.Context, home string) (*store.Store, bool, error) {
	if db, ok := ctx.Value(disposeStoreKey).(*store.Store); ok && db != nil {
		return db, false, nil
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		return nil, false, err
	}
	return db, true, nil
}

func disposeTx(ctx context.Context, db *store.Store, home string, card *model.Card, res harvest.Result) ([]Notice, error) {
	attemptID, _ := ctx.Value(disposeAttemptKey).(string)
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		found, err := openHarvestAttempt(ctx, db, card.ID)
		if err != nil {
			return nil, err
		}
		attemptID = found
	}
	if attemptID == "" {
		return nil, fmt.Errorf("loop: Dispose: no open attempt for %s", card.ID)
	}
	attempt, err := db.GetAttempt(ctx, attemptID)
	if err != nil {
		return nil, err
	}
	if attempt.Card != card.ID {
		return nil, fmt.Errorf("loop: Dispose: attempt does not belong to card %s", card.ID)
	}
	held, err := attemptDispositionHeld(ctx, db, attempt.ID)
	if err != nil {
		return nil, err
	}
	if held || attempt.HistoricalCompatibleHoldQuarantine() {
		if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
			receipt.IgnoredStale = true
			receipt.HeldAttempt = true
		}
		return nil, nil
	}
	var notices []Notice
	shot, err := db.SingleShot(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	if shot.Enabled() {
		current, consumed, err := disposeSingleShot(ctx, db, *card, attempt.ID, res)
		if err != nil {
			return nil, err
		}
		*card = current
		if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
			receipt.PersistedCard = true
			receipt.HeldAttempt = true
		}
		if consumed == nil {
			return nil, nil
		}
		attempt = *consumed
	} else {
		// A passing ranking harvest can still fail acceptance. Use one effective
		// result for both disposition and the probe, including stopped cards.
		if card.Kind == model.KindRanking {
			res = rankingFailureResult(res)
		}
		notices, err = disposeHarvestTx(ctx, db, home, card, attempt, res)
		if err != nil {
			return nil, err
		}
		attempt.Outcome = res.Outcome
		if attempt.ErrorExcerpt == "" {
			attempt.ErrorExcerpt = res.Excerpt
		}
	}
	return notices, settleHealthProbeTx(ctx, db, attempt, time.Now().UTC(), nil)
}

func disposeHarvestTx(ctx context.Context, db *store.Store, home string, card *model.Card, attempt model.Attempt, res harvest.Result) ([]Notice, error) {
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	if stored.StrictComparison() || card.StrictComparison() || attempt.StrictComparison() {
		// Strict evidence is handled atomically by the isolated result store.
		// A generic caller must not treat this as an ordinary consumable result.
		return nil, fmt.Errorf("loop: strict comparison excludes generic disposition")
	}
	if stored.Kind != card.Kind || stored.Objective != card.Objective {
		return nil, fmt.Errorf("loop: Dispose: current card identity changed")
	}
	if designOriginal(stored.Kind) || stored.Kind == model.KindNormalize {
		d := Deps{Store: db}
		current, err := d.currentAttemptID(ctx, stored.ID)
		if err != nil {
			return nil, err
		}
		if current != attempt.ID {
			if err := d.noteStaleDesignAttempt(ctx, stored.ID, attempt.ID, current, res.Outcome); err != nil {
				return nil, err
			}
			*card = stored // do not adopt claims or state from the stale harvest
			if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
				receipt.IgnoredStale = true
			}
			return nil, nil
		}
	}
	if stored.Kind == model.KindRanking {
		return disposeRanking(ctx, db, home, card, attempt, res)
	}
	var notices []Notice
	if designKind(stored.Kind) {
		notices, err = disposeDesign(ctx, db, home, card, attempt, res)
	} else {
		notices, err = disposeDev(ctx, db, home, card, attempt, res)
	}
	if err != nil {
		return nil, err
	}
	if designOriginal(stored.Kind) || stored.Kind == model.KindNormalize {
		// Persist harvested claims and the decided state under the same
		// writer reservation as the authoritative attempt check.
		if err := db.UpdateCard(ctx, card); err != nil {
			return nil, err
		}
		if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
			receipt.PersistedCard = true
		}
	}
	return notices, nil
}

func disposeRanking(ctx context.Context, db *store.Store, home string, card *model.Card, attempt model.Attempt, res harvest.Result) ([]Notice, error) {
	harvested := RankingHarvest{
		AttemptID:  attempt.ID,
		Outcome:    res.Outcome,
		ErrorClass: res.ErrorClass,
		Acceptance: acceptanceFromEvidence(res.Evidence),
		ResultText: res.ResultText,
	}
	fresh, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	stopped := fresh.Status == model.CardFailed || fresh.Status == model.CardCanceled
	if rankingAbsorbable(fresh, harvested) {
		if err := AbsorbHarvestedRanking(ctx, Deps{Store: db}, fresh, harvested); err != nil {
			return nil, err
		}
		if err := ensureDevDisposed(ctx, db, attempt, res.Outcome); err != nil {
			return nil, err
		}
		return refreshDisposedCard(ctx, db, card)
	}
	if stopped {
		if err := ensureDevDisposed(ctx, db, attempt, res.Outcome); err != nil {
			return nil, err
		}
		return refreshDisposedCard(ctx, db, card)
	}
	done, err := attemptDisposed(ctx, db, attempt.ID)
	if err != nil {
		return nil, err
	}
	if done {
		return refreshDisposedCard(ctx, db, card)
	}
	return disposeDev(ctx, db, home, card, attempt, res)
}

func refreshDisposedCard(ctx context.Context, db *store.Store, card *model.Card) ([]Notice, error) {
	fresh, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	if len(fresh.Claims) == 0 && len(card.Claims) > 0 {
		fresh.Claims = append([]model.Claim(nil), card.Claims...)
	}
	if strings.TrimSpace(fresh.AuthorFamily) == "" && strings.TrimSpace(card.AuthorFamily) != "" {
		fresh.AuthorFamily = card.AuthorFamily
	}
	*card = fresh
	return nil, nil
}

func ensureDevDisposed(ctx context.Context, db *store.Store, attempt model.Attempt, outcome model.Outcome) error {
	done, err := attemptDisposed(ctx, db, attempt.ID)
	if err != nil || done {
		return err
	}
	return markDevDisposed(ctx, db, attempt, outcome)
}

func attemptDispositionHeld(ctx context.Context, db *store.Store, id string) (bool, error) {
	events, err := db.ListEvents(ctx, "attempt:"+id)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.Type == model.EventStrictBudgetStopped || event.Type == model.EventCompatibleAttemptHeld || event.Type == model.EventCompatibleRefusedNoWire || event.Type == model.EventLegacyClaudeBuildHeld {
			return true, nil
		}
	}
	return false, nil
}

func attemptDisposed(ctx context.Context, db *store.Store, attemptID string) (bool, error) {
	events, err := db.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return false, err
	}
	for _, event := range events {
		if event.Type == "dev_disposed" {
			return true, nil
		}
	}
	return false, nil
}

// rankingFailureResult keeps an outcome Decide already disposes. Acceptance
// failed or timeout, and a blocking error class on a passing outcome, use that same row.
func rankingFailureResult(res harvest.Result) harvest.Result {
	if designFailureOutcome(res.Outcome) {
		return res
	}
	switch strings.TrimSpace(acceptanceFromEvidence(res.Evidence)) {
	case "", "ok", "passed":
	default:
		res.Outcome = model.OutcomeTestsFailed
		if res.ErrorClass == "" || res.ErrorClass == model.ErrorPassed || res.ErrorClass == model.ErrorResultUnparsable {
			res.ErrorClass = model.ErrorTestsFailed
		}
		return res
	}
	switch res.ErrorClass {
	case model.ErrorTestsFailed:
		res.Outcome = model.OutcomeTestsFailed
	case model.ErrorRefusal:
		res.Outcome = model.OutcomeRefusal
	case model.ErrorBudgetLimited:
		res.Outcome = model.OutcomeBudgetLimited
	case model.ErrorViolation:
		res.Outcome = model.OutcomeViolation
	case model.ErrorNoOutput:
		res.Outcome = model.OutcomeNoOutput
	case model.ErrorQuotaHit:
		res.Outcome = model.OutcomeQuotaHit
	case model.ErrorSubscriptionExhausted:
		res.Outcome = model.OutcomeSubscriptionExhausted
	case model.ErrorAuthFailed:
		res.Outcome = model.OutcomeAuthFailed
	case model.ErrorUnavailable:
		res.Outcome = model.OutcomeUnavailable
	case model.ErrorTransport:
		res.Outcome = model.OutcomeTransport
	case model.ErrorTimeout:
		res.Outcome = model.OutcomeTimeout
	case model.ErrorPermissionDenied:
		res.Outcome = model.OutcomePermissionDenied
	}
	return res
}

func acceptanceFromEvidence(evidence string) string {
	const key = "acceptance="
	i := strings.Index(evidence, key)
	if i < 0 {
		return ""
	}
	rest := evidence[i+len(key):]
	if sp := strings.IndexAny(rest, " \t\n"); sp >= 0 {
		rest = rest[:sp]
	}
	return rest
}

func designKind(kind model.CardKind) bool {
	switch kind {
	case model.KindDesign, model.KindResearch, model.KindPlan, model.KindReplan, model.KindSpike:
		return true
	default:
		return false
	}
}

func disposeDesign(ctx context.Context, db *store.Store, home string, card *model.Card, attempt model.Attempt, res harvest.Result) ([]Notice, error) {
	if designFailureOutcome(res.Outcome) {
		return disposeDev(ctx, db, home, card, attempt, res)
	}
	if listedPlan(card.Kind, res) {
		return disposeDev(ctx, db, home, card, attempt, res)
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return nil, err
	}
	d := Deps{Store: db, WS: workspace.Git{}, Notify: notify.Stub{}}
	handled, err := d.attemptHandled(ctx, attempt.ID)
	if err != nil {
		return nil, err
	}
	if !handled {
		text := res.ResultText
		if err := d.absorbAttempt(ctx, obj, *card, attempt.ID, attempt.BaseCommit, text, res.Outcome); err != nil {
			return nil, err
		}
		if err := markDevDisposed(ctx, db, attempt, res.Outcome); err != nil {
			return nil, err
		}
	}
	fresh, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	if len(fresh.Claims) == 0 && len(card.Claims) > 0 {
		fresh.Claims = card.Claims
	}
	if strings.TrimSpace(fresh.AuthorFamily) == "" && strings.TrimSpace(card.AuthorFamily) != "" {
		fresh.AuthorFamily = card.AuthorFamily
	}
	*card = fresh
	return nil, nil
}

// designFailureOutcome is a design-family harvest §5 must dispose before consume.
func designFailureOutcome(outcome model.Outcome) bool {
	switch outcome {
	case model.OutcomeTestsFailed, model.OutcomeNoOutput, model.OutcomeQuotaHit, model.OutcomeSubscriptionExhausted,
		model.OutcomeAuthFailed, model.OutcomeTransport, model.OutcomeTimeout,
		model.OutcomePermissionDenied, model.OutcomeRefusal, model.OutcomeBudgetLimited,
		model.OutcomeViolation, model.OutcomeUnavailable, model.OutcomeLaunchFailed:
		return true
	default:
		return false
	}
}

// listedPlan is a passing plan or replan whose result can carry a card list
// or design sections. Empty and header-less unusable text stays on absorbAttempt.
func listedPlan(kind model.CardKind, res harvest.Result) bool {
	if kind != model.KindPlan && kind != model.KindReplan {
		return false
	}
	if res.Outcome != model.OutcomePassed {
		return false
	}
	text := res.ResultText
	if _, ok := structuralPlanBody(text); ok {
		return true
	}
	list := ParseCardList(text, "", nil)
	if !list.Bad && (len(list.Cards) > 0 || len(list.Events) > 0 || len(list.Questions) > 0) {
		return true
	}
	if designUnusable(text, res.Outcome) {
		return false
	}
	return true
}

// finishDesignFailure records the design-side skip after §5 has succeeded.
// A card that was sent back to work is not treated as a terminal research skip.
func finishDesignFailure(ctx context.Context, db *store.Store, card *model.Card, attempt model.Attempt) error {
	d := Deps{Store: db, WS: workspace.Git{}, Notify: notify.Stub{}}
	fresh, err := db.GetCard(ctx, card.ID)
	if err != nil {
		return err
	}
	obj, err := db.GetObjective(ctx, fresh.Objective)
	if err != nil {
		return err
	}
	if fresh.Kind == model.KindResearch && terminalCard(fresh.Status) {
		if err := d.disposeSkippedResearch(ctx, obj, fresh, attempt.ID, attempt.BaseCommit); err != nil {
			return err
		}
	}
	if err := d.markAttempt(ctx, attempt.ID); err != nil {
		return err
	}
	if err := d.settleFrozenResearch(ctx, obj); err != nil {
		return err
	}
	if len(fresh.Claims) == 0 && len(card.Claims) > 0 {
		fresh.Claims = append([]model.Claim(nil), card.Claims...)
	}
	if strings.TrimSpace(fresh.AuthorFamily) == "" && strings.TrimSpace(card.AuthorFamily) != "" {
		fresh.AuthorFamily = card.AuthorFamily
	}
	*card = fresh
	return nil
}

func disposeDev(ctx context.Context, db *store.Store, home string, card *model.Card, attempt model.Attempt, res harvest.Result) ([]Notice, error) {
	cfg := LoadConfig(home)
	snap, err := loadSnap(ctx, db, card.Objective)
	if err != nil {
		return nil, err
	}
	st := &step{
		ctx:              ctx,
		db:               db,
		home:             home,
		cfg:              cfg,
		snap:             snap,
		now:              time.Now().UTC(),
		diffs:            preparedAttemptDiffsFrom(ctx),
		reviewCandidates: preparedReviewCandidatesFrom(ctx),
	}
	// ResultText is this attempt's harvest payload. decideHarvest uses it for
	// a design issue and does not read an older attempt's result file instead.
	st.ctx = withBoundDesignIssue(st.ctx, res.ResultText)
	current, ok := st.snap.card(card.ID)
	if !ok {
		current = *card
	}
	if len(card.Claims) > 0 {
		current.Claims = append([]model.Claim(nil), card.Claims...)
	}
	if strings.TrimSpace(card.AuthorFamily) != "" {
		current.AuthorFamily = card.AuthorFamily
	}
	st.snap.putCard(current)
	attempt.Outcome = res.Outcome
	if res.ErrorClass != "" {
		attempt.ErrorClass = res.ErrorClass
	}
	captureNote := strings.TrimSpace(res.Excerpt)
	// A capture failure must reach the void question even when the host already
	// stored a quota diagnostic. Other violations keep that host excerpt.
	if res.Outcome == model.OutcomeViolation && strings.Contains(captureNote, "Candidate capture failed") {
		hostExcerpt := strings.TrimSpace(attempt.ErrorExcerpt)
		attempt.ErrorExcerpt = captureNote
		if hostExcerpt != "" && hostExcerpt != captureNote && !strings.HasPrefix(hostExcerpt, "Candidate capture failed") {
			// Put hostExcerpt on its own line so line-anchored diagnostics
			// (such as Cursor model-level usage exhaustion) remain detectable.
			attempt.ErrorExcerpt += "\nExecutor error:\n" + hostExcerpt
		}
	} else if captureNote != "" &&
		!(attempt.ErrorClass == model.ErrorQuotaHit && runner.CursorUsageExhaustion([]byte(attempt.ErrorExcerpt), "") != "") {
		hostEx := strings.TrimSpace(attempt.ErrorExcerpt)
		keepHost := hostEx != "" &&
			res.Outcome != model.OutcomeTestsFailed &&
			res.Outcome != model.OutcomeResultUnparsable &&
			!strings.HasPrefix(hostEx, `{"type":"init"`) &&
			!strings.HasPrefix(hostEx, `{"type":"system"`)
		if !keepHost {
			attempt.ErrorExcerpt = res.Excerpt
		}
	}
	putAttempt(st.snap, attempt)
	if st.snap.disposed(attempt.ID) {
		if saved, ok := st.snap.card(card.ID); ok {
			*card = saved
		}
		if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
			receipt.IgnoredStale = true
		}
		return nil, nil
	}
	if err := st.decideHarvest(current, attempt); err != nil {
		return nil, err
	}
	if saved, ok := st.snap.card(card.ID); ok {
		if err := db.UpdateCard(ctx, &saved); err != nil {
			return nil, err
		}
		*card = saved
		if receipt, ok := ctx.Value(disposeReceiptKey).(*DispositionReceipt); ok && receipt != nil {
			receipt.PersistedCard = true
		}
	}
	notices := append([]Notice(nil), st.notices...)
	return notices, nil
}

func putAttempt(s *snap, attempt model.Attempt) {
	list := s.attempts[attempt.Card]
	for i := range list {
		if list[i].ID == attempt.ID {
			list[i] = attempt
			s.attempts[attempt.Card] = list
			return
		}
	}
	s.attempts[attempt.Card] = append(list, attempt)
}

func openHarvestAttempt(ctx context.Context, db *store.Store, cardID string) (string, error) {
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return "", err
	}
	var id string
	var index int
	for _, attempt := range attempts {
		if attempt.Outcome != "" {
			continue
		}
		if attempt.EndedAt.IsZero() && attempt.Exit == nil {
			continue
		}
		if id == "" || attempt.Index >= index {
			id = attempt.ID
			index = attempt.Index
		}
	}
	return id, nil
}

func markDevDisposed(ctx context.Context, db *store.Store, attempt model.Attempt, outcome model.Outcome) error {
	raw, err := json.Marshal(map[string]string{
		"outcome": string(outcome),
		"card":    attempt.Card,
	})
	if err != nil {
		return err
	}
	event := model.Event{Entity: "attempt:" + attempt.ID, Type: "dev_disposed", Data: raw}
	return db.AppendEvent(ctx, &event)
}
