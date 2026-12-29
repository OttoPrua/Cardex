package sched

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

const (
	eventPinReleased        = "pin_released"
	eventLaunchRouteDropped = "launch_route_dropped"
	pinReasonMissing        = "missing"
)

// pinRelease is one explicit channel or model dropped for this request only.
// The objective row is never written. Channel and Model are the original pin.
type pinRelease struct {
	released       bool
	reason         string
	channel        string
	model          string
	failoverOrigin string
}

type reviewRoutingKey struct{}

func (r *Runner) withReviewRouting(ctx context.Context, db *store.Store, card model.Card) (context.Context, error) {
	if card.Kind != model.KindReview || ctx.Value(reviewRoutingKey{}) != nil {
		return ctx, nil
	}
	policy, err := loop.LoadConfig(r.Home).ReviewModelSelection.Routing(ctx, db, r.Home, card)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, reviewRoutingKey{}, policy), nil
}

func reviewRequest(ctx context.Context, req route.Request) route.Request {
	req.ReviewRouting, _ = ctx.Value(reviewRoutingKey{}).(route.ReviewRouting)
	return req
}

// resolveLaunchRoute reuses the route recorded on the latest launch_failed
// event since the last successful start when the effective spec is not an
// explicit channel. Card channel or model is that spec; otherwise the
// objective is. A card model therefore keeps the saved route when the
// objective names a channel. An explicit card channel, or an objective
// channel when the card specifies neither, still selects normally. A missing
// channel, or health other than ok, falls back once and records why. A saved
// channel at its concurrency limit, or outside this call's candidate set,
// waits: no attempt, no fallback, and no drop.
func (r *Runner) resolveLaunchRoute(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas, classified model.Tier) (model.Route, model.RouteReason, pinRelease, bool, error) {
	if card.StrictComparison() {
		req := attachAttemptIndex(ctx, db, card.ID, launchRequest(card, obj, channels, pos, inUse, quotas, classified, r.now()))
		req, bindErr := r.bindLaunchSpeed(ctx, db, req)
		if bindErr != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, bindErr
		}
		rt, reason, err := route.Select(ctx, req)
		if errors.Is(err, route.ErrStrictComparisonUnavailable) {
			card.Status = model.CardNeedsInput
			card.WaitReason = "strict comparison target is unavailable; no route substitution was attempted"
			err = db.UpdateCard(ctx, &card)
			return model.Route{}, reason, pinRelease{}, err == nil, err
		}
		return rt, reason, pinRelease{}, false, err
	}
	ctx, err := r.withReviewRouting(ctx, db, card)
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	if len(route.ExplicitCompatibleHold(launchRequest(card, obj, channels, pos, inUse, quotas, classified, r.now()))) != 0 {
		return model.Route{}, model.RouteReason{}, pinRelease{}, true, r.holdExplicitCompatibleCard(ctx, db, card, obj, card)
	}
	if _, _, _, held := loop.ReviewHold(card); held {
		return r.chooseHeldReviewRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	req, err := r.retryRequest(ctx, db, launchRequest(card, obj, channels, pos, inUse, quotas, classified, r.now()))
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	channel, modelName := route.EffectivePin(req)
	if card.Channel == "" && card.Model == "" {
		obj.Channel, obj.Model = channel, modelName
		req.Objective = obj
	}
	if channel == "" && !profileSelectsRetry(req) {
		saved, ok, err := savedLaunchRoute(ctx, db, req)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		if ok {
			return r.reuseSavedRoute(ctx, db, card, obj, saved, channels, pos, inUse, quotas, classified)
		}
	}
	return r.choosePreparedRoute(ctx, db, card, obj, req)
}

// Without an active preference, an automatic saved review must qualify
// for its kind and tier on its own. Explicit pins keep their retry rules.
func savedReviewNeedsSelection(req route.Request, saved model.Route) bool {
	if req.Card.Kind != model.KindReview {
		return false
	}
	channel, name := route.EffectivePin(req)
	return channel == "" && name == "" && !loop.ReviewRouteFloorMet(req,
		saved.Channel, saved.Model, effectiveRequestTier(req.Card, req.Classified))
}

// Resolve the same concrete model and eligibility in simulation and launch.
func savedRouteTarget(req route.Request, ch model.Channel, saved model.Route) (model.Route, bool) {
	rt := saved
	if rt.Model == "" {
		rt.Model = req.Card.Model
	}
	if rt.Model == "" && len(ch.Models) > 0 {
		rt.Model = pinnedAutomaticModel([]model.Channel{ch}, ch.ID, "", req.SubscriptionPolicy)
		if rt.Model == "" {
			return model.Route{}, false
		}
	}
	if ch.HealthBlocksRoute(rt.Model, req.HealthProbeEligible) {
		return model.Route{}, false
	}
	if req.SubscriptionPolicy.ManualOnly(route.SubscriptionModelName(rt.Model, rt.Channel)) &&
		!(req.Card.ManualModel != "" && req.Card.Model == rt.Model) {
		return model.Route{}, false
	}
	if savedReviewNeedsSelection(req, rt) || !route.PinnedRequirementsMet(req, rt.Model) {
		return model.Route{}, false
	}
	if route.ReviewAuthorConflict(req, ch, rt.Model) != "" {
		_, pinModel := route.EffectivePin(req)
		if req.ReviewRouting.Mode == route.RequireDifferent || len(req.ReviewRouting.ExcludeFamilies) > 0 || req.ReviewRouting.AuthorModel != "" && pinModel == "" {
			return model.Route{}, false
		}
	}
	if strings.TrimSpace(req.RequestedSpeed) != "" {
		if req.SpeedSupported == nil || !req.SpeedSupported(ch, req.RequestedSpeed) {
			return model.Route{}, false
		}
		rt.Speed = req.RequestedSpeed
	} else {
		rt.Speed = ""
	}
	return rt, true
}

// TierNone requires reselection. A managed retry must establish its actual
// tier before it can be checked against tier-specific limits.
func savedRouteTier(ctx context.Context, db *store.Store, req route.Request, ch model.Channel, rt model.Route, policy *route.SubscriptionPolicy) (tier model.Tier, pinned, balanceRequired bool) {
	pinChannel, pinModel := route.EffectivePin(req)
	pinned = pinModel != "" && routeMatchesPin(rt, pinChannel, pinModel)
	balanceRequired = balanceAdmissionOn(policy) && !balanceManualPin(ctx, db, req.Card, rt, pinned)
	if req.Card.Kind == model.KindReview || !pinned || balanceRequired {
		actual := automaticCandidateTier(ctx, req, ch, rt)
		if req.Card.Kind == model.KindReview && actual == model.TierNone {
			// A retained review can be more than one tier above its request.
			actual = positionedPinTier(req, rt.Model)
		}
		if actual != model.TierNone || balanceRequired && policy.BalancePoolID(ch, rt.Model) != "" &&
			(len(policy.Balance.EligibleKinds) == 0 || slices.Contains(policy.Balance.EligibleKinds, string(req.Card.Kind))) {
			return actual, pinned, balanceRequired
		}
	}
	return effectiveRequestTier(req.Card, req.Classified), pinned, balanceRequired
}

