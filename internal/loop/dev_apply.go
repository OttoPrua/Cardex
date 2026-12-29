package loop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

type harvested struct {
	cardID    string
	attemptID string
}

func (st *step) disposeAll() error {
	var todo []harvested
	for _, card := range st.snap.cards {
		for _, attempt := range st.snap.attempts[card.ID] {
			if !st.snap.pendingDisposition(card, attempt) {
				continue
			}
			todo = append(todo, harvested{cardID: card.ID, attemptID: attempt.ID})
		}
	}
	sort.Slice(todo, func(i, j int) bool {
		ai := st.attempt(todo[i].cardID, todo[i].attemptID)
		aj := st.attempt(todo[j].cardID, todo[j].attemptID)
		if ai.Index != aj.Index {
			return ai.Index < aj.Index
		}
		if ai.Card != aj.Card {
			return ai.Card < aj.Card
		}
		return ai.ID < aj.ID
	})
	for _, item := range todo {
		card, ok := st.snap.card(item.cardID)
		if !ok {
			continue
		}
		attempt := st.attempt(item.cardID, item.attemptID)
		shot, err := st.db.SingleShot(st.ctx, card.ID)
		if err != nil {
			return err
		}
		if shot.Enabled() {
			fresh, consumed, err := disposeSingleShot(st.ctx, st.db, card, attempt.ID, harvest.Result{
				Outcome: attempt.Outcome, ErrorClass: attempt.ErrorClass, Excerpt: attempt.ErrorExcerpt,
			})
			if err != nil {
				return err
			}
			st.snap.putCard(fresh)
			if consumed == nil {
				continue
			}
			attempt = *consumed
			putAttempt(st.snap, attempt)
		} else if err := st.decideHarvest(card, attempt); err != nil {
			return err
		}
		if err := settleHealthProbeTx(st.ctx, st.db, attempt, st.now, st.snap); err != nil {
			return err
		}
	}
	return nil
}

func (st *step) attempt(cardID, attemptID string) model.Attempt {
	for _, attempt := range st.snap.attempts[cardID] {
		if attempt.ID == attemptID {
			return attempt
		}
	}
	return model.Attempt{}
}

// decideHarvest is the one dev, review, and normalize disposition.
// Dispose and disposeAll both call it.
func (st *step) decideHarvest(card model.Card, attempt model.Attempt) error {
	if card.StrictComparison() || attempt.StrictComparison() {
		return nil
	}
	if designOriginal(card.Kind) || card.Kind == model.KindNormalize {
		d := Deps{Store: st.db}
		current, err := d.currentAttemptID(st.ctx, card.ID)
		if err != nil {
			return err
		}
		if current != attempt.ID {
			return d.noteStaleDesignAttempt(st.ctx, card.ID, attempt.ID, current, attempt.Outcome)
		}
	}
	if err := st.apply(card, attempt); err != nil {
		return err
	}
	if saved, ok := st.snap.card(card.ID); ok {
		card = saved
	}
	if err := st.recordHarvestedDesignIssue(card, attempt); err != nil {
		return err
	}
	if !designKind(card.Kind) || !designFailureOutcome(attempt.Outcome) {
		return nil
	}
	current := card
	if saved, ok := st.snap.card(card.ID); ok {
		current = saved
	}
	if err := finishDesignFailure(st.ctx, st.db, &current, attempt); err != nil {
		return err
	}
	st.snap.putCard(current)
	return nil
}

// recordHarvestedDesignIssue applies ## 设计问题 from the current dev or review
// harvest. Dispose binds ResultText; a non-empty payload wins over the attempt
// file. An empty payload uses this attempt's own result file.
func (st *step) recordHarvestedDesignIssue(card model.Card, attempt model.Attempt) error {
	if card.Kind != model.KindDev && card.Kind != model.KindReview || st.db == nil {
		return nil
	}
	d := Deps{Store: st.db}
	return d.recordDesignIssue(st.ctx, st.snap.obj, card, attempt.ID, st.designIssueResult(attempt), attempt.Outcome)
}

func (st *step) designIssueResult(attempt model.Attempt) string {
	if text, ok := boundDesignIssue(st.ctx); ok && strings.TrimSpace(text) != "" {
		return text
	}
	return readResult(attempt)
}

func (st *step) apply(card model.Card, attempt model.Attempt) error {
	// A terminal card stays terminal: dispose the attempt and stop here, so a
	// late harvest never reroutes, retries, reworks, or opens a review for it.
	if terminalCard(card.Status) {
		if card.Kind == model.KindNormalize {
			d := Deps{Store: st.db, WS: workspace.Git{}, Notify: notify.Stub{}}
			if err := d.applyNormalize(st.ctx, st.snap.obj, card, attempt.ID, "", attempt.Outcome); err != nil {
				return err
			}
		}
		return st.dispose(attempt)
	}
	// A violation voids the normalize attempt and leaves the original waiting.
	// Launch failures use ActionLaunchBackoff (3 consecutive failures -> NeedsInput).
	if card.Kind == model.KindNormalize && attempt.Outcome != "" && attempt.Outcome != model.OutcomePassed && attempt.Outcome != model.OutcomeViolation && attempt.Outcome != model.OutcomeLaunchFailed {
		if err := st.failNormalize(card, attempt); err != nil {
			return err
		}
		return st.dispose(attempt)
	}
	hist := historyBefore(st.snap.attempts[card.ID], attempt)
	dec := Decide(card, attempt.Outcome, attempt.ErrorExcerpt, st.cfg.ReworkLimit, st.cfg.TransportRetries, st.budgetLeft(), hist)
	if dec.QuestionText == noOutputQuestion {
		dec.QuestionText = noOutputDetail(st.snap.attempts[card.ID], attempt)
	}
	switch dec.Action {
	case ActionReview:
		if err := st.ensureReview(card, attempt); err != nil {
			return err
		}
	case ActionRework:
		card.ReworkCount = dec.ReworkCount
		if err := st.reschedule(card, attempt, dec); err != nil {
			return err
		}
		if err := st.noteRework(card, attempt, reworkSourceTests, false); err != nil {
			return err
		}
	case ActionQuestion, ActionVoid:
		card.WaitReason = ""
		var retryReason model.CardRetryReason
		if dec.Action == ActionQuestion && attempt.Outcome == model.OutcomeNoOutput {
			retryReason = model.CardRetryNoOutput
		}
		captureFailure := dec.Action == ActionVoid && st.isCaptureFailureAttempt(attempt)
		var (
			questionID string
			err        error
		)
		if captureFailure {
			questionID, err = st.blockOnAttemptQuestion(&card, dec.QuestionKind, dec.QuestionText, attempt)
		} else {
			questionID, err = st.blockOnRetryQuestion(&card, dec.QuestionKind, dec.QuestionText, attempt, retryReason)
		}
		if err != nil {
			return err
		}
		if dec.Action == ActionQuestion && reworkLimitQuestion(dec.QuestionText) {
			if err := st.db.NoteReworkLimit(st.ctx, card, dec.QuestionText, questionID); err != nil {
				return err
			}
			if err := st.noteRework(card, attempt, reworkSourceTests, true); err != nil {
				return err
			}
		}
		if dec.Action == ActionVoid {
			if attempt.ErrorClass == model.ErrorQuotaHit {
				if ch, ok := st.snap.channel(attempt.Route.Channel); ok && st.matchesDispatchQuotaTarget(attempt, ch) {
					if err := st.blockQuota(ch, attempt); err != nil {
						return err
					}
				}
			}
			payload := map[string]string{
				"branch": attempt.Branch,
				"card":   card.ID,
			}
			if captureFailure && questionID != "" {
				payload["question"] = questionID
			}
			if err := st.event("attempt:"+attempt.ID, "attempt_voided", payload); err != nil {
				return err
			}
		}
	case ActionReschedule, ActionRetrySame, ActionContinue:
		if err := st.reschedule(card, attempt, dec); err != nil {
			return err
		}
	case ActionNormalize:
		if err := st.createNormalize(card, attempt.ID); err != nil {
			return err
		}
	case ActionQuotaMove:
		ch, ok := st.snap.channel(attempt.Route.Channel)
		if !ok {
			return fmt.Errorf("quota_hit channel %s missing", attempt.Route.Channel)
		}
		if st.matchesDispatchQuotaTarget(attempt, ch) {
			if err := st.blockQuota(ch, attempt); err != nil {
				return err
			}
		}
		if err := st.reschedule(card, attempt, dec); err != nil {
			return err
		}
	case ActionAuthMove:
		ch, ok := st.snap.channel(attempt.Route.Channel)
		if !ok {
			return fmt.Errorf("auth_failed channel %s missing", attempt.Route.Channel)
		}
		if err := st.markAuth(ch, attempt.ErrorExcerpt, attempt.ID); err != nil {
			return err
		}
		if err := st.reschedule(card, attempt, dec); err != nil {
			return err
		}
	case ActionUnavailableMove:
		ch, ok := st.snap.channel(attempt.Route.Channel)
		if !ok {
			return fmt.Errorf("unavailable channel %s missing", attempt.Route.Channel)
		}
		beforeHealth := ch.Health
		if err := st.markUnavailable(ch, attempt); err != nil {
			return err
		}
		if updated, ok := st.snap.channel(ch.ID); ok && updated.Health == model.HealthDegraded && beforeHealth != model.HealthDegraded {
			if err := st.db.NoteChannelDegraded(st.ctx, card, attempt, updated.LastError); err != nil {
				return err
			}
		}
		if err := st.reschedule(card, attempt, dec); err != nil {
			return err
		}
	case ActionAbsorb:
		if err := st.absorb(card, attempt); err != nil {
			return err
		}
	case ActionLaunchBackoff:
		card.Status, card.WaitReason = DecideLaunchFailure(hist.LaunchFailures).Backoff(st.cfg.RetryBackoff, time.Now)
		if err := st.saveCard(card); err != nil {
			return err
		}
	default:
		if dec.NeedsInput {
			card.Status = model.CardNeedsInput
			if err := st.saveCard(card); err != nil {
				return err
			}
		}
	}
	return st.dispose(attempt)
}

func (st *step) budgetLeft() bool {
	hard := st.snap.obj.Budget.HardTokens
	if hard <= 0 {
		return true
	}
	return st.snap.spend() < hard
}

func historyBefore(attempts []model.Attempt, cur model.Attempt) History {
	earlier := make([]model.Attempt, 0, len(attempts))
	for _, attempt := range attempts {
		if attempt.ID == cur.ID {
			continue
		}
		if attempt.Index < cur.Index || (attempt.Index == cur.Index && attempt.ID < cur.ID) {
			earlier = append(earlier, attempt)
		}
	}
	sort.Slice(earlier, func(i, j int) bool {
		if earlier[i].Index != earlier[j].Index {
			return earlier[i].Index < earlier[j].Index
		}
		return earlier[i].ID < earlier[j].ID
	})
	var hist History
	for _, attempt := range earlier {
		if attempt.Outcome == model.OutcomeNoOutput {
			hist.NoOutput++
		}
		if attempt.Outcome == model.OutcomeBudgetLimited {
			hist.BudgetLimited++
		}
	}
	for i := len(earlier) - 1; i >= 0; i-- {
		attempt := earlier[i]
		if attempt.Route.Channel != cur.Route.Channel {
			break
		}
		if attempt.Outcome != model.OutcomeTransport && attempt.Outcome != model.OutcomeTimeout {
			break
		}
		hist.SameChannelRetries++
	}
	for i := len(earlier) - 1; i >= 0; i-- {
		if earlier[i].Outcome != model.OutcomeLaunchFailed {
			break
		}
		hist.LaunchFailures++
	}
	return hist
}

func (st *step) ensureReview(card model.Card, attempt model.Attempt) error {
	for _, other := range st.snap.cards {
		if reviewCovers(st.snap, other, card.ID) {
			// An open review (often a paused rv- card) already covers this card.
			// Still move the card out of running: its attempt is disposed and no
			// later tick will look at it again.
			if card.Status == model.CardReviewing {
				return nil
			}
			card.Status = model.CardReviewing
			card.WaitReason = ""
			if err := st.saveCard(card); err != nil {
				return err
			}
			return st.event("card:"+card.ID, "review_reused", map[string]string{"card": card.ID, "review": other.ID, "review_status": string(other.Status)})
		}
	}
	derived := st.reviewFamily(attempt)
	if derived != "" && derived != card.AuthorFamily {
		card.AuthorFamily = derived
	}
	var stat *diffStat
	if reviewModeFor(card, st.snap.obj, st.snap.project) == model.ReviewFull {
		var err error
		stat, err = st.reviewAttemptDiff(attempt)
		if err != nil {
			return err
		}
	}
	plan := planReview(card, st.snap.obj, st.snap.project, stat)
	prior, hasPrior := st.priorReview(card.ID)
	holdChannel, holdModel := "", ""
	if hasPrior {
		plan = raiseReviewFloor(plan, prior)
		holdChannel = strings.TrimSpace(prior.Channel)
		holdModel = strings.TrimSpace(prior.Model)
	}
	if plan.Mode == model.ReviewOff || plan.Mode == model.ReviewBatch {
		card.Status = model.CardMergeQueued
		card.WaitReason = ""
		if err := st.saveCard(card); err != nil {
			return err
		}
		if plan.Mode == model.ReviewBatch {
			return st.event("card:"+card.ID, model.EventBatchReviewDeferred, map[string]string{
				"card": card.ID, "attempt_id": attempt.ID, "mode": string(plan.Mode), "reason": plan.Why,
			})
		}
		return st.event("card:"+card.ID, "review_skipped", map[string]string{"card": card.ID, "reason": plan.Why})
	}
	if hasPrior {
		recovery, err := LoadHealthRecovery(st.ctx, st.db, st.snap.channels, st.now)
		if err != nil {
			return err
		}
		// A retained reviewer can wait for automatic recovery. This allowance
		// is only for creating the review; dispatch still requires a due probe.
		recoverable := make(map[model.Route]bool)
		for _, state := range recovery {
			switch state.Status {
			case model.HealthCooldown, model.HealthProbing, model.HealthProbeEligible:
				recoverable[model.Route{Channel: state.Channel, Model: state.Model}] = true
			}
		}
		req := route.Request{Channels: st.snap.channels, Positioning: st.snap.positioning, HealthProbeEligible: recoverable}
		if !ReviewRouteFloorMet(req, holdChannel, holdModel, plan.Tier) {
			reason := reviewHoldUnmetReason(plan.Tier, holdChannel, holdModel)
			card.WaitReason = reason
			if _, err := st.blockOnQuestion(&card, false, model.QuestionCustom, reason); err != nil {
				return err
			}
			wire, _ := model.TranslateLegacyTier(plan.Tier)
			return st.event("card:"+card.ID, "review_hold_unmet", map[string]string{
				"card": card.ID, "tier": string(wire), "tier_convention": model.LegacyTierWire,
				"channel": holdChannel, "model": holdModel, "reason": reason,
			})
		}
	}
	card.Status = model.CardReviewing
	if err := st.saveCard(card); err != nil {
		return err
	}
	var hold *model.Card
	if hasPrior {
		hold = &prior
	}
	review := model.NewReviewChild(card, string(plan.Mode), plan.Tier, reviewBody(plan, card.AuthorFamily), hold)
	admission, err := st.postFixReviewAdmission(card, attempt, plan)
	if err != nil {
		return err
	}
	if admission.Mode == reviewAdmissionIncremental {
		if !strings.HasSuffix(review.Body, "\n") {
			review.Body += "\n"
		}
		review.Body += admission.Note
	}
	created, err := st.createCard(review)
	if err != nil {
		return err
	}
	wire, _ := model.TranslateLegacyTier(plan.Tier)
	fields := map[string]string{"card": card.ID, "review": created.ID, "mode": string(plan.Mode), "tier": string(wire), "tier_convention": model.LegacyTierWire, "reason": plan.Why}
	if admission.Mode == reviewAdmissionIncremental || admission.Mode == reviewAdmissionFull {
		fields["admission"] = admission.Mode
		fields["admission_reason"] = admission.Reason
	}
	return st.event("card:"+card.ID, "review_planned", fields)
}

