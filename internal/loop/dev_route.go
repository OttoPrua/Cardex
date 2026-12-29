package loop

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

// routeRequestFrom assembles the facts DevStep uses for an automatic channel
// choice. deciding clears card and objective pins on the probe so the choice
// itself is not an explicit pin. The readback projection distinguishes
// recorded prior pins and excludes the active chain's failed carriers. The
// scheduler separately preserves stored pins until their ordinary release.
// An empty positioning table supplies unsaved rows from each channel's own
// tier and models; those rows are not written to the store.
func routeRequestFrom(ctx context.Context, db *store.Store, card model.Card, objective model.Objective, now time.Time, failed string, deciding bool) (route.Request, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return route.Request{}, err
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		return route.Request{}, err
	}
	cfg := LoadConfig(rankingDir(ctx))
	rows = rowsWithModel(rows)
	if len(rows) == 0 {
		channels, rows = candidatesFromChannels(channels, cfg.SubscriptionRouting)
	}
	inUse, attempts, err := globalOccupancy(ctx, db, channels, card.ID, now)
	if err != nil {
		return route.Request{}, err
	}
	events, err := db.ListRouteEvents(ctx, card.ID)
	if err != nil {
		return route.Request{}, err
	}
	led, err := quota.BuildLedger(ctx, quota.BuildInput{
		Channels: channels,
		Attempts: attempts,
		Blocks:   QuotaBlockObservations(events),
		Unsent:   unsentAttempts(ctx, db, attempts),
		Now:      now,
	})
	if err != nil {
		return route.Request{}, err
	}
	probe := card
	obj := objective
	after := lastPassingAttempt(attempts, card.ID)
	auto := latestAutoChoice(events, card.ID, after)
	laterModel := laterPinnedModel(card, objective, auto)
	excluded := autoExcludedSince(events, card.ID, after)
	policy := LoadSubscriptionPolicy(ctx, channels, now)
	policy, err = attachFailoverBalanceOccupancy(ctx, db, channels, policy, cfg.SubscriptionRouting.MaxAge, now)
	if err != nil {
		return route.Request{}, err
	}
	if deciding {
		restoreSubscriptionCarriers(excluded, card, channels, attempts, events, policy, after)
		probe.Channel = ""
		probe.Model = ""
		obj.Channel = ""
		obj.Model = ""
		if failed != "" {
			excluded[failed] = true
		}
	} else {
		if failed == "" {
			failed = auto.exclude
		}
		if failed != "" {
			excluded[failed] = true
		}
		// The channel written by this switch is the automatic choice. Put a
		// user pin back only when that channel has not failed on this card,
		// including a failure from an earlier automatic switch.
		if auto.channel != "" && probe.Channel == auto.channel {
			probe.Channel = ""
			if auto.model != "" && (probe.Model == "" || probe.Model == auto.model) {
				probe.Model = ""
			}
			if auto.pin != "" && !excluded[auto.pin] {
				probe.Channel = auto.pin
				if auto.hasModelPin {
					probe.Model = auto.modelPin
				}
			}
		}
		// A channel written after the automatic switch stays, even when an
		// earlier exclude names it. Only the switch's own channel is cleared.
		postEvent := auto.channel != "" && probe.Channel != "" && probe.Channel != auto.channel
		if !postEvent && excluded[probe.Channel] {
			probe.Channel = ""
		}
		if auto.hasObjChannel {
			if obj.Channel != "" && obj.Channel == auto.objectiveChannel && excluded[obj.Channel] {
				obj.Channel = ""
				if !auto.hasObjModel || obj.Model == auto.objectiveModel {
					obj.Model = ""
				}
			}
		} else if excluded[obj.Channel] {
			obj.Channel = ""
		}
	}
	omit := ""
	if !deciding {
		omit = failed
	}
	if !deciding && auto.channel != "" {
		if probe.Channel != "" && probe.Channel != auto.channel && omit == probe.Channel {
			omit = ""
		}
		if obj.Channel != "" && auto.hasObjChannel && obj.Channel != auto.objectiveChannel && omit == obj.Channel {
			omit = ""
		}
	}
	// A model written after the switch keeps every channel that can serve it,
	// including one this card's earlier failure removed.
	if !deciding && omit != "" {
		if laterModel != "" && channelsOffer(channels, omit, laterModel) {
			omit = ""
		}
	}
	if floor, channel, name, held := ReviewHold(card); held {
		if probe.Tier.Rank() < floor.Rank() {
			probe.Tier = floor
		}
		if channel != "" {
			probe.Channel = channel
		}
		if name != "" {
			probe.Model = name
		}
	}
	profile, err := cfg.EffectiveProfile(ctx, db, cmp.Or(card.Objective, objective.ID))
	if err != nil {
		return route.Request{}, err
	}
	req := BuildRouteRequest(RouteInputs{
		Profile:   profile,
		Objective: obj, Channels: withoutChannel(channels, omit), Positioning: rows, InUse: inUse,
		Quota: led, AvoidChannels: excluded, SubscriptionPolicy: policy,
		UnknownQuota: cfg.UnknownQuota, ChannelBilling: cfg.ChannelBilling,
		ChannelSpeedArgs: cfg.ChannelSpeedArgs,
	}, probe, now)
	recovery, err := LoadHealthRecovery(ctx, db, req.Channels, now)
	if err != nil {
		return route.Request{}, err
	}
	req.HealthProbeEligible = model.HealthProbeEligibleSet(recovery)
	if card.Kind == model.KindReview {
		home := rankingDir(ctx)
		req.ReviewRouting, err = cfg.ReviewModelSelection.Routing(ctx, db, home, card)
	}
	return req, err
}