func (r *Runner) reuseSavedRoute(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, saved model.Route, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas, classified model.Tier) (model.Route, model.RouteReason, pinRelease, bool, error) {
	req, err := r.retryRequest(ctx, db, launchRequest(card, obj, channels, pos, inUse, quotas, classified, r.now()))
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	// Revalidate an automatic retry through all current filters. A matching
	// preference still wins if admitted. Explicit pins keep their retry path.
	if profileSelectsRetry(req) || req.AvoidChannels[saved.Channel] {
		return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	if r != nil && !r.balanceOccReady && db != nil {
		if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
	}
	configured, err := db.ListChannels(ctx)
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	ch, found := channelByID(configured, saved.Channel)
	if found && ch.CompatibleRuntimeHeld() {
		if req.Card.Channel != "" || req.Objective.Channel != "" {
			return model.Route{}, model.RouteReason{}, pinRelease{}, true, r.holdCompatibleCard(ctx, db, card, obj, func(tx context.Context) (bool, error) {
				current, ok, err := savedLaunchRoute(tx, db, req)
				if err != nil || !ok || current != saved {
					return false, err
				}
				return heldCompatibleChannel(tx, db, saved.Channel)
			})
		}
		// Do not allow a stale automatic launch-failure receipt to displace
		// current eligible routes, but also never change an explicit API pin.
		return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	if !found || ch.HealthBlocksRoute(saved.Model, req.HealthProbeEligible) {
		why := pinReasonMissing
		health := ""
		if found {
			why = route.ReasonHealth
			health = string(ch.Health)
		}
		if werr := r.writeRouteDropped(ctx, db, card.ID, saved, why, health); werr != nil {
			fmt.Fprintf(os.Stderr, "launch route dropped card=%s channel=%s reason=%s write=%v\n", card.ID, saved.Channel, why, werr)
		}
		return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	if _, inSet := channelByID(channels, saved.Channel); !inSet {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, route.ErrPinnedUnavailable
	}
	req.SubscriptionPolicy = r.poolPolicy(ctx, channels)
	rt, usable := savedRouteTarget(req, ch, saved)
	if !usable {
		return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	if req.SubscriptionPolicy.PoolBlocked(rt.Channel, rt.Model) {
		chosen, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
		reason.Filtered = append(reason.Filtered, poolRefusal(rt.Channel, rt.Model).Filtered...)
		if errors.Is(err, route.ErrNoCandidate) {
			err = subscriptionRefusal(reason, card, classified)
		}
		return chosen, reason, rel, settled, err
	}
	if ch.Concurrency > 0 && inUse[saved.Channel] >= ch.Concurrency {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, route.ErrPinnedUnavailable
	}
	manualModelPin := card.ManualModel != "" && card.Model == rt.Model && !card.StrictComparison()
	if !manualModelPin || req.HealthProbeEligible[routeIdentity(rt)] {
		if why := route.CandidateQuotaRefusal(ctx, req, ch, rt.Model); why != "" {
			chosen, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: rt.Channel, Model: rt.Model, Reason: why})
			if errors.Is(err, route.ErrNoCandidate) {
				if blocked := subscriptionRefusal(reason, card, classified); blocked != nil {
					err = blocked
				}
			}
			return chosen, reason, rel, settled, err
		}
	}
	balancePolicy, _, err := r.strictBudgetBalanceBypass(ctx, db, card, req.SubscriptionPolicy)
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	tier, pinned, balanceRequired := savedRouteTier(ctx, db, req, ch, rt, balancePolicy)
	if tier == model.TierNone {
		return r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
	}
	if balanceRequired && balanceCardEligible(balancePolicy, card, tier) {
		if why := balanceCandidateRefusal(balancePolicy, ch, rt.Model, tier, r.now()); why != "" {
			chosen, reason, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, inUse, quotas, classified)
			refused := model.FilteredCandidate{Channel: rt.Channel, Model: rt.Model, Reason: why}
			if !slices.Contains(reason.Filtered, refused) {
				reason.Filtered = append(reason.Filtered, refused)
			}
			if errors.Is(err, route.ErrNoCandidate) {
				if blocked := balanceRefusal(reason, card, classified); blocked != nil {
					err = blocked
				}
			}
			return chosen, reason, rel, settled, err
		}
	}
	profile := req.Profile.Record(card.Kind, req.Now)
	if profile != nil && profile.FallbackReason == "" {
		profile.FallbackReason = "explicit_pin"
	}
	reason := model.RouteReason{
		Profile:     profile,
		PinSelected: &pinned,
		Candidates: []model.RouteCandidate{{
			Channel: rt.Channel, Model: rt.Model, Family: ch.Family, Tier: tier,
		}},
		Filtered: []model.FilteredCandidate{},
		Scores:   []model.RouteScore{{Channel: rt.Channel, Model: rt.Model}},
	}
	if strings.TrimSpace(rt.Speed) != "" {
		reason.Dispatch = &model.RouteDispatch{Speed: rt.Speed, SpeedSource: req.SpeedSource}
	}
	return rt, reason, pinRelease{}, false, nil
}

// sameLaunchRoute matches a launch_failed receipt to its attempt. Older
// receipts omitted speed; an empty event speed still names that attempt.
func sameLaunchRoute(attempt, found model.Route) bool {
	if attempt.Channel != found.Channel || attempt.Model != found.Model {
		return false
	}
	return found.Speed == "" || attempt.Speed == "" || attempt.Speed == found.Speed
}

func (r *Runner) holdExplicitCompatibleCard(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, probe model.Card) error {
	return r.holdCompatibleCard(ctx, db, card, obj, func(tx context.Context) (bool, error) {
		configured, err := db.ListChannels(tx)
		if err != nil {
			return false, err
		}
		return len(route.ExplicitCompatibleHold(route.Request{Card: probe, Objective: obj, Channels: configured})) != 0, nil
	})
}

func heldCompatibleChannel(ctx context.Context, db *store.Store, id string) (bool, error) {
	ch, err := db.GetChannel(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && ch.CompatibleRuntimeHeld(), err
}

// An unreserved dispatch observation cannot rewrite operator changes. This
// applies equally to strict and legacy cards, and re-proves the route under
// the same writer lock rather than holding based on a stale in-memory pin.
func (r *Runner) holdCompatibleCard(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, routeStillHeld func(context.Context) (bool, error)) error {
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		current, err := db.GetCard(tx, card.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !reflect.DeepEqual(current, card) || !canDispatch(current) {
			return err
		}
		objective, err := db.GetObjective(tx, current.Objective)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || !reflect.DeepEqual(objective, obj) ||
			(objective.Status != model.ObjectiveActive && objective.Status != model.ObjectiveDoneCandidate) {
			return err
		}
		attempts, err := db.ListAttempts(tx, current.ID)
		if err != nil {
			return err
		}
		for _, attempt := range attempts {
			if attemptOpen(attempt) {
				return nil
			}
		}
		stillHeld, err := routeStillHeld(tx)
		if err != nil || !stillHeld {
			return err
		}
		return db.MarkCompatibleCardHeld(tx, current)
	})
}

func channelByID(channels []model.Channel, id string) (model.Channel, bool) {
	for i := range channels {
		if channels[i].ID == id {
			return channels[i], true
		}
	}
	return model.Channel{}, false
}

// savedLaunchRoute is the latest launch_failed route since the last start
// that got past launch. An event with no channel does not count.
func savedLaunchRoute(ctx context.Context, db *store.Store, req route.Request) (model.Route, bool, error) {
	cardID := req.Card.ID
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return model.Route{}, false, err
	}
	var success time.Time
	for _, attempt := range attempts {
		if attempt.Outcome == model.OutcomeLaunchFailed {
			continue
		}
		if attempt.PID > 0 || attempt.Outcome != "" {
			if success.IsZero() || attempt.StartedAt.After(success) {
				success = attempt.StartedAt
			}
		}
	}
	events, err := db.ListEvents(ctx, "card:"+cardID)
	if err != nil {
		return model.Route{}, false, err
	}
	type failure struct {
		model.Route
		Attempt string `json:"attempt"`
		Step    string `json:"step"`
	}
	var found failure
	for _, ev := range events {
		if ev.Type != model.EventLaunchFailed {
			continue
		}
		if !success.IsZero() && !ev.TS.After(success) {
			continue
		}
		var payload failure
		if json.Unmarshal(ev.Data, &payload) != nil || payload.Channel == "" {
			continue
		}
		found = payload
	}
	if found.Channel == "" || req.AvoidChannels[found.Channel] {
		return model.Route{}, false, nil
	}
	// A failed profile launch may have bypassed normal positioning. Match
	// the event to its own attempt, never an older failure on the same route.
	// Worktree preparation can fail before there is an attempt to consult.
	recheck := found.Attempt == "" && found.Step != ""
	for _, a := range attempts {
		if a.ID != found.Attempt || a.Outcome != model.OutcomeLaunchFailed || !sameLaunchRoute(a.Route, found.Route) {
			continue
		}
		if found.Speed == "" {
			found.Speed = a.Route.Speed
		}
		recheck = a.RouteReason.Profile != nil && a.RouteReason.Profile.Applied
		break
	}
	if recheck && retryNeedsSelection(ctx, req, found.Route) {
		return model.Route{}, false, nil
	}
	return found.Route, true, nil
}

func (r *Runner) writeRouteDropped(ctx context.Context, db *store.Store, cardID string, saved model.Route, why, health string) error {
	text := "saved route dropped: channel " + saved.Channel + " is missing"
	if why == route.ReasonHealth {
		text = "saved route dropped: channel " + saved.Channel + " health is " + health
	}
	payload := map[string]string{
		"channel": saved.Channel,
		"model":   saved.Model,
		"reason":  why,
		"text":    text,
	}
	if health != "" {
		payload["health"] = health
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		TS:     r.now().UTC(),
		Entity: "card:" + cardID,
		Type:   eventLaunchRouteDropped,
		Data:   data,
	})
}

// Check membership, not the winner. A replayable target may still borrow
// a tier, but a single-channel probe cannot tell if borrowing is needed.
func retryNeedsSelection(ctx context.Context, req route.Request, rt model.Route) bool {
	// Leave missing and unhealthy carriers to the ordinary drop/release
	// path, even when they would also fail the review floor.
	if ch, ok := channelByID(req.Channels, rt.Channel); !ok || ch.HealthBlocksRoute(rt.Model, req.HealthProbeEligible) {
		return false
	}
	if req.Card.Kind == model.KindReview {
		return savedReviewNeedsSelection(req, rt)
	}
	if channel, name := route.EffectivePin(req); channel != "" || name != "" {
		return false
	}
	req.Profile, req.InUse, req.Quota, req.SubscriptionPolicy = nil, nil, nil, nil
	req.UnknownQuota = "allow" // Membership only. Reuse checks the actual quota policy.
	_, why, err := route.Select(ctx, req)
	return err != nil || !slices.ContainsFunc(why.Candidates, func(c model.RouteCandidate) bool {
		return c.Channel == rt.Channel && c.Model == rt.Model
	})
}