// priorReview is the latest finished review of cardID. Canceled and unanswered reviews do not set the floor.
func (st *step) priorReview(cardID string) (model.Card, bool) {
	var best model.Card
	var bestAt time.Time
	var bestAttempt model.Attempt
	found := false
	for _, other := range st.snap.cards {
		if other.Kind != model.KindReview || !hasDep(other, cardID) {
			continue
		}
		if other.Status != model.CardDone && other.Status != model.CardMerged {
			continue
		}
		var latest model.Attempt
		for _, attempt := range st.snap.attempts[other.ID] {
			if attempt.Outcome == model.OutcomePassed && attempt.EndedAt.After(latest.EndedAt) {
				latest = attempt
			}
		}
		at := latest.EndedAt
		if !found || at.After(bestAt) || (at.Equal(bestAt) && other.ID > best.ID) {
			best = other
			bestAt = at
			bestAttempt = latest
			found = true
		}
	}
	if !found {
		return best, false
	}
	if d := bestAttempt.RouteReason.Dispatch; d != nil {
		channel, modelName := d.Channel, d.Model
		if best.Channel == "" && best.Model == "" &&
			((channel != "" && channel != bestAttempt.Route.Channel) || (modelName != "" && modelName != bestAttempt.Route.Model)) {
			// Older attempts could record an objective pin that routing ignored.
			channel, modelName = route.EffectivePin(route.Request{
				Card: best, Objective: model.Objective{Channel: channel, Model: modelName},
				Channels: st.snap.channels, Positioning: st.snap.positioning,
			})
		}
		best.Channel, best.Model = channel, modelName
	}
	best.RetainReviewFloor(bestAttempt)
	return best, found
}

// reviewFamily is the positioning family of the attempt's model.
// An empty family on that row falls back to the successful channel, as does a model with no row.
func (st *step) reviewFamily(attempt model.Attempt) string {
	name := strings.TrimSpace(attempt.Route.Model)
	if name != "" {
		for _, row := range st.snap.positioning {
			if row.Model != name {
				continue
			}
			if family := strings.TrimSpace(row.Family); family != "" {
				return family
			}
			break
		}
	}
	if ch, ok := st.snap.channel(attempt.Route.Channel); ok {
		return strings.TrimSpace(ch.Family)
	}
	return ""
}

func (st *step) createNormalize(card model.Card, attemptID string) error {
	for _, other := range st.snap.cards {
		if other.Kind == model.KindNormalize && hasDep(other, card.ID) && !TerminalCard(other.Status) {
			return nil
		}
	}
	created, err := st.createCard(model.Card{
		Objective: card.Objective,
		Node:      card.Node,
		Kind:      model.KindNormalize,
		Title:     "normalize " + card.Title,
		Tier:      model.TierT3,
		Status:    model.CardReady,
		Deps:      []string{card.ID},
	})
	if err != nil {
		return err
	}
	card.Status = model.CardWaiting
	card.WaitReason = "normalize:" + created.ID
	if err := st.saveCard(card); err != nil {
		return err
	}
	return (Deps{Store: st.db}).noteNormalizePlan(st.ctx, attemptID, created.ID)
}

func (st *step) failNormalize(card model.Card, attempt model.Attempt) error {
	if len(card.Deps) > 0 {
		if parent, ok := st.snap.card(card.Deps[0]); ok {
			if designOriginal(parent.Kind) {
				d := Deps{Store: st.db, WS: workspace.Git{}, Notify: notify.Stub{}}
				if err := d.applyNormalize(st.ctx, st.snap.obj, card, attempt.ID, "", attempt.Outcome); err != nil {
					return err
				}
				fresh, err := st.db.GetCard(st.ctx, parent.ID)
				if err != nil {
					return err
				}
				st.snap.putCard(fresh)
				card.Status = model.CardFailed
				return st.saveCard(card)
			}
			parent.Status = model.CardNeedsInput
			parent.WaitReason = ""
			if err := st.saveCard(parent); err != nil {
				return err
			}
		}
	}
	card.Status = model.CardFailed
	return st.saveCard(card)
}

func (st *step) reschedule(card model.Card, attempt model.Attempt, dec Decision) error {
	if dec.UseBranch && attempt.Branch != "" {
		card.Base = attempt.Branch
	}
	previousWait := card.WaitReason
	subscriptionWaiting := WaitingForSubscriptionRetry(card)
	card.WaitReason = ""
	if dec.SameChannel {
		// Capture the user limit before the attempt channel is stored.
		// An unpinned card records an empty pin so the later switch still runs.
		prior := route.CardUserChannel(card, st.snap.events)
		if attempt.Route.Channel != "" {
			card.Channel = attempt.Route.Channel
		}
		// Ranking harvest must leave a settled status, so it does not take the dev backoff hold.
		if st.cfg.RetryBackoff > 0 && transportRetry(attempt.Outcome) && card.Kind != model.KindRanking {
			return st.holdBackoff(card, prior)
		}
		card.Status = model.CardReady
		if err := st.saveCard(card); err != nil {
			return err
		}
		if transportRetry(attempt.Outcome) {
			return st.event("card:"+card.ID, "retry_backoff", map[string]string{
				"until":   st.now.UTC().Format(time.RFC3339Nano),
				"channel": card.Channel,
				"pin":     prior,
			})
		}
		return nil
	}
	if dec.OtherChannel {
		channelID, modelName, waiting, err := st.nextRoute(card, attempt.Route, attempt.Outcome == model.OutcomeSubscriptionExhausted, subscriptionWaiting, strings.HasPrefix(previousWait, poolRetryPrefix))
		if err != nil {
			return err
		}
		if waiting != "" {
			card.Status = model.CardWaiting
			card.WaitReason = waiting + attempt.ID
			if card.WaitReason == previousWait {
				return nil
			}
			return st.saveCard(card)
		}
		if channelID == "" {
			_, err := st.blockOnRetryQuestion(&card, model.QuestionCustom, noOtherChannelText(attempt, st.snap.channels),
				attempt, model.CardRetryChannelsExhausted)
			return err
		}
		if channelID == attempt.Route.Channel {
			card.Status = model.CardReady
			return st.saveCard(card)
		}
		pin := keptPin(st.snap.events, card, lastPassingAttempt(st.snap.attempts[card.ID], card.ID))
		// The objective pin stays stored. This card's own later request
		// suppresses it when the recorded channel is one this card failed.
		objChannel := st.snap.obj.Channel
		objModel := st.snap.obj.Model
		modelPin := card.Model
		card.Model = modelName
		card.Channel = channelID
		card.Status = model.CardReady
		if err := st.saveCard(card); err != nil {
			return err
		}
		return st.event("card:"+card.ID, "auto_route", map[string]string{
			"channel":           channelID,
			"model":             modelName,
			"exclude":           attempt.Route.Channel,
			"attempt":           attempt.ID,
			"pin":               pin,
			"model_pin":         modelPin,
			"objective_channel": objChannel,
			"objective_model":   objModel,
		})
	}
	card.Status = model.CardReady
	return st.saveCard(card)
}

func transportRetry(outcome model.Outcome) bool {
	return outcome == model.OutcomeTransport || outcome == model.OutcomeTimeout
}

// holdBackoff keeps a same-channel transport or timeout retry off the ready
// queue until the backoff has elapsed. The first wait uses RetryBackoff.
// A later wait on the same card is twice that base. The deadline is the wait reason.
func (st *step) holdBackoff(card model.Card, prior string) error {
	wait := st.cfg.RetryBackoff
	if st.backoffHolds(card.ID) >= 1 {
		wait *= 2
	}
	until := st.now.UTC().Add(wait)
	card.Status = model.CardWaiting
	card.WaitReason = "backoff:" + until.Format(time.RFC3339Nano)
	if err := st.saveCard(card); err != nil {
		return err
	}
	return st.event("card:"+card.ID, "retry_backoff", map[string]string{
		"until":   until.Format(time.RFC3339Nano),
		"channel": card.Channel,
		"pin":     prior,
	})
}

// releaseBackoff promotes cards whose backoff deadline has arrived.
// It runs before harvest disposition, so a deadline written in this step stays held.
func (st *step) releaseBackoff() error {
	for _, card := range append([]model.Card{}, st.snap.cards...) {
		until, ok := backoffDeadline(card.WaitReason)
		if !ok || card.Status != model.CardWaiting || until.After(st.now) {
			continue
		}
		shot, err := st.db.SingleShot(st.ctx, card.ID)
		if err != nil {
			return err
		}
		if shot.Enabled() {
			continue
		}
		changed, err := st.db.ReleaseCardBackoff(st.ctx, card.ID, card.WaitReason)
		if err != nil {
			return err
		}
		if changed {
			card.Status = model.CardReady
			card.WaitReason = ""
			card.WaitQuestionID = ""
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

func (st *step) backoffHolds(cardID string) int {
	return st.snap.retryBackoffCount("card:" + cardID)
}

func backoffDeadline(reason string) (time.Time, bool) {
	const prefix = "backoff:"
	if !strings.HasPrefix(reason, prefix) {
		return time.Time{}, false
	}
	until, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(reason, prefix))
	if err != nil {
		return time.Time{}, false
	}
	return until, true
}

const subscriptionRetryPrefix = "subscription-redline-retry:"
const poolRetryPrefix = "subscription-pool-retry:"

func WaitingForSubscriptionRetry(card model.Card) bool {
	return card.Status == model.CardWaiting && (strings.HasPrefix(card.WaitReason, subscriptionRetryPrefix) || strings.HasPrefix(card.WaitReason, poolRetryPrefix))
}

// ResumeSubscriptionRetry also serves manual objectives, which Tick does not advance via DevStep.
func ResumeSubscriptionRetry(ctx context.Context, db *store.Store, home string, card model.Card, now time.Time) error {
	st := &step{db: db, home: home, now: now}
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		st.ctx = tx
		s, err := loadSnap(tx, db, card.Objective)
		if err != nil {
			return err
		}
		st.snap = s
		if fresh, ok := s.card(card.ID); ok {
			return st.retrySubscriptionRoute(fresh)
		}
		return nil
	})
}

func (st *step) retrySubscriptionRoutes() error {
	for _, card := range st.snap.cards {
		if err := st.retrySubscriptionRoute(card); err != nil {
			return err
		}
	}
	return nil
}

func (st *step) retrySubscriptionRoute(card model.Card) error {
	if WaitingForSubscriptionRetry(card) {
		id := strings.TrimPrefix(strings.TrimPrefix(card.WaitReason, subscriptionRetryPrefix), poolRetryPrefix)
		if attempt := st.attempt(card.ID, id); attempt.ID != "" {
			return st.reschedule(card, attempt, Decision{OtherChannel: true})
		}
	}
	return nil
}

func (st *step) nextRoute(card model.Card, previous model.Route, exhausted, alreadyWaiting, waitingForPool bool) (channel, name, waitPrefix string, err error) {
	failed := previous.Channel
	// A recovery has been approved for one named channel, not for sending
	// the repair to a different provider if that channel fails again.
	if pin, ok := route.RecoveryPin(card, st.snap.events); ok && pin.Channel == failed {
		return "", "", "", nil
	}
	req, err := routeRequestFrom(st.ctx, st.db, card, st.snap.obj, st.now, failed, true)
	if err != nil {
		return "", "", "", err
	}
	if waitingForPool || (exhausted && (alreadyWaiting || req.SubscriptionPolicy != nil && req.SubscriptionPolicy.EnforceRedline && req.SubscriptionPolicy.Exhausted[failed])) {
		req, err = routeRequestFrom(st.ctx, st.db, card, st.snap.obj, st.now, "", true)
		if err != nil {
			return "", "", "", err
		}
		failed = ""
	}
	picked, reason, err := route.Select(st.ctx, req)
	if usableFallback(picked, failed, err) {
		if waitingForPool && picked.Channel == previous.Channel &&
			(card.Channel == "" || route.CardUserChannel(card, st.snap.events) == card.Channel) {
			req.Card, req.Objective = card, st.snap.obj
			if pinChannel, pinModel := route.EffectivePin(req); pinChannel != "" || pinModel != "" {
				target, pinReason, pinErr := route.Select(st.ctx, req)
				if card.Kind == model.KindSpike && pinChannel != "" && pinModel == "" {
					if pinErr == nil && target.Channel == picked.Channel {
						picked = target
					} else if errors.Is(pinErr, route.ErrNoCandidate) && slices.ContainsFunc(pinReason.Filtered,
						func(f model.FilteredCandidate) bool { return f.Reason == route.ReasonExhaustionPool }) {
						return "", "", poolRetryPrefix, nil
					}
				} else if pinErr == nil && req.SubscriptionPolicy.PoolBlocked(target.Channel, target.Model) {
					return "", "", poolRetryPrefix, nil
				}
			}
		}
		return picked.Channel, surfaceModel(picked.Model), "", nil
	}
	if errors.Is(err, route.ErrNoCandidate) && (req.SubscriptionPolicy.PoolBlocked(previous.Channel, previous.Model) ||
		slices.ContainsFunc(reason.Filtered, func(f model.FilteredCandidate) bool { return f.Reason == route.ReasonExhaustionPool })) {
		return "", "", poolRetryPrefix, nil
	}
	if waitingForPool && errors.Is(err, route.ErrNoCandidate) {
		estimate, err := req.Quota.Remaining(st.ctx, previous.Channel)
		if err != nil {
			return "", "", "", err
		}
		if estimate.Blocked && estimate.Reset.After(st.now) {
			return "", "", poolRetryPrefix, nil
		}
	}
	if !errors.Is(err, route.ErrNoCandidate) {
		return "", "", "", nil
	}
	balanced := req.SubscriptionPolicy != nil && req.SubscriptionPolicy.Balance != nil &&
		req.SubscriptionPolicy.Balance.Mode == "balanced"
	hasBalanceCapacity := balanced && route.HasBalanceRefusal(reason)
	if balanced && !hasBalanceCapacity && slices.ContainsFunc(reason.Filtered, func(f model.FilteredCandidate) bool {
		return f.Reason == route.ReasonConcurrency
	}) {
		// Channel concurrency is evaluated before pool admission. Keep the
		// pool occupancy in this probe to expose any masked pool refusal.
		probe := req
		probe.InUse = nil
		_, withoutChannelUse, probeErr := route.Select(st.ctx, probe)
		if probeErr != nil && !errors.Is(probeErr, route.ErrNoCandidate) && !errors.Is(probeErr, route.ErrPinnedUnavailable) {
			return "", "", "", probeErr
		}
		hasBalanceCapacity = route.HasBalanceRefusal(withoutChannelUse)
	}
	enforcing := req.SubscriptionPolicy != nil && (req.SubscriptionPolicy.EnforceRedline || req.SubscriptionPolicy.HasRuleExclusions() || hasBalanceCapacity)
	if !enforcing && !alreadyWaiting {
		return "", "", "", nil
	}
	// Probe reachability without transient gates. A free slot on one channel,
	// released pool occupancy, or a reset on another can make the next real selection succeed.
	req.InUse = nil
	if req.SubscriptionPolicy != nil {
		probe := *req.SubscriptionPolicy
		probe.EnforceRedline = false
		probe.IgnoreRuleExclusions = true
		probe.PoolInFlight = nil
		probe.PoolReserved = nil
		req.SubscriptionPolicy = &probe
	}
	otherwise, probeReason, probeErr := route.Select(st.ctx, req)
	if errors.Is(probeErr, route.ErrNoCandidate) && balanced &&
		(hasBalanceCapacity || route.HasBalanceRefusal(probeReason)) {
		// Test a full quota window with the real balance evaluator. Keep the
		// candidate's effective tier and channel/default redline in the probe.
		req.SubscriptionPolicy = fullFailoverBalancePolicy(req)
		otherwise, _, probeErr = route.Select(st.ctx, req)
	}
	if usableFallback(otherwise, failed, probeErr) {
		if waitingForPool {
			return "", "", poolRetryPrefix, nil
		}
		return "", "", subscriptionRetryPrefix, nil
	}
	return "", "", "", nil
}

func usableFallback(picked model.Route, failed string, err error) bool {
	return err == nil && picked.Channel != "" && picked.Channel != failed
}