// fullFailoverBalancePolicy represents capacity that a future quota refresh
// could make available. The caller has already released transient occupancy
// in the probe. Retain the lowest floor attainable during a configured ramp.
func fullFailoverBalancePolicy(req route.Request) *route.SubscriptionPolicy {
	probe := *req.SubscriptionPolicy
	balance := *probe.Balance
	balance.Pools = slices.Clone(balance.Pools)
	// With occupancy cleared, every spec can read the same full window.
	// Keep each spec's own reserve and tier costs, even for missing windows.
	full := 1.0
	windows := []quota.SubscriptionWindow{{ID: "full", Remaining: &full, ResetAt: req.Now.Add(time.Hour)}}
	for i := range balance.Pools {
		pool := &balance.Pools[i]
		pool.Windows = slices.Clone(pool.Windows)
		for j := range pool.Windows {
			window := &pool.Windows[j]
			window.ID, window.Period = windows[0].ID, ""
			if window.TailRampStart > 0 && window.TailReserve != nil {
				window.Reserve = min(window.Reserve, *window.TailReserve)
				window.TailRampStart = 0
			}
		}
	}
	probe.Balance = &balance
	probe.Signals = make(map[string]quota.SubscriptionSignal, len(req.Channels))
	for _, ch := range req.Channels {
		probe.Signals[ch.ID] = quota.SubscriptionSignal{
			Provider: req.SubscriptionPolicy.BalanceProvider(ch),
			State:    quota.SignalUsable, Windows: windows, Floor: &full,
		}
	}
	return &probe
}

const (
	failoverDefaultSettleGrace   = 2 * time.Minute
	failoverDefaultReserveMaxAge = 10 * time.Minute
	failoverMaxReserveMaxAge     = 15 * time.Minute
)