func (r *Runner) retryRequest(ctx context.Context, db *store.Store, req route.Request) (route.Request, error) {
	req, err := r.launchPolicy(ctx, db, req)
	if err != nil {
		return req, err
	}
	err = prepareProfileRetry(ctx, db, &req, nil)
	return req, err
}

// DevStep can copy the attempted channel without writing retry_backoff.
// Channel-only user pins can have a nil PinSelected, so check the original
// dispatch constraints as well.
func automaticRetryAttempt(a model.Attempt) bool {
	why := a.RouteReason
	if a.EndedAt.IsZero() || why.PinSelected != nil && *why.PinSelected {
		return false
	}
	if d := why.Dispatch; d != nil && (d.Channel != "" || d.Model != "") {
		return false
	}
	switch a.Outcome {
	case model.OutcomeTestsFailed, model.OutcomeBudgetLimited, model.OutcomeQuotaHit, model.OutcomeLaunchFailed,
		model.OutcomeTransport, model.OutcomeTimeout:
		return true
	case model.OutcomePassed:
		return why.Dispatch != nil
	}
	return false
}

// A launch failure or a pass followed by rework leaves the previous
// DevStep suggestion in place. Never trace through a user-pinned dispatch.
func keepsRetryChannel(a model.Attempt) bool {
	return (a.Outcome == model.OutcomePassed || a.Outcome == model.OutcomeLaunchFailed) &&
		a.RouteReason.Dispatch != nil && automaticRetryAttempt(a)
}

// Recheck automatic profile targets, including when the preference changed
// or expired. Other automatic review retries must still meet the floor.
func prepareProfileRetry(ctx context.Context, db *store.Store, req *route.Request, events []model.Event) error {
	card := req.Card
	if card.Channel == "" || db == nil || card.StrictComparison() || hasManualCardPin(card) {
		return nil
	}
	var err error
	if events == nil {
		events, err = db.ListEvents(ctx, "card:"+card.ID)
		if err != nil {
			return err
		}
	}
	if _, approved := route.RecoveryPin(card, events); approved {
		return nil
	}
	internal := internalPoolPin(card, events)
	if card.Model != "" && (!internal || route.CardAutomaticModel(card, events) != card.Model) {
		return nil
	}
	reselect := false
	name := card.Model
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return err
	}
	last, ok := latestRetrySource(attempts, card.ID, "")
	carried := ok && keepsRetryChannel(last)
	if carried {
		// A complete pair was already verified against auto_route above.
		// The preceding attempt may have run on the failed channel.
		if name != "" {
			reselect = true
		} else {
			// A launch failure alone cannot have written a channel-only
			// suggestion. An operator may have set it since the failure.
			last, ok = latestRetrySource(slices.DeleteFunc(attempts, keepsRetryChannel), card.ID, "")
		}
	}
	switched := route.LatestAutoSelection(events, card.ID)
	source := card
	if ok && last.Route.Channel == card.Channel && (name == "" || name == last.Route.Model) {
		// Check the actual model, never a stronger sibling on the channel.
		name = last.Route.Model
		if automaticRetryAttempt(last) {
			internal = true
			reselect = carried || last.RouteReason.Profile != nil && last.RouteReason.Profile.Applied
			if card.Model == "" && last.RouteReason.Dispatch != nil && switched.Channel != "" {
				// A same-channel retry records the actual dispatch, which
				// may differ from the suggestion that began this failure chain.
				source.Channel = switched.Channel
			}
		}
	}
	if !internal {
		return nil
	}
	// DevStep's target is a suggestion. A new preference need not match it.
	// Exclude earlier failures before resolving the objective pin, so clearing
	// the suggestion cannot restore the carrier that caused the switch.
	auto := *req
	auto.Card.Channel, auto.Card.Model = "", ""
	if switched.Channel != "" {
		auto.AvoidChannels, _, err = loop.AutomaticFallbackExclusions(ctx, db, source)
		if err != nil {
			return err
		}
		delete(auto.AvoidChannels, source.Channel)
		if source.Channel != card.Channel && len(auto.AvoidChannels) > 0 {
			reselect = true
		}
		if auto.AvoidChannels[auto.Objective.Channel] {
			auto.Objective.Channel, auto.Objective.Model = "", ""
		}
	}
	target := model.Route{Channel: card.Channel, Model: name}
	if reselect || profileSelectsRetry(auto) || name != "" && !route.PinnedRequirementsMet(auto, name) ||
		(card.Model != "" || card.Kind == model.KindReview) && retryNeedsSelection(ctx, auto, target) {
		*req = auto
	}
	return nil
}

// chooseHeldReviewRoute enforces the original constraints before invoking the ordinary selector.
func (r *Runner) chooseHeldReviewRoute(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas, classified model.Tier) (model.Route, model.RouteReason, pinRelease, bool, error) {
	if r != nil && !r.balanceOccReady && db != nil {
		if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
	}
	floor, originalChannel, originalModel, _ := loop.ReviewHold(card)
	probe := card
	if probe.Tier.Rank() < floor.Rank() {
		probe.Tier = floor
	}
	if (originalChannel != "" && probe.Channel != "" && probe.Channel != originalChannel) ||
		(originalModel != "" && probe.Model != "" && probe.Model != originalModel) {
		err := r.settleHeldReview(ctx, db, card, obj, floor, originalChannel, originalModel, "card pin conflicts with the original review")
		return model.Route{}, model.RouteReason{}, pinRelease{}, err == nil, err
	}
	if originalChannel != "" {
		probe.Channel = originalChannel
	}
	if originalModel != "" {
		probe.Model = originalModel
	}
	req, err := r.launchPolicy(ctx, db, launchRequest(probe, obj, channels, pos, inUse, quotas, classified, r.now()))
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	if len(route.ExplicitCompatibleHold(req)) != 0 {
		return model.Route{}, model.RouteReason{}, pinRelease{}, true, r.holdExplicitCompatibleCard(ctx, db, card, obj, probe)
	}
	if originalChannel == "" && originalModel == "" {
		if err := prepareProfileRetry(ctx, db, &req, nil); err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		probe = req.Card
	}
	objectivePin := probe.Channel == "" && probe.Model == ""
	probe.Channel, probe.Model = route.EffectivePin(req)
	objectiveModelPinned := objectivePin && probe.Model != ""

	routed := channels
	var preFiltered []model.FilteredCandidate
	if probe.Channel != "" || probe.Model != "" {
		routed = nil
		for _, ch := range channels {
			if probe.Channel != "" && ch.ID != probe.Channel {
				continue
			}
			var eligible []string
			for _, name := range ch.Models {
				if probe.Model != "" && probe.Model != name {
					continue
				}
				if ch.HealthBlocksRoute(name, req.HealthProbeEligible) {
					healthy := ch
					healthy.Health = model.HealthOK
					healthy.LastError = ""
					if loop.ReviewFloorMet([]model.Channel{healthy}, pos, ch.ID, name, probe.Tier) {
						preFiltered = append(preFiltered, model.FilteredCandidate{
							Channel: ch.ID,
							Model:   name,
							Reason:  route.ReasonHealth,
						})
					}
					continue
				}
				if loop.ReviewRouteFloorMet(req, ch.ID, name, probe.Tier) {
					eligible = append(eligible, name)
				}
			}
			if len(eligible) == 0 {
				continue
			}
			blocked, err := quotaBlocked(ctx, quotas, ch.ID, r.now())
			if err != nil {
				return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
			}
			if blocked {
				preFiltered = append(preFiltered, model.FilteredCandidate{
					Channel: ch.ID,
					Reason:  "quota_blocked",
				})
				continue
			}
			ch.Models = eligible
			routed = append(routed, ch)
		}
	}

	req.Card, req.Channels = probe, routed
	req = attachAttemptIndex(ctx, db, card.ID, req)
	req.Objective.Channel, req.Objective.Model = "", ""
	req.SubscriptionPolicy = r.poolPolicy(ctx, channels)
	policy, bypass, err := r.strictBudgetBalanceBypass(ctx, db, card, req.SubscriptionPolicy)
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	req.SubscriptionPolicy = policy
	balanceModeName := balanceMode(policy)
	if bypass {
		balanceModeName = balanceMode(r.poolPolicy(ctx, channels))
	}
	if req.SubscriptionPolicy != nil && len(req.SubscriptionPolicy.PoolBlocks) > 0 {
		events, err := db.ListEvents(ctx, "card:"+card.ID)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		req.CheckPinnedPool = balanceInternalPoolPin(card, events)
	}
	var balanceFiltered []model.FilteredCandidate
	if balanceAdmissionOn(req.SubscriptionPolicy) && (probe.Channel != "" || probe.Model != "") {
		filteredChannels := make([]model.Channel, 0, len(req.Channels))
		for _, ch := range req.Channels {
			var keptModels []string
			for _, name := range ch.Models {
				tier := pinnedCandidateTier(req, ch, name)
				rt := model.Route{Channel: ch.ID, Model: name}
				if balanceCardEligible(req.SubscriptionPolicy, probe, tier) && !balanceManualPin(ctx, db, card, rt, objectiveModelPinned) {
					if why := balanceCandidateRefusal(req.SubscriptionPolicy, ch, name, tier, r.now()); why != "" {
						balanceFiltered = append(balanceFiltered, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: why})
						continue
					}
				}
				keptModels = append(keptModels, name)
			}
			if len(keptModels) > 0 {
				ch.Models = keptModels
				filteredChannels = append(filteredChannels, ch)
			}
		}
		req.Channels = filteredChannels
	}
	rt, reason, err := selectHeldReviewRoute(ctx, req)
	if bypass {
		bypassStrictBudgetBalance(&reason, balanceModeName)
	}
	for _, item := range balanceFiltered {
		if !slices.Contains(reason.Filtered, item) {
			reason.Filtered = append(reason.Filtered, item)
		}
	}
	if err == nil && balanceAdmissionOn(req.SubscriptionPolicy) && !balanceManualPin(ctx, db, card, rt, objectiveModelPinned) {
		selectedTier := effectiveBalanceTier(probe, rt, reason, model.SingleShot{})
		if balanceCardEligible(req.SubscriptionPolicy, probe, selectedTier) {
			if ch, ok := channelByID(routed, rt.Channel); ok {
				if why := balanceCandidateRefusal(req.SubscriptionPolicy, ch, rt.Model, selectedTier, r.now()); why != "" {
					refused := model.FilteredCandidate{Channel: rt.Channel, Model: rt.Model, Reason: why}
					if !slices.Contains(reason.Filtered, refused) {
						reason.Filtered = append(reason.Filtered, refused)
					}
					return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, probe, classified)
				}
			}
		}
	}
	if err == nil {
		return rt, reason, pinRelease{}, false, nil
	}
	if !errors.Is(err, route.ErrNoCandidate) && !errors.Is(err, route.ErrPinnedUnavailable) {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	if blocked := subscriptionRefusal(reason, probe, classified); errors.Is(err, route.ErrNoCandidate) && blocked != nil {
		return model.Route{}, reason, pinRelease{}, false, blocked
	}
	// A retained pin filtered by pool admission can be retried. In particular,
	// unknown_quota alone doesn't distinguish billing from ordinary quota filters.
	if len(balanceFiltered) != 0 || route.HasBalanceRefusal(reason) {
		return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, probe, classified)
	}
	if req.ReviewRouting.Mode == route.RequireDifferent && probe.Channel == "" && probe.Model == "" &&
		errors.Is(err, route.ErrNoCandidate) {
		return model.Route{}, reason, pinRelease{}, false, err
	}
	filtered := reason.Filtered
	if len(inUse) > 0 {
		req.InUse = nil
		_, withoutReason, withoutOccupancy := selectHeldReviewRoute(ctx, req)
		if withoutOccupancy == nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		if !errors.Is(withoutOccupancy, route.ErrNoCandidate) && !errors.Is(withoutOccupancy, route.ErrPinnedUnavailable) {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, withoutOccupancy
		}
		if blocked := subscriptionRefusal(withoutReason, probe, classified); errors.Is(withoutOccupancy, route.ErrNoCandidate) && blocked != nil {
			return model.Route{}, withoutReason, pinRelease{}, false, blocked
		}
		if blocked := balanceRefusal(withoutReason, probe, classified); blocked != nil {
			return model.Route{}, withoutReason, pinRelease{}, false, blocked
		}
		if len(withoutReason.Filtered) > 0 {
			filtered = withoutReason.Filtered
		}
	}
	allFiltered := append(append([]model.FilteredCandidate(nil), preFiltered...), filtered...)
	if waitingForHealth(req.HealthProbeEligible, allFiltered) {
		reason.Filtered = allFiltered
		return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, probe, classified)
	}
	reasonText := "no available channel/model meets the retained tier and pins"
	if detail := formatHeldReviewFiltered(channels, allFiltered); detail != "" {
		reasonText += "; filtered: " + detail
	}
	err = r.settleHeldReview(ctx, db, card, obj, probe.Tier, probe.Channel, probe.Model, reasonText)
	return model.Route{}, model.RouteReason{}, pinRelease{}, err == nil, err
}

