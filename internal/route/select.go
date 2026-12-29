package route

import (
	"context"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

// Select follows design §7.1: pin, tier, candidates, filters, pace order, structured reason.
func Select(ctx context.Context, req Request) (model.Route, model.RouteReason, error) {
	if err := ctx.Err(); err != nil {
		return model.Route{}, emptyReason(), err
	}
	now := req.Now.UTC()
	if req.Now.IsZero() {
		now = time.Now().UTC()
	}
	tier := resolveTier(req)
	if req.Card.StrictComparison() {
		return selectStrictComparison(ctx, req, tier, now)
	}
	// Wait for a healthy independent reviewer even when its pool is temporarily full.
	if req.Objective.Review == string(model.ReviewBatch) && len(req.ReviewRouting.ExcludeFamilies) > 0 &&
		req.ReviewRouting.Mode == PreferDifferent && hasIndependentBatchReviewer(req, tier, now) {
		req.ReviewRouting.Mode = RequireDifferent
	}
	if filtered := ExplicitCompatibleHold(req); len(filtered) > 0 {
		reason := emptyReason()
		reason.Filtered = filtered
		return model.Route{}, reason, ErrCompatibleRuntimeHeld
	}
	if channelID, modelName := EffectivePin(req); channelID != "" || modelName != "" {
		req.Now = now
		profile := req.Profile.Record(req.Card.Kind, now)
		if profile != nil && profile.FallbackReason == "" {
			profile.FallbackReason = "explicit_pin"
		}
		if manualCardPin(req) {
			rt, reason, err := selectManualCardPin(ctx, req, channelID, modelName, tier)
			reason.Profile = profile
			if err != nil {
				return rt, reason, err
			}
			return finishSpeed(req, rt, reason, nil)
		}
		reason := emptyReason()
		reason.Profile = profile
		strictReview := req.Card.Kind == model.KindReview && req.ReviewRouting.Mode == RequireDifferent
		choosePinnedModel := modelName == "" && (strictReview || needsExec(req.Card))
		// A channel-only pin can skip a quota-refused probe. Check its pool
		// against the actual selection below, without picking a model twice.
		if req.CheckPinnedPool && modelName != "" {
			channels := make([]model.Channel, 0, len(req.Channels))
			for _, ch := range req.Channels {
				if (channelID != "" && ch.ID != channelID) || (channelID == "" && !offers(ch, modelName)) {
					continue
				}
				if req.SubscriptionPolicy.PoolBlocked(ch.ID, modelName) {
					reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: modelName, Reason: ReasonExhaustionPool})
					continue
				}
				channels = append(channels, ch)
			}
			req.Channels = channels
		}
		if modelName != "" && manualOnlyBlocked(req, modelName) {
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: channelID, Model: modelName, Reason: ReasonManualOnly})
			return model.Route{}, reason, ErrPinnedUnavailable
		}
		ch, chosen, err := matchPinned(ctx, req, req.Channels, channelID, modelName)
		if err != nil {
			if len(reason.Filtered) == 0 {
				if extra := pinnedSpeedFilters(req, req.Channels, channelID, modelName); len(extra) > 0 {
					reason.Filtered = extra
					return model.Route{}, reason, ErrPinnedUnavailable
				}
			}
			if len(reason.Filtered) != 0 {
				return model.Route{}, reason, ErrNoCandidate
			}
			return model.Route{}, reason, err
		}
		if chosen != "" && manualOnlyBlocked(req, chosen) {
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonManualOnly})
			return model.Route{}, reason, ErrPinnedUnavailable
		}
		if choosePinnedModel {
			var ok bool
			chosen, ok = chooseChannelModel(req, ch, chosen, &reason, func(name string) bool {
				return quotaAdmissionRefusal(ctx, req, ch, name, now) != ""
			})
			if !ok {
				for _, candidate := range reason.Filtered {
					if candidate.Reason == ReasonExhaustionPool || candidate.Reason == ReasonSubscriptionRedline {
						return model.Route{}, reason, ErrNoCandidate
					}
				}
				if strictReview {
					return model.Route{}, reason, ErrNoCandidate
				}
				return model.Route{}, reason, ErrPinnedUnavailable
			}
		} else if modelName == "" && req.CheckPinnedPool && req.SubscriptionPolicy.PoolBlocked(ch.ID, chosen) {
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonExhaustionPool})
			return model.Route{}, reason, ErrNoCandidate
		} else if !PinnedRequirementsMet(req, chosen) {
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonCapability})
			return model.Route{}, reason, ErrPinnedUnavailable
		} else if strictReview {
			if conflict := ReviewAuthorConflict(req, ch, chosen); conflict != "" {
				reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: conflict})
				return model.Route{}, reason, ErrNoCandidate
			}
		}
		est, known := fetchEst(ctx, req.Quota, ch.ID)
		if !manualCardPin(req) {
			if channelID == "" && modelName != "" || req.healthProbeEligible(ch.ID, chosen) {
				if req.SubscriptionPolicy.PoolBlocked(ch.ID, chosen) {
					reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonExhaustionPool})
					reason.Filtered = appendSkippedSpeed(reason.Filtered, req, req.Channels, channelID, modelName, ch.ID)
					return model.Route{}, reason, ErrNoCandidate
				}
				if why := quotaAdmissionRefusal(ctx, req, ch, chosen, now); why != "" {
					reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: why})
					reason.Filtered = appendSkippedSpeed(reason.Filtered, req, req.Channels, channelID, modelName, ch.ID)
					return model.Route{}, reason, ErrNoCandidate
				}
			} else {
				if err := model.ValidateRedline(ch.Redline); err != nil {
					reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonInvalidRedline})
					return model.Route{}, reason, ErrNoCandidate
				}
				if !known && excludeUnknown(req, ch) {
					reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: chosen, Reason: ReasonUnknownQuota})
					return model.Route{}, reason, ErrNoCandidate
				}
			}
		}
		cand := model.RouteCandidate{
			Channel: ch.ID, Model: chosen, Family: ch.Family, Tier: tier, Remaining: est.Ratio,
		}
		reason.Filtered = appendSkippedSpeed(reason.Filtered, req, req.Channels, channelID, modelName, ch.ID)
		if filtered, blocked := speedUnsupported(req, ch, chosen); blocked {
			reason.Filtered = append(reason.Filtered, filtered)
			return model.Route{}, reason, ErrPinnedUnavailable
		}
		pinned := true
		return finishSpeed(req, model.Route{Channel: ch.ID, Model: chosen}, model.RouteReason{
			Profile:           profile,
			PinSelected:       &pinned,
			Candidates:        []model.RouteCandidate{cand},
			Filtered:          reason.Filtered,
			Scores:            []model.RouteScore{{Channel: ch.ID, Model: chosen, Score: 0}},
			SubscriptionRules: reason.SubscriptionRules,
		}, nil)
	}

	sub := subscriptionSelection{policy: req.SubscriptionPolicy}
	kept, filtered := rankTier(ctx, req, tier, now, &sub, false)
	borrowReason := ""
	if len(kept) == 0 || (req.ReviewRouting.AuthorModel == "" && allSameFamily(kept)) {
		// Also retain the legacy family-only borrow when the author model is unknown.
		if next, ok := upOne(tier); ok && (req.Card.Kind != model.KindResearch || next != model.TierT1) {
			more, extra := rankTier(ctx, req, next, now, &sub, true)
			if len(kept) == 0 || (len(more) > 0 && !allSameFamily(more)) {
				if len(kept) == 0 {
					borrowReason = "tier_unavailable"
				} else {
					borrowReason = "same_family"
				}
				for _, item := range kept {
					filtered = append(filtered, model.FilteredCandidate{Channel: item.ch.ID, Model: item.modelName, Reason: item.authorConflict})
				}
				filtered = append(filtered, extra...)
				kept = more
			}
		}
	}

	reason := emptyReason()
	reason.Filtered = filtered
	if reason.Filtered == nil {
		reason.Filtered = []model.FilteredCandidate{}
	}
	var balanceErr error
	if len(kept) > 0 {
		kept = sub.order(kept, &reason)
		kept, balanceErr = applyBalance(req, kept, &reason, now)
	}
	if len(kept) > 0 {
		reason.BorrowReason = borrowReason
	}
	kept = applyProfile(ctx, req, tier, kept, &reason, now, &sub)
	reason.Subscription = sub.evidence
	reason.SubscriptionRules = sub.ruleEvidence
	if reason.Profile != nil && reason.Profile.Applied && len(kept) > 0 {
		balanceErr = nil
	}
	if balanceErr != nil {
		return model.Route{}, reason, balanceErr
	}
	if len(kept) == 0 {
		return model.Route{}, reason, ErrNoCandidate
	}
	if kept[0].tier != tier {
		reason.RequestedTier = tier
		reason.ActualTier = kept[0].tier
	}
	for _, item := range kept {
		reason.Candidates = append(reason.Candidates, model.RouteCandidate{
			Channel:    item.ch.ID,
			Model:      item.modelName,
			Family:     item.family,
			Tier:       item.tier,
			Preference: item.pref,
			Remaining:  item.est.Ratio,
		})
		reason.Scores = append(reason.Scores, model.RouteScore{
			Channel: item.ch.ID,
			Model:   item.modelName,
			Score:   item.pace,
		})
	}
	win := kept[0]
	return finishSpeed(req, model.Route{Channel: win.ch.ID, Model: win.modelName}, reason, nil)
}