func rowsWithModel(rows []model.Positioning) []model.Positioning {
	out := make([]model.Positioning, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.Model) == "" {
			continue
		}
		out = append(out, row)
	}
	return out
}

func (st *step) matchesDispatchQuotaTarget(attempt model.Attempt, ch model.Channel) bool {
	d := attempt.RouteReason.Dispatch
	if d == nil {
		return true
	}
	if d.Runner != "" && d.Runner != ch.Runner {
		return false
	}
	if d.ExhaustionPoolID != "" {
		home := st.home
		if strings.TrimSpace(home) == "" {
			home = HomeFrom(st.ctx)
		}
		if d.ExhaustionPoolID != quota.PoolForChannel(home, ch).Identity() {
			return false
		}
	}
	return true
}

func QuotaAttemptScope(ch model.Channel, attempt model.Attempt) string {
	return QuotaAttemptScopeWithEvidence(ch, attempt, nil, "")
}

func QuotaAttemptScopeWithEvidence(_ model.Channel, attempt model.Attempt, output []byte, prompt string) string {
	name := strings.TrimSpace(attempt.Route.Model)
	if attempt.ErrorClass != model.ErrorQuotaHit || name == "" {
		return "*"
	}
	if runner.ModelSubscriptionExhaustion(attempt.ErrorClass, attempt.ErrorExcerpt, output, prompt) {
		return "model:" + strings.ToLower(name)
	}
	return "*"
}

func (st *step) blockQuota(ch model.Channel, attempt model.Attempt) error {
	home := st.home
	if strings.TrimSpace(home) == "" {
		home = HomeFrom(st.ctx)
	}
	var output, prompt []byte
	if home != "" || attempt.PromptPath != "" {
		output, _ = os.ReadFile(filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), "output.log"))
	}
	if attempt.PromptPath != "" {
		prompt, _ = os.ReadFile(roots.ResolveStored(home, attempt.PromptPath))
	}
	scope := QuotaAttemptScopeWithEvidence(ch, attempt, output, string(prompt))
	if scope != "*" {
		return nil
	}
	observedAt := attempt.EndedAt
	if observedAt.IsZero() {
		observedAt = st.now
	}
	payload := map[string]string{
		"channel":     ch.ID,
		"attempt_id":  attempt.ID,
		"observed_at": observedAt.UTC().Format(time.RFC3339Nano),
		"scope":       scope,
	}
	if reset, ok := quota.FindResetAt(attempt.ErrorExcerpt, attempt.EndedAt); ok && reset.UTC().After(observedAt.UTC()) {
		resetUTC := reset.UTC()
		payload["reset"] = resetUTC.Format(time.RFC3339Nano)
		payload["source"] = "runner_error"
	} else {
		retryAfter := observedAt.UTC().Add(quota.ExhaustionRecheckCooldown)
		payload["reset"] = ""
		payload["retry_after"] = retryAfter.Format(time.RFC3339Nano)
		payload["source"] = "unknown_reset"
	}
	return st.event("channel:"+ch.ID, "quota_block", payload)
}

func resetTime(excerpt string, ch model.Channel, now time.Time) time.Time {
	if reset, ok := quota.FindResetAt(excerpt, now); ok {
		return reset.UTC()
	}
	for _, window := range ch.QuotaWindows {
		if !window.ResetAt.IsZero() && window.ResetAt.After(now) {
			return window.ResetAt.UTC()
		}
	}
	return now.UTC().Add(time.Hour)
}

func (st *step) markAuth(ch model.Channel, excerpt, attemptID string) error {
	ch.Health = model.HealthAuthFailed
	if excerpt != "" {
		ch.LastError = model.PreserveHealthScope(ch.LastError, excerpt)
	}
	if err := st.db.UpdateChannel(st.ctx, &ch); err != nil {
		return err
	}
	if err := st.event("channel:"+ch.ID, model.EventModelHealthRecovery, model.ModelHealthRecoveryEvent{Action: "cleared"}); err != nil {
		return err
	}
	st.snap.putChannel(ch)
	text := "auth failed"
	if excerpt != "" {
		text += ": " + excerpt
	}
	if err := st.noticeEpisode("auth-"+ch.ID, "auth_failed", text, attemptID); err != nil {
		return err
	}
	return st.event("channel:"+ch.ID, "notify", map[string]string{
		"kind":    "auth_failed",
		"channel": ch.ID,
	})
}

// markUnavailable takes the channel out of automatic routing. Health
// degraded is the existing "do not auto-select" state; LastError keeps the
// model and the CLI's own words so doctor and the notice show the cause.
//
// One failure alone does not degrade: CLIs sometimes report "unknown model"
// for a moment while the same model works on the next call. The first
// failure is recorded as a strike and only the card moves on; a second
// strike on the same channel and model within unavailableWindow degrades.
func (st *step) markUnavailable(ch model.Channel, attempt model.Attempt) error {
	ch, err := st.db.GetChannel(st.ctx, ch.ID)
	if err != nil {
		return err
	}
	if ch.Health == model.HealthAuthFailed {
		return nil
	}
	name := attempt.Route.Model
	events, err := st.db.ListEntityEvents(st.ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
	if err != nil {
		return err
	}
	view, err := channelRecovery(st.ctx, st.db, ch, events, nil, st.now)
	if err != nil {
		return err
	}
	state := view.ForModel(name)
	probe := attempt.ID != "" && state.ProbeAttempt == attempt.ID
	if !probe {
		// Do not turn an old probe into a fresh strike after reset, takeover
		// or recovery. Nor may an ordinary in-flight task replace a holder.
		if ch.HealthBlocksModel(name) {
			return nil
		}
		for _, e := range events {
			var d model.ModelHealthRecoveryEvent
			if json.Unmarshal(e.Data, &d) == nil && d.Action == "probe_claimed" && d.AttemptID == attempt.ID {
				return nil
			}
		}
	}
	strikes, err := st.unavailableStrikes(ch.ID, name)
	if err != nil {
		return err
	}
	if err := st.event("channel:"+ch.ID, "unavailable_strike", map[string]string{
		"channel": ch.ID, "model": name, "attempt": attempt.ID,
	}); err != nil {
		return err
	}
	reachedLimit := probe || strikes+1 >= unavailableStrikeLimit
	lastError := model.RecordUnavailableModels([]string{name}, attempt.ErrorExcerpt)
	if reachedLimit {
		var names []string
		if ch.Health == model.HealthDegraded {
			names = model.QuarantinedModels(ch.LastError)
		}
		ch.Health = model.HealthDegraded
		ch.LastError = model.MarkModelQuarantine("", append(names, name), lastError)
	} else if ch.Health != model.HealthDegraded {
		ch.LastError = model.PreserveHealthScope(ch.LastError, lastError)
	}
	if err := st.db.UpdateChannel(st.ctx, &ch); err != nil {
		return err
	}
	st.snap.putChannel(ch)
	if !reachedLimit {
		return nil
	}
	if err := degradeModelTx(st.ctx, st.db, attempt, state, st.now); err != nil {
		return err
	}
	text := fmt.Sprintf("channel %s unavailable (attempt %s): %s", ch.ID, attempt.ID, ch.LastError)
	if err := st.noticeEpisode("unavailable-"+ch.ID, "channel_unavailable", text, attempt.ID); err != nil {
		return err
	}
	return st.event("channel:"+ch.ID, "notify", map[string]string{
		"kind":    "channel_unavailable",
		"channel": ch.ID,
		"model":   attempt.Route.Model,
		"attempt": attempt.ID,
	})
}

const (
	unavailableStrikeLimit = 2
	unavailableWindow      = 30 * time.Minute
)

// unavailableStrikes counts earlier unavailable strikes for this channel and
// model inside unavailableWindow. Strikes from before the channel was last
// set back to ok still count while inside the window: a repeat soon after a
// manual reset is a real failure.
func (st *step) unavailableStrikes(channel, modelName string) (int, error) {
	events, err := st.db.ListEntityEvents(st.ctx, "channel:"+channel, "unavailable_strike")
	if err != nil {
		return 0, err
	}
	since := st.now.Add(-unavailableWindow)
	n := 0
	for _, e := range events {
		if e.TS.Before(since) {
			continue
		}
		var data map[string]string
		if json.Unmarshal(e.Data, &data) != nil || data["model"] != modelName {
			continue
		}
		n++
	}
	return n, nil
}

// AppendHealthRecoveryTx is called only in the transaction that changed
// channel health or the ownership of a real task.
func AppendHealthRecoveryTx(ctx context.Context, db *store.Store, channel string, now time.Time, d model.ModelHealthRecoveryEvent) error {
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{Entity: "channel:" + channel, Type: model.EventModelHealthRecovery, TS: now.UTC(), Data: data})
}

func degradeModelTx(ctx context.Context, db *store.Store, a model.Attempt, state model.ModelHealthRecoveryState, now time.Time) error {
	step := 0
	if state.ProbeAttempt != "" && state.ProbeAttempt == a.ID {
		step = min(3, state.BackoffStep+1)
	}
	return AppendHealthRecoveryTx(ctx, db, a.Route.Channel, now, model.ModelHealthRecoveryEvent{
		Action: "degraded", Model: a.Route.Model, AttemptID: a.ID, BackoffStep: step,
		NextProbeAt: now.UTC().Add(model.ModelDegradedCooldown(step)),
	})
}

// Only ownership matters at settlement. An expired lease remains settleable
// until another task actually claims it under the same SQLite writer lock.
func healthProbeOwnerTx(ctx context.Context, db *store.Store, a model.Attempt, now time.Time) (model.Channel, model.ModelHealthRecoveryState, error) {
	var state model.ModelHealthRecoveryState
	if a.ID == "" || a.Route.Channel == "" {
		return model.Channel{}, state, nil
	}
	ch, err := db.GetChannel(ctx, a.Route.Channel)
	if errors.Is(err, sql.ErrNoRows) {
		return ch, state, nil
	}
	if err != nil || ch.Health != model.HealthDegraded {
		return ch, state, err
	}
	events, err := db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
	if err != nil {
		return ch, state, err
	}
	view, err := channelRecovery(ctx, db, ch, events, nil, now)
	return ch, view.ForModel(a.Route.Model), err
}

func settleHealthProbeTx(ctx context.Context, db *store.Store, a model.Attempt, now time.Time, snapshot *snap) error {
	ch, state, err := healthProbeOwnerTx(ctx, db, a, now)
	if err != nil || a.ID == "" || state.ProbeAttempt != a.ID {
		return err
	}
	d := model.ModelHealthRecoveryEvent{Model: a.Route.Model, AttemptID: a.ID}
	switch a.Outcome {
	case model.OutcomePassed:
		remaining, updated := model.RemoveModelQuarantine(ch.LastError, a.Route.Model)
		ch.LastError = updated
		if len(remaining) == 0 {
			ch.Health = model.HealthOK
		}
		d.Action = "recovered"
	case model.OutcomeUnavailable:
		// Normal dev disposition has already settled in markUnavailable.
		// A stale, ranking or single-shot disposition can bypass that path.
		return degradeModelTx(ctx, db, a, state, now)
	case model.OutcomeAuthFailed:
		ch.Health = model.HealthAuthFailed
		if a.ErrorExcerpt != "" {
			ch.LastError = model.PreserveHealthScope(ch.LastError, a.ErrorExcerpt)
		}
		d = model.ModelHealthRecoveryEvent{Action: "cleared"}
	default:
		return releaseHealthProbe(ctx, db, a, state, now, false)
	}
	if err := db.UpdateChannel(ctx, &ch); err != nil {
		return err
	}
	if snapshot != nil {
		snapshot.putChannel(ch)
	}
	return AppendHealthRecoveryTx(ctx, db, ch.ID, now, d)
}

// ReleaseHealthProbeTx handles scheduler closures outside Dispose. A rollback
// before launch leaves the original deadline intact for another real task.
func ReleaseHealthProbeTx(ctx context.Context, db *store.Store, a model.Attempt, now time.Time, preStart bool) error {
	_, state, err := healthProbeOwnerTx(ctx, db, a, now)
	if err != nil || a.ID == "" || state.ProbeAttempt != a.ID {
		return err
	}
	return releaseHealthProbe(ctx, db, a, state, now, preStart)
}

func releaseHealthProbe(ctx context.Context, db *store.Store, a model.Attempt, state model.ModelHealthRecoveryState, now time.Time, preStart bool) error {
	d := model.ModelHealthRecoveryEvent{Action: "probe_released", Model: a.Route.Model, AttemptID: a.ID, Outcome: string(a.Outcome), BackoffStep: state.BackoffStep}
	if !preStart {
		d.NextProbeAt = now.UTC().Add(model.ModelDegradedReleaseCooldown)
		if state.NextProbeAt.After(d.NextProbeAt) {
			d.NextProbeAt = state.NextProbeAt
		}
	}
	return AppendHealthRecoveryTx(ctx, db, a.Route.Channel, now, d)
}

func (st *step) isCaptureFailureAttempt(attempt model.Attempt) bool {
	if attempt.Outcome != model.OutcomeViolation {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(attempt.ErrorExcerpt), "Candidate capture failed") {
		return true
	}
	entity := "attempt:" + attempt.ID
	var failed bool
	for _, ev := range st.snap.events {
		if ev.Entity != entity {
			continue
		}
		switch ev.Type {
		case "workspace_commit":
			var payload struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}
			failed = strings.TrimSpace(payload.Error) != ""
		case "host_lost":
			var payload struct {
				CaptureError string `json:"capture_error"`
			}
			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}
			if strings.TrimSpace(payload.CaptureError) != "" {
				failed = true
			}
		}
	}
	return failed
}

func (st *step) attemptQuestionID(attemptID, cardID string) string {
	entity := "attempt:" + attemptID
	for i := len(st.snap.events) - 1; i >= 0; i-- {
		ev := st.snap.events[i]
		if ev.Entity != entity || ev.Type != "attempt_voided" {
			continue
		}
		var payload struct {
			Question string `json:"question"`
		}
		if json.Unmarshal(ev.Data, &payload) != nil || strings.TrimSpace(payload.Question) == "" {
			continue
		}
		for _, q := range st.snap.questions {
			if q.ID == payload.Question && q.Objective == st.snap.obj.ID && q.Scope == cardID {
				return q.ID
			}
		}
	}
	return ""
}

func (st *step) blockOnAttemptQuestion(card *model.Card, kind model.QuestionKind, text string, attempt model.Attempt) (string, error) {
	id := st.attemptQuestionID(attempt.ID, card.ID)
	if id == "" {
		var err error
		id, err = st.openFreshQuestion(kind, card.ID, "card", text, true)
		if err != nil {
			return "", err
		}
	}
	card.Status = model.CardNeedsInput
	card.WaitQuestionID = id
	return id, st.saveDep(*card, false)
}

func (st *step) blockOnQuestion(card *model.Card, foreign bool, kind model.QuestionKind, text string) (string, error) {
	id, err := st.openQuestion(kind, card.ID, "card", text, true)
	if err != nil {
		return "", err
	}
	card.Status = model.CardNeedsInput
	card.WaitQuestionID = id
	return id, st.saveDep(*card, foreign)
}

func (st *step) openQuestion(kind model.QuestionKind, scope, scopeKind, text string, deliver bool) (string, error) {
	for _, question := range st.snap.questions {
		if question.Objective == st.snap.obj.ID && question.Kind == kind && question.Scope == scope && question.Answer == "" {
			return question.ID, nil
		}
	}
	return st.openFreshQuestion(kind, scope, scopeKind, text, deliver)
}

func (st *step) openFreshQuestion(kind model.QuestionKind, scope, scopeKind, text string, deliver bool) (string, error) {
	return st.openFreshQuestionWithWake(kind, scope, scopeKind, text, deliver, "", false)
}

func (st *step) openFreshQuestionWithWake(kind model.QuestionKind, scope, scopeKind, text string, deliver bool, stallEpisode string, urgentBreaker bool, options ...string) (string, error) {
	if len(options) == 0 {
		options = []string{"approve", "reject"}
	}
	question := model.Question{
		Objective: st.snap.obj.ID,
		Scope:     scope,
		ScopeKind: scopeKind,
		Kind:      kind,
		Text:      text,
		Options:   options,
	}
	if deliver {
		question.Deliveries = []model.Delivery{{
			At:            st.now,
			Adapter:       "file",
			Destination:   st.snap.obj.Origin,
			StallEpisode:  stallEpisode,
			UrgentBreaker: urgentBreaker,
		}}
	}
	if err := st.db.CreateQuestion(st.ctx, &question); err != nil {
		return "", err
	}
	st.snap.questions = append(st.snap.questions, question)
	if deliver {
		return question.ID, st.notice(question.ID, string(kind), text)
	}
	return question.ID, nil
}