func selectHeldReviewRoute(ctx context.Context, req route.Request) (model.Route, model.RouteReason, error) {
	card := req.Card
	if len(req.InUse) > 0 && (card.Channel != "" || card.Model != "") {
		// Explicit pins bypass the selector's concurrency filter.
		var free []model.Channel
		for _, ch := range req.Channels {
			if ch.Concurrency <= 0 || req.InUse[ch.ID] < ch.Concurrency {
				free = append(free, ch)
			}
		}
		req.Channels = free
	}
	rt, reason, err := chooseRoute(ctx, req)
	if errors.Is(err, route.ErrNoCandidate) && card.Tier == model.TierT3 {
		// Only the baseline gets a second borrow. The profile was already
		// evaluated against T3, including any T3-only reserve or pool limit.
		// A refused model may itself be positioned for ordinary T1 review.
		var refused model.Route
		if profileSelectsRetry(req) {
			refused = req.Profile.Kinds[card.Kind]
		}
		refusedModel := func(name string) bool {
			return name == refused.Model || route.SubscriptionModelName(name, refused.Channel) == refused.Model
		}
		if ch, ok := channelByID(req.Channels, refused.Channel); ok && refused.Channel != "" {
			models := slices.DeleteFunc(slices.Clone(ch.Models), refusedModel)
			req.Channels = replaceChannelModels(req.Channels, ch.ID, models)
		}
		req.Profile = nil
		req.Card.Tier = model.TierT1
		next, nextReason, nextErr := chooseRoute(ctx, req)
		if !errors.Is(nextErr, route.ErrNoCandidate) || subscriptionRefusal(reason, card, req.Classified) == nil {
			nextReason.Profile = reason.Profile
			if nextErr == nil && nextReason.PinSelected == nil {
				nextReason.RequestedTier, nextReason.ActualTier = card.Tier, model.TierT1
				nextReason.BorrowReason = "tier_unavailable"
			}
			for _, item := range reason.Filtered {
				if nextErr == nil && (item.Channel != refused.Channel || !refusedModel(item.Model)) {
					continue
				}
				if !slices.Contains(nextReason.Filtered, item) {
					nextReason.Filtered = append(nextReason.Filtered, item)
				}
			}
			rt, reason, err = next, nextReason, nextErr
		}
	}
	if err == nil {
		recordPinnedCandidateTier(req, rt, &reason)
		profileApplied := reason.Profile != nil && reason.Profile.Applied
		if (card.Channel != "" && rt.Channel != card.Channel) || (card.Model != "" && rt.Model != card.Model) ||
			!profileApplied && (reason.SelectedTier(rt).Rank() < card.Tier.Rank() ||
				!loop.ReviewRouteFloorMet(req, rt.Channel, rt.Model, card.Tier)) {
			err = route.ErrNoCandidate
		}
	}
	return rt, reason, err
}

const maxHeldReviewFilteredLen = 400