func hasIndependentBatchReviewer(req Request, tier model.Tier, now time.Time) bool {
	independent := func(c cand) bool {
		return c.authorConflict == "" && !req.healthBlocked(c.ch, c.modelName)
	}
	configured, _ := collect(req, tier)
	if slices.ContainsFunc(configured, independent) {
		return true
	}
	// An active profile can supply the only independent model outside this tier.
	p := req.Profile.Record(req.Card.Kind, now)
	if p == nil || p.FallbackReason != "" {
		return false
	}
	c, why := resolveProfileCandidate(req, p.Preferred)
	return why == "" && independent(c)
}

func applyProfile(ctx context.Context, req Request, requestedTier model.Tier, kept []ranked, reason *model.RouteReason, now time.Time, sub *subscriptionSelection) []ranked {
	p := req.Profile.Record(req.Card.Kind, now)
	reason.Profile = p
	if p == nil || p.FallbackReason != "" {
		return kept
	}
	i := slices.IndexFunc(kept, func(item ranked) bool {
		return item.ch.ID == p.Preferred.Channel &&
			(item.modelName == p.Preferred.Model || routeSurface(item.modelName, item.ch.ID) == p.Preferred.Model)
	})
	var item ranked
	if i >= 0 {
		item = kept[i]
	} else {
		var ok bool
		item, p.FallbackReason, ok = buildProfileCandidate(ctx, req, p.Preferred, requestedTier, now, sub, kept)
		if !ok {
			if item.modelName != "" {
				f := model.FilteredCandidate{Channel: item.ch.ID, Model: item.modelName, Reason: p.FallbackReason}
				if !slices.Contains(reason.Filtered, f) {
					reason.Filtered = append(reason.Filtered, f)
				}
			}
			return kept
		}
	}
	// A borrowed winner may have skipped balance on its own tier even
	// though the requested tier requires admission.
	if i != 0 || item.tier != requestedTier {
		p.FallbackReason = profileBalanceRefusal(req, item, requestedTier, reason, now)
	}
	if p.FallbackReason != "" {
		if i < 0 {
			return kept
		}
		kept = slices.Delete(kept, i, i+1)
		if i == 0 {
			rec := reason.Balance
			if len(kept) == 0 {
				reason.BorrowReason = ""
				rec.Chosen = ""
				clearChosenBottleneck(rec)
			} else {
				alignChosenToRoute(req, balancePolicy(req), rec, kept, kept[0], now)
			}
		}
		return kept
	}
	p.Applied = true
	reason.Filtered = slices.DeleteFunc(reason.Filtered, func(f model.FilteredCandidate) bool {
		return f.Channel == item.ch.ID && f.Model == item.modelName
	})
	if i < 0 {
		// The profile supplied this route independently of the baseline borrow.
		reason.BorrowReason = ""
		return slices.Insert(kept, 0, item)
	}
	copy(kept[1:i+1], kept[:i])
	kept[0] = item
	return kept
}