func attachFailoverBalanceOccupancy(ctx context.Context, db *store.Store, channels []model.Channel, policy *route.SubscriptionPolicy, configuredMaxAge time.Duration, now time.Time) (*route.SubscriptionPolicy, error) {
	if policy == nil || policy.Balance == nil || policy.Balance.Mode != "balanced" || db == nil {
		return policy, nil
	}
	grace := failoverDefaultSettleGrace
	if policy.Balance.SettleGrace > 0 {
		grace = policy.Balance.SettleGrace
	}
	maxAge := failoverDefaultReserveMaxAge
	if configuredMaxAge > 0 {
		maxAge = configuredMaxAge
	}
	if grace > maxAge {
		maxAge = grace
	}
	if maxAge > failoverMaxReserveMaxAge {
		maxAge = failoverMaxReserveMaxAge
	}
	rows, err := db.ListBalanceAttempts(ctx, now.Add(-maxAge))
	if err != nil {
		return nil, err
	}
	attemptIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.AttemptID != "" && row.Outcome == model.OutcomeLaunchFailed {
			attemptIDs = append(attemptIDs, row.AttemptID)
		}
	}
	unsent, unsentErr := db.UnsentAttemptIDs(ctx, attemptIDs)
	if unsentErr != nil {
		unsent = nil
	}
	byChannel := make(map[string]model.Channel, len(channels))
	for _, ch := range channels {
		byChannel[ch.ID] = ch
	}
	inFlight := map[string]int{}
	reserved := map[string]map[string]float64{}
	for _, row := range rows {
		if row.UsageSource == "strict_budget_no_send" {
			continue
		}
		if row.Outcome == model.OutcomeLaunchFailed && unsent[row.AttemptID] {
			continue
		}
		if !row.CardFound {
			continue
		}
		if row.SingleShotEnabled && row.SingleShotStopped && !row.SingleShotHostClaimed {
			continue
		}
		poolID := failoverBalancePool(policy, row, byChannel)
		if poolID == "" || poolID == "unmanaged" {
			continue
		}
		var sig quota.SubscriptionSignal
		if policy.Signals != nil {
			sig = policy.Signals[row.Channel]
		}
		open, holdReserve := failoverBalanceHold(row, sig, grace, maxAge, now)
		if !open && !holdReserve {
			continue
		}
		if open {
			inFlight[poolID]++
		}
		if holdReserve {
			costs, ok := failoverBalanceCosts(policy, poolID, row)
			if ok {
				if reserved[poolID] == nil {
					reserved[poolID] = map[string]float64{}
				}
				for key, cost := range costs {
					if key != "" && cost > 0 {
						reserved[poolID][key] += cost
					}
				}
			}
		}
	}
	cloned := *policy
	cloned.PoolInFlight = inFlight
	cloned.PoolReserved = reserved
	return &cloned, nil
}

func failoverBalancePool(policy *route.SubscriptionPolicy, row store.BalanceAttemptRow, channels map[string]model.Channel) string {
	if policy == nil || policy.Balance == nil {
		return ""
	}
	if rec := row.RouteReason.Balance; rec != nil && rec.Applied && rec.ChosenPool != "" && rec.ChosenPool != "unmanaged" {
		return rec.ChosenPool
	}
	ch := channels[row.Channel]
	ch.ID = row.Channel // Historical attempts may outlive their channel.
	return policy.BalancePoolID(ch, row.Model)
}

func failoverBalanceHold(row store.BalanceAttemptRow, sig quota.SubscriptionSignal, grace, maxAge time.Duration, now time.Time) (open, reserve bool) {
	if row.Outcome == "" && row.EndedAt.IsZero() && !row.Exited {
		return true, true
	}
	if row.EndedAt.IsZero() {
		return false, false
	}
	if maxAge > 0 && !now.Before(row.EndedAt.Add(maxAge)) {
		return false, false
	}
	if sig.State != quota.SignalUsable && sig.UnknownWhy == quota.ReasonStale {
		return false, false
	}
	if sig.CapturedAt.IsZero() {
		return false, now.Before(row.EndedAt.Add(grace))
	}
	if sig.State == quota.SignalUsable && sig.CapturedAt.After(row.EndedAt.Add(grace)) {
		return false, false
	}
	return false, true
}

func failoverBalanceTier(row store.BalanceAttemptRow) model.Tier {
	if row.SingleShotEnabled {
		if row.Tier.Valid() && row.Tier != model.TierNone {
			return row.Tier
		}
		return model.DefaultTier(model.KindSpike)
	}
	rt := model.Route{Channel: row.Channel, Model: row.Model}
	if selected := row.RouteReason.SelectedTier(rt); selected.Valid() && selected != model.TierNone {
		return selected
	}
	if row.RouteReason.ActualTier.Valid() && row.RouteReason.ActualTier != model.TierNone {
		return row.RouteReason.ActualTier
	}
	if dispatch := row.RouteReason.Dispatch; dispatch != nil {
		if dispatch.ActualTier.Rank() > 0 {
			return dispatch.ActualTier
		}
		reason := row.RouteReason
		reason.Dispatch = nil
		if selected := reason.SelectedTier(rt); selected.Rank() > 0 {
			return selected
		}
		if dispatch.Tier.Rank() > 0 {
			return dispatch.Tier
		}
	}
	tier := row.Tier
	if !tier.Valid() || tier == model.TierNone {
		tier = model.DefaultTier(row.Kind)
	}
	if row.Kind == model.KindResearch && tier == model.TierT1 {
		return model.TierT2
	}
	return tier
}