func formatHeldReviewFiltered(channels []model.Channel, filtered []model.FilteredCandidate) string {
	if len(filtered) == 0 {
		return ""
	}
	health := make(map[string]string, len(channels))
	for _, ch := range channels {
		if ch.Health != "" {
			health[ch.ID] = string(ch.Health)
		}
	}
	parts := make([]string, 0, len(filtered))
	seen := make(map[string]bool, len(filtered))
	for _, f := range filtered {
		reason := strings.TrimSpace(f.Reason)
		if reason == "" {
			continue
		}
		if reason == route.ReasonHealth {
			if h := health[f.Channel]; h != "" {
				reason = "health " + h
			}
		}
		channelID := strings.TrimSpace(f.Channel)
		modelName := strings.TrimSpace(route.SubscriptionModelName(f.Model, f.Channel))
		var target string
		switch {
		case channelID != "" && modelName != "":
			target = channelID + "/" + modelName
		case channelID != "":
			target = channelID
		case modelName != "":
			target = modelName
		default:
			continue
		}
		item := target + ": " + reason
		if seen[item] {
			continue
		}
		seen[item] = true
		parts = append(parts, item)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	if len(parts) == 1 {
		if len(parts[0]) <= maxHeldReviewFilteredLen {
			return parts[0]
		}
		return textclip.TruncateHead(parts[0], maxHeldReviewFilteredLen-3) + "..."
	}
	var b strings.Builder
	firstSuffix := fmt.Sprintf("; +%d more", len(parts)-1)
	if len(parts[0])+len(firstSuffix) > maxHeldReviewFilteredLen {
		budget := maxHeldReviewFilteredLen - len(firstSuffix) - 3
		if budget <= 0 {
			return textclip.TruncateHead(firstSuffix, maxHeldReviewFilteredLen)
		}
		return textclip.TruncateHead(parts[0], budget) + "..." + firstSuffix
	}
	b.WriteString(parts[0])
	shown := 1
	for i := 1; i < len(parts); i++ {
		item := parts[i]
		remaining := len(parts) - (i + 1)
		afterSuffix := ""
		if remaining > 0 {
			afterSuffix = fmt.Sprintf("; +%d more", remaining)
		}
		if b.Len()+len("; ")+len(item)+len(afterSuffix) > maxHeldReviewFilteredLen {
			fmt.Fprintf(&b, "; +%d more", len(parts)-shown)
			break
		}
		b.WriteString("; ")
		b.WriteString(item)
		shown++
	}
	return b.String()
}

func (r *Runner) settleHeldReview(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, tier model.Tier, channel, modelName, reason string) error {
	text := fmt.Sprintf("review hold unmet: tier %s channel %q model %q: %s", tier, channel, modelName, reason)
	return r.settleNoChannel(ctx, db, card, obj, text)
}

func (r *Runner) chooseRouteWithModelPinRecheck(ctx context.Context, req *route.Request) (model.Route, model.RouteReason, error) {
	rt, reason, err := chooseRoute(ctx, *req)
	pinChannel, pinModel := route.EffectivePin(*req)
	if pinChannel != "" || pinModel == "" || !errors.Is(err, route.ErrNoCandidate) {
		return rt, reason, err
	}
	original := reason
	req.SubscriptionPolicy = r.adoptedModelPinPoolPolicy(ctx, req.SubscriptionPolicy)
	rt, reason, err = chooseRoute(ctx, *req)
	for _, candidate := range original.Filtered {
		if !slices.Contains(reason.Filtered, candidate) {
			reason.Filtered = append(reason.Filtered, candidate)
		}
	}
	return rt, reason, err
}

// chooseLaunchRoute selects the attempt route.
// Backlog fill keeps today's route errors so a single-channel probe can move on.
// Other cards try a fallback before waiting for a probe or asking for input.
func (r *Runner) chooseLaunchRoute(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas, classified model.Tier) (model.Route, model.RouteReason, pinRelease, bool, error) {
	req, err := r.retryRequest(ctx, db, launchRequest(card, obj, channels, pos, inUse, quotas, classified, r.now()))
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	return r.choosePreparedRoute(ctx, db, card, obj, req)
}

func (r *Runner) choosePreparedRoute(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, req route.Request) (model.Route, model.RouteReason, pinRelease, bool, error) {
	ctx = context.WithValue(ctx, healthEligibilityKey{}, req.HealthProbeEligible)
	channels, pos, inUse, quotas, classified := req.Channels, req.Positioning, req.InUse, req.Quota, req.Classified
	if r != nil && !r.balanceOccReady && db != nil {
		if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
	}
	probe, probeObj := req.Card, req.Objective
	routed := channels
	var rel pinRelease
	var err error
	if card.Kind != model.KindBacklog {
		probe, probeObj, routed, rel, err = releaseUnusablePin(ctx, r.now(), probe, probeObj, channels, quotas)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
	}
	req.Card, req.Objective, req.Channels = probe, probeObj, routed
	req = attachAttemptIndex(ctx, db, card.ID, req)
	req.SubscriptionPolicy = r.poolPolicy(ctx, channels)
	policy, bypass, err := r.strictBudgetBalanceBypass(ctx, db, card, req.SubscriptionPolicy)
	if err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	req.SubscriptionPolicy = policy
	balanceModeName := balanceMode(policy)
	if bypass {
		balanceModeName = balanceMode(r.poolPolicy(ctx, channels))
	}
	spikeChannelPin := probe.Kind == model.KindSpike && probe.Channel != "" && probe.Model == ""
	var spikePinEvents []model.Event
	if spikeChannelPin && req.SubscriptionPolicy != nil {
		var err error
		spikePinEvents, err = db.ListEvents(ctx, "card:"+card.ID)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		req.CheckPinnedPool = internalPoolPin(card, spikePinEvents)
	}
	releasePoolPin := func(events []model.Event, why string) error {
		avoid, origin, err := loop.AutomaticFallbackExclusions(ctx, db, card)
		if err != nil {
			return err
		}
		delete(avoid, probe.Channel)
		req.AvoidChannels, rel.failoverOrigin = avoid, origin
		req.Card.Channel, req.Card.Model = "", ""
		req.CheckPinnedPool = false
		objectivePin := model.Route{Channel: req.Objective.Channel, Model: req.Objective.Model}
		pin, replaced := route.ReleasedPinForReplacement(card, events)
		if modelPin, released := releasedModelPoolPin(card, events); released {
			pin, replaced = modelPin, true
			// Keep the original pin release attached to the new replacement.
			rel.released, rel.channel, rel.model, rel.reason = true, modelPin.Channel, modelPin.Model, why
		}
		if avoid[objectivePin.Channel] || (replaced && pin == objectivePin) {
			req.Objective.Channel, req.Objective.Model = "", ""
		}
		return nil
	}
	var poolFiltered []model.FilteredCandidate
	if !spikeChannelPin && probe.Channel != "" && req.SubscriptionPolicy.PoolBlocked(probe.Channel, pinnedAutomaticModel(routed, probe.Channel, probe.Model, req.SubscriptionPolicy)) {
		events, err := db.ListEvents(ctx, "card:"+card.ID)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		if balanceInternalPoolPin(card, events) {
			poolFiltered = poolRefusal(probe.Channel, pinnedAutomaticModel(routed, probe.Channel, probe.Model, req.SubscriptionPolicy)).Filtered
			if err := releasePoolPin(events, route.ReasonExhaustionPool); err != nil {
				return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
			}
		}
	}
	if rel.released && rel.channel == card.Channel {
		var err error
		req.AvoidChannels, rel.failoverOrigin, err = loop.AutomaticFallbackExclusions(ctx, db, card)
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
	}
	if !spikeChannelPin && len(poolFiltered) == 0 && !rel.released && probe.Channel != "" && probe.Model == "" && req.SubscriptionPolicy != nil {
		if ch, found := channelByID(routed, card.Channel); found && len(ch.Models) > 0 &&
			slices.ContainsFunc(req.SubscriptionPolicy.RuleHits[ch.ID][route.SubscriptionModelName(ch.Models[0], ch.ID)], func(h model.SubscriptionRuleHit) bool {
				return h.Mode == "on" && h.Action == route.RuleExclude
			}) {
			avoid, automatic, err := loop.AutomaticFallbackExclusions(ctx, db, card)
			if err != nil {
				return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
			}
			if automatic != "" {
				delete(avoid, ch.ID)
				req.AvoidChannels = avoid
				req.Card.Channel, req.Card.Model = "", ""
				req.Objective.Channel, req.Objective.Model = "", ""
			}
		}
	}
	if balanceAdmissionOn(req.SubscriptionPolicy) {
		pinCh, pinModel := route.EffectivePin(req)
		if ch, found := channelByID(req.Channels, pinCh); found {
			var events []model.Event
			if req.Card.Channel != "" && db != nil {
				events = spikePinEvents
				if events == nil {
					events, err = db.ListEvents(ctx, "card:"+card.ID)
					if err != nil {
						return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
					}
				}
			}
			internal := req.Card.Channel != "" && balanceInternalPoolPin(card, events)
			scope := route.ChannelScope(card, obj, events)
			if pin, released := releasedModelPoolPin(card, events); internal && released {
				scope = obj.Channel
				if pin == (model.Route{Channel: obj.Channel, Model: obj.Model}) {
					scope = ""
				}
			}
			if hasManualCardPin(req.Card) && req.Card.ManualChannel != "" {
				scope = req.Card.ManualChannel
			}
			pinBlocked := false
			target := model.Route{Channel: pinCh, Model: pinModel}
			objectiveModelPinned := req.Card.Channel == "" && req.Card.Model == "" && pinModel != ""
			if (pinModel != "" || len(ch.Models) == 0) && !balanceManualPin(ctx, db, card, target, objectiveModelPinned) {
				tier := pinnedCandidateTier(req, ch, pinModel)
				if balanceCardEligible(req.SubscriptionPolicy, probe, tier) {
					if why := balanceCandidateRefusal(req.SubscriptionPolicy, ch, pinModel, tier, r.now()); why != "" {
						pinBlocked = true
						poolFiltered = append(poolFiltered, model.FilteredCandidate{Channel: ch.ID, Model: pinModel, Reason: why})
					}
				}
			}
			// An automatic model stored on the scoped channel can be replaced
			// by a sibling model while the channel limit stays in force.
			reselectModel := pinBlocked && pinModel != "" && scope == pinCh &&
				(route.CardUserChannel(card, events) == pinCh || req.Card.ManualChannel == pinCh || obj.Model == "")
			if reselectModel {
				req.Card.Channel, req.Card.Model = pinCh, ""
			}
			if (reselectModel || pinModel == "") && len(ch.Models) > 0 {
				admissible, refused := filterChannelBalanceModels(req, ch, internal, r.now())
				for _, candidate := range refused {
					if !slices.Contains(poolFiltered, candidate) {
						poolFiltered = append(poolFiltered, candidate)
					}
				}
				if reselectModel || len(refused) > 0 {
					pinBlocked = len(admissible) == 0
					if !pinBlocked {
						req.Channels = replaceChannelModels(req.Channels, ch.ID, admissible)
					}
				}
			}
			if pinBlocked {
				if !internal || scope == pinCh {
					reason := model.RouteReason{Filtered: poolFiltered}
					return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, card, classified)
				}
				if err := releasePoolPin(events, poolFiltered[0].Reason); err != nil {
					return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
				}
			}
		}
	}
	rt, reason, err := r.chooseRouteWithModelPinRecheck(ctx, &req)
	if err == nil {
		recordPinnedCandidateTier(req, rt, &reason)
	}
	if bypass {
		bypassStrictBudgetBalance(&reason, balanceModeName)
	}
	if spikeChannelPin && req.CheckPinnedPool && probe.Channel != obj.Channel &&
		errors.Is(err, route.ErrNoCandidate) && subscriptionRefusal(reason, card, classified) != nil {
		if err := releasePoolPin(spikePinEvents, route.ReasonExhaustionPool); err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		var fallback model.RouteReason
		rt, fallback, err = chooseRoute(ctx, req)
		if err == nil {
			recordPinnedCandidateTier(req, rt, &fallback)
		}
		if bypass {
			bypassStrictBudgetBalance(&fallback, balanceModeName)
		}
		for _, candidate := range reason.Filtered {
			if !slices.Contains(fallback.Filtered, candidate) {
				fallback.Filtered = append(fallback.Filtered, candidate)
			}
		}
		reason = fallback
	}
	if len(poolFiltered) > 0 {
		for _, item := range poolFiltered {
			if !slices.Contains(reason.Filtered, item) {
				reason.Filtered = append(reason.Filtered, item)
			}
		}
	}
	if err == nil {
		return rt, reason, rel, false, nil
	}
	if blocked := subscriptionRefusal(reason, card, classified); errors.Is(err, route.ErrNoCandidate) && blocked != nil {
		return model.Route{}, reason, pinRelease{}, false, blocked
	}
	if blocked := balanceRefusal(reason, card, classified); errors.Is(err, route.ErrNoCandidate) && blocked != nil {
		return model.Route{}, reason, pinRelease{}, false, blocked
	}
	routeErr := errors.Is(err, route.ErrNoCandidate) || errors.Is(err, route.ErrPinnedUnavailable)
	if card.Kind == model.KindBacklog || !routeErr || (!rel.released && !errors.Is(err, route.ErrPinnedUnavailable)) {
		if routeErr {
			return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(err, reason, card, classified)
		}
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	if probe.Channel != "" || probe.Model != "" || probeObj.Channel != "" || probeObj.Model != "" {
		keep, filtered, quotaWait, keepErr := usableModelCarriers(ctx, r.now(), probe, probeObj, channels, quotas, req.RequestedSpeed, req.SpeedSupported)
		if keepErr != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, keepErr
		}
		// Manual model pins skip quota admission. Offering the cooled carrier
		// back to Select would dispatch it. Hold the pin and wait for reset.
		if quotaWait && hasManualCardPin(probe) {
			marked, markErr := speedQuotaWaitFilters(ctx, probe.Model, channels, quotas, r.now(), req.RequestedSpeed, req.SpeedSupported)
			if markErr != nil {
				return model.Route{}, model.RouteReason{}, pinRelease{}, false, markErr
			}
			for _, item := range marked {
				if !slices.Contains(reason.Filtered, item) {
					reason.Filtered = append(reason.Filtered, item)
				}
			}
			return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, card, classified)
		}
		next := channels
		if keep {
			next = filtered
		} else {
			if !rel.released {
				rel = pinnedRefusal(ctx, probe, probeObj, channels, req.RequestedSpeed, req.SpeedSupported)
			}
			probe.Channel, probe.Model = "", ""
			probeObj.Channel, probeObj.Model = "", ""
		}
		var err2 error
		req, err := r.launchPolicy(ctx, db, launchRequest(probe, probeObj, next, pos, inUse, quotas, classified, r.now()))
		if err != nil {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
		}
		req = attachAttemptIndex(ctx, db, card.ID, req)
		req.SubscriptionPolicy = r.poolPolicy(ctx, channels)
		if bypass {
			cloned, _, bypassErr := r.strictBudgetBalanceBypass(ctx, db, card, req.SubscriptionPolicy)
			if bypassErr != nil {
				return model.Route{}, model.RouteReason{}, pinRelease{}, false, bypassErr
			}
			req.SubscriptionPolicy = cloned
		}
		rt, reason, err2 = r.chooseRouteWithModelPinRecheck(ctx, &req)
		if err2 == nil {
			recordPinnedCandidateTier(req, rt, &reason)
		}
		if bypass {
			bypassStrictBudgetBalance(&reason, balanceModeName)
		}
		if err2 == nil {
			return rt, reason, rel, false, nil
		}
		if blocked := subscriptionRefusal(reason, card, classified); errors.Is(err2, route.ErrNoCandidate) && blocked != nil {
			return model.Route{}, reason, pinRelease{}, false, blocked
		}
		if blocked := balanceRefusal(reason, card, classified); errors.Is(err2, route.ErrNoCandidate) && blocked != nil {
			return model.Route{}, reason, pinRelease{}, false, blocked
		}
		// A kept model pin that still has no candidate must wait. Quota windows
		// that are both exhausted and cooling report redline before blocked,
		// and either reason is a temporary refusal rather than needs_input.
		if keep && errors.Is(err2, route.ErrNoCandidate) {
			return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(err2, reason, card, classified)
		}
		if !errors.Is(err2, route.ErrNoCandidate) && !errors.Is(err2, route.ErrPinnedUnavailable) {
			return model.Route{}, model.RouteReason{}, pinRelease{}, false, err2
		}
	}
	if excluded, _ := ctx.Value(healthExclusionsKey{}).(map[model.Route]bool); len(excluded) != 0 {
		return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, card, classified)
	}
	if rel.reason == route.ReasonHealth {
		// The fallback may omit the original pin (e.g. outside its tier).
		// Keep the stored pin dispatchable while its own probe is pending.
		for _, ch := range channels {
			for _, name := range ch.Models {
				rt := model.Route{Channel: ch.ID, Model: name}
				if due, known := req.HealthProbeEligible[rt]; known && !due && routeMatchesPin(rt, rel.channel, rel.model) {
					f := model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: route.ReasonHealth}
					if !slices.Contains(reason.Filtered, f) {
						reason.Filtered = append(reason.Filtered, f)
					}
					return model.Route{}, reason, pinRelease{}, false, newRouteRefusal(route.ErrNoCandidate, reason, card, classified)
				}
			}
		}
	}
	if err := r.settleNoChannel(ctx, db, card, obj, rel.reason); err != nil {
		return model.Route{}, model.RouteReason{}, pinRelease{}, false, err
	}
	return model.Route{}, model.RouteReason{}, pinRelease{}, true, nil
}