// New notices must check durable episode receipts even after another
// objective already swept the global backlog.
func (st *step) loadNotices() error {
	if !st.snap.needNotices {
		return nil
	}
	events, err := st.db.ListNoticeEvents(st.ctx)
	if err != nil {
		return err
	}
	st.snap.events = append(st.snap.events, events...)
	st.snap.needNotices = false
	return nil
}

// queueRedelivery sends notices whose delivery never succeeded for this fault.
// A notice already queued in this step is not added again.
// A successful delivery of an earlier fault does not retire a later one.
func (st *step) queueRedelivery() error {
	if err := st.loadNotices(); err != nil {
		return err
	}
	type dueNotice struct {
		kind      string
		text      string
		origin    string
		objective string
		episode   string
	}
	due := map[string]dueNotice{}
	for _, event := range st.snap.noticeDueEvents() {
		if !strings.HasPrefix(event.Entity, "notice:") {
			continue
		}
		id := strings.TrimPrefix(event.Entity, "notice:")
		var data struct {
			Kind      string `json:"kind"`
			Text      string `json:"text"`
			Origin    string `json:"origin"`
			Objective string `json:"objective"`
			Episode   string `json:"episode"`
		}
		if json.Unmarshal(event.Data, &data) != nil || !redeliverableKind(data.Kind) {
			continue
		}
		due[id] = dueNotice{
			kind: data.Kind, text: data.Text, origin: data.Origin,
			objective: data.Objective, episode: data.Episode,
		}
	}
	queued := map[string]bool{}
	for _, n := range st.notices {
		queued[n.QuestionID] = true
	}
	for id, item := range due {
		if id == "" || queued[id] || st.snap.episodeDelivered(id, item.episode) {
			continue
		}
		objective := item.objective
		if objective == "" {
			objective = st.snap.obj.ID
		}
		st.notices = append(st.notices, Notice{
			QuestionID: id,
			Origin:     st.noticeOrigin(item.origin, objective),
			Text:       item.text,
			Kind:       item.kind,
			Objective:  objective,
			Episode:    item.episode,
		})
	}
	return nil
}

func (st *step) notice(id, kind, text string) error {
	return st.noticeEpisode(id, kind, text, "")
}

// noticeEpisode records one fault. The same episode is not queued twice.
// A later episode reuses id and is still delivered after an earlier success.
func (st *step) noticeEpisode(id, kind, text, episode string) error {
	episode = strings.TrimSpace(episode)
	if id != "" {
		if err := st.loadNotices(); err != nil {
			return err
		}
		for _, n := range st.notices {
			if n.QuestionID == id && n.Episode == episode {
				return nil
			}
		}
		if redeliverableKind(kind) && st.snap.episodeDelivered(id, episode) {
			return nil
		}
	}
	rawOrigin := st.snap.obj.Origin
	st.notices = append(st.notices, Notice{
		QuestionID: id,
		Origin:     st.noticeOrigin(rawOrigin, st.snap.obj.ID),
		Text:       text,
		Kind:       kind,
		Objective:  st.snap.obj.ID,
		Episode:    episode,
	})
	if !redeliverableKind(kind) || id == "" {
		return nil
	}
	if current, ok := st.snap.dueEpisode(id); ok && current == episode {
		return nil
	}
	return st.event("notice:"+id, "notice_due", map[string]string{
		"kind":      kind,
		"text":      text,
		"origin":    rawOrigin,
		"objective": st.snap.obj.ID,
		"episode":   episode,
	})
}

// noticeOrigin fills an empty stored origin from the notice's own objective.
// That objective's origin wins. notify.fallback is used only when it has none.
func (st *step) noticeOrigin(stored, objectiveID string) string {
	if strings.TrimSpace(stored) != "" {
		return stored
	}
	id := strings.TrimSpace(objectiveID)
	if id == "" {
		id = st.snap.obj.ID
	}
	origin := ""
	if id == st.snap.obj.ID {
		origin = st.snap.obj.Origin
	} else if obj, err := st.db.GetObjective(st.ctx, id); err == nil {
		origin = obj.Origin
	}
	if strings.TrimSpace(origin) == "" {
		return st.cfg.NotifyFallback
	}
	return origin
}

func eventEpisode(event model.Event) string {
	var data struct {
		Episode string `json:"episode"`
	}
	if json.Unmarshal(event.Data, &data) != nil {
		return ""
	}
	return data.Episode
}

func (st *step) absorb(card model.Card, attempt model.Attempt) error {
	switch card.Kind {
	case model.KindPlan:
		return st.absorbListed(card, attempt, st.absorbPlan)
	case model.KindReview:
		return st.absorbReview(card, attempt)
	case model.KindNormalize:
		return st.absorbNormalize(card, attempt)
	case model.KindReplan:
		return st.absorbListed(card, attempt, st.absorbReplan)
	default:
		return nil
	}
}

// absorbListed applies a plan or replan card list when the result has one,
// then absorbs design sections. A bad list leaves the card needing input and
// does not mark it done. Design prose without a list only absorbs design output.
// An unclear freeze on this card's own result dispatches one normalize card.
func (st *step) absorbListed(card model.Card, attempt model.Attempt, apply func(model.Card, model.Attempt) error) error {
	d := Deps{Store: st.db, WS: workspace.Git{}, Notify: notify.Stub{}}
	current, err := d.currentAttemptID(st.ctx, card.ID)
	if err != nil || attempt.Card != card.ID || current != attempt.ID || card.Status == model.CardCanceled {
		return err
	}
	text := readResult(attempt)
	if judgeResultFreeze(text) == freezeUnclear {
		if _, err := d.recoverUnparsed(st.ctx, st.snap.obj, card, attempt.ID, normalizeBadControl); err != nil {
			return err
		}
		if cards, err := st.db.ListCards(st.ctx, st.snap.obj.ID); err == nil {
			st.snap.cards = cards
		}
		return nil
	}
	_, hasList := structuralPlanBody(text)
	list := ParseCardList(text, card.Node, nil)
	prose := strings.Contains(text, "##") && !hasList && list.Bad
	if !prose {
		if err := apply(card, attempt); err != nil {
			return err
		}
	}
	if current, ok := st.snap.card(card.ID); ok && current.Status == model.CardNeedsInput {
		return nil
	}
	return st.finishDesignFamily(card, attempt)
}

func (st *step) finishDesignFamily(card model.Card, attempt model.Attempt) error {
	current := card
	if saved, ok := st.snap.card(card.ID); ok {
		current = saved
		if len(card.Claims) > 0 {
			current.Claims = append([]model.Claim(nil), card.Claims...)
		}
	}
	d := Deps{Store: st.db, WS: workspace.Git{}, Notify: notify.Stub{}}
	if err := d.applyDesign(st.ctx, st.snap.obj, current, readResult(attempt)); err != nil {
		return err
	}
	if err := d.markPassedDone(st.ctx, current, model.OutcomePassed); err != nil {
		return err
	}
	fresh, err := st.db.GetCard(st.ctx, card.ID)
	if err != nil {
		return err
	}
	merge, err := d.designFileChanged(st.ctx, fresh, current.Claims)
	if err != nil {
		return err
	}
	if merge && fresh.Status != model.CardMerged && fresh.Status != model.CardMergeQueued {
		fresh.Status = model.CardMergeQueued
		fresh.WaitReason = ""
	}
	if len(current.Claims) > 0 {
		fresh.Claims = append([]model.Claim(nil), current.Claims...)
	}
	if err := st.saveCard(fresh); err != nil {
		return err
	}
	if err := d.markAbsorbed(st.ctx, card.ID, nil); err != nil {
		return err
	}
	if err := d.markAttempt(st.ctx, attempt.ID); err != nil {
		return err
	}
	if fresh.Kind != model.KindReplan {
		return nil
	}
	if _, err := d.protectRecoveredNormalizes(st.ctx, fresh.Objective, fresh.Node, fresh.ID); err != nil {
		return err
	}
	return st.reloadCards()
}

func (st *step) absorbPlan(card model.Card, attempt model.Attempt) error {
	known := map[string]bool{}
	for _, existing := range st.snap.cards {
		known[existing.ID] = true
	}
	list := ParseCardList(readResult(attempt), card.Node, known)
	if list.Bad {
		card.Status = model.CardNeedsInput
		card.WaitReason = "" // the current typed plan_unparsable event supersedes older waits
		if err := st.saveCard(card); err != nil {
			return err
		}
		return st.event("card:"+card.ID, "plan_unparsable", map[string]string{"card": card.ID, "attempt": attempt.ID})
	}
	for _, event := range list.Events {
		switch event.Type {
		case "invalid_dep":
			if err := st.event("card:"+card.ID, "invalid_dep", map[string]string{"card": event.Card, "dep": event.Dep}); err != nil {
				return err
			}
		case "cycle_break":
			if err := st.event("card:"+card.ID, "cycle_break", map[string]string{"from": event.From, "to": event.To}); err != nil {
				return err
			}
		}
	}
	if err := st.hangQuestions(list.Questions, card.Node); err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, existing := range st.snap.cards {
		taken[existing.ID] = true
	}
	creates := make([]ListedCard, 0, len(list.Cards))
	for _, draft := range list.Cards {
		if draft.Op == "delete" {
			continue
		}
		creates = append(creates, draft)
	}
	creates, _, err := bindCreatedCards(creates, nil, taken)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(creates))
	for _, draft := range creates {
		if draft.ID == "" {
			return fmt.Errorf("new card %q has no id", draft.Key)
		}
		created, err := st.createCard(cardFromDraft(st.snap.obj.ID, card.Node, draft))
		if err != nil {
			return err
		}
		ids = append(ids, created.ID)
	}
	if err := appendStageParents(st.ctx, st.db, ids, card.ID, attempt.ID); err != nil {
		return err
	}
	return st.event("card:"+card.ID, "plan_split", map[string]any{"node": card.Node, "cards": ids})
}

func (st *step) absorbReview(card model.Card, attempt model.Attempt) error {
	raw := readResult(attempt)
	verdict, opinion, parsed := ReviewOf(raw)
	stored := reviewOpinion(raw)
	parent, foreign, standalone, missing, err := st.reviewParent(card, attempt)
	if err != nil {
		return err
	}
	if missing != "" {
		// The named parent is not stored. Keep the conclusion off that id.
		card.Status = model.CardNeedsInput
		card.WaitReason = "review subject " + missing + " does not exist"
		if err := st.saveCard(card); err != nil {
			return err
		}
		payload := map[string]any{"card": card.ID, "subject": missing, "error": card.WaitReason}
		if parsed {
			payload["verdict"] = verdict
			payload["opinion"] = stored
		}
		return st.event("card:"+card.ID, "review_subject_missing", payload)
	}
	if !parsed {
		card.Status = model.CardNeedsInput
		if err := st.saveCard(card); err != nil {
			return err
		}
		return st.event("card:"+card.ID, "review_unparsable", map[string]string{"card": card.ID, "attempt": attempt.ID})
	}
	if !standalone && st.snap.hasEvent("card:"+card.ID, evReviewBind) {
		// A freeze proposal can also come from a replan after reopening.
		// designStep owns its verdict and any decision to reopen the node.
		card.Status = model.CardDone
		return st.saveCard(card)
	}
	if !standalone && parent.Kind == model.KindDev {
		prefixReview := reviewNames(card, parent.ID)
		autoDepPass := !prefixReview && !foreign && verdict == "pass" && hasDep(card, parent.ID)
		if prefixReview || autoDepPass {
			reviewed, candidate, ok := st.reviewCandidateMatch(parent, attempt, autoDepPass)
			if !ok {
				return errReviewCandidateStale
			}
			mismatch := false
			if prefixReview {
				mismatch = reviewed == "" || candidate == "" || reviewed != candidate
			} else if reviewed != "" && candidate != "" && reviewed != candidate {
				mismatch = true
			}
			if mismatch {
				if err := st.event("card:"+card.ID, "review_candidate_mismatch", map[string]any{
					"card":      card.ID,
					"subject":   parent.ID,
					"reviewed":  reviewed,
					"candidate": candidate,
					"requeued":  parent.Status == model.CardReviewing,
				}); err != nil {
					return err
				}
				if parent.Status == model.CardReviewing {
					// The current delivery may have reused this in-flight review.
					card.Status = model.CardReady
					card.WaitReason = ""
					return st.saveCard(card)
				}
				standalone = true
			}
		}
	}
	if standalone {
		bind, err := st.db.BatchReviewBinding(st.ctx, card)
		if err != nil {
			return err
		}
		if bind != nil {
			return st.absorbBatchReview(card, attempt, *bind, verdict, opinion)
		}
		// A standalone review has no parent to merge or rework: keep the
		// verdict on the review card itself and finish it.
		if err := st.noteReviewVerdict(card, card, attempt, verdict, stored, false); err != nil {
			return err
		}
		card.Status = model.CardDone
		return st.saveCard(card)
	}
	if parent.Status == model.CardCanceled || parent.Kind == model.KindDesign {
		// A manual design review has no freeze binding. Keep its verdict
		// without sending the design through dev merge or rework.
		if err := st.noteReviewVerdict(parent, card, attempt, verdict, stored, false); err != nil {
			return err
		}
		card.Status = model.CardDone
		return st.saveCard(card)
	}
	switch verdict {
	case verdictBlocked:
		// The reviewer could not verify; a person decides. No rework is spent.
		parent.WaitReason = ""
		text := "review blocked"
		if opinion != "" {
			text += ": " + opinion
		}
		qid, err := st.openFreshQuestionWithWake(model.QuestionCustom, parent.ID, "card", text, true, "", false, "rereview", "redev", "reject")
		if err != nil {
			return err
		}
		parent.Status, parent.WaitQuestionID = model.CardNeedsInput, qid
		if err := st.saveDep(parent, foreign); err != nil {
			return err
		}
		attempts := st.snap.attempts[parent.ID]
		if foreign {
			attempts, err = st.db.ListAttempts(st.ctx, parent.ID)
			if err != nil {
				return err
			}
		}
		source := reviewSourceAttempt(attempts, attempt.BaseCommit)
		if err := st.event("question:"+qid, model.EventReviewBlockedDecision, model.ReviewBlockedDecision{
			ParentCardID: parent.ID, SourceAttemptID: source.ID, CandidateBase: source.BaseCommit,
			CandidateHead: source.HeadCommit, ReviewCardID: card.ID, ReviewAttemptID: attempt.ID,
		}); err != nil {
			return err
		}
		if err := st.noteReviewVerdict(parent, card, attempt, verdict, stored, true); err != nil {
			return err
		}
		card.Status = model.CardDone
		return st.saveCard(card)
	case verdictEscalate:
		// An unsure reviewer hands over one tier up; at T1 it is a person's call.
		if err := st.noteReviewVerdict(parent, card, attempt, verdict, stored, false); err != nil {
			return err
		}
		card.Status = model.CardDone
		if err := st.saveCard(card); err != nil {
			return err
		}
		cur := card.Tier
		if cur == "" {
			cur = model.TierT1
		}
		next, ok := upTier(cur)
		if !ok {
			parent.WaitReason = ""
			_, err := st.blockOnQuestion(&parent, foreign, model.QuestionCustom, "review escalated at T1: "+opinion)
			return err
		}
		up := model.Card{
			Objective:    card.Objective,
			Node:         card.Node,
			Kind:         model.KindReview,
			Title:        card.Title,
			Body:         strings.TrimSpace(card.Body) + "\n上一档复核（" + string(cur) + "）没把握，已升到 " + string(next) + "。上一档意见：" + opinion + "\n",
			Tier:         next,
			Status:       model.CardReady,
			Deps:         []string{parent.ID},
			AuthorFamily: card.AuthorFamily,
			Review:       card.Review,
		}
		created, err := st.createCard(up)
		if err != nil {
			return err
		}
		wire, _ := model.TranslateLegacyTier(next)
		return st.event("card:"+parent.ID, "review_escalated", map[string]string{"card": parent.ID, "from": card.ID, "review": created.ID, "tier": string(wire), "tier_convention": model.LegacyTierWire})
	}
	if verdict == "pass" {
		parent.Status = model.CardMergeQueued
		if err := st.saveDep(parent, foreign); err != nil {
			return err
		}
		if err := st.noteReviewVerdict(parent, card, attempt, verdict, stored, false); err != nil {
			return err
		}
		card.Status = model.CardDone
		return st.saveCard(card)
	}
	parent.ReworkNote = opinion
	dec := reworkOrQuestion(parent, st.cfg.ReworkLimit, "review rework")
	questionOpened := !dec.SetRework
	if dec.SetRework {
		parent.ReworkCount = dec.ReworkCount
		parent.Status = model.CardReady
		parent.WaitReason = ""
		if branch := st.latestBranch(parent.ID); branch != "" {
			parent.Base = branch
		}
		if err := st.saveDep(parent, foreign); err != nil {
			return err
		}
	} else {
		parent.WaitReason = ""
		text := dec.QuestionText
		if opinion != "" {
			text += ": " + opinion
		}
		questionID, err := st.blockOnQuestion(&parent, foreign, dec.QuestionKind, text)
		if err != nil {
			return err
		}
		if err := st.db.NoteReworkLimit(st.ctx, parent, text, questionID); err != nil {
			return err
		}
	}
	if err := st.noteReviewVerdict(parent, card, attempt, verdict, stored, questionOpened); err != nil {
		return err
	}
	if err := st.noteRework(parent, attempt, reworkSourceReview, questionOpened); err != nil {
		return err
	}
	card.Status = model.CardDone
	return st.saveCard(card)
}