// Resolve the automatic profile target before quota and concurrency admission.
func resolveProfileCandidate(req Request, preferred model.Route) (cand, string) {
	var c cand
	for _, ch := range req.Channels {
		if ch.ID != preferred.Channel {
			continue
		}
		for _, name := range ch.Models {
			if name == preferred.Model || routeSurface(name, ch.ID) == preferred.Model {
				c.ch, c.modelName = ch, name
				break
			}
		}
		break
	}
	if c.modelName == "" {
		return c, "not_eligible"
	}
	if manualOnlyBlocked(req, routeSurface(c.modelName, c.ch.ID)) {
		return c, ReasonManualOnly
	}
	if c.ch.CompatibleRuntimeHeld() {
		return c, ReasonCompatibleRuntime
	}
	if _, blocked := speedUnsupported(req, c.ch, c.modelName); blocked {
		return c, ReasonSpeedUnsupported
	}
	capsOK := hasCardCaps(nil, req.Card)
	for _, row := range req.Positioning {
		if row.Model != c.modelName {
			continue
		}
		capsOK = capsOK || hasCardCaps(row.Capabilities, req.Card)
		if c.family == "" {
			c.family = row.Family
		}
	}
	if !capsOK {
		return c, ReasonCapability
	}
	if c.family == "" {
		c.family = c.ch.Family
	}
	c.authorConflict = reviewAuthorReason(req, c.ch, c.modelName, c.family)
	return c, ""
}

func buildProfileCandidate(ctx context.Context, req Request, preferred model.Route, requestedTier model.Tier, now time.Time, sub *subscriptionSelection, kept []ranked) (ranked, string, bool) {
	c, why := resolveProfileCandidate(req, preferred)
	if why != "" {
		return ranked{cand: c}, why, false
	}
	rejectConflict := reviewConflictFilter(req.ReviewRouting.Mode, kept)
	if rejectConflict(c.authorConflict) {
		return ranked{cand: c}, c.authorConflict, false
	}
	c.tier = profileCandidateTier(req.Positioning, c.ch, c.modelName, requestedTier)
	item, why := rankCandidate(ctx, req, c, now, sub)
	return item, why, why == ""
}

func profileCandidateTier(rows []model.Positioning, ch model.Channel, name string, requested model.Tier) model.Tier {
	var stronger, weaker model.Tier
	for _, row := range rows {
		if row.Model != name {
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
	if weaker != model.TierNone {
		return weaker
	}
	if ch.Tier.Rank() > 0 {
		return ch.Tier
	}
	return requested
}

func chooseChannelModel(req Request, ch model.Channel, first string, reason *model.RouteReason, quotaRefused func(string) bool) (string, bool) {
	spike := req.Card.Kind == model.KindSpike
	sub := subscriptionSelection{policy: req.SubscriptionPolicy}
	if reason != nil && spike && req.CheckPinnedPool {
		defer func() { reason.SubscriptionRules = sub.ruleEvidence }()
	}
	names := ch.Models
	if len(names) == 0 {
		names = []string{first}
	}
	var fallback string
	for _, name := range names {
		if req.healthBlocked(ch, name) {
			continue
		}
		if manualOnlyBlocked(req, routeSurface(name, ch.ID)) {
			if reason != nil {
				reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: ReasonManualOnly})
			}
			continue
		}
		rejection := ""
		if req.ReviewRouting.Mode == RequireDifferent {
			rejection = ReviewAuthorConflict(req, ch, name)
		}
		if !spike && req.CheckPinnedPool && req.SubscriptionPolicy.PoolBlocked(ch.ID, name) {
			rejection = ReasonExhaustionPool
		}
		if rejection == "" && !PinnedRequirementsMet(req, name) {
			rejection = ReasonCapability
		}
		probe := req.healthProbeEligible(ch.ID, name)
		if rejection == "" && (spike || probe) {
			switch {
			case req.SubscriptionPolicy.PoolBlocked(ch.ID, name):
				rejection = ReasonExhaustionPool
			case (req.CheckPinnedPool || probe) && sub.evaluateRules(ch, name) == RuleExclude:
				rejection = ReasonSubscriptionRedline
			case probe && quotaRefused != nil && quotaRefused(name):
				// Keep the first otherwise suitable probe for Select to report
				// its quota refusal if no sibling can run.
				if fallback == "" {
					fallback = name
				}
				continue
			}
		}
		if rejection == "" {
			return name, true
		}
		if reason != nil {
			reason.Filtered = append(reason.Filtered, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: rejection})
		}
	}
	return fallback, fallback != ""
}

type ranked struct {
	cand
	subscriptionRank
	demoted bool
	pace    float64
}

// rankTier filters one tier and preserves the baseline order. Borrow looks at this
// result, so a tier full of unusable candidates does not count as available.
func rankTier(ctx context.Context, req Request, tier model.Tier, now time.Time, sub *subscriptionSelection, borrowed bool) ([]ranked, []model.FilteredCandidate) {
	cands, filtered := collect(req, tier)
	kept := make([]ranked, 0, len(cands))
	for _, c := range cands {
		if borrowed && req.SubscriptionPolicy != nil && req.SubscriptionPolicy.ProtectedChannels[c.ch.ID] {
			filtered = append(filtered, model.FilteredCandidate{Channel: c.ch.ID, Model: c.modelName, Reason: ReasonProtectedTier})
			continue
		}
		item, why := rankCandidate(ctx, req, c, now, sub)
		if why != "" {
			filtered = append(filtered, model.FilteredCandidate{Channel: c.ch.ID, Model: c.modelName, Reason: why})
			continue
		}
		kept = append(kept, item)
	}
	rejectConflict := reviewConflictFilter(req.ReviewRouting.Mode, kept)
	eligible := kept[:0]
	for _, item := range kept {
		if rejectConflict(item.authorConflict) {
			filtered = append(filtered, model.FilteredCandidate{Channel: item.ch.ID, Model: item.modelName, Reason: item.authorConflict})
			continue
		}
		eligible = append(eligible, item)
	}
	kept = eligible
	sortRanked(kept, false, false)
	return kept, filtered
}