func failoverBalanceCosts(policy *route.SubscriptionPolicy, poolID string, row store.BalanceAttemptRow) (map[string]float64, bool) {
	if policy == nil || policy.Balance == nil {
		return nil, false
	}
	var pool route.BalancePool
	found := false
	for _, p := range policy.Balance.Pools {
		if p.ID == poolID {
			pool = p
			found = true
			break
		}
	}
	if !found {
		return nil, false
	}
	tier := failoverBalanceTier(row)
	out := map[string]float64{}
	known := false
	for _, window := range pool.Windows {
		cost := window.EstimatedCost
		if window.CostByTier != nil {
			if c, ok := window.CostByTier[string(tier)]; ok && c > 0 {
				cost = c
			}
		}
		if cost <= 0 {
			continue
		}
		known = true
		if window.ID != "" {
			out[window.ID] = cost
		}
		if window.Period != "" {
			out[window.Period] = cost
		}
	}
	return out, known
}

func unsentAttempts(ctx context.Context, db *store.Store, attempts []model.Attempt) map[string]bool {
	ids := make([]string, 0, len(attempts))
	for i := range attempts {
		a := attempts[i]
		if a.ID != "" && (a.ErrorClass == model.ErrorLaunchFailed || a.Outcome == model.OutcomeLaunchFailed) {
			ids = append(ids, a.ID)
		}
	}
	if db == nil {
		return nil
	}
	unsent, err := db.UnsentAttemptIDs(ctx, ids)
	if err != nil {
		return nil
	}
	return unsent
}

func restoreSubscriptionCarriers(excluded map[string]bool, card model.Card, channels []model.Channel,
	attempts []model.Attempt, events []model.Event, p *route.SubscriptionPolicy, after time.Time) {
	if p == nil || !p.EnforceRedline || len(excluded) == 0 {
		return
	}
	recorded := make(map[string]model.Attempt)
	for _, a := range attempts {
		if a.Card == card.ID {
			recorded[a.ID] = a
		}
	}
	hard, exhausted := map[string]bool{}, map[string]bool{}
	for _, e := range events {
		if release, ok := activeRelease(e, card.ID, after); ok {
			hard[release.PinChannel] = true
		}
		if !activeAutoRoute(e, card.ID, after) {
			continue
		}
		var data struct {
			Exclude string `json:"exclude"`
			Attempt string `json:"attempt"`
		}
		if json.Unmarshal(e.Data, &data) != nil || data.Exclude == "" {
			continue
		}
		a := recorded[data.Attempt]
		if a.Route.Channel == data.Exclude && a.Outcome == model.OutcomeSubscriptionExhausted {
			exhausted[data.Exclude] = true
		} else {
			hard[data.Exclude] = true
		}
	}
	for _, ch := range channels {
		key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
		if ch.Runner == model.RunnerGrok && (p.Groups[key] || p.Groups["*"]) &&
			exhausted[ch.ID] && !hard[ch.ID] && !p.Exhausted[ch.ID] {
			delete(excluded, ch.ID)
		}
	}
}