const (
	reworkSourceReview = "review"
	reworkSourceTests  = "tests_failed"
)

func reworkLimitQuestion(text string) bool {
	return strings.HasPrefix(text, "rework_count would exceed ")
}

func (st *step) noteReviewVerdict(parent, review model.Card, attempt model.Attempt, verdict, opinion string, questionOpened bool) error {
	text, truncated := truncateOpinion(opinion)
	fields := map[string]any{
		"review_card_id":     review.ID,
		"review_attempt_id":  attempt.ID,
		"verdict":            verdict,
		"opinion":            text,
		"truncated":          truncated,
		"rework_count":       parent.ReworkCount,
		"question_opened":    questionOpened,
		"verdict_coordinate": st.boundVerdictCoordinate(parent, attempt),
	}
	if questionOpened {
		fields["question_id"] = parent.WaitQuestionID
	}
	return st.event("card:"+parent.ID, "review_verdict", fields)
}

// boundVerdictCoordinate reads the short pack for the candidate this review
// names. A missing, damaged, or differently bound pack yields unknown and
// does not carry a previous conclusion or the author session.
func (st *step) boundVerdictCoordinate(subject model.Card, review model.Attempt) harvest.VerdictCoordinate {
	source, ok := st.shortEvidenceAttempt(subject, review)
	if !ok {
		return harvest.UnknownVerdict()
	}
	pack, err := harvest.LoadShortEvidence(st.home, source)
	if err != nil || pack.Verdict.Status != harvest.VerdictBound {
		return harvest.UnknownVerdict()
	}
	if got := strings.TrimSpace(review.BaseCommit); got != "" && got != pack.Head && got != pack.Base {
		return harvest.UnknownVerdict()
	}
	return harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: pack.Base, Head: pack.Head, Points: pack.Verdict.Points}
}

// shortEvidenceAttempt is the candidate attempt whose pack may bind this
// verdict. When the review names a head, an older attempt is not a substitute.
func (st *step) shortEvidenceAttempt(subject model.Card, review model.Attempt) (model.Attempt, bool) {
	if subject.ID == "" {
		return model.Attempt{}, false
	}
	if subject.ID == review.Card {
		return review, review.ID != ""
	}
	chosen := reviewSourceAttempt(st.snap.attempts[subject.ID], review.BaseCommit)
	return chosen, chosen.ID != ""
}

func reviewSourceAttempt(attempts []model.Attempt, reviewed string) model.Attempt {
	want := strings.TrimSpace(reviewed)
	var chosen model.Attempt
	for _, attempt := range attempts {
		if attempt.ID == "" || strings.TrimSpace(attempt.BaseCommit) == "" {
			continue
		}
		if want != "" && attempt.HeadCommit != want && attempt.BaseCommit != want {
			continue
		}
		if chosen.ID == "" || attempt.Index > chosen.Index || (attempt.Index == chosen.Index && attempt.ID > chosen.ID) {
			chosen = attempt
		}
	}
	return chosen
}

func (st *step) noteRework(card model.Card, attempt model.Attempt, source string, questionOpened bool) error {
	data := map[string]any{
		"source":          source,
		"attempt_id":      attempt.ID,
		"rework_count":    card.ReworkCount,
		"question_opened": questionOpened,
	}
	if source == reworkSourceTests {
		data["acceptance_log"] = roots.EvidenceRef(st.home, attempt.ID, attempt.PromptPath, "acceptance.log")
		data["excerpt"] = st.existingExcerpt(attempt)
	}
	return st.event("card:"+card.ID, "rework", data)
}

// existingExcerpt prefers the excerpt already stored on the attempt. Deliver
// still leaves that value in place when it is non-empty.
func (st *step) existingExcerpt(attempt model.Attempt) string {
	stored, err := st.db.GetAttempt(st.ctx, attempt.ID)
	if err == nil && stored.ErrorExcerpt != "" {
		return stored.ErrorExcerpt
	}
	return attempt.ErrorExcerpt
}

func (st *step) absorbNormalize(card model.Card, attempt model.Attempt) error {
	if len(card.Deps) == 0 {
		return fmt.Errorf("normalize %s has no original card", card.ID)
	}
	parent, ok := st.snap.card(card.Deps[0])
	if !ok {
		return fmt.Errorf("normalize %s missing card %s", card.ID, card.Deps[0])
	}
	if designOriginal(parent.Kind) {
		return st.absorbNormalizedOriginal(card, parent, attempt)
	}
	text := readResult(attempt)
	for _, prior := range st.snap.attempts[parent.ID] {
		if prior.Worktree == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(prior.Worktree, ".cardex-result.md"), []byte(text), 0o644); err != nil {
			return err
		}
	}
	if text != "" && !strings.Contains(parent.Body, text) {
		parent.Body += resultMarker + text
	}
	if parent.Status == model.CardWaiting {
		parent.Status = model.CardReady
		parent.WaitReason = ""
	}
	if err := st.saveCard(parent); err != nil {
		return err
	}
	if err := st.event("card:"+parent.ID, "normalize_backfill", map[string]string{"card": parent.ID, "result": text}); err != nil {
		return err
	}
	card.Status = model.CardDone
	return st.saveCard(card)
}

func designOriginal(kind model.CardKind) bool {
	return kind == model.KindDesign || kind == model.KindPlan || kind == model.KindReplan
}

// absorbNormalizedOriginal applies a successful normalize onto a design,
// plan, or replan card through the design absorber and finishes that card.
// The normalize attempt gets the same loop.absorbed mark design advance
// already treats as consumed, so that step does not apply the result again.
// A dev original keeps the text backfill instead.
func (st *step) absorbNormalizedOriginal(norm model.Card, parent model.Card, attempt model.Attempt) error {
	text := readResult(attempt)
	d := Deps{Store: st.db, WS: workspace.Git{}, Notify: notify.Stub{}}
	if err := d.applyNormalize(st.ctx, st.snap.obj, norm, attempt.ID, text, attempt.Outcome); err != nil {
		return err
	}
	if fresh, err := st.db.GetCard(st.ctx, parent.ID); err == nil {
		st.snap.putCard(fresh)
	}
	if nodes, err := st.db.ListNodes(st.ctx, st.snap.obj.ID); err == nil {
		st.snap.nodes = nodes
	}
	if err := d.markAttempt(st.ctx, attempt.ID); err != nil {
		return err
	}
	norm.Status = model.CardDone
	return st.saveCard(norm)
}

func (st *step) absorbReplan(card model.Card, attempt model.Attempt) error {
	known := map[string]bool{}
	for _, existing := range st.snap.cards {
		known[existing.ID] = true
	}
	list := ParseCardList(readResult(attempt), card.Node, known)
	if list.Bad {
		card.Status = model.CardNeedsInput
		card.WaitReason = "" // the current typed plan_unparsable event supersedes older waits
		if err := st.saveCard(card); err != nil {
			return err
		}
		return st.event("card:"+card.ID, "plan_unparsable", map[string]string{"card": card.ID, "attempt": attempt.ID})
	}
	started := map[string]bool{}
	for id, attempts := range st.snap.attempts {
		if len(attempts) > 0 {
			started[id] = true
		}
	}
	change := PlanReplan(st.snap.cards, started, card.Node, list)
	if err := st.hangQuestions(change.Questions, card.Node); err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, existing := range st.snap.cards {
		taken[existing.ID] = true
	}
	creates, edits, err := bindCreatedCards(change.Create, change.Edit, taken)
	if err != nil {
		return err
	}
	for _, draft := range creates {
		if draft.ID == "" {
			return fmt.Errorf("new card %q has no id", draft.Key)
		}
		if _, err := st.createCard(cardFromDraft(st.snap.obj.ID, card.Node, draft)); err != nil {
			return err
		}
	}
	for _, draft := range edits {
		current, ok := st.snap.card(draft.Key)
		if !ok {
			continue
		}
		current.Kind = draft.Kind
		current.Title = draft.Title
		current.Body = draft.Body
		current.Tier = draft.Tier
		current.Deps = draft.Deps
		current.Acceptance = draft.Acceptance
		current.Claims = draft.Claims
		if err := st.saveCard(current); err != nil {
			return err
		}
	}
	for _, id := range change.Delete {
		if err := st.db.DeleteCard(st.ctx, id); err != nil {
			return err
		}
		st.snap.dropCard(id)
	}
	return nil
}

func cardFromDraft(objective, node string, draft ListedCard) model.Card {
	target := node
	if draft.Node != "" && !draft.Outside {
		target = draft.Node
	}
	return model.Card{
		ID:         draft.ID,
		Objective:  objective,
		Node:       target,
		Kind:       draft.Kind,
		Title:      draft.Title,
		Body:       draft.Body,
		Tier:       draft.Tier,
		Claims:     draft.Claims,
		Deps:       draft.Deps,
		Acceptance: draft.Acceptance,
		Review:     draft.Review,
		Status:     model.CardReady,
	}
}

func (st *step) hangQuestions(questions []ListQuestion, current string) error {
	for _, question := range questions {
		text := question.Text
		nodeID := question.Node
		node, ok := st.snap.node(nodeID)
		if !ok {
			if nodeID != "" && !strings.Contains(text, nodeID) {
				text += " (" + nodeID + ")"
			}
			node, ok = st.snap.node(current)
			if !ok {
				continue
			}
		}
		if hasOpenText(node, text) {
			continue
		}
		node.OpenQuestions = append(node.OpenQuestions, model.OpenQuestion{
			ID:     fmt.Sprintf("oq-%s-%d", node.ID, len(node.OpenQuestions)+1),
			Text:   text,
			Type:   model.OQDecision,
			Status: model.OQOpen,
		})
		if err := st.db.UpdateNode(st.ctx, &node); err != nil {
			return err
		}
		st.snap.putNode(node)
	}
	return nil
}

func hasOpenText(node model.DesignNode, text string) bool {
	for _, question := range node.OpenQuestions {
		if question.Text == text {
			return true
		}
	}
	return false
}

func (st *step) latestBranch(cardID string) string {
	attempts := append([]model.Attempt{}, st.snap.attempts[cardID]...)
	if len(attempts) == 0 {
		// A card in another objective (a cross-objective review's subject)
		// has no attempts in this snapshot.
		if stored, err := st.db.ListAttempts(st.ctx, cardID); err == nil {
			attempts = stored
		}
	}
	sort.Slice(attempts, func(i, j int) bool {
		if attempts[i].Index != attempts[j].Index {
			return attempts[i].Index > attempts[j].Index
		}
		return attempts[i].ID > attempts[j].ID
	})
	for _, attempt := range attempts {
		if attempt.Branch != "" {
			return attempt.Branch
		}
	}
	return ""
}

func hasDep(card model.Card, id string) bool {
	for _, dep := range card.Deps {
		if dep == id {
			return true
		}
	}
	return false
}

// reviewNames reports an rv- review whose prefix, not an explicit dependency,
// names subjectID. The caller uses it only for a card that is already stored.
func reviewNames(review model.Card, subjectID string) bool {
	if review.Kind != model.KindReview || subjectID == "" {
		return false
	}
	id, explicit := model.ReviewSubject(review)
	return !explicit && id == subjectID && id != review.ID
}

// reviewCovers reports whether an open review targets subjectID. A subject
// pinned at launch takes precedence over the card's current deps or prefix.
func reviewCovers(s *snap, review model.Card, subjectID string) bool {
	if review.Kind != model.KindReview || subjectID == "" || TerminalCard(review.Status) {
		return false
	}
	if subject, standalone, ok := latestPinnedReview(s, review.ID); ok {
		return !standalone && subject == subjectID
	}
	subject, _ := model.ReviewSubject(review)
	return subject == subjectID && subject != review.ID
}

func latestPinnedReview(s *snap, reviewID string) (subject string, standalone, ok bool) {
	if s == nil || reviewID == "" {
		return "", false, false
	}
	attempts := append([]model.Attempt{}, s.attempts[reviewID]...)
	sort.Slice(attempts, func(i, j int) bool {
		if attempts[i].Index != attempts[j].Index {
			return attempts[i].Index > attempts[j].Index
		}
		return attempts[i].ID > attempts[j].ID
	})
	if len(attempts) == 0 {
		return "", false, false
	}
	return s.pinnedReviewSubject(attempts[0].ID)
}

// reviewParent resolves the card a review verdict is written to.
// A subject pinned on the attempt wins over the cards stored now.
// standalone means the verdict stays on the review. missing is a subject
// that is not stored; that id is never written.
func (st *step) reviewParent(card model.Card, attempt model.Attempt) (parent model.Card, foreign, standalone bool, missing string, err error) {
	if subject, alone, ok := st.snap.pinnedReviewSubject(attempt.ID); ok {
		if alone || subject == "" || subject == card.ID {
			return model.Card{}, false, true, "", nil
		}
		parent, foreign, ok = st.depCard(subject)
		if ok {
			return parent, foreign, false, "", nil
		}
		_, getErr := st.db.GetCard(st.ctx, subject)
		if getErr != nil && !errors.Is(getErr, sql.ErrNoRows) {
			return model.Card{}, false, false, "", getErr
		}
		return model.Card{}, false, false, subject, nil
	}
	id, explicit := model.ReviewSubject(card)
	if !explicit && id == card.ID {
		return model.Card{}, false, true, "", nil
	}
	parent, foreign, ok := st.depCard(id)
	if ok {
		return parent, foreign, false, "", nil
	}
	_, getErr := st.db.GetCard(st.ctx, id)
	if getErr != nil && !errors.Is(getErr, sql.ErrNoRows) {
		return model.Card{}, false, false, "", getErr
	}
	if explicit {
		return model.Card{}, false, false, id, nil
	}
	return model.Card{}, false, true, "", nil
}

func readResult(attempt model.Attempt) string {
	if attempt.Worktree == "" {
		return ""
	}
	body, err := os.ReadFile(filepath.Join(attempt.Worktree, ".cardex-result.md"))
	if err != nil {
		return ""
	}
	return string(body)
}

type replanTrigger struct {
	Kind string
	Key  string
}