func rankCandidate(ctx context.Context, req Request, c cand, now time.Time, sub *subscriptionSelection) (ranked, string) {
	subRank := sub.evaluate(c.ch, now)
	subRank.ruleAction = sub.evaluateRules(c.ch, c.modelName)
	if req.SubscriptionPolicy.PoolBlocked(c.ch.ID, c.modelName) {
		return ranked{cand: c}, ReasonExhaustionPool
	}
	c.est, c.known = fetchEst(ctx, req.Quota, c.ch.ID)
	if why := rejectReason(c, req, now, subRank.blocked || subRank.ruleAction == RuleExclude); why != "" {
		return ranked{cand: c}, why
	}
	item := ranked{cand: c, subscriptionRank: subRank}
	if c.known {
		item.demoted = overUsed(c.est, 90)
		item.pace = paceOf(c.est.Ratio, c.est.Reset, now)
	}
	return item, ""
}

// Prefer another family, then a different model in the same family,
// then the author. Strict reviews only admit the first group.
func reviewConflictFilter(mode ReviewModelMode, kept []ranked) func(string) bool {
	hasCross, hasPeer := false, false
	for _, item := range kept {
		hasCross = hasCross || item.authorConflict == ""
		hasPeer = hasPeer || item.authorConflict == ReasonFamily
	}
	return func(conflict string) bool {
		return conflict != "" && (mode == RequireDifferent || hasCross || hasPeer && conflict == ReasonAuthorModel)
	}
}

func sortRanked(kept []ranked, soft, boost bool) {
	sort.SliceStable(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if boost {
			if a.boosted != b.boosted {
				return a.boosted
			}
			if a.boosted {
				if !a.cycleReset.Equal(b.cycleReset) {
					return a.cycleReset.Before(b.cycleReset)
				}
				if a.cycleRemaining != b.cycleRemaining {
					return a.cycleRemaining > b.cycleRemaining
				}
			}
		}
		if a.pref != b.pref {
			return a.pref < b.pref
		}
		if a.tier != b.tier {
			return a.tier < b.tier
		}
		if a.known != b.known {
			return a.known
		}
		if soft && a.softDemoted != b.softDemoted {
			return !a.softDemoted
		}
		// SourceGroup is a group key, like preference: demotion and Pace
		// compare only after two candidates share that group.
		if a.ch.SourceGroup != b.ch.SourceGroup {
			return a.ch.SourceGroup < b.ch.SourceGroup
		}
		if a.demoted != b.demoted {
			return !a.demoted
		}
		if a.pace != b.pace {
			return a.pace > b.pace
		}
		if a.ch.ID != b.ch.ID {
			return a.ch.ID < b.ch.ID
		}
		return a.modelName < b.modelName
	})
}

type cand struct {
	ch             model.Channel
	modelName      string
	family         string
	tier           model.Tier
	pref           int
	est            quota.Estimate
	known          bool
	authorConflict string
}

// manualCardPin is a card-level channel or model chosen by the operator.
// System-written Card.Channel/Card.Model, objective pins, and unpinned cards
// keep the positioning and filter path. The operator pin stays in force only
// while the card still carries that recorded channel and model.
func manualCardPin(req Request) bool {
	if req.Card.StrictComparison() {
		return false
	}
	if req.Card.ManualChannel == "" && req.Card.ManualModel == "" {
		return false
	}
	if req.Card.Channel == "" && req.Card.Model == "" {
		return false
	}
	if req.Card.ManualChannel != "" && req.Card.Channel != req.Card.ManualChannel {
		return false
	}
	if req.Card.ManualModel != "" && req.Card.Model != req.Card.ManualModel {
		return false
	}
	return true
}

// selectManualCardPin matches the named channel or model and skips review-family,
// positioning admission, and pinned-pool interception.
func selectManualCardPin(ctx context.Context, req Request, channelID, modelName string, tier model.Tier) (model.Route, model.RouteReason, error) {
	ch, chosen, err := matchPinned(ctx, req, req.Channels, channelID, modelName)
	if err != nil {
		if extra := pinnedSpeedFilters(req, req.Channels, channelID, modelName); len(extra) > 0 {
			reason := emptyReason()
			reason.Filtered = extra
			return model.Route{}, reason, ErrPinnedUnavailable
		}
		return model.Route{}, emptyReason(), err
	}
	if modelName != "" && len(ch.Models) > 0 && !offers(ch, chosen) {
		return model.Route{}, emptyReason(), ErrPinnedUnavailable
	}
	if modelName == "" && chosen != "" && req.SubscriptionPolicy.ManualOnly(routeSurface(chosen, ch.ID)) {
		return model.Route{}, emptyReason(), ErrPinnedUnavailable
	}
	if filtered, blocked := speedUnsupported(req, ch, chosen); blocked {
		reason := emptyReason()
		reason.Filtered = []model.FilteredCandidate{filtered}
		return model.Route{}, reason, ErrPinnedUnavailable
	}
	if why := manualProbeRefusal(ctx, req, ch, chosen); why != "" {
		reason := emptyReason()
		reason.Filtered = []model.FilteredCandidate{{Channel: ch.ID, Model: chosen, Reason: why}}
		return model.Route{}, reason, ErrNoCandidate
	}
	est, _ := fetchEst(ctx, req.Quota, ch.ID)
	pinned := true
	return model.Route{Channel: ch.ID, Model: chosen}, model.RouteReason{
		PinSelected: &pinned,
		Candidates: []model.RouteCandidate{{
			Channel: ch.ID, Model: chosen, Family: ch.Family, Tier: tier, Remaining: est.Ratio,
		}},
		Filtered: appendSkippedSpeed(nil, req, req.Channels, channelID, modelName, ch.ID),
		Scores:   []model.RouteScore{{Channel: ch.ID, Model: chosen, Score: 0}},
	}, nil
}

