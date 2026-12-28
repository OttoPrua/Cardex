package sched

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

type RouteSimulation struct {
	Card         string                     `json:"card"`
	Tier         model.Tier                 `json:"tier"`
	Kind         model.CardKind             `json:"kind"`
	Status       model.CardStatus           `json:"status"`
	Path         string                     `json:"path"`
	Current      *SimulatedRoute            `json:"current,omitempty"`
	Soft         *SimulatedRoute            `json:"soft,omitempty"`
	Full         *SimulatedRoute            `json:"full,omitempty"`
	Balanced     *SimulatedRoute            `json:"balanced,omitempty"`
	Diverged     bool                       `json:"diverged"`
	Signals      []quota.SubscriptionStatus `json:"signals,omitempty"`
	PoolRefusals []model.FilteredCandidate  `json:"pool_refusals,omitempty"`
	Coverage     []string                   `json:"coverage"`
}

type SimulatedRoute struct {
	Route  model.Route       `json:"route"`
	Reason model.RouteReason `json:"reason"`
	Error  string            `json:"error,omitempty"`
}

func annotatePinnedSpeed(out *RouteSimulation, req route.Request, channels []model.Channel) {
	if out == nil || out.Path != "pinned" || strings.TrimSpace(req.RequestedSpeed) == "" {
		return
	}
	pinCh, pinModel := route.EffectivePin(req)
	var filtered []model.FilteredCandidate
	var chosen model.Channel
	chosenModel := ""
	supported := false
	for _, ch := range channels {
		if pinCh != "" && ch.ID != pinCh {
			continue
		}
		if pinCh == "" && pinModel != "" && len(ch.Models) > 0 && !slices.Contains(ch.Models, pinModel) {
			continue
		}
		name := pinModel
		if name == "" {
			name = pinnedAutomaticModel([]model.Channel{ch}, ch.ID, "", req.SubscriptionPolicy)
		}
		shown := name
		if shown == "" && len(ch.Models) > 0 {
			shown = ch.Models[0]
		}
		reject := func(reason string) {
			if ch.ID == "" {
				return
			}
			filtered = append(filtered, model.FilteredCandidate{Channel: ch.ID, Model: shown, Reason: reason})
		}
		if ch.CompatibleRuntimeHeld() {
			reject(route.ReasonCompatibleRuntime)
		} else if name == "" || (req.SubscriptionPolicy.ManualOnly(route.SubscriptionModelName(name, ch.ID)) && !operatorPinnedModel(req.Card, ch.ID, name)) {
			reject(route.ReasonManualOnly)
		} else if ch.HealthBlocksModel(name) {
			reject(route.ReasonHealth)
		} else if req.SpeedSupported == nil || !req.SpeedSupported(ch, req.RequestedSpeed) {
			reject(route.ReasonSpeedUnsupported)
		} else {
			chosen = ch
			chosenModel = name
			supported = true
			break
		}
		if pinCh != "" {
			break
		}
	}
	current := &SimulatedRoute{}
	if !supported {
		current.Error = route.ErrPinnedUnavailable.Error()
		current.Reason.Filtered = filtered
	} else {
		current.Route = model.Route{Channel: chosen.ID, Model: chosenModel, Speed: req.RequestedSpeed}
		current.Reason.Dispatch = &model.RouteDispatch{Speed: req.RequestedSpeed, SpeedSource: req.SpeedSource}
		current.Reason.Filtered = filtered
	}
	out.Current = current
}

func operatorPinnedModel(card model.Card, channelID, modelName string) bool {
	if card.StrictComparison() || card.ManualModel == "" || card.Model != modelName {
		return false
	}
	if card.ManualChannel != "" && card.Channel != card.ManualChannel {
		return false
	}
	if card.Channel != "" && card.Channel != channelID {
		return false
	}
	return true
}