func (st *step) advance() error {
	if st.snap.obj.Mode != model.ModeAuto {
		return nil
	}
	fired := map[string]string{}
	nodes := append([]model.DesignNode{}, st.snap.nodes...)
	for _, node := range nodes {
		if err := st.noteReopenGap(node); err != nil {
			return err
		}
		in := st.breakerInput(node.ID)
		reason, ok := EvaluateBreaker(in)
		if !ok {
			continue
		}
		if st.snap.needStalls {
			events, err := st.db.ListEvents(st.ctx, model.StallNoticeEntity)
			if err != nil {
				return err
			}
			st.snap.events = append(st.snap.events, events...)
			st.snap.needStalls = false
		}
		fired[node.ID] = reason
		if err := st.pauseNode(node.ID); err != nil {
			return err
		}
		if reason == model.StallBreakerReason {
			if err := st.openStallQuestion(node.ID, in); err != nil {
				return err
			}
		} else if err := st.openUrgentBreaker(node.ID, reason); err != nil {
			return err
		}
	}
	for _, node := range nodes {
		if st.outstandingReplan(node.ID) {
			continue
		}
		split := st.completedSplit(node.ID)
		var triggers []replanTrigger
		if split != "" {
			triggers = append(triggers, replanTrigger{Kind: "split", Key: split})
		}
		if node.Status == model.NodeReopened && node.DesignHoldReason == "" {
			key := st.reopenKey(node.ID)
			if !st.triggerConsumed(node.ID, "reopen", key) {
				triggers = append(triggers, replanTrigger{Kind: "reopen", Key: key})
			}
		}
		if reason := fired[node.ID]; reason != "" {
			key := st.breakerKey(node.ID, reason)
			if !st.triggerConsumed(node.ID, "breaker", key) {
				triggers = append(triggers, replanTrigger{Kind: "breaker", Key: key})
			}
		}
		if len(triggers) == 0 {
			continue
		}
		if _, err := st.createCard(model.Card{
			Objective: st.snap.obj.ID,
			Node:      node.ID,
			Kind:      model.KindReplan,
			Title:     "replan " + node.ID,
			Tier:      model.TierT1,
			Status:    model.CardReady,
			Deps:      replanDeps(split),
		}); err != nil {
			return err
		}
		for _, trigger := range triggers {
			if trigger.Kind == "split" {
				continue
			}
			if err := st.event("node:"+node.ID, "replan_consumed", map[string]string{
				"node": node.ID,
				"kind": trigger.Kind,
				"key":  trigger.Key,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (st *step) noteReopenGap(node model.DesignNode) error {
	if node.Status == model.NodeReopened || !st.reopenConsumedSinceGap(node.ID) {
		return nil
	}
	return st.event("node:"+node.ID, "reopen_gap", map[string]string{"node": node.ID})
}

func (st *step) reopenKey(nodeID string) string {
	return strconvReopen(st.snap.reopenGapCount("node:" + nodeID))
}

func strconvReopen(n int) string {
	return fmt.Sprintf("%d", n)
}

func (st *step) reopenConsumedSinceGap(nodeID string) bool {
	return st.snap.reopenConsumedSinceGap("node:" + nodeID)
}

// breakerKey names the evidence a breaker replan already handled. A failure
// batch is the attempt ids only, so a later reason for that same batch is
// not a new trigger. A stall keeps its own anchor because its evidence is
// the window, not those attempts.
func (st *step) breakerKey(nodeID, reason string) string {
	in := st.breakerInput(nodeID)
	facts := withoutReplanFacts(in.Attempts)
	if reason == model.StallBreakerReason {
		return reason + "\n" + stallAnchorKey(in, facts)
	}
	ids := breakerEvidenceIDs(facts, reason)
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

func withoutReplanFacts(facts []AttemptFact) []AttemptFact {
	out := make([]AttemptFact, 0, len(facts))
	for _, fact := range facts {
		if fact.Kind == model.KindReplan {
			continue
		}
		out = append(out, fact)
	}
	return out
}

// breakerEvidenceIDs is the attempts that make this breaker true.
// Attempts on the replan that handled it are already removed, so absorbing
// that replan does not change the key.
func breakerEvidenceIDs(facts []AttemptFact, reason string) []string {
	switch {
	case strings.HasPrefix(reason, "repeated error "):
		return signatureIDs(facts, strings.TrimPrefix(reason, "repeated error "))
	case strings.HasPrefix(reason, "consecutive failures"):
		return trailingFailureIDs(facts)
	case strings.HasPrefix(reason, "repair streak "):
		return repairEvidenceIDs(facts, reason)
	default:
		ids := make([]string, 0, len(facts))
		for _, fact := range facts {
			if fact.ID != "" {
				ids = append(ids, fact.ID)
			}
		}
		return ids
	}
}

func signatureIDs(facts []AttemptFact, sig string) []string {
	var ids []string
	for _, fact := range facts {
		if fact.ID == "" || fact.Outcome == "" || fact.Outcome == model.OutcomePassed {
			continue
		}
		if signature(fact) != sig {
			continue
		}
		ids = append(ids, fact.ID)
	}
	return ids
}

func trailingFailureIDs(facts []AttemptFact) []string {
	ordered := append([]AttemptFact(nil), facts...)
	sortFacts(ordered)
	var ids []string
	for i := len(ordered) - 1; i >= 0; i-- {
		if !countsAsFailure(ordered[i].Outcome) {
			if ordered[i].Outcome == model.OutcomePassed {
				break
			}
			continue
		}
		if ordered[i].ID != "" {
			ids = append(ids, ordered[i].ID)
		}
	}
	return ids
}

func repairEvidenceIDs(facts []AttemptFact, reason string) []string {
	parent := reason
	if i := strings.LastIndex(reason, " on "); i >= 0 {
		parent = reason[i+len(" on "):]
	}
	var list []AttemptFact
	for _, fact := range facts {
		if fact.Kind != model.KindRepair {
			continue
		}
		owner := fact.RepairOf
		if owner == "" {
			owner = fact.Card
		}
		if owner == parent {
			list = append(list, fact)
		}
	}
	sortFacts(list)
	var ids []string
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].Outcome == model.OutcomePassed {
			break
		}
		if list[i].Outcome != model.OutcomeTestsFailed || list[i].ID == "" {
			continue
		}
		ids = append(ids, list[i].ID)
	}
	return ids
}

func stallAnchorKey(in BreakerInput, facts []AttemptFact) string {
	var first time.Time
	for _, fact := range facts {
		if fact.At.IsZero() {
			continue
		}
		if first.IsZero() || fact.At.Before(first) {
			first = fact.At
		}
	}
	anchor := first
	if !in.MergeAt.IsZero() {
		anchor = in.MergeAt
	}
	if anchor.IsZero() {
		return "none"
	}
	return anchor.UTC().Format(time.RFC3339Nano)
}

func (st *step) triggerConsumed(nodeID, kind, key string) bool {
	var batches []string
	for _, event := range st.snap.replanConsumedEvents("node:" + nodeID) {
		var data struct {
			Kind string `json:"kind"`
			Key  string `json:"key"`
		}
		if json.Unmarshal(event.Data, &data) != nil {
			continue
		}
		if data.Kind != kind {
			continue
		}
		if data.Key == key {
			return true
		}
		if kind == "breaker" && failureBatchKey(data.Key) {
			batches = append(batches, data.Key)
		}
	}
	return kind == "breaker" && failureBatchKey(key) && batchCovered(key, batches)
}

// failureBatchKey is a breaker consumption key made of attempt ids. Stall
// keys carry the reason and an anchor, so they stay on exact match.
func failureBatchKey(key string) bool {
	return key != "" && !strings.Contains(key, "\n")
}

// batchCovered reports whether every id in key already belongs to the union
// of consumed failure batches. One record does not have to hold every id.
// An id outside that union is a new trigger.
func batchCovered(key string, batches []string) bool {
	have := map[string]bool{}
	for _, batch := range batches {
		for _, id := range strings.Split(batch, ",") {
			if id != "" {
				have[id] = true
			}
		}
	}
	want := strings.Split(key, ",")
	if len(want) == 0 || len(have) == 0 {
		return false
	}
	for _, id := range want {
		if id == "" || !have[id] {
			return false
		}
	}
	return true
}

func replanDeps(split string) []string {
	if split == "" {
		return nil
	}
	return []string{split}
}

func (st *step) breakerInput(nodeID string) BreakerInput {
	in := BreakerInput{Now: st.now, Config: st.cfg}
	var nodeMerge time.Time
	mergedMissing := false
	for _, card := range st.snap.cards {
		if card.Node != nodeID {
			continue
		}
		var latest time.Time
		for _, attempt := range st.snap.attempts[card.ID] {
			at := attempt.EndedAt
			if at.IsZero() {
				at = attempt.StartedAt
			}
			if at.After(latest) {
				latest = at
			}
			repairOf := ""
			if card.Kind == model.KindRepair && len(card.Deps) > 0 {
				repairOf = card.Deps[0]
			}
			in.Attempts = append(in.Attempts, AttemptFact{
				ID:       attempt.ID,
				Card:     card.ID,
				Kind:     card.Kind,
				Outcome:  attempt.Outcome,
				Class:    attempt.ErrorClass,
				Excerpt:  attempt.ErrorExcerpt,
				Tokens:   attempt.Usage.Tokens,
				At:       at,
				RepairOf: repairOf,
			})
			if attempt.Usage.Tokens > 0 {
				in.Spend += attempt.Usage.Tokens
			}
		}
		cardMerge := st.snap.latestMergeSuccess("card:" + card.ID)
		if card.Status == model.CardMerged && cardMerge.IsZero() {
			mergedMissing = true
		}
		if cardMerge.After(nodeMerge) {
			nodeMerge = cardMerge
		}
		in.Cards = append(in.Cards, NodeCard{ID: card.ID, Status: card.Status, Latest: latest})
	}
	// Unknown while any current merged card lacks its own merge_success.
	// Otherwise the clock is the latest own merge_success on the node,
	// whatever status that card has now. No event leaves MergeAt zero
	// so the stall uses the first attempt.
	if mergedMissing {
		in.MergeUnknown = true
		return in
	}
	in.MergeAt = nodeMerge
	return in
}

func (st *step) reloadCards() error {
	cards, err := st.db.ListCards(st.ctx, st.snap.obj.ID)
	if err != nil {
		return err
	}
	st.snap.cards = cards
	return nil
}

// pauseNode restores normalize cards whose recovery replan has committed,
// then pauses the other non-running work. A latched breaker calls this on
// later steps; cards already paused are not marked again.
func (st *step) pauseNode(nodeID string) error {
	d := Deps{Store: st.db}
	protected, err := d.protectRecoveredNormalizes(st.ctx, st.snap.obj.ID, nodeID, "")
	if err != nil {
		return err
	}
	for _, card := range append([]model.Card{}, st.snap.cards...) {
		// Inside this writer, recovery can only restore unstarted work.
		if card.Node != nodeID || card.Kind == model.KindReplan || TerminalCard(card.Status) || card.Status == model.CardRunning || (card.Status == model.CardPaused && !protected[card.ID]) {
			continue
		}
		fresh, err := st.db.GetCard(st.ctx, card.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return err
		}
		if fresh.Status == model.CardRunning || TerminalCard(fresh.Status) {
			continue
		}
		if protected[fresh.ID] {
			st.snap.putCard(fresh)
			continue
		}
		if fresh.Status == model.CardPaused {
			st.snap.putCard(fresh)
			continue
		}
		fresh.Status = model.CardPaused
		if err := st.saveCard(fresh); err != nil {
			return err
		}
		if err := d.noteSystemNodePause(st.ctx, fresh); err != nil {
			return err
		}
	}
	return nil
}

func (st *step) outstandingReplan(nodeID string) bool {
	for _, card := range st.snap.cards {
		if card.Node == nodeID && card.Kind == model.KindReplan && !TerminalCard(card.Status) {
			return true
		}
	}
	return false
}

func (st *step) completedSplit(nodeID string) string {
	for _, event := range st.snap.planSplitEvents() {
		var data struct {
			Node  string   `json:"node"`
			Cards []string `json:"cards"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil {
			continue
		}
		if data.Node != nodeID || len(data.Cards) == 0 {
			continue
		}
		planID := strings.TrimPrefix(event.Entity, "card:")
		if st.splitReplanned(planID) {
			continue
		}
		ready := true
		for _, id := range data.Cards {
			card, ok := st.snap.card(id)
			if !ok || !TerminalCard(card.Status) {
				ready = false
				break
			}
		}
		if ready {
			return planID
		}
	}
	return ""
}

func (st *step) splitReplanned(planID string) bool {
	for _, card := range st.snap.cards {
		if card.Kind == model.KindReplan && hasDep(card, planID) {
			return true
		}
	}
	return false
}

func (st *step) budgetLines() error {
	spend := st.snap.spend()
	obj := st.snap.obj
	if SoftHit(spend, obj.Budget.SoftTokens) && !HardHit(spend, obj.Budget.HardTokens) {
		if !st.snap.hasEvent("objective:"+obj.ID, "budget_reminder") {
			if err := st.notice("budget-reminder-"+obj.ID, "budget_reminder", "objective spend reached 80% of soft_tokens"); err != nil {
				return err
			}
			if err := st.event("objective:"+obj.ID, "budget_reminder", map[string]int64{"spend": spend, "soft": obj.Budget.SoftTokens}); err != nil {
				return err
			}
		}
	}
	if !HardHit(spend, obj.Budget.HardTokens) {
		return nil
	}
	if obj.Status == model.ObjectiveActive {
		st.snap.obj.Status = model.ObjectivePaused
		if err := st.saveObjective(); err != nil {
			return err
		}
	}
	_, err := st.openQuestion(model.QuestionBudget, obj.ID, "objective", "objective spend reached hard_tokens", true)
	return err
}

func (st *step) complete() error {
	obj := st.snap.obj
	if obj.Status == model.ObjectiveDone || st.snap.hasEvent("objective:"+obj.ID, "merged_local") ||
		st.snap.hasEvent("objective:"+obj.ID, model.EventOptionalManualNoChange) {
		return nil
	}
	if st.snap.comparisonNeedsReconciliation(st.ctx, st.db) {
		return comparisonResumeDiagnostic(obj)
	}
	if !st.completionReserved {
		// The generic step's snapshot was loaded before its transaction;
		// even its lack of a comparison receipt may be stale. Reserve only
		// once this step could complete, not for routine planning or budget
		// work. The marked Git lane still requires its own two transactions.
		if obj.Status == model.ObjectiveDoneCandidate || st.pending(model.QuestionDone, obj.ID) {
			_, _, accepted := st.snap.doneApproval()
			if !accepted {
				return nil
			}
		} else if obj.Status != model.ObjectiveActive || !st.allFrozen() {
			return nil
		}
		if err := st.db.ReserveObjectiveCompletionWriter(st.ctx, obj.ID); err != nil {
			return err
		}
		fresh, err := loadSnap(st.ctx, st.db, obj.ID)
		if err != nil {
			return err
		}
		st.snap = fresh
		obj = fresh.obj
		if fresh.comparisonNeedsReconciliation(st.ctx, st.db) {
			return comparisonResumeDiagnostic(obj)
		}
		if obj.Status == model.ObjectiveDone || fresh.hasEvent("objective:"+obj.ID, "merged_local") ||
			fresh.hasEvent("objective:"+obj.ID, model.EventOptionalManualIntegration) ||
			fresh.hasEvent("objective:"+obj.ID, model.EventOptionalManualNoChange) {
			return nil
		}
	}
	if obj.Status == model.ObjectiveDoneCandidate || st.pending(model.QuestionDone, obj.ID) {
		return st.mergeIfApproved()
	}
	if obj.Status != model.ObjectiveActive {
		return nil
	}
	if !st.allFrozen() {
		return nil
	}
	unfinished, excluded, err := st.anyUnfinished()
	if err != nil || unfinished {
		return err
	}
	previous, alreadyGated := st.snap.comparisonCompletionReceipt()
	if alreadyGated && previous.Question == "" {
		return nil
	}
	custody, known := st.snap.comparisonCustodyReceipt(previous)
	if !known {
		return nil
	}
	// A terminal comparison can fall outside anyUnfinished without its
	// attempt, decision, or required execution dependency being settled.
	// Check current strict custody before either approval lane is chosen.
	safe, err := st.comparisonCardsSafe(custody)
	if err != nil || !safe {
		return err
	}
	if len(excluded) != 0 || alreadyGated {
		if alreadyGated {
			if observed, err := st.observeLateComparisonExemptions(custody, excluded); observed || err != nil {
				return err
			}
			if !st.snap.comparisonNewSubjectsPresent(previous, custody) {
				return nil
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
		outcome, err := st.testComparisonAcceptance(pin)
		if err != nil || outcome != comparisonQualificationPassed {
			return err
		}
		return st.openComparisonCandidate(pin, excluded, custody)
	}
	return st.finishOrdinaryAcceptance(obj)
}

func (st *step) allFrozen() bool {
	if len(st.snap.nodes) == 0 {
		return false
	}
	for _, node := range st.snap.nodes {
		if node.Status != model.NodeFrozen {
			return false
		}
	}
	return true
}

const (
	// EventObjectiveCompletionCardDisposition records a human waive, exclude, or revoke
	// action bound to one card's status, latest attempt ID, and definition digest (D-17).
	EventObjectiveCompletionCardDisposition = "objective_completion_card_disposition"
	// EventObjectiveCompletionCandidate binds an ordinary done_candidate approval question
	// to its exact integration SHA, primary ref/before SHA, scope digest, and integration mode.
	EventObjectiveCompletionCandidate = "objective_completion_candidate"
	// EventObjectiveIntegrationIntent is committed before git update-ref in auto_after_approval mode.
	EventObjectiveIntegrationIntent = "objective_integration_intent"
	// EventObjectiveIntegrationDiagnostic records why an approved candidate remained done_candidate.
	EventObjectiveIntegrationDiagnostic = "objective_integration_diagnostic"
	// EventObjectiveMergedLocal is the existing merged_local event type.
	EventObjectiveMergedLocal = "merged_local"
)

// CompletionCardDisposition is the payload of EventObjectiveCompletionCardDisposition.
type CompletionCardDisposition struct {
	Version        int    `json:"version"`
	DecisionID     string `json:"decision_id"`
	ObjectiveID    string `json:"objective_id"`
	CardID         string `json:"card_id"`
	Action         string `json:"action"` // "waive" | "exclude" | "revoke"
	ExpectedStatus string `json:"expected_status,omitempty"`
	AttemptID      string `json:"attempt_id,omitempty"`
	CardDigest     string `json:"card_digest,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Actor          string `json:"actor,omitempty"`
}

// CompletionCandidate is the payload of EventObjectiveCompletionCandidate.
type CompletionCandidate struct {
	Version          int    `json:"version"`
	CandidateID      string `json:"candidate_id"`
	QuestionID       string `json:"question_id"`
	ObjectiveID      string `json:"objective_id"`
	IntegrationRef   string `json:"integration_ref"`
	IntegrationSHA   string `json:"integration_sha"`
	PrimaryRef       string `json:"primary_ref"`
	PrimaryBefore    string `json:"primary_before"`
	ScopeDigest      string `json:"scope_digest"`
	AcceptanceDigest string `json:"acceptance_digest"`
	IntegrationMode  string `json:"integration_mode"`
}

// ObjectiveIntegrationIntent is the payload of EventObjectiveIntegrationIntent.
type ObjectiveIntegrationIntent struct {
	Version        int    `json:"version"`
	OperationID    string `json:"operation_id"`
	CandidateID    string `json:"candidate_id"`
	QuestionID     string `json:"question_id"`
	IntegrationSHA string `json:"integration_sha"`
	PrimaryRef     string `json:"primary_ref"`
	PrimaryBefore  string `json:"primary_before"`
	ScopeDigest    string `json:"scope_digest"`
}

func randomHexID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func cardDefinitionDigest(c model.Card) string {
	deps := slices.Clone(c.Deps)
	if deps == nil {
		deps = []string{}
	}
	sort.Strings(deps)
	claims := make([]string, 0, len(c.Claims))
	for _, cl := range c.Claims {
		claims = append(claims, cl.Path+"#"+cl.Symbol)
	}
	sort.Strings(claims)
	acc := slices.Clone(c.Acceptance)
	if acc == nil {
		acc = []string{}
	}
	raw, _ := json.Marshal(struct {
		ID         string   `json:"id"`
		Objective  string   `json:"objective"`
		Kind       string   `json:"kind"`
		Title      string   `json:"title"`
		Body       string   `json:"body"`
		Deps       []string `json:"deps"`
		Claims     []string `json:"claims"`
		Acceptance []string `json:"acceptance"`
		StrictDeps bool     `json:"strict_deps"`
	}{
		ID:         c.ID,
		Objective:  c.Objective,
		Kind:       string(c.Kind),
		Title:      c.Title,
		Body:       c.Body,
		Deps:       deps,
		Claims:     claims,
		Acceptance: acc,
		StrictDeps: c.StrictDeps,
	})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func latestAttemptID(attempts []model.Attempt) string {
	if len(attempts) == 0 {
		return ""
	}
	best := attempts[0]
	for _, a := range attempts[1:] {
		if a.Index > best.Index {
			best = a
			continue
		}
		if a.Index == best.Index && a.ID > best.ID {
			best = a
		}
	}
	return best.ID
}

// activeCompletionDispositions returns currently valid human waive/exclude dispositions
// keyed by card ID. Any status change, new attempt, definition edit, or revoke invalidates
// the prior disposition automatically (D-17).
func (s *snap) activeCompletionDispositions() map[string]CompletionCardDisposition {
	entity := "objective:" + s.obj.ID
	raw := map[string]CompletionCardDisposition{}
	for _, ev := range s.events {
		if ev.Entity != entity || ev.Type != EventObjectiveCompletionCardDisposition {
			continue
		}
		var d CompletionCardDisposition
		if json.Unmarshal(ev.Data, &d) != nil || d.CardID == "" || d.ObjectiveID != s.obj.ID {
			continue
		}
		switch d.Action {
		case "waive", "exclude":
			raw[d.CardID] = d
		case "revoke":
			delete(raw, d.CardID)
		}
	}
	if len(raw) == 0 {
		return nil
	}
	cards := make(map[string]model.Card, len(s.cards))
	for _, c := range s.cards {
		cards[c.ID] = c
	}
	active := make(map[string]CompletionCardDisposition, len(raw))
	for cardID, d := range raw {
		c, ok := cards[cardID]
		if !ok {
			continue
		}
		if c.Status != model.CardFailed && c.Status != model.CardCanceled {
			continue
		}
		if d.ExpectedStatus != string(c.Status) {
			continue
		}
		if d.AttemptID != latestAttemptID(s.attempts[c.ID]) {
			continue
		}
		if d.CardDigest != cardDefinitionDigest(c) {
			continue
		}
		active[cardID] = d
	}
	return active
}

func (s *snap) latestCompletionCandidate() (CompletionCandidate, bool) {
	entity := "objective:" + s.obj.ID
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if ev.Entity != entity || ev.Type != EventObjectiveCompletionCandidate {
			continue
		}
		var c CompletionCandidate
		if json.Unmarshal(ev.Data, &c) == nil && c.CandidateID != "" && c.QuestionID != "" && c.IntegrationSHA != "" {
			return c, true
		}
	}
	return CompletionCandidate{}, false
}

func (s *snap) hasIntegrationIntent(opID, candidateID string) bool {
	entity := "objective:" + s.obj.ID
	for i := len(s.events) - 1; i >= 0; i-- {
		ev := s.events[i]
		if ev.Entity != entity || ev.Type != EventObjectiveIntegrationIntent {
			continue
		}
		var intent ObjectiveIntegrationIntent
		if json.Unmarshal(ev.Data, &intent) == nil && intent.OperationID == opID && intent.CandidateID == candidateID {
			return true
		}
	}
	return false
}

// RecordCompletionCardDisposition persists a human waive, exclude, or revoke event for a
// failed/canceled card on an objective. Managed executors are forbidden from self-waiving.
func RecordCompletionCardDisposition(ctx context.Context, db *store.Store, objectiveID, cardID, action, reason, actor string) (CompletionCardDisposition, error) {
	if strings.TrimSpace(os.Getenv(proc.ManagedExecutorEnv)) != "" || strings.EqualFold(strings.TrimSpace(actor), "managed_executor") {
		return CompletionCardDisposition{}, fmt.Errorf("managed executors cannot waive, exclude, or revoke card completion dispositions")
	}
	action = strings.ToLower(strings.TrimSpace(action))
	if action != "waive" && action != "exclude" && action != "revoke" {
		return CompletionCardDisposition{}, fmt.Errorf("invalid completion disposition action %q (want waive, exclude, or revoke)", action)
	}
	if strings.TrimSpace(objectiveID) == "" || strings.TrimSpace(cardID) == "" {
		return CompletionCardDisposition{}, fmt.Errorf("objective id and card id are required")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "operator"
	}
	var out CompletionCardDisposition
	err := db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		obj, err := db.GetObjective(tx, objectiveID)
		if err != nil {
			return err
		}
		card, err := db.GetCard(tx, cardID)
		if err != nil {
			return err
		}
		if card.Objective != obj.ID {
			return fmt.Errorf("card %s belongs to objective %s, not %s", card.ID, card.Objective, obj.ID)
		}
		if action == "waive" || action == "exclude" {
			if card.Status != model.CardFailed && card.Status != model.CardCanceled {
				return fmt.Errorf("cannot %s card %s in status %s (must be failed or canceled)", action, card.ID, card.Status)
			}
		}
		attempts, err := db.ListAttempts(tx, card.ID)
		if err != nil {
			return err
		}
		out = CompletionCardDisposition{
			Version:        1,
			DecisionID:     randomHexID("disp-"),
			ObjectiveID:    obj.ID,
			CardID:         card.ID,
			Action:         action,
			ExpectedStatus: string(card.Status),
			AttemptID:      latestAttemptID(attempts),
			CardDigest:     cardDefinitionDigest(card),
			Reason:         strings.TrimSpace(reason),
			Actor:          strings.TrimSpace(actor),
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return db.AppendEvent(tx, &model.Event{
			Entity: "objective:" + obj.ID,
			Type:   EventObjectiveCompletionCardDisposition,
			Data:   raw,
			TS:     clockFrom(tx),
		})
	})
	return out, err
}

func completionScopeDigest(s *snap, integrationRef, scratch string, activeDisps map[string]CompletionCardDisposition, projCfg ProjectCompletionConfig) string {
	type nodeScope struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	type cardScope struct {
		ID        string   `json:"id"`
		Status    string   `json:"status"`
		Deps      []string `json:"deps"`
		AttemptID string   `json:"attempt_id"`
		Digest    string   `json:"digest"`
	}
	type dispScope struct {
		CardID     string `json:"card_id"`
		DecisionID string `json:"decision_id"`
		Action     string `json:"action"`
	}
	nodes := make([]nodeScope, 0, len(s.nodes))
	for _, n := range s.nodes {
		nodes = append(nodes, nodeScope{ID: n.ID, Status: string(n.Status)})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })

	cards := make([]cardScope, 0, len(s.cards))
	for _, c := range s.cards {
		deps := slices.Clone(c.Deps)
		if deps == nil {
			deps = []string{}
		}
		sort.Strings(deps)
		cards = append(cards, cardScope{
			ID:        c.ID,
			Status:    string(c.Status),
			Deps:      deps,
			AttemptID: latestAttemptID(s.attempts[c.ID]),
			Digest:    cardDefinitionDigest(c),
		})
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].ID < cards[j].ID })

	disps := make([]dispScope, 0, len(activeDisps))
	for _, d := range activeDisps {
		disps = append(disps, dispScope{CardID: d.CardID, DecisionID: d.DecisionID, Action: d.Action})
	}
	sort.Slice(disps, func(i, j int) bool { return disps[i].CardID < disps[j].CardID })

	raw, _ := json.Marshal(struct {
		Version          string      `json:"version"`
		ObjectiveID      string      `json:"objective_id"`
		ProjectID        string      `json:"project_id"`
		Mode             string      `json:"mode"`
		RepoPath         string      `json:"repo_path"`
		IntegrationRef   string      `json:"integration_ref"`
		IntegrationMode  string      `json:"integration_mode"`
		PrimaryBranch    string      `json:"primary_branch"`
		AcceptanceDigest string      `json:"acceptance_digest"`
		EnvDigest        string      `json:"env_digest"`
		Nodes            []nodeScope `json:"nodes"`
		Cards            []cardScope `json:"cards"`
		Dispositions     []dispScope `json:"dispositions"`
	}{
		Version:          "cardex-completion-scope-v1",
		ObjectiveID:      s.obj.ID,
		ProjectID:        s.obj.Project,
		Mode:             string(s.obj.Mode),
		RepoPath:         s.project.RepoPath,
		IntegrationRef:   integrationRef,
		IntegrationMode:  projCfg.Integration,
		PrimaryBranch:    projCfg.PrimaryBranch,
		AcceptanceDigest: acceptanceContractDigest(s.obj.Acceptance),
		EnvDigest:        acceptanceEnvDigest(scratch),
		Nodes:            nodes,
		Cards:            cards,
		Dispositions:     disps,
	})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (st *step) completionCardDecision(card model.Card, disps map[string]CompletionCardDisposition) (eligible, excluded bool, err error) {
	// The weekly ranking card stays on the active objective until it can run.
	// It is not that objective's unfinished work.
	if card.Kind == model.KindRanking && strings.HasPrefix(card.ID, "sch-ranking-") {
		return true, true, nil
	}
	if completionSucceeded(card.Status) {
		return true, false, nil
	}
	if card.Status == model.CardFailed || card.Status == model.CardCanceled {
		if d, ok := disps[card.ID]; ok && (d.Action == "waive" || d.Action == "exclude") {
			return true, d.Action == "exclude", nil
		}
		return false, false, nil
	}
	optional, err := st.optionalHeldComparison(card)
	if err != nil || !optional {
		return false, false, err
	}
	return true, true, nil
}

func (st *step) anyUnfinished() (bool, []string, error) {
	disps := st.snap.activeCompletionDispositions()
	var exempted []string
	for _, card := range st.snap.cards {
		if card.Kind == model.KindRanking && strings.HasPrefix(card.ID, "sch-ranking-") {
			continue
		}
		eligible, excluded, err := st.completionCardDecision(card, disps)
		if err != nil || !eligible {
			return true, nil, err
		}
		if excluded && !card.StrictComparison() {
			continue
		}
		if excluded {
			exempted = append(exempted, card.ID)
		}
	}
	return false, exempted, nil
}

func (st *step) pending(kind model.QuestionKind, scope string) bool {
	for _, question := range st.snap.questions {
		if question.Objective == st.snap.obj.ID && question.Kind == kind && question.Scope == scope && question.Answer == "" {
			return true
		}
	}
	return false
}

func (st *step) mergeIfApproved() error {
	approval, gated, accepted := st.snap.doneApproval()
	if !accepted {
		return nil
	}
	if gated {
		if !st.completionReserved || st.snap.obj.Status != model.ObjectiveDoneCandidate || st.snap.comparisonMergeUnknown() {
			return nil
		}
		return st.prepareAcceptedComparison(approval)
	}
	// An ordinary approval opened before a strict comparison was present
	// does not exempt that comparison or waive its durable custody checks.
	for _, card := range st.snap.cards {
		if card.StrictComparison() && !completionTerminalCard(card.Status) {
			return nil
		}
	}
	safe, err := st.comparisonCardsSafe(comparisonExemption{})
	if err != nil || !safe {
		return err
	}
	if st.snap.project.RepoPath == "" || st.snap.obj.IntegrationBranch == "" {
		return fmt.Errorf("done merge requires a project repo and an integration branch")
	}
	if err := mergeLocal(st.ctx, st.snap.project.RepoPath, st.snap.obj.IntegrationBranch); err != nil {
		return err
	}
	return st.finishObjectiveMerge()
}

func completionSucceeded(status model.CardStatus) bool {
	return status == model.CardMerged || status == model.CardDone
}

func completionTerminalCard(status model.CardStatus) bool {
	return completionSucceeded(status)
}

func (st *step) finishObjectiveMerge() error {
	st.snap.obj.Status = model.ObjectiveDone
	if err := st.saveObjective(); err != nil {
		return err
	}
	receipt := map[string]string{"branch": st.snap.obj.IntegrationBranch, "repo": st.snap.project.RepoPath}
	return st.event("objective:"+st.snap.obj.ID, EventObjectiveMergedLocal, receipt)
}

func resolvePrimaryRef(ctx context.Context, repo, configured string) (string, error) {
	name := strings.TrimSpace(configured)
	if name != "" {
		ref := name
		if !strings.HasPrefix(ref, "refs/heads/") {
			ref = "refs/heads/" + ref
		}
		if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", ref); err != nil {
			return "", fmt.Errorf("primary branch %s not found: %w", ref, err)
		}
		return ref, nil
	}
	main, err := mainBranch(ctx, repo)
	if err != nil {
		return "", err
	}
	return "refs/heads/" + main, nil
}

func primaryBranchCheckedOut(ctx context.Context, repo, primaryRef string) (bool, error) {
	out, err := acceptGit(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	want := "branch " + primaryRef
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == want {
			return true, nil
		}
	}
	return false, nil
}

func isGitAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	cmd := exactAcceptanceGit(proc.WithExactGitObjects(ctx), repo, "merge-base", "--is-ancestor", ancestor, descendant)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func updateRefCAS(ctx context.Context, repo, ref, newOID, oldOID string) error {
	out, err := git(ctx, repo, "update-ref", ref, newOID, oldOID)
	if err != nil {
		return fmt.Errorf("git update-ref %s %s %s failed: %s: %w", ref, newOID, oldOID, strings.TrimSpace(out), err)
	}
	return nil
}

func verifyOrdinaryCandidateReady(ctx context.Context, db *store.Store, home string, cfg Config, projCfg ProjectCompletionConfig, s *snap, cand CompletionCandidate, now time.Time) error {
	if s.obj.Status != model.ObjectiveDoneCandidate {
		return fmt.Errorf("objective %s is %s (must be done_candidate)", s.obj.ID, s.obj.Status)
	}
	if _, marked := s.comparisonCompletionReceipt(); marked {
		return fmt.Errorf("objective %s is in comparison completion mode and cannot be manually confirmed via ordinary integration", s.obj.ID)
	}
	approvedQ := false
	for _, q := range s.questions {
		if q.ID == cand.QuestionID && q.Kind == model.QuestionDone && q.Objective == s.obj.ID && approved(q.Answer) {
			approvedQ = true
			break
		}
	}
	if !approvedQ {
		return fmt.Errorf("objective %s question %s is not approved", s.obj.ID, cand.QuestionID)
	}
	st := &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: now}
	if !st.allFrozen() {
		return fmt.Errorf("objective %s nodes are not all frozen", s.obj.ID)
	}
	unfinished, excluded, err := st.anyUnfinished()
	if err != nil {
		return err
	}
	if unfinished || len(excluded) != 0 {
		return fmt.Errorf("objective %s has unfinished or unwaived cards", s.obj.ID)
	}
	safe, err := st.comparisonCardsSafe(comparisonExemption{})
	if err != nil {
		return err
	}
	if !safe {
		return fmt.Errorf("objective %s has unsafe comparison cards", s.obj.ID)
	}
	curRef := model.ComparisonIntegrationRef(s.obj.IntegrationBranch)
	if cand.IntegrationRef != "" && curRef != cand.IntegrationRef {
		return fmt.Errorf("objective %s integration ref changed from %s to %s since candidate %s was created", s.obj.ID, cand.IntegrationRef, curRef, cand.CandidateID)
	}
	scratch := st.acceptanceScratch()
	curScope := completionScopeDigest(s, curRef, scratch, s.activeCompletionDispositions(), projCfg)
	if curScope != cand.ScopeDigest {
		return fmt.Errorf("objective %s scope digest changed since candidate %s was created", s.obj.ID, cand.CandidateID)
	}
	return nil
}

// ConfirmManualObjectiveIntegration verifies that the approved candidate SHA is an
// ancestor of the current primary branch SHA (D-16) and atomically marks the objective
// done with a merged_local receipt.
func ConfirmManualObjectiveIntegration(ctx context.Context, db *store.Store, home, objectiveID, candidateID, actor string) (map[string]any, error) {
	if strings.TrimSpace(os.Getenv(proc.ManagedExecutorEnv)) != "" || strings.EqualFold(strings.TrimSpace(actor), "managed_executor") {
		return nil, fmt.Errorf("managed executors cannot confirm manual objective integration")
	}
	if strings.TrimSpace(objectiveID) == "" {
		return nil, fmt.Errorf("objective id required")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "operator"
	}
	now := clockFrom(ctx).UTC()
	cfg := LoadConfig(home)
	s, err := loadSnap(ctx, db, objectiveID)
	if err != nil {
		return nil, err
	}
	cand, ok := s.latestCompletionCandidate()
	if !ok {
		return nil, fmt.Errorf("objective %s has no completion candidate event to confirm", s.obj.ID)
	}
	if candidateID != "" && cand.CandidateID != candidateID {
		return nil, fmt.Errorf("candidate %s does not match latest candidate %s", candidateID, cand.CandidateID)
	}
	projCfg := cfg.ObjectiveCompletionFor(s.obj.Project)
	if err := verifyOrdinaryCandidateReady(ctx, db, home, cfg, projCfg, s, cand, now); err != nil {
		return nil, err
	}
	if s.project.RepoPath == "" {
		return nil, fmt.Errorf("objective %s project has no repo_path", s.obj.ID)
	}
	exactCtx := proc.WithExactGitObjects(ctx)
	primaryRef := cand.PrimaryRef
	if primaryRef == "" {
		primaryRef, err = resolvePrimaryRef(exactCtx, s.project.RepoPath, projCfg.PrimaryBranch)
		if err != nil {
			return nil, err
		}
	}
	primaryOut, err := acceptGit(exactCtx, s.project.RepoPath, "rev-parse", "--verify", "--quiet", primaryRef)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve primary ref %s: %w", primaryRef, err)
	}
	currentPrimarySHA := strings.TrimSpace(primaryOut)
	anc, err := isGitAncestor(exactCtx, s.project.RepoPath, cand.IntegrationSHA, currentPrimarySHA)
	if err != nil {
		return nil, fmt.Errorf("failed to verify ancestry: %w", err)
	}
	if !anc {
		return nil, fmt.Errorf("approved SHA %s is not an ancestor of %s (%s)", cand.IntegrationSHA, primaryRef, currentPrimarySHA)
	}
	opID := randomHexID("manual-")
	receipt := map[string]any{
		"branch":          s.obj.IntegrationBranch,
		"repo":            s.project.RepoPath,
		"candidate_id":    cand.CandidateID,
		"operation_id":    opID,
		"integration_sha": cand.IntegrationSHA,
		"primary_ref":     primaryRef,
		"primary_sha":     currentPrimarySHA,
		"manual":          true,
		"actor":           actor,
	}
	err = db.WithTopLevelWriteTx(ctx, func(tx context.Context) error {
		fresh, err := loadSnap(tx, db, objectiveID)
		if err != nil {
			return err
		}
		latest, ok := fresh.latestCompletionCandidate()
		if !ok || latest.CandidateID != cand.CandidateID {
			return fmt.Errorf("objective %s candidate changed during confirmation", fresh.obj.ID)
		}
		freshCfg := LoadConfig(home)
		freshProjCfg := freshCfg.ObjectiveCompletionFor(fresh.obj.Project)
		if err := verifyOrdinaryCandidateReady(tx, db, home, freshCfg, freshProjCfg, fresh, latest, now); err != nil {
			return err
		}
		fresh.obj.Status = model.ObjectiveDone
		if err := db.UpdateObjective(tx, &fresh.obj); err != nil {
			return err
		}
		raw, err := json.Marshal(receipt)
		if err != nil {
			return err
		}
		return db.AppendEvent(tx, &model.Event{
			Entity: "objective:" + fresh.obj.ID,
			Type:   EventObjectiveMergedLocal,
			Data:   raw,
			TS:     clockFrom(tx),
		})
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

func approved(answer string) bool { return model.ComparisonApproved(answer) }

func acceptancePasses(ctx context.Context, repo, branch string, commands []string, scratchRoot string) (bool, error) {
	if len(commands) == 0 {
		return true, nil
	}
	if repo == "" || branch == "" {
		return false, nil
	}
	gitCtx := proc.WithExactGitObjects(ctx)
	if _, err := acceptGit(gitCtx, repo, "rev-parse", "--verify", "--quiet", branch); err != nil {
		return false, nil
	}
	var parent string
	var cleanup func() error
	env := os.Environ()
	if strings.TrimSpace(scratchRoot) == "" {
		var err error
		parent, err = os.MkdirTemp("", "cardex-accept-")
		if err != nil {
			return false, err
		}
		cleanup = func() error { return os.RemoveAll(parent) }
	} else {
		dir, clean, err := roots.PrepareAttemptScratch(scratchRoot, "accept")
		if err != nil {
			return false, err
		}
		parent = dir
		cleanup = clean
		env = roots.ApplyTempEnv(env, dir)
	}
	defer cleanup()
	dir := filepath.Join(parent, "wt")
	if _, err := acceptGit(gitCtx, repo, "worktree", "add", "--detach", dir, branch); err != nil {
		return false, err
	}
	defer acceptGit(context.WithoutCancel(gitCtx), repo, "worktree", "remove", "--force", dir)
	for _, command := range commands {
		cmd := proc.Shell(ctx, command)
		cmd.Dir = dir
		cmdEnv := proc.AcceptanceEnv(proc.CompatibleChildEnv(ctx, env))
		if proc.ExactGitObjects(ctx) {
			// Re-apply exact Git object isolation after AcceptanceEnv strips ambient GIT_*.
			cmdEnv = append(proc.GitObjectScopeEnv(cmdEnv), "GIT_CONFIG_NOSYSTEM=1")
		}
		cmd.Env = append(cmdEnv, "GIT_TERMINAL_PROMPT=0")
		prepareAcceptanceCmdGroup(cmd)
		if err := host.RunAcceptanceCommand(cmd, nil); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
	}
	return true, nil
}

func mergeLocal(ctx context.Context, repo, integration string) error {
	main, err := mainBranch(ctx, repo)
	if err != nil {
		return err
	}
	if _, err := git(ctx, repo, "checkout", main); err != nil {
		return err
	}
	if _, err := git(ctx, repo, "merge", "--no-edit", integration); err != nil {
		return err
	}
	return nil
}

func mainBranch(ctx context.Context, repo string) (string, error) {
	for _, name := range []string{"main", "master"} {
		if _, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("project %s has no main branch", repo)
}

// devCandidateReviewed resolves the recorded checkout and the candidate tip.
// A mutable worktree HEAD cannot establish what an attempt started from.
func (st *step) devCandidateReviewed(parent model.Card, attempt model.Attempt) (reviewed, candidate string) {
	repo := strings.TrimSpace(st.snap.project.RepoPath)
	obj := strings.TrimSpace(parent.Objective)
	if obj == "" {
		obj = st.snap.obj.ID
	}
	if repo == "" || obj == "" || parent.ID == "" {
		return "", ""
	}
	candidate = store.CandidateHead(st.ctx, repo, obj, parent.ID)
	if base := strings.TrimSpace(attempt.BaseCommit); base != "" {
		reviewed = st.resolveRepoCommit(base)
	}
	return reviewed, candidate
}

func (st *step) resolveRepoCommit(rev string) string {
	return resolveRepoCommitIn(st.ctx, strings.TrimSpace(st.snap.project.RepoPath), rev)
}

func resolveRepoCommitIn(ctx context.Context, repo, rev string) string {
	repo = strings.TrimSpace(repo)
	rev = strings.TrimSpace(rev)
	if repo == "" || rev == "" {
		return ""
	}
	out, err := git(ctx, repo, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func git(ctx context.Context, repo string, args ...string) (string, error) {
	return gitWith(ctx, repo, gitEnv(), args...)
}

// acceptGit runs the git commands that prepare an acceptance worktree.
// Those must not follow serve's GIT_EXEC_PATH, template, or config.
func acceptGit(ctx context.Context, repo string, args ...string) (string, error) {
	if !proc.ExactGitObjects(ctx) {
		return gitWith(ctx, repo, acceptGitEnv(), args...)
	}
	out, err := exactAcceptanceGit(ctx, repo, args...).Output()
	return string(out), err
}

func exactAcceptanceGit(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := proc.Git(ctx, acceptGitEnv(), append([]string{"-C", dir, "--no-replace-objects", "--no-optional-locks",
		"-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = exactAcceptanceGitEnv(cmd.Env)
	return cmd
}

func exactAcceptanceGitEnv(base []string) []string {
	// Apply these fixed settings after both the env and credential scrubs.
	return append(proc.GitObjectScopeEnv(base), "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_CONFIG_COUNT=5",
		"GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0="+os.DevNull,
		"GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=core.attributesFile", "GIT_CONFIG_VALUE_2="+os.DevNull,
		"GIT_CONFIG_KEY_3=core.autocrlf", "GIT_CONFIG_VALUE_3=false",
		"GIT_CONFIG_KEY_4=core.eol", "GIT_CONFIG_VALUE_4=lf")
}

func gitWith(ctx context.Context, repo string, env []string, args ...string) (string, error) {
	cmd := proc.Git(ctx, env, append([]string{
		"-C", repo,
		"-c", "user.name=cardex",
		"-c", "user.email=cardex@cardex.invalid",
		"-c", "commit.gpgsign=false",
	}, args...)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gitEnv is the local-merge environment. It drops repository pointers so
// checkout and merge use the project passed to git -C, and it keeps
// GIT_CONFIG_GLOBAL (and the rest of the user's git config) so a configured
// hooks path still runs. Acceptance worktrees use acceptGitEnv instead.
func gitEnv() []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+3)
	for _, env := range base {
		if strings.HasPrefix(env, "GIT_DIR=") || strings.HasPrefix(env, "GIT_WORK_TREE=") || strings.HasPrefix(env, "GIT_INDEX_FILE=") {
			continue
		}
		out = append(out, env)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "GIT_PAGER=cat")
}

// acceptGitEnv is the acceptance environment plus the git settings Cardex
// itself needs. AcceptanceEnv drops GIT_DIR, GIT_EXEC_PATH, GIT_TEMPLATE_DIR,
// GIT_CONFIG_GLOBAL, and the rest of GIT_*.
func acceptGitEnv() []string {
	return append(proc.AcceptanceEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "GIT_PAGER=cat")
}

// noOutputDetail names each no-output attempt on the card, with its channel,
// model, error class and excerpt, so the question shows the cause instead of
// one generic line.
func noOutputDetail(attempts []model.Attempt, cur model.Attempt) string {
	var b strings.Builder
	b.WriteString(noOutputQuestion)
	seen := map[string]bool{}
	list := append([]model.Attempt{}, attempts...)
	list = append(list, cur)
	for _, a := range list {
		if seen[a.ID] || (a.ID != cur.ID && a.Outcome != model.OutcomeNoOutput) {
			continue
		}
		if a.Index > cur.Index {
			continue
		}
		seen[a.ID] = true
		class := string(a.ErrorClass)
		if class == "" {
			class = "unclassified"
		}
		fmt.Fprintf(&b, "\n- attempt %s on %s/%s: %s", a.ID, a.Route.Channel, a.Route.Model, class)
		exSrc := a.ErrorExcerpt
		if diag := runner.LastErrorDiagnostic([]byte(exSrc)); diag != "" {
			exSrc = diag
		}
		if ex := oneLine(exSrc, 200); ex != "" {
			b.WriteString(": " + ex)
		}
	}
	return b.String()
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// noOtherChannelText keeps the "no other channel is available" prefix the board
// reads, and after an auth failure names the channel and how to sign it in.
func noOtherChannelText(attempt model.Attempt, channels []model.Channel) string {
	const base = "no other channel is available"
	if attempt.Outcome != model.OutcomeAuthFailed || attempt.Route.Channel == "" {
		return base
	}
	id := attempt.Route.Channel
	login := "its CLI's login"
	for _, ch := range channels {
		if ch.ID == id {
			if cmd := model.LoginCommand(ch.Runner); cmd != "" {
				login = cmd
			}
			break
		}
	}
	return base + " (channel " + id + " is not signed in: run " + login + ", then cardex channel set -id " + id + " -health ok, then answer approve to retry)"
}