func waitingForHealth(eligible map[model.Route]bool, filtered []model.FilteredCandidate) bool {
	for _, f := range filtered {
		if due, known := eligible[model.Route{Channel: f.Channel, Model: f.Model}]; f.Reason == route.ReasonHealth && known && !due {
			return true
		}
	}
	return false
}

// automaticCandidateTier resolves a retained route without letting its stored
// channel/model pin make the selector report the requested tier.
func automaticCandidateTier(ctx context.Context, req route.Request, ch model.Channel, target model.Route) model.Tier {
	req.Card.Channel, req.Card.Model = "", ""
	req.Objective.Channel, req.Objective.Model = "", ""
	if target.Model != "" {
		ch.Models = []string{target.Model}
	}
	req.Channels = []model.Channel{ch}
	req.InUse, req.Quota, req.SubscriptionPolicy = nil, nil, nil
	req.Profile = nil
	req.UnknownQuota = "allow" // Resolve positioning without rechecking billing against an empty ledger.
	_, proof, err := route.Select(ctx, req)
	if err != nil {
		return model.TierNone
	}
	return proof.SelectedTier(target)
}

// A fixed route can select outside the selector's one-tier borrowing range.
// Prefer the requested positioning, then the nearest stronger tier, then the
// nearest weaker tier when the pin has no positioning that meets the request.
func positionedPinTier(req route.Request, name string) model.Tier {
	requested := effectiveRequestTier(req.Card, req.Classified)
	var stronger, weaker model.Tier
	for _, row := range req.Positioning {
		if name == "" || row.Model != name || (len(row.Kinds) > 0 && !slices.Contains(row.Kinds, req.Card.Kind)) {
			continue
		}
		for _, tier := range row.Tiers {
			switch {
			case tier == requested:
				return tier
			case tier.Rank() > requested.Rank():
				if stronger == model.TierNone || tier.Rank() < stronger.Rank() {
					stronger = tier
				}
			case tier.Rank() > weaker.Rank():
				weaker = tier
			}
		}
	}
	if stronger != model.TierNone {
		return stronger
	}
	return weaker
}

func pinnedCandidateTier(req route.Request, ch model.Channel, name string) model.Tier {
	if tier := positionedPinTier(req, name); tier != model.TierNone {
		return tier
	}
	if ch.Tier.Rank() > 0 {
		return ch.Tier
	}
	return effectiveRequestTier(req.Card, req.Classified)
}