func (r *Runner) SimulateRoute(ctx context.Context, db *store.Store, id, policy string) (RouteSimulation, error) {
	card, err := db.GetCard(ctx, id)
	if err != nil {
		return RouteSimulation{}, err
	}
	out := RouteSimulation{Card: id, Tier: card.Tier, Kind: card.Kind, Status: card.Status, Path: "automatic",
		Coverage: []string{"automatic routing only; no classification, checkout, claim, fill, pin release, or future occupancy changes"}}
	if !out.Tier.Valid() || out.Tier == model.TierNone {
		out.Tier = model.DefaultTier(card.Kind)
	}
	obj, err := db.GetObjective(ctx, card.Objective)
	if err != nil {
		return out, err
	}
	if policy == "balanced" {
		if shot, err := db.SingleShot(ctx, id); err != nil {
			return out, err
		} else if shot.Enabled() {
			out.Path = "single_shot"
			return out, nil
		}
		if policyBudget, err := db.StrictAttemptPolicy(ctx, card.Objective); err != nil {
			return out, err
		} else if policyBudget != nil {
			out.Path = "strict_attempt_budget"
			return out, nil
		}
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return out, err
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		return out, err
	}
	ctx, err = r.withReviewRouting(ctx, db, card)
	if err != nil {
		return out, err
	}
	req := reviewRequest(ctx, routingRequest(card, obj, channels, rows))
	events, err := db.ListEvents(ctx, "card:"+id)
	if err != nil {
		return out, err
	}
	_, recovery := route.RecoveryPin(card, events)
	heldFloor, heldChannel, heldModel, held := loop.ReviewHold(card)
	homeCfg := loop.LoadConfig(r.Home)
	cfg := homeCfg.SubscriptionRouting
	now := r.now()
	req.Now = now
	req.Profile, err = homeCfg.EffectiveProfile(ctx, db, card.Objective)
	if err != nil {
		return out, err
	}
	req = loop.BindSpeed(req, homeCfg.ChannelSpeedArgs)
	if heldChannel == "" && heldModel == "" {
		if held && req.Card.Tier.Rank() < heldFloor.Rank() {
			req.Card.Tier = heldFloor
		}
		if err := prepareProfileRetry(ctx, db, &req, events); err != nil {
			return out, err
		}
		card, obj = req.Card, req.Objective
	}
	internal := internalPoolPin(card, events)
	pinCh, pinModel := route.EffectivePin(req)
	poolPolicy := loop.SubscriptionPolicyFor(r.Home, channels, now, cfg)
	if balanceAdmissionOn(poolPolicy) {
		poolPolicy, err = r.simulationSubscriptionPolicy(ctx, db, channels, now, cfg)
		if err != nil {
			return out, err
		}
	}
	balancePolicy, _, err := r.strictBudgetBalanceBypass(ctx, db, card, poolPolicy)
	if err != nil {
		return out, err
	}
	var addRefusal func(string, string, bool, bool)
	addRefusal = func(ch, name string, checkPool, manualPoolBypass bool) {
		if ch == "" && name != "" {
			for _, channel := range channels {
				if slices.Contains(channel.Models, name) {
					addRefusal(channel.ID, name, checkPool, manualPoolBypass)
				}
			}
			return
		}
		name = pinnedAutomaticModel(channels, ch, name, poolPolicy)
		manual := balanceManualPin(ctx, db, card, model.Route{Channel: ch, Model: name}, true)
		if checkPool && !(manualPoolBypass && manual) && poolPolicy.PoolBlocked(ch, name) {
			out.PoolRefusals = append(out.PoolRefusals, poolRefusal(ch, name).Filtered...)
		}
		channel, ok := channelByID(channels, ch)
		if !ok || name == "" || manual || !balanceAdmissionOn(balancePolicy) {
			return
		}
		tier := pinnedCandidateTier(req, channel, name)
		if balanceCardEligible(balancePolicy, card, tier) {
			if why := balanceCandidateRefusal(balancePolicy, channel, name, tier, now); why != "" {
				out.PoolRefusals = append(out.PoolRefusals, model.FilteredCandidate{Channel: ch, Model: name, Reason: why})
			}
		}
	}
	selectRoute := route.Select
	switch {
	case card.StrictComparison():
		out.Path = "strict_comparison"
	case len(route.ExplicitCompatibleHold(req)) != 0:
		out.Path = "api_hold"
	case held && heldChannel == "" && heldModel == "" && pinCh == "" && pinModel == "":
		out.Tier = card.Tier
		selectRoute = selectHeldReviewRoute
	case held:
		out.Path = "held_review"
		if internal {
			if heldChannel != "" {
				addRefusal(heldChannel, heldModel, true, true)
			} else {
				for _, ch := range channels {
					if slices.Contains(ch.Models, heldModel) {
						addRefusal(ch.ID, heldModel, true, true)
					}
				}
			}
		}
	case recovery:
		out.Path = "approved_recovery_pin"
	default:
		if pinCh == "" && !profileSelectsRetry(req) {
			savedRoute, saved, err := savedLaunchRoute(ctx, db, req)
			if err != nil {
				return out, err
			}
			if saved {
				ch, _ := channelByID(channels, savedRoute.Channel)
				req.SubscriptionPolicy = poolPolicy
				if rt, ok := savedRouteTarget(req, ch, savedRoute); ok {
					if tier, _, _ := savedRouteTier(ctx, db, req, ch, rt, balancePolicy); tier != model.TierNone {
						out.Path = "saved_route"
						addRefusal(rt.Channel, rt.Model, true, false)
					}
				}
			}
		}
		if out.Path == "automatic" && internal {
			addRefusal(pinCh, pinModel, true, true)
			if len(out.PoolRefusals) != 0 {
				card.Channel, card.Model, obj.Channel, obj.Model = "", "", "", ""
			} else {
				out.Path = "pinned"
			}
		} else if out.Path == "automatic" && (pinCh != "" || pinModel != "") {
			out.Path = "pinned"
			addRefusal(pinCh, pinModel, pinCh == "" && pinModel != "", true)
		}
	}
	req.SubscriptionPolicy = poolPolicy
	annotatePinnedSpeed(&out, req, channels)
	if out.Path != "automatic" {
		return out, nil
	}
	inUse, resume, err := simulationOccupancy(ctx, db, card.ID)
	if err != nil {
		return out, err
	}
	if resume {
		out.Path = "open_attempt"
		return out, nil
	}
	quotas, err := r.quotaView(ctx, db, channels)
	if err != nil {
		return out, err
	}
	out.Signals = quota.SubscriptionStatuses(r.Home, channels, now, cfg.MaxAge, cfg.DefaultRedline)
	cardAttempts, err := db.ListAttempts(ctx, id)
	if err != nil {
		return out, err
	}
	req = reviewRequest(ctx, BuildRouteRequest(RouteInputs{
		Profile: req.Profile, AvoidChannels: req.AvoidChannels, ChannelSpeedArgs: homeCfg.ChannelSpeedArgs,
		Objective: obj, Channels: channels, Positioning: rows, Quota: quotas, InUse: inUse,
		AttemptIndex: len(cardAttempts), UnknownQuota: homeCfg.UnknownQuota, ChannelBilling: homeCfg.ChannelBilling,
	}, card, now))
	const shadowOccupancyUnavailableCoverage = "shadow balance trial unavailable: live occupancy projection failed"
	run := func(cfg loop.SubscriptionRoutingConfig) (*SimulatedRoute, error) {
		var err error
		req.SubscriptionPolicy, err = r.simulationSubscriptionPolicy(ctx, db, channels, now, cfg)
		if err != nil {
			return nil, err
		}
		if req.SubscriptionPolicy != nil && req.SubscriptionPolicy.BalanceOccupancyUnavailable &&
			!slices.Contains(out.Coverage, shadowOccupancyUnavailableCoverage) {
			out.Coverage = append(out.Coverage, shadowOccupancyUnavailableCoverage)
		}
		picked, reason, err := selectRoute(ctx, req)
		result := &SimulatedRoute{Route: picked, Reason: reason}
		if errors.Is(err, route.ErrNoCandidate) {
			result.Error = err.Error()
			err = nil
		}
		return result, err
	}
	out.Current, err = run(cfg)
	if err != nil || policy == "current" {
		return out, err
	}
	if policy == "balanced" {
		trial := cfg
		trial.Balance.Mode = "balanced"
		if trial.Balance.UnmanagedPolicy == "" {
			trial.Balance.UnmanagedPolicy = "fallback_only"
		}
		out.Balanced, err = run(trial)
		if err == nil && out.Current != nil && out.Balanced != nil {
			out.Diverged = out.Current.Route != out.Balanced.Route
		}
		return out, err
	}
	cfg.Mode, cfg.RedlineMode, cfg.ResetBoostMode = "soft", "off", "off"
	if len(cfg.Groups) == 0 {
		cfg.Groups = map[string]bool{"*": true}
	}
	if policy == "soft" {
		out.Soft, err = run(cfg)
		if err != nil {
			return out, err
		}
		out.Diverged = out.Current.Route != out.Soft.Route
	} else {
		cfg.RedlineMode, cfg.ResetBoostMode = "enforce", "on"
		cfg.Rules = append([]loop.SubscriptionRuleConfig(nil), cfg.Rules...)
		for i := range cfg.Rules {
			if cfg.Rules[i].Mode == "shadow" {
				cfg.Rules[i].Mode = "on"
			}
		}
		out.Full, err = run(cfg)
		if err != nil {
			return out, err
		}
		out.Diverged = out.Current.Route != out.Full.Route
	}
	return out, nil
}