// AutomaticFallbackExclusions returns the active chain's exclusions and event
// ID. It is only used after an unusable pin was released: a viable stored
// channel cannot distinguish an automatic suggestion from a same-valued pin.
func AutomaticFallbackExclusions(ctx context.Context, db *store.Store, card model.Card) (excluded map[string]bool, origin string, err error) {
	if card.Channel == "" {
		return nil, "", nil
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return nil, "", err
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil {
		return nil, "", err
	}
	after := lastPassingAttempt(attempts, card.ID)
	auto := latestAutoChoice(events, card.ID, after)
	if auto.exclude == "" || !matchesAutomaticTarget(events, card, auto, after) {
		return nil, "", nil
	}
	// Validate the switch against its cause, not the newest attempt. An
	// ordinary same-channel retry does not end the automatic failure chain.
	for _, a := range attempts {
		if a.Route.Channel != auto.exclude || a.EndedAt.IsZero() ||
			(!after.IsZero() && !a.EndedAt.After(after)) ||
			(auto.attempt == "" && a.EndedAt.After(auto.at)) || (auto.attempt != "" && a.ID != auto.attempt) {
			continue
		}
		switch a.Outcome {
		case model.OutcomeNoOutput, model.OutcomeQuotaHit, model.OutcomeSubscriptionExhausted, model.OutcomeAuthFailed, model.OutcomeUnavailable,
			model.OutcomeTransport, model.OutcomeTimeout:
			excluded := autoExcludedSince(events, card.ID, after)
			excluded[card.Channel] = true
			return excluded, auto.id, nil
		}
	}
	return nil, "", nil
}

type hardAutoRelease struct {
	Origin     string `json:"failover_origin"`
	PinChannel string `json:"pin_channel"`
	PinModel   string `json:"pin_model"`
	Channel    string `json:"channel"`
	Model      string `json:"model"`
}

func activeRelease(event model.Event, cardID string, after time.Time) (hardAutoRelease, bool) {
	var release hardAutoRelease
	ok := event.Type == "pin_released" && event.Entity == "card:"+cardID &&
		(after.IsZero() || event.TS.After(after)) && json.Unmarshal(event.Data, &release) == nil &&
		release.Origin != "" && release.PinChannel != "" && release.Channel != "" && release.PinChannel != release.Channel
	return release, ok
}

// Each durable hard release links the previous effective pin to the route
// actually written with it. Use links rather than timestamps for the chain's
// order, since callers can share the same clock value.
func matchesAutomaticTarget(events []model.Event, card model.Card, auto autoChoice, after time.Time) bool {
	if auto.channel == "" {
		return false
	}
	next := map[model.Route]model.Route{}
	for _, event := range events {
		if release, ok := activeRelease(event, card.ID, after); ok && release.Origin == auto.id {
			next[model.Route{Channel: release.PinChannel, Model: release.PinModel}] = model.Route{Channel: release.Channel, Model: release.Model}
		}
	}
	target := model.Route{Channel: auto.channel, Model: auto.model}
	for i := 0; i <= len(next); i++ {
		step, ok := next[target]
		if !ok && target.Model != "" {
			step, ok = next[model.Route{Channel: target.Channel}]
		}
		if !ok && target.Channel != "" {
			for from, to := range next {
				if from.Channel == target.Channel && (from.Model == "" || target.Model == "" || from.Model == target.Model) {
					step, ok = to, true
					break
				}
			}
		}
		if !ok {
			return target.Channel == card.Channel && (card.Model == "" || target.Model == "" || card.Model == target.Model)
		}
		target = step
	}
	return false
}

func globalOccupancy(ctx context.Context, db *store.Store, channels []model.Channel, cardID string, now time.Time) (map[string]int, []model.Attempt, error) {
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	inUse := map[string]int{}
	for _, card := range cards {
		if card.Status == model.CardRunning && card.Channel != "" {
			inUse[card.Channel]++
		}
	}
	seen := map[string]bool{}
	var attempts []model.Attempt
	appendUnique := func(list []model.Attempt) {
		for _, attempt := range list {
			if attempt.ID == "" || seen[attempt.ID] {
				continue
			}
			seen[attempt.ID] = true
			attempts = append(attempts, attempt)
		}
	}
	open, err := db.ListOpenAttempts(ctx)
	if err != nil {
		return nil, nil, err
	}
	appendUnique(open)
	if cardID != "" {
		own, err := db.ListAttempts(ctx, cardID)
		if err != nil {
			return nil, nil, err
		}
		appendUnique(own)
	}
	if since, ok := earliestWindowStart(channels, now); ok {
		usageRows, err := db.ListRoutingUsage(ctx, since)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range usageRows {
			if r.ID == "" || seen[r.ID] {
				continue
			}
			seen[r.ID] = true
			attempts = append(attempts, model.Attempt{
				ID:           r.ID,
				Card:         r.Card,
				Route:        model.Route{Channel: r.Channel, Model: r.Model},
				StartedAt:    r.StartedAt,
				EndedAt:      r.EndedAt,
				Outcome:      r.Outcome,
				ErrorClass:   r.ErrorClass,
				ErrorExcerpt: r.ErrorExcerpt,
				PromptPath:   r.PromptPath,
				Usage:        r.Usage,
			})
		}
	}
	return inUse, attempts, nil
}

func earliestWindowStart(channels []model.Channel, now time.Time) (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, ch := range channels {
		for _, w := range ch.QuotaWindows {
			start, _, ok := quota.WindowBounds(w, now)
			if !ok {
				continue
			}
			if !found || start.Before(earliest) {
				earliest = start
				found = true
			}
		}
	}
	return earliest, found
}

// withoutChannel preserves the readback projection's omission of the most
// recent failed channel; AvoidChannels filters other failed carriers.
func withoutChannel(channels []model.Channel, failed string) []model.Channel {
	if failed == "" {
		out := append([]model.Channel(nil), channels...)
		return out
	}
	out := make([]model.Channel, 0, len(channels))
	for _, ch := range channels {
		if ch.ID == failed {
			continue
		}
		out = append(out, ch)
	}
	return out
}

type autoChoice struct {
	id               string
	at               time.Time
	attempt          string
	channel          string
	pin              string
	exclude          string
	model            string
	modelPin         string
	hasModelPin      bool
	objectiveChannel string
	hasObjChannel    bool
	objectiveModel   string
	hasObjModel      bool
}

func latestAutoChoice(events []model.Event, cardID string, after time.Time) autoChoice {
	var last autoChoice
	for _, event := range events {
		if !activeAutoRoute(event, cardID, after) {
			continue
		}
		var data struct {
			Channel          string  `json:"channel"`
			Model            string  `json:"model"`
			Pin              string  `json:"pin"`
			Exclude          string  `json:"exclude"`
			Attempt          string  `json:"attempt"`
			ModelPin         *string `json:"model_pin"`
			ObjectiveChannel *string `json:"objective_channel"`
			ObjectiveModel   *string `json:"objective_model"`
		}
		if json.Unmarshal(event.Data, &data) != nil {
			continue
		}
		last = autoChoice{id: event.ID, at: event.TS, attempt: data.Attempt, channel: data.Channel, pin: data.Pin, exclude: data.Exclude, model: data.Model}
		if data.ModelPin != nil {
			last.modelPin = *data.ModelPin
			last.hasModelPin = true
		}
		if data.ObjectiveChannel != nil {
			last.objectiveChannel = *data.ObjectiveChannel
			last.hasObjChannel = true
		}
		if data.ObjectiveModel != nil {
			last.objectiveModel = *data.ObjectiveModel
			last.hasObjModel = true
		}
	}
	return last
}

// laterPinnedModel is a Model assignment written after the latest automatic
// switch. The model recorded on that switch is the earlier pin, not a new one.
// A card model is the one route.Select will use, so an unchanged card model
// does not fall through to the objective.
func laterPinnedModel(card model.Card, obj model.Objective, auto autoChoice) string {
	if auto.channel == "" {
		return ""
	}
	if strings.TrimSpace(card.Model) != "" {
		name := strings.TrimSpace(card.Model)
		automatic := auto.model != "" && name == auto.model
		if !automatic && auto.hasModelPin && name != auto.modelPin {
			return name
		}
		if !automatic && !auto.hasModelPin {
			return name
		}
	}
	if auto.hasObjModel {
		if m := strings.TrimSpace(obj.Model); m != "" && m != auto.objectiveModel {
			return m
		}
	}
	return ""
}

func channelsOffer(channels []model.Channel, id, modelName string) bool {
	modelName = strings.TrimSpace(modelName)
	if modelName == "" {
		return false
	}
	for _, ch := range channels {
		if ch.ID != id {
			continue
		}
		for _, name := range ch.Models {
			if name == modelName || surfaceModel(name) == modelName {
				return true
			}
		}
	}
	return false
}

func activeAutoRoute(event model.Event, cardID string, after time.Time) bool {
	return event.Type == "auto_route" && event.Entity == "card:"+cardID && (after.IsZero() || event.TS.After(after))
}

// Later switches keep suppressing the earlier failed carriers of this chain,
// not just the most recently failed one.
func autoExcludedSince(events []model.Event, cardID string, after time.Time) map[string]bool {
	out := map[string]bool{}
	roots := map[string]bool{}
	for _, event := range events {
		if !activeAutoRoute(event, cardID, after) {
			continue
		}
		var data struct {
			Exclude string `json:"exclude"`
		}
		if json.Unmarshal(event.Data, &data) != nil || data.Exclude == "" {
			continue
		}
		out[data.Exclude] = true
		roots[event.ID] = true
	}
	for _, event := range events {
		if release, ok := activeRelease(event, cardID, after); ok && roots[release.Origin] {
			out[release.PinChannel] = true
		}
	}
	return out
}

// A successful attempt ends the automatic failure chain. Later rework does
// not inherit the transient exclusions of an attempt that has already passed.
func lastPassingAttempt(attempts []model.Attempt, cardID string) time.Time {
	var at time.Time
	for _, attempt := range attempts {
		if attempt.Card == cardID && attempt.Outcome == model.OutcomePassed && attempt.EndedAt.After(at) {
			at = attempt.EndedAt
		}
	}
	return at
}

// keptPin is the user pin to remember across an automatic write. A channel
// stored by the previous auto_route is not itself a user pin. A pin that
// names a channel an earlier automatic switch already failed is not kept.
func keptPin(events []model.Event, card model.Card, after time.Time) string {
	auto := latestAutoChoice(events, card.ID, after)
	pin := card.Channel
	if matchesAutomaticTarget(events, card, auto, after) {
		pin = auto.pin
	}
	if autoExcludedSince(events, card.ID, after)[pin] {
		return ""
	}
	return pin
}

// modelChannelSep aliases a model name that several channels offer, so one
// channel's tier cannot qualify another channel.
const modelChannelSep = route.ChannelModelSeparator

// candidatesFromChannels builds selector rows from each channel's own tier
// and models. Shared model names are aliased per channel. Nothing is stored.
func candidatesFromChannels(channels []model.Channel, routing SubscriptionRoutingConfig) ([]model.Channel, []model.Positioning) {
	counts := map[string]int{}
	for _, ch := range channels {
		for _, name := range uniqueModels(ch.Models) {
			if routing.ManualOnly(name) {
				continue
			}
			counts[name]++
		}
	}
	bound := make([]model.Channel, len(channels))
	var rows []model.Positioning
	for i, ch := range channels {
		bound[i] = ch
		names := uniqueModels(ch.Models)
		offered := make([]string, 0, len(names))
		for _, name := range names {
			if routing.ManualOnly(name) {
				continue
			}
			label := name
			if counts[name] > 1 {
				label = name + modelChannelSep + ch.ID
			}
			offered = append(offered, label)
			if ch.Tier == "" || ch.Tier == model.TierNone {
				continue
			}
			rows = append(rows, model.Positioning{
				Model: label,
				Tiers: []model.Tier{ch.Tier},
			})
		}
		bound[i].Models = offered
	}
	return bound, rows
}

func uniqueModels(models []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range models {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func surfaceModel(name string) string {
	if i := strings.Index(name, modelChannelSep); i >= 0 {
		return name[:i]
	}
	return name
}

// QuotaBlockObservations parses quota_block events (both legacy reset-only
// and v2 reset/retry_after formats) into quota.LimitObservation values.
func QuotaBlockObservations(events []model.Event) []quota.LimitObservation {
	var out []quota.LimitObservation
	for _, event := range events {
		if event.Type != "quota_block" {
			continue
		}
		var data struct {
			Channel    string `json:"channel"`
			AttemptID  string `json:"attempt_id"`
			ObservedAt string `json:"observed_at"`
			Scope      string `json:"scope"`
			Reset      string `json:"reset"`
			RetryAfter string `json:"retry_after"`
			Source     string `json:"source"`
		}
		if err := json.Unmarshal(event.Data, &data); err != nil || data.Channel == "" {
			continue
		}
		obs := event.TS.UTC()
		if data.ObservedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, data.ObservedAt); err == nil {
				obs = t.UTC()
			}
		}
		item := quota.LimitObservation{
			Channel:    data.Channel,
			AttemptID:  data.AttemptID,
			ObservedAt: obs,
			Scope:      data.Scope,
			Source:     data.Source,
		}
		if data.Reset != "" {
			if t, err := time.Parse(time.RFC3339Nano, data.Reset); err == nil {
				utc := t.UTC()
				item.ResetAt = &utc
			}
		}
		if data.RetryAfter != "" {
			if t, err := time.Parse(time.RFC3339Nano, data.RetryAfter); err == nil {
				utc := t.UTC()
				item.RetryAfter = &utc
			}
		}
		if item.ResetAt != nil || item.RetryAfter != nil {
			out = append(out, item)
		}
	}
	return out
}

// LoadHealthRecovery shares the same read-only projection across dispatch,
// failover, Inspect and doctor. Only legacy quarantines need strike history.
func LoadHealthRecovery(ctx context.Context, db *store.Store, channels []model.Channel, now time.Time) (model.ChannelHealthRecoveryView, error) {
	var out model.ChannelHealthRecoveryView
	var byChannel map[string][]model.Event
	var open map[string]model.Attempt
	for _, ch := range channels {
		if ch.Health == model.HealthDegraded && len(model.QuarantinedModels(ch.LastError)) > 0 && byChannel == nil {
			events, err := db.ListEventsByTypes(ctx, model.EventModelHealthRecovery)
			if err != nil {
				return nil, err
			}
			byChannel = make(map[string][]model.Event)
			for _, e := range events {
				byChannel[e.Entity] = append(byChannel[e.Entity], e)
			}
			rows, err := db.ListOpenAttempts(ctx)
			if err != nil {
				return nil, err
			}
			open = make(map[string]model.Attempt, len(rows))
			for _, a := range rows {
				open[a.ID] = a
			}
		}
		view, err := channelRecovery(ctx, db, ch, byChannel["channel:"+ch.ID], open, now)
		if err != nil {
			return nil, err
		}
		out = append(out, view...)
	}
	return out, nil
}

func channelRecovery(ctx context.Context, db *store.Store, ch model.Channel, events []model.Event, open map[string]model.Attempt, now time.Time) (model.ChannelHealthRecoveryView, error) {
	var strikes []model.Event
	view := model.EvaluateChannelHealthRecovery(ch, events, nil, open, now)
	for _, state := range view {
		if state.Model != "" && state.Status == model.HealthManualRecovery {
			var err error
			strikes, err = db.ListEntityEvents(ctx, "channel:"+ch.ID, "unavailable_strike")
			if err != nil {
				return nil, err
			}
			view = model.EvaluateChannelHealthRecovery(ch, events, strikes, open, now)
			break
		}
	}
	// Ordinary StartedAt binds the checkout preparation receipt. Use the
	// host's executor start for the live deadline only in this projection.
	// Missing execution evidence still has the bounded StartedAt fallback.
	var adjusted bool
	for _, state := range view {
		a, ok := open[state.ProbeAttempt]
		if !ok || now.Before(state.ExpiresAt) || !host.LiveHost(a) || a.Outcome != "" {
			continue
		}
		starts, err := db.ListEntityEvents(ctx, "attempt:"+a.ID, "executor_pgid")
		if err != nil {
			return nil, err
		}
		if n := len(starts); n > 0 && starts[n-1].TS.After(a.StartedAt) {
			a.StartedAt = starts[n-1].TS
			open[a.ID] = a
			adjusted = true
		}
	}
	if adjusted {
		view = model.EvaluateChannelHealthRecovery(ch, events, strikes, open, now)
	}
	return view, nil
}

// HealthProbeStateTx reads the current claim under the caller's write lock.
// Before lease expiry the holder may not even have an attempt row yet.
func HealthProbeStateTx(ctx context.Context, db *store.Store, ch model.Channel, name string, now time.Time) (model.ModelHealthRecoveryState, error) {
	events, err := db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
	if err != nil {
		return model.ModelHealthRecoveryState{}, err
	}
	view, err := channelRecovery(ctx, db, ch, events, nil, now)
	s := view.ForModel(name)
	if err != nil || s.ProbeAttempt == "" || now.Before(s.ExpiresAt) {
		return s, err
	}
	a, err := db.GetAttempt(ctx, s.ProbeAttempt)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	view, err = channelRecovery(ctx, db, ch, events, map[string]model.Attempt{a.ID: a}, now)
	return view.ForModel(name), err
}