// Manual pins bypass normal admission only for non-probe routes.
func manualProbeRefusal(ctx context.Context, req Request, ch model.Channel, name string) string {
	if !req.healthProbeEligible(ch.ID, name) {
		return ""
	}
	if req.SubscriptionPolicy.PoolBlocked(ch.ID, name) {
		return ReasonExhaustionPool
	}
	return CandidateQuotaRefusal(ctx, req, ch, name)
}

func appendSkippedSpeed(filtered []model.FilteredCandidate, req Request, channels []model.Channel, channelID, modelName, chosenChannel string) []model.FilteredCandidate {
	for _, extra := range pinnedSpeedFilters(req, channels, channelID, modelName) {
		if extra.Channel == chosenChannel {
			continue
		}
		filtered = append(filtered, extra)
	}
	return filtered
}

// EffectivePin returns the pin used by selection, before checking availability.
func EffectivePin(req Request) (channelID, modelName string) {
	if req.Card.Channel != "" || req.Card.Model != "" {
		return req.Card.Channel, req.Card.Model
	}
	channelID, modelName = req.Objective.Channel, req.Objective.Model
	if (channelID != "" || modelName != "") && objectivePinConflicts(req, channelID, modelName) {
		return "", ""
	}
	return channelID, modelName
}

// objectivePinConflicts is true only for an objective pin: the card names no
// channel and no model, and either the review policy prefers a different
// model or the pinned selection does not satisfy Card.Requires.
// A found pin with no model name has an empty capability set. A pin that
// cannot be matched is not a conflict by itself.
func objectivePinConflicts(req Request, channelID, modelName string) bool {
	if req.Card.Channel != "" || req.Card.Model != "" {
		return false
	}
	ch, chosen, found := findPinTarget(req, req.Channels, channelID, modelName)
	if found && channelID != "" && modelName == "" && req.Card.Kind == model.KindSpike {
		req.SubscriptionPolicy = nil
		_, ok := chooseChannelModel(req, ch, chosen, nil, nil)
		return !ok
	}
	// A model-only pin with no healthy provider stays on the pin path.
	// matchPinned returns ErrPinnedUnavailable instead of the candidate pool.
	if channelID == "" && found && req.healthBlocked(ch, modelName) {
		return false
	}
	modelToUse := modelName
	if modelToUse == "" {
		modelToUse = chosen
	}
	family := ""
	var caps []string
	knownModel := false
	if modelToUse != "" {
		for _, row := range req.Positioning {
			if row.Model != modelToUse {
				continue
			}
			family = row.Family
			caps = row.Capabilities
			knownModel = true
			break
		}
	}
	if family == "" && found {
		family = ch.Family
	}
	// A found pin is a known selection even when it names no model. No model
	// name, or a name absent from the positioning table, has an empty
	// capability set.
	if !knownModel && found {
		knownModel = true
	}
	if reviewAuthorReason(req, ch, modelToUse, family) != "" {
		return true
	}
	if knownModel {
		if req.Card.Kind == model.KindSpike {
			return !PinnedRequirementsMet(req, modelToUse)
		}
		return !hasCaps(caps, req.Card.Requires)
	}
	return false
}

// findPinTarget locates the channel and model a pin would use. A named
// channel is returned as listed; matchPinned still applies health. A
// model-only pin uses the first healthy provider, or the first provider
// when none are healthy, so family and Requires see the channel matchPinned
// would return.
func findPinTarget(req Request, channels []model.Channel, channelID, modelName string) (model.Channel, string, bool) {
	if channelID != "" {
		for _, ch := range channels {
			if ch.ID != channelID {
				continue
			}
			chosen := modelName
			if chosen == "" {
				chosen = firstAutomaticModel(ch, req, nil)
			}
			return ch, chosen, true
		}
		return model.Channel{}, modelName, false
	}
	var fallback model.Channel
	found := false
	for _, ch := range channels {
		if modelName == "" || !offers(ch, modelName) {
			continue
		}
		if !req.healthBlocked(ch, modelName) && !ch.CompatibleRuntimeHeld() {
			return ch, modelName, true
		}
		if !found {
			fallback = ch
			found = true
		}
	}
	if found {
		return fallback, modelName, true
	}
	return model.Channel{}, modelName, false
}

// ExplicitCompatibleHold detects an explicitly named compatible route before
// workflow code can release the unavailable pin and send this card elsewhere.
// A model-only pin may use an ordinary carrier offering that exact model.
func ExplicitCompatibleHold(req Request) []model.FilteredCandidate {
	channelID, modelName := req.Card.Channel, req.Card.Model
	if channelID == "" && modelName == "" {
		channelID, modelName = req.Objective.Channel, req.Objective.Model
	}
	if channelID == "" && modelName == "" {
		return nil
	}
	var held []model.FilteredCandidate
	for _, ch := range req.Channels {
		if channelID != "" {
			if ch.ID != channelID {
				continue
			}
		} else if !offers(ch, modelName) {
			continue
		}
		if !ch.CompatibleRuntimeHeld() {
			return nil
		}
		name := modelName
		if name == "" {
			name = firstAutomaticModel(ch, req, nil)
			if name == "" && len(ch.Models) != 0 {
				name = ch.Models[0]
			}
		}
		held = append(held, model.FilteredCandidate{Channel: ch.ID, Model: name, Reason: ReasonCompatibleRuntime})
	}
	return held
}