func recordPinnedCandidateTier(req route.Request, rt model.Route, reason *model.RouteReason) {
	if reason.PinSelected == nil || !*reason.PinSelected || req.Card.StrictComparison() {
		return
	}
	ch, ok := channelByID(req.Channels, rt.Channel)
	if !ok {
		return
	}
	for i := range reason.Candidates {
		candidate := &reason.Candidates[i]
		if candidate.Channel == rt.Channel && candidate.Model == rt.Model {
			candidate.Tier = pinnedCandidateTier(req, ch, rt.Model)
			return
		}
	}
}

func filterChannelBalanceModels(req route.Request, ch model.Channel, internal bool, now time.Time) (admissible []string, refused []model.FilteredCandidate) {
	manual := hasManualCardPin(req.Card)
	checkPool := internal || req.CheckPinnedPool || req.Card.Kind == model.KindSpike
	for _, name := range ch.Models {
		if ch.HealthBlocksRoute(name, req.HealthProbeEligible) {
			continue
		}
		if req.SubscriptionPolicy.ManualOnly(route.SubscriptionModelName(name, ch.ID)) {
			continue
		}
		// Manual channel pins bypass these route filters but still need
		// balance admission for the model's pool.
		if !manual {
			if checkPool && req.SubscriptionPolicy.PoolBlocked(ch.ID, name) {
				continue
			}
			if !route.PinnedRequirementsMet(req, name) {
				continue
			}
			if req.ReviewRouting.Mode == route.RequireDifferent && route.ReviewAuthorConflict(req, ch, name) != "" {
				continue
			}
		}
		tier := pinnedCandidateTier(req, ch, name)
		if balanceCardEligible(req.SubscriptionPolicy, req.Card, tier) {
			if why := balanceCandidateRefusal(req.SubscriptionPolicy, ch, name, tier, now); why != "" {
				refused = append(refused, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: why})
				continue
			}
		}
		admissible = append(admissible, name)
	}
	return admissible, refused
}

func replaceChannelModels(channels []model.Channel, channelID string, models []string) []model.Channel {
	out := make([]model.Channel, len(channels))
	copy(out, channels)
	for i := range out {
		if out[i].ID == channelID {
			out[i].Models = append([]string(nil), models...)
			break
		}
	}
	return out
}

func profileSelectsRetry(req route.Request) bool {
	if req.Profile.Status(req.Now) != "active" {
		return false
	}
	pref := req.Profile.Kinds[req.Card.Kind]
	channel, name := route.EffectivePin(req)
	return pref.Channel != "" && pref.Model != "" && channel == "" && name == ""
}

func (r *Runner) launchPolicy(ctx context.Context, db *store.Store, req route.Request) (route.Request, error) {
	ctx, err := withHealthEligibility(ctx, db, req.Channels, req.Now)
	if err != nil {
		return req, err
	}
	req.HealthProbeEligible = healthEligibility(ctx)
	req = reviewRequest(ctx, req)
	if r == nil || r.Home == "" {
		return loop.BindSpeed(req, nil), nil
	}
	cfg := loop.LoadConfig(r.Home)
	req.UnknownQuota = cfg.UnknownQuota
	req.ChannelBilling = cfg.ChannelBilling
	profile, err := cfg.EffectiveProfile(ctx, db, cmp.Or(req.Card.Objective, req.Objective.ID))
	req.Profile = profile
	return loop.BindSpeed(req, cfg.ChannelSpeedArgs), err
}

// bindLaunchSpeed attaches profile speed without the quota settings launchPolicy writes.
func (r *Runner) bindLaunchSpeed(ctx context.Context, db *store.Store, req route.Request) (route.Request, error) {
	if r == nil || r.Home == "" {
		return loop.BindSpeed(req, nil), nil
	}
	cfg := loop.LoadConfig(r.Home)
	profile, err := cfg.EffectiveProfile(ctx, db, cmp.Or(req.Card.Objective, req.Objective.ID))
	req.Profile = profile
	return loop.BindSpeed(req, cfg.ChannelSpeedArgs), err
}

func launchRequest(card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas, classified model.Tier, now time.Time) route.Request {
	return BuildRouteRequest(RouteInputs{
		Objective: obj, Channels: channels, Positioning: pos, InUse: inUse, Quota: quotas, Classified: classified,
	}, card, now)
}

func attachAttemptIndex(ctx context.Context, db *store.Store, cardID string, req route.Request) route.Request {
	if db == nil || cardID == "" {
		return req
	}
	attempts, err := db.ListAttempts(ctx, cardID)
	if err != nil {
		return req
	}
	req.AttemptIndex = len(attempts)
	return req
}

// releaseUnusablePin drops an explicit channel or model route would keep launching.
// A pin is unusable only when its channel is missing, health is not ok, or the
// channel is blocked until a known reset. Remaining quota at or below the red
// line does not release it. An unusable effective pin clears both the card and
// target copies so automatic selection cannot inherit the other one. A model pin
// with a healthy unblocked carrier stays, and only the unusable carriers are
// removed from the returned channel list. The stored objective is not updated.
func releaseUnusablePin(ctx context.Context, now time.Time, card model.Card, obj model.Objective, channels []model.Channel, quotas route.Quotas) (model.Card, model.Objective, []model.Channel, pinRelease, error) {
	var rel pinRelease
	if card.Channel != "" {
		bad, reason, err := channelUnusable(ctx, card.Channel, card.Model, channels, quotas, now)
		if err != nil {
			return card, obj, nil, pinRelease{}, err
		}
		if !bad {
			return card, obj, channels, rel, nil
		}
		rel = pinRelease{released: true, reason: reason, channel: card.Channel, model: card.Model}
		card.Channel, card.Model = "", ""
		obj.Channel, obj.Model = "", ""
		return card, obj, channels, rel, nil
	}
	if card.Model != "" {
		return releaseModelPin(ctx, now, card, obj, channels, quotas, card.Model)
	}
	if obj.Channel != "" {
		bad, reason, err := channelUnusable(ctx, obj.Channel, obj.Model, channels, quotas, now)
		if err != nil {
			return card, obj, nil, pinRelease{}, err
		}
		if !bad {
			return card, obj, channels, rel, nil
		}
		rel = pinRelease{released: true, reason: reason, channel: obj.Channel, model: obj.Model}
		card.Channel, card.Model = "", ""
		obj.Channel, obj.Model = "", ""
		return card, obj, channels, rel, nil
	}
	if obj.Model != "" {
		return releaseModelPin(ctx, now, card, obj, channels, quotas, obj.Model)
	}
	return card, obj, channels, rel, nil
}

func releaseModelPin(ctx context.Context, now time.Time, card model.Card, obj model.Objective, channels []model.Channel, quotas route.Quotas, name string) (model.Card, model.Objective, []model.Channel, pinRelease, error) {
	bad, reason, err := modelPinUnusable(ctx, name, channels, quotas, now)
	if err != nil {
		return card, obj, nil, pinRelease{}, err
	}
	if !bad {
		filtered, err := withoutUnusableModelCarriers(ctx, name, channels, quotas, now)
		if err != nil {
			return card, obj, nil, pinRelease{}, err
		}
		return card, obj, filtered, pinRelease{}, nil
	}
	rel := pinRelease{released: true, reason: reason, model: name}
	if card.Model == "" {
		rel.channel = obj.Channel
		rel.model = obj.Model
	}
	card.Channel, card.Model = "", ""
	obj.Channel, obj.Model = "", ""
	return card, obj, channels, rel, nil
}

// withoutUnusableModelCarriers removes carriers the model pin must not launch.
// Channels that do not offer the model stay, so a later automatic selection can
// still see them when the pin itself is released by another path.
func withoutUnusableModelCarriers(ctx context.Context, name string, channels []model.Channel, quotas route.Quotas, now time.Time) ([]model.Channel, error) {
	kept := make([]model.Channel, 0, len(channels))
	for i := range channels {
		ch := channels[i]
		if channelOffers(ch, name) {
			bad, _, err := channelUnusable(ctx, ch.ID, name, channels, quotas, now)
			if err != nil {
				return nil, err
			}
			if bad {
				continue
			}
		}
		kept = append(kept, ch)
	}
	return kept, nil
}