func (r *Runner) simulationSubscriptionPolicy(ctx context.Context, db *store.Store, channels []model.Channel, now time.Time, cfg loop.SubscriptionRoutingConfig) (*route.SubscriptionPolicy, error) {
	policy := loop.SubscriptionPolicyFor(r.Home, channels, now, cfg)
	if !balanceOccupancyOn(policy) {
		return policy, nil
	}
	occ, err := r.projectBalanceOccupancyLive(ctx, db, channels, policy, now)
	if err != nil {
		if balanceMode(policy) == "shadow" && ctx.Err() == nil {
			cloned := *policy
			cloned.BalanceOccupancyUnavailable = true
			return &cloned, nil
		}
		return nil, err
	}
	cloned := *policy
	cloned.PoolInFlight = maps.Clone(occ.PoolInFlight)
	cloned.PoolReserved = make(map[string]map[string]float64, len(occ.PoolReserved))
	for pool, windows := range occ.PoolReserved {
		cloned.PoolReserved[pool] = maps.Clone(windows)
	}
	return &cloned, nil
}

func simulationOccupancy(ctx context.Context, db *store.Store, cardID string) (map[string]int, bool, error) {
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return nil, false, err
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return nil, false, err
	}
	byID, live := map[string]model.Card{}, map[string]bool{}
	for _, c := range cards {
		byID[c.ID] = c
	}
	for _, a := range attempts {
		active := host.LiveHost(a)
		if active {
			live[a.Card] = true
		}
		if a.Card == cardID && (active || (a.PID == 0 && attemptOpen(a))) {
			return nil, true, nil
		}
	}
	inUse := map[string]int{}
	for _, a := range attempts {
		if !attemptOccupies(a) {
			continue
		}
		c := byID[a.Card]
		if a.PID == 0 {
			if c.StrictDeps {
				continue
			}
			if !live[c.ID] && (c.Status == model.CardReady || (c.Status == model.CardWaiting && c.WaitReason == model.PreparedRetainedCheckoutWait) || c.GeneratedFileClaimWait()) {
				provisional, err := db.IsProvisionalRetainedPreparation(ctx, c, a)
				if err != nil {
					return nil, false, err
				}
				if provisional {
					continue
				}
			}
		}
		inUse[a.Route.Channel]++
	}
	return inUse, false, nil
}