func matchPinned(ctx context.Context, req Request, channels []model.Channel, channelID, modelName string) (model.Channel, string, error) {
	manual := manualCardPin(req)
	if channelID != "" {
		for _, ch := range channels {
			if ch.ID != channelID {
				continue
			}
			if req.healthBlocked(ch, modelName) || ch.CompatibleRuntimeHeld() {
				return model.Channel{}, "", ErrPinnedUnavailable
			}
			chosen := modelName
			if chosen == "" {
				chosen = firstAutomaticModel(ch, req, func(name string) bool {
					if manual {
						return CandidateQuotaRefusal(ctx, req, ch, name) != ""
					}
					return quotaAdmissionRefusal(ctx, req, ch, name, req.Now) != ""
				})
				if chosen == "" && req.SubscriptionPolicy != nil && len(req.SubscriptionPolicy.ManualOnlyModels) > 0 {
					return model.Channel{}, "", ErrPinnedUnavailable
				}
			}
			return ch, chosen, nil
		}
		return model.Channel{}, "", ErrPinnedUnavailable
	}
	var fallback model.Channel
	var firstHealthy model.Channel
	hasHealthy := false
	found := false
	for _, ch := range channels {
		if !offers(ch, modelName) || ch.CompatibleRuntimeHeld() {
			continue
		}
		if !req.healthBlocked(ch, modelName) {
			// A speed-unsupported carrier must not occupy firstHealthy. A later
			// speed-capable carrier that is only pool or quota blocked has to
			// stay visible so Select can wait instead of refusing the pin.
			if _, blocked := speedUnsupported(req, ch, modelName); blocked {
				continue
			}
			if manual && manualProbeRefusal(ctx, req, ch, modelName) != "" ||
				!manual && (req.SubscriptionPolicy.PoolBlocked(ch.ID, modelName) || quotaAdmissionRefusal(ctx, req, ch, modelName, req.Now) != "") {
				if !hasHealthy {
					firstHealthy = ch
					hasHealthy = true
				}
				continue
			}
			return ch, modelName, nil
		}
		if !found {
			fallback = ch
			found = true
		}
	}
	if hasHealthy {
		return firstHealthy, modelName, nil
	}
	if found && req.healthBlocked(fallback, modelName) {
		return model.Channel{}, "", ErrPinnedUnavailable
	}
	return model.Channel{}, "", ErrPinnedUnavailable
}

// pinnedSpeedFilters lists healthy model-only carriers that cannot run the
// requested speed. A named channel keeps the caller's own speed check.
func pinnedSpeedFilters(req Request, channels []model.Channel, channelID, modelName string) []model.FilteredCandidate {
	if strings.TrimSpace(req.RequestedSpeed) == "" || channelID != "" || modelName == "" {
		return nil
	}
	var out []model.FilteredCandidate
	for _, ch := range channels {
		if !offers(ch, modelName) || ch.CompatibleRuntimeHeld() || req.healthBlocked(ch, modelName) {
			continue
		}
		if filtered, blocked := speedUnsupported(req, ch, modelName); blocked {
			out = append(out, filtered)
		}
	}
	return out
}

func resolveTier(req Request) model.Tier {
	tier := model.DefaultTier(req.Card.Kind)
	if req.Card.Tier.Valid() && req.Card.Tier != model.TierNone {
		tier = req.Card.Tier
	} else if req.Classified.Valid() && req.Classified != model.TierNone {
		tier = req.Classified
	}
	if req.Card.Kind == model.KindResearch && tier == model.TierT1 && !req.Card.StrictComparison() {
		return model.TierT2
	}
	return tier
}

func upOne(t model.Tier) (model.Tier, bool) {
	switch t {
	case model.TierT3:
		return model.TierT2, true
	case model.TierT2:
		return model.TierT1, true
	default:
		return "", false
	}
}

func authorFamily(req Request) string {
	if req.AuthorFamily != "" {
		return req.AuthorFamily
	}
	return req.Card.AuthorFamily
}

func collect(req Request, tier model.Tier) ([]cand, []model.FilteredCandidate) {
	var cands []cand
	var filtered []model.FilteredCandidate
	for _, row := range req.Positioning {
		if row.Model == "" || !tierListed(row.Tiers, tier) || !kindListed(row.Kinds, req.Card.Kind) {
			continue
		}
		for _, ch := range req.Channels {
			if !offers(ch, row.Model) {
				continue
			}
			if manualOnlyBlocked(req, routeSurface(row.Model, ch.ID)) {
				filtered = append(filtered, model.FilteredCandidate{Channel: ch.ID, Model: row.Model, Reason: ReasonManualOnly})
				continue
			}
			if !hasCardCaps(row.Capabilities, req.Card) {
				if needsExec(req.Card) {
					filtered = append(filtered, model.FilteredCandidate{Channel: ch.ID, Model: row.Model, Reason: ReasonCapability})
				}
				continue
			}
			if ch.CompatibleRuntimeHeld() {
				filtered = append(filtered, model.FilteredCandidate{Channel: ch.ID, Model: row.Model, Reason: ReasonCompatibleRuntime})
				continue
			}
			if rejected, blocked := speedUnsupported(req, ch, row.Model); blocked {
				filtered = append(filtered, rejected)
				continue
			}
			fam := row.Family
			if fam == "" {
				fam = ch.Family
			}
			cands = append(cands, cand{
				ch: ch, modelName: row.Model, family: fam, tier: tier, pref: row.Preference,
				authorConflict: reviewAuthorReason(req, ch, row.Model, fam),
			})
		}
	}
	return dedupeCands(cands), filtered
}

func speedUnsupported(req Request, ch model.Channel, modelName string) (model.FilteredCandidate, bool) {
	if strings.TrimSpace(req.RequestedSpeed) == "" {
		return model.FilteredCandidate{}, false
	}
	if req.SpeedSupported != nil && req.SpeedSupported(ch, req.RequestedSpeed) {
		return model.FilteredCandidate{}, false
	}
	return model.FilteredCandidate{Channel: ch.ID, Model: modelName, Reason: ReasonSpeedUnsupported}, true
}

func finishSpeed(req Request, rt model.Route, reason model.RouteReason, err error) (model.Route, model.RouteReason, error) {
	if err != nil || strings.TrimSpace(req.RequestedSpeed) == "" {
		return rt, reason, err
	}
	rt.Speed = req.RequestedSpeed
	if reason.Dispatch == nil {
		reason.Dispatch = &model.RouteDispatch{}
	}
	reason.Dispatch.Speed = req.RequestedSpeed
	reason.Dispatch.SpeedSource = req.SpeedSource
	return rt, reason, nil
}