// usableModelCarriers is the second release site. A model pin that still has a
// healthy unblocked carrier is kept, and the unusable carriers are omitted.
// A channel pin, or a model whose carriers are all unusable, is not kept.
func usableModelCarriers(ctx context.Context, now time.Time, card model.Card, obj model.Objective, channels []model.Channel, quotas route.Quotas, speed string, supported func(model.Channel, string) bool) (bool, []model.Channel, bool, error) {
	name := ""
	if card.Channel == "" && card.Model != "" {
		name = card.Model
	} else if card.Channel == "" && card.Model == "" && obj.Channel == "" && obj.Model != "" {
		name = obj.Model
	}
	if name == "" {
		return false, channels, false, nil
	}
	bad, _, err := modelPinUnusable(ctx, name, channels, quotas, now)
	if err != nil {
		return false, nil, false, err
	}
	if bad {
		return false, channels, false, nil
	}
	filtered, err := withoutUnusableModelCarriers(ctx, name, channels, quotas, now)
	if err != nil {
		return false, nil, false, err
	}
	if strings.TrimSpace(speed) == "" {
		return true, filtered, false, nil
	}
	next := make([]model.Channel, 0, len(filtered))
	offersSpeed := false
	for _, ch := range filtered {
		if channelOffers(ch, name) && channelLacksSpeed(ch, speed, supported) {
			continue
		}
		if channelOffers(ch, name) {
			offersSpeed = true
		}
		next = append(next, ch)
	}
	if !offersSpeed {
		// A quota-cooled carrier is already gone from filtered. Releasing the
		// model pin here would dispatch another model. Keep the pin and hand
		// the original channels back so automatic selection waits on the reset.
		// quotaWait tells the caller a manual pin must not select those channels:
		// manual matching skips quota admission and would launch the cooled carrier.
		wait, err := speedCapableQuotaWait(ctx, name, channels, quotas, now, speed, supported)
		if err != nil {
			return false, nil, false, err
		}
		if wait {
			return true, channels, true, nil
		}
		return false, channels, false, nil
	}
	return true, next, false, nil
}

// speedQuotaWaitFilters lists model carriers that support speed and are blocked
// until a known quota reset. The manual-pin hold records them as the wait reason.
func speedQuotaWaitFilters(ctx context.Context, name string, channels []model.Channel, quotas route.Quotas, now time.Time, speed string, supported func(model.Channel, string) bool) ([]model.FilteredCandidate, error) {
	if name == "" {
		return nil, nil
	}
	var out []model.FilteredCandidate
	for _, ch := range channels {
		if !channelOffers(ch, name) || ch.HealthBlocksRoute(name, healthEligibility(ctx)) || ch.CompatibleRuntimeHeld() || channelLacksSpeed(ch, speed, supported) {
			continue
		}
		blocked, err := quotaBlocked(ctx, quotas, ch.ID, now)
		if err != nil {
			return nil, err
		}
		if blocked {
			out = append(out, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: route.ReasonBlocked})
		}
	}
	return out, nil
}

// speedCapableQuotaWait reports a model carrier that supports speed and is
// blocked until a known quota reset. That carrier must keep the model pin.
func speedCapableQuotaWait(ctx context.Context, name string, channels []model.Channel, quotas route.Quotas, now time.Time, speed string, supported func(model.Channel, string) bool) (bool, error) {
	if name == "" || strings.TrimSpace(speed) == "" {
		return false, nil
	}
	for _, ch := range channels {
		if !channelOffers(ch, name) || ch.HealthBlocksRoute(name, healthEligibility(ctx)) || ch.CompatibleRuntimeHeld() || channelLacksSpeed(ch, speed, supported) {
			continue
		}
		blocked, err := quotaBlocked(ctx, quotas, ch.ID, now)
		if err != nil {
			return false, err
		}
		if blocked {
			return true, nil
		}
	}
	return false, nil
}

func channelLacksSpeed(ch model.Channel, speed string, supported func(model.Channel, string) bool) bool {
	if strings.TrimSpace(speed) == "" {
		return false
	}
	return supported == nil || !supported(ch, speed)
}

func channelUnusable(ctx context.Context, id, modelName string, channels []model.Channel, quotas route.Quotas, now time.Time) (bool, string, error) {
	if id == "" {
		return false, "", nil
	}
	var found *model.Channel
	for i := range channels {
		if channels[i].ID == id {
			found = &channels[i]
			break
		}
	}
	if found == nil {
		return true, pinReasonMissing, nil
	}
	if found.CompatibleRuntimeHeld() {
		return true, route.ReasonCompatibleRuntime, nil
	}
	if found.HealthBlocksRoute(modelName, healthEligibility(ctx)) {
		return true, route.ReasonHealth, nil
	}
	blocked, err := quotaBlocked(ctx, quotas, id, now)
	if err != nil {
		return false, "", err
	}
	if blocked {
		return true, route.ReasonBlocked, nil
	}
	return false, "", nil
}

// modelPinUnusable reports that every carrier of the model is missing, not ok,
// or blocked until a known reset. One healthy unblocked carrier keeps the pin.
// Remaining quota at or below the red line does not make a carrier unusable.
func modelPinUnusable(ctx context.Context, name string, channels []model.Channel, quotas route.Quotas, now time.Time) (bool, string, error) {
	if name == "" {
		return false, "", nil
	}
	saw := false
	blocked := false
	for i := range channels {
		ch := channels[i]
		if !channelOffers(ch, name) {
			continue
		}
		saw = true
		if ch.HealthBlocksRoute(name, healthEligibility(ctx)) || ch.CompatibleRuntimeHeld() {
			continue
		}
		held, err := quotaBlocked(ctx, quotas, ch.ID, now)
		if err != nil {
			return false, "", err
		}
		if held {
			blocked = true
			continue
		}
		return false, "", nil
	}
	if !saw {
		return true, pinReasonMissing, nil
	}
	if blocked {
		return true, route.ReasonBlocked, nil
	}
	return true, route.ReasonHealth, nil
}

func channelOffers(ch model.Channel, name string) bool {
	for _, modelName := range ch.Models {
		if modelName == name {
			return true
		}
	}
	return false
}

func quotaBlocked(ctx context.Context, quotas route.Quotas, channelID string, now time.Time) (bool, error) {
	if quotas == nil || channelID == "" {
		return false, nil
	}
	est, err := quotas.Remaining(ctx, channelID)
	if err != nil {
		return false, err
	}
	return est.Blocked && !est.Reset.IsZero() && now.Before(est.Reset), nil
}

func pinnedRefusal(ctx context.Context, card model.Card, obj model.Objective, channels []model.Channel, speed string, supported func(model.Channel, string) bool) pinRelease {
	channelID, modelName := card.Channel, card.Model
	if channelID == "" && modelName == "" {
		channelID, modelName = obj.Channel, obj.Model
	}
	reason := route.ReasonHealth
	if channelID != "" {
		reason = pinReasonMissing
		for _, ch := range channels {
			if ch.ID != channelID {
				continue
			}
			reason = route.ReasonHealth
			if !ch.HealthBlocksRoute(modelName, healthEligibility(ctx)) && !ch.CompatibleRuntimeHeld() && channelLacksSpeed(ch, speed, supported) {
				reason = route.ReasonSpeedUnsupported
			}
			break
		}
	} else if modelOnlyLacksSpeed(ctx, channels, modelName, speed, supported) {
		reason = route.ReasonSpeedUnsupported
	}
	return pinRelease{released: true, reason: reason, channel: channelID, model: modelName}
}

func modelOnlyLacksSpeed(ctx context.Context, channels []model.Channel, modelName, speed string, supported func(model.Channel, string) bool) bool {
	if modelName == "" || strings.TrimSpace(speed) == "" {
		return false
	}
	saw := false
	for _, ch := range channels {
		if !channelOffers(ch, modelName) || ch.HealthBlocksRoute(modelName, healthEligibility(ctx)) || ch.CompatibleRuntimeHeld() {
			continue
		}
		if !channelLacksSpeed(ch, speed, supported) {
			return false
		}
		saw = true
	}
	return saw
}

func noChannelQuestion(reason string) string {
	if reason == "" {
		return "no other channel is available"
	}
	return "no other channel is available (" + reason + ")"
}

// settleNoChannel records the one question §5 asks for when no candidate can take the card.
// A later launch with the same reason does not add a second question.
func (r *Runner) settleNoChannel(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, reason string) error {
	_, err := withObservedCard(ctx, db, card, func(ctx context.Context) error {
		return r.recordNoChannel(ctx, db, card, obj, reason)
	})
	return err
}

func (r *Runner) recordNoChannel(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, reason string) error {
	text := noChannelQuestion(reason)
	questions, err := db.ListQuestions(ctx, obj.ID)
	if err != nil {
		return err
	}
	open := false
	for _, question := range questions {
		if question.Scope == card.ID && question.Answer == "" && question.Text == text {
			open = true
			break
		}
	}
	if !open {
		question := model.Question{
			Objective: obj.ID,
			Scope:     card.ID,
			ScopeKind: "card",
			Kind:      model.QuestionCustom,
			Text:      text,
			Options:   []string{"approve", "reject"},
		}
		if err := db.CreateQuestion(ctx, &question); err != nil {
			return err
		}
	}
	card.Status = model.CardNeedsInput
	card.WaitReason = ""
	return db.UpdateCard(ctx, &card)
}

func appendPinRelease(ctx context.Context, db *store.Store, now time.Time, cardID string, rel pinRelease, rt model.Route) error {
	payload := map[string]string{
		"pin_channel": rel.channel,
		"pin_model":   rel.model,
		"channel":     rt.Channel,
		"model":       rt.Model,
		"reason":      rel.reason,
	}
	if rel.failoverOrigin != "" {
		payload["failover_origin"] = rel.failoverOrigin
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		TS:     now.UTC(),
		Entity: "card:" + cardID,
		Type:   eventPinReleased,
		Data:   raw,
	})
}