func needsExec(card model.Card) bool {
	if card.Kind == model.KindSpike {
		return true
	}
	for _, capability := range card.Requires {
		if capability == "exec" {
			return true
		}
	}
	return false
}

func hasCardCaps(caps []string, card model.Card) bool {
	return hasCaps(caps, card.Requires) && (card.Kind != model.KindSpike || hasCaps(caps, []string{"exec"}))
}

// PinnedRequirementsMet enforces execution admission on pinned or saved models,
// including all declared capabilities for Spike.
func PinnedRequirementsMet(req Request, name string) bool {
	if !needsExec(req.Card) {
		return true
	}
	for _, row := range req.Positioning {
		if row.Model != name || !kindListed(row.Kinds, req.Card.Kind) {
			continue
		}
		if req.Card.Kind == model.KindSpike && hasCardCaps(row.Capabilities, req.Card) ||
			req.Card.Kind != model.KindSpike && hasCaps(row.Capabilities, []string{"exec"}) {
			return true
		}
	}
	return false
}

// kindListed reports whether a row applies to kind; an empty list applies to all.
func kindListed(kinds []model.CardKind, kind model.CardKind) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, k := range kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// dedupeCands keeps one candidate per channel and model, the one with the best
// (lowest) preference, so a model listed in several rows is tried once.
func dedupeCands(in []cand) []cand {
	best := map[string]int{}
	out := make([]cand, 0, len(in))
	for _, c := range in {
		key := c.ch.ID + "\x00" + c.modelName
		if i, ok := best[key]; ok {
			if c.pref < out[i].pref {
				out[i] = c
			}
			continue
		}
		best[key] = len(out)
		out = append(out, c)
	}
	return out
}

func quotaAdmissionRefusal(ctx context.Context, req Request, ch model.Channel, modelName string, now time.Time) string {
	sub := subscriptionSelection{policy: req.SubscriptionPolicy}
	subRank := sub.evaluate(ch, now)
	subRank.ruleAction = sub.evaluateRules(ch, modelName)
	est, known := fetchEst(ctx, req.Quota, ch.ID)
	subscriptionBlocked := subRank.blocked || subRank.ruleAction == RuleExclude
	if err := model.ValidateRedline(ch.Redline); err != nil {
		return ReasonInvalidRedline
	}
	if (known || est.Uncertain) && belowRedline(est, ch.Redline) {
		return ReasonRedline
	}
	if est.Blocked && ((!est.Reset.IsZero() && now.Before(est.Reset)) || (!est.RetryAfter.IsZero() && now.Before(est.RetryAfter))) {
		return ReasonBlocked
	}
	if (known || est.Uncertain) && overUsed(est, 98) {
		return ReasonCutoff
	}
	if (!known || est.Uncertain) && excludeUnknown(req, ch) {
		return ReasonUnknownQuota
	}
	if subscriptionBlocked {
		return ReasonSubscriptionRedline
	}
	return ""
}

// CandidateQuotaRefusal enforces the same quota, block, redline, cutoff,
// unknown-quota, and subscription-redline checks as automatic routing for a
// single candidate. It returns "" when admitted or the Reason* constant.
func CandidateQuotaRefusal(ctx context.Context, req Request, ch model.Channel, modelName string) string {
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	sub := subscriptionSelection{policy: req.SubscriptionPolicy}
	subRank := sub.evaluate(ch, now)
	subRank.ruleAction = sub.evaluateRules(ch, modelName)
	est, known := fetchEst(ctx, req.Quota, ch.ID)
	return rejectReason(cand{ch: ch, modelName: modelName, est: est, known: known}, req, now, subRank.blocked || subRank.ruleAction == RuleExclude)
}

func rejectReason(c cand, req Request, now time.Time, subscriptionBlocked bool) string {
	if req.AvoidChannels[c.ch.ID] {
		return ReasonPriorFailure
	}
	if req.healthBlocked(c.ch, c.modelName) {
		return ReasonHealth
	}
	inUse := 0
	if req.InUse != nil {
		inUse = req.InUse[c.ch.ID]
	}
	if c.ch.Concurrency > 0 && inUse >= c.ch.Concurrency {
		return ReasonConcurrency
	}
	if err := model.ValidateRedline(c.ch.Redline); err != nil {
		return ReasonInvalidRedline
	}
	if (c.known || c.est.Uncertain) && belowRedline(c.est, c.ch.Redline) {
		return ReasonRedline
	}
	if c.est.Blocked && ((!c.est.Reset.IsZero() && now.Before(c.est.Reset)) || (!c.est.RetryAfter.IsZero() && now.Before(c.est.RetryAfter))) {
		return ReasonBlocked
	}
	if (c.known || c.est.Uncertain) && overUsed(c.est, 98) {
		return ReasonCutoff
	}
	if (!c.known || c.est.Uncertain) && excludeUnknown(req, c.ch) {
		return ReasonUnknownQuota
	}
	if subscriptionBlocked {
		return ReasonSubscriptionRedline
	}
	return ""
}

func excludeUnknown(req Request, ch model.Channel) bool {
	switch strings.ToLower(strings.TrimSpace(req.UnknownQuota)) {
	case "exclude":
		return true
	case "allow":
		return false
	default:
		// "" / "auto" / unrecognized: classify by channel billing mode (decision #5, D-09).
		// Only a validated mapping confirmation (key, provider, fingerprint) or a
		// verified usable subscription signal matching ch proves subscription.
		hasConf := false
		if req.SubscriptionPolicy != nil {
			key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
			var conf *quota.MappingConfirmation
			if req.SubscriptionPolicy.Confirmations != nil {
				conf = req.SubscriptionPolicy.Confirmations[key]
			}
			sig, hasSig := quota.SubscriptionSignal{}, false
			if req.SubscriptionPolicy.Signals != nil {
				sig, hasSig = req.SubscriptionPolicy.Signals[ch.ID]
			}
			if conf != nil {
				if hasSig && (sig.UnknownWhy == quota.ReasonProviderMismatch || sig.UnknownWhy == quota.ReasonMappingChanged) {
					hasConf = false
				} else {
					sigProvider := ""
					if hasSig {
						sigProvider = sig.Provider
					}
					hasConf = quota.ValidMappingConfirmation(conf, ch, sigProvider)
				}
			} else if hasSig && sig.State == quota.SignalUsable && sig.Provider != "" && (sig.Key == "" || sig.Key == key) {
				hasConf = true
			}
		}
		mode := ClassifyChannelBilling(ch, req.ChannelBilling, hasConf)
		return mode != BillingSynthetic && mode != BillingSubscription
	}
}

func routeSurface(name, channel string) string {
	return SubscriptionModelName(name, channel)
}

// manualOnlyBlocked withholds a configured manual-only model unless the
// operator pinned that exact model on the card.
func manualOnlyBlocked(req Request, modelName string) bool {
	if !req.SubscriptionPolicy.ManualOnly(modelName) {
		return false
	}
	return !(manualCardPin(req) && strings.TrimSpace(req.Card.ManualModel) != "" && req.Card.Model == modelName)
}

func (req Request) healthProbeEligible(channel, name string) bool {
	return req.HealthProbeEligible[model.Route{Channel: channel, Model: routeSurface(name, channel)}]
}

func (req Request) healthBlocked(ch model.Channel, modelName string) bool {
	// DevStep disambiguates duplicate models with a channel suffix when
	// there is no positioning table. Health always uses the real name.
	return ch.HealthBlocksRoute(routeSurface(modelName, ch.ID), req.HealthProbeEligible)
}

// Keep a refused probe only as a fallback so the caller can report why the
// pin must wait when no other model is available.
func firstAutomaticModel(ch model.Channel, req Request, quotaRefused func(string) bool) string {
	sub := subscriptionSelection{policy: req.SubscriptionPolicy}
	var fallback string
	for _, name := range ch.Models {
		if req.healthBlocked(ch, name) {
			continue
		}
		if req.SubscriptionPolicy.ManualOnly(routeSurface(name, ch.ID)) {
			continue
		}
		if req.healthProbeEligible(ch.ID, name) && (req.SubscriptionPolicy.PoolBlocked(ch.ID, name) ||
			sub.evaluateRules(ch, name) == RuleExclude || quotaRefused != nil && quotaRefused(name)) {
			if fallback == "" {
				fallback = name
			}
			continue
		}
		return name
	}
	if fallback != "" {
		return fallback
	}
	if len(ch.Models) != 0 && (req.SubscriptionPolicy == nil || len(req.SubscriptionPolicy.ManualOnlyModels) == 0) {
		return ch.Models[0] // Legacy fallback after whole-channel rejection.
	}
	return ""
}

func offers(ch model.Channel, modelName string) bool {
	for _, name := range ch.Models {
		if name == modelName {
			return true
		}
	}
	return false
}

func tierListed(tiers []model.Tier, want model.Tier) bool {
	for _, t := range tiers {
		if t == want {
			return true
		}
	}
	return false
}

// hostProvided are card requirements the host meets itself, for any model:
// "browser" means the host starts a Chrome for the attempt. They are not
// model capabilities and do not narrow routing.
var hostProvided = map[string]struct{}{"browser": {}}

func hasCaps(have, need []string) bool {
	if len(need) == 0 {
		return true
	}
	set := map[string]struct{}{}
	for _, item := range have {
		set[item] = struct{}{}
	}
	for _, item := range need {
		if _, host := hostProvided[item]; host {
			continue
		}
		if _, ok := set[item]; !ok {
			return false
		}
	}
	return true
}

func fetchEst(ctx context.Context, q Quotas, id string) (quota.Estimate, bool) {
	if q == nil {
		return quota.Estimate{Unknown: true}, false
	}
	est, err := q.Remaining(ctx, id)
	if err != nil {
		return quota.Estimate{Unknown: true}, false
	}
	if est.Unknown || est.Uncertain || (est.LimitTokens <= 0 && est.LimitRequests <= 0) {
		return est, false
	}
	return est, true
}

func paceOf(ratio float64, reset, now time.Time) float64 {
	hours := reset.Sub(now).Hours()
	if hours < 1 {
		hours = 1
	}
	return ratio / hours
}

func overUsed(est quota.Estimate, pct int64) bool {
	hit := false
	if est.LimitTokens > 0 {
		hit = est.UsedTokens*100 > est.LimitTokens*pct
	}
	if est.LimitRequests > 0 && est.UsedRequests*100 > est.LimitRequests*pct {
		hit = true
	}
	if est.LimitTokens <= 0 && est.LimitRequests <= 0 {
		return (1 - est.Ratio) > float64(pct)/100+1e-9
	}
	return hit
}

func belowRedline(est quota.Estimate, redline float64) bool {
	if est.Unknown {
		return false
	}
	ppm := int64(math.Round(redline * 1_000_000))
	hit := false
	have := false
	if est.LimitTokens > 0 {
		have = true
		remain := est.LimitTokens - est.UsedTokens
		if remain < 0 || remain*1_000_000 <= est.LimitTokens*ppm {
			hit = true
		}
	}
	if est.LimitRequests > 0 {
		have = true
		remain := est.LimitRequests - est.UsedRequests
		if remain < 0 || remain*1_000_000 <= est.LimitRequests*ppm {
			hit = true
		}
	}
	if !have {
		return est.Ratio <= redline
	}
	return hit
}

func emptyReason() model.RouteReason {
	return model.RouteReason{
		Candidates: []model.RouteCandidate{},
		Filtered:   []model.FilteredCandidate{},
		Scores:     []model.RouteScore{},
	}
}

func allSameFamily(items []ranked) bool {
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if item.authorConflict != ReasonFamily {
			return false
		}
	}
	return true
}
