package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	defaultSettleGrace   = 2 * time.Minute
	defaultReserveMaxAge = 10 * time.Minute
	maxReserveMaxAge     = 15 * time.Minute
)

// BalanceOccupancy is the live in-flight projection for one dispatch tick.
// Unknown quota is never stored here as 0 or 1; reserved costs come only
// from configured estimated_cost / cost_by_tier values.
type BalanceOccupancy struct {
	PoolInFlight map[string]int
	PoolReserved map[string]map[string]float64
	Unavailable  bool
}

var (
	errPoolReservationChanged = errors.New("balance pool concurrency or reserve changed")
	listBalanceAttempts       = func(ctx context.Context, db *store.Store, since time.Time) ([]store.BalanceAttemptRow, error) {
		return db.ListBalanceAttempts(ctx, since)
	}
)

func (o *BalanceOccupancy) ensure() {
	if o.PoolInFlight == nil {
		o.PoolInFlight = map[string]int{}
	}
	if o.PoolReserved == nil {
		o.PoolReserved = map[string]map[string]float64{}
	}
}

// AddOpen records one live open attempt against its pool's concurrency count.
func (o *BalanceOccupancy) AddOpen(poolID string) {
	if o == nil || poolID == "" || poolID == "unmanaged" {
		return
	}
	o.ensure()
	o.PoolInFlight[poolID]++
}

// AddReserve records estimated in-flight or settling quota costs against a pool
// without occupying a concurrency slot.
func (o *BalanceOccupancy) AddReserve(poolID string, reserved map[string]float64) {
	if o == nil || poolID == "" || poolID == "unmanaged" || len(reserved) == 0 {
		return
	}
	o.ensure()
	if o.PoolReserved[poolID] == nil {
		o.PoolReserved[poolID] = map[string]float64{}
	}
	for key, cost := range reserved {
		if key == "" || cost <= 0 {
			continue
		}
		o.PoolReserved[poolID][key] += cost
	}
}

// Add records one newly started attempt against its pool so the next card
// in the same tick sees the updated N_p and I_pw.
func (o *BalanceOccupancy) Add(poolID string, reserved map[string]float64) {
	o.AddOpen(poolID)
	o.AddReserve(poolID, reserved)
}

func balanceMode(policy *route.SubscriptionPolicy) string {
	if policy == nil || policy.Balance == nil {
		return "off"
	}
	if policy.Balance.Mode == "" {
		return "off"
	}
	return policy.Balance.Mode
}

func balanceAdmissionOn(policy *route.SubscriptionPolicy) bool {
	return balanceMode(policy) == "balanced"
}

func balanceOccupancyOn(policy *route.SubscriptionPolicy) bool {
	mode := balanceMode(policy)
	return mode == "balanced" || mode == "shadow"
}

func settleGraceOf(policy *route.SubscriptionPolicy) time.Duration {
	if policy != nil && policy.Balance != nil && policy.Balance.SettleGrace > 0 {
		return policy.Balance.SettleGrace
	}
	return defaultSettleGrace
}

func (r *Runner) reserveMaxAge(grace time.Duration) time.Duration {
	configured := time.Duration(0)
	if r != nil && r.Home != "" {
		configured = loop.LoadConfig(r.Home).SubscriptionRouting.MaxAge
	}
	return reserveMaxAgeOf(grace, configured)
}

func reserveMaxAgeOf(grace, configured time.Duration) time.Duration {
	base := defaultReserveMaxAge
	if configured > 0 {
		base = configured
	}
	if grace > base {
		base = grace
	}
	if base > maxReserveMaxAge {
		return maxReserveMaxAge
	}
	return base
}

func (r *Runner) liveBalanceAdmissionConfig(channels []model.Channel) (*route.SubscriptionPolicy, time.Duration) {
	if r == nil || r.Home == "" {
		return nil, defaultReserveMaxAge
	}
	cfg := loop.LoadConfig(r.Home).SubscriptionRouting
	policy := loop.SubscriptionPolicyFor(r.Home, channels, r.now(), cfg)
	return policy, reserveMaxAgeOf(settleGraceOf(policy), cfg.MaxAge)
}

func (r *Runner) liveBalancePolicy(channels []model.Channel) *route.SubscriptionPolicy {
	policy, _ := r.liveBalanceAdmissionConfig(channels)
	return policy
}

func (r *Runner) ensureBalanceOccupancy(ctx context.Context, db *store.Store, channels []model.Channel, attempts []model.Attempt) error {
	if r == nil {
		return nil
	}
	policy := r.liveBalancePolicy(channels)
	if !balanceOccupancyOn(policy) {
		r.balanceOcc = BalanceOccupancy{}
		r.balanceOccReady = false
		return nil
	}
	var occ BalanceOccupancy
	var err error
	if attempts == nil {
		occ, err = r.projectBalanceOccupancyLive(ctx, db, channels, policy, r.now())
	} else {
		occ, err = r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, r.now())
	}
	if err != nil {
		if balanceMode(policy) == "shadow" && ctx.Err() == nil {
			r.noteTickError(ctx, db, "subscription_routing", "", "", fmt.Errorf("shadow balance occupancy unavailable: %w", err))
			r.balanceOcc = BalanceOccupancy{Unavailable: true}
			r.balanceOccReady = true
			return nil
		}
		r.balanceOcc = BalanceOccupancy{}
		r.balanceOccReady = false
		return err
	}
	r.balanceOcc = occ
	r.balanceOccReady = true
	return nil
}

func (r *Runner) attachBalanceOccupancy(policy *route.SubscriptionPolicy) *route.SubscriptionPolicy {
	if policy == nil || !balanceOccupancyOn(policy) || r == nil || !r.balanceOccReady {
		return policy
	}
	cloned := *policy
	if r.balanceOcc.Unavailable {
		if balanceMode(policy) == "shadow" {
			cloned.BalanceOccupancyUnavailable = true
		}
		cloned.PoolInFlight = nil
		cloned.PoolReserved = nil
		return &cloned
	}
	cloned.BalanceOccupancyUnavailable = false
	cloned.PoolInFlight = maps.Clone(r.balanceOcc.PoolInFlight)
	cloned.PoolReserved = map[string]map[string]float64{}
	for pool, windows := range r.balanceOcc.PoolReserved {
		cloned.PoolReserved[pool] = maps.Clone(windows)
	}
	return &cloned
}

func (r *Runner) projectBalanceOccupancyLive(ctx context.Context, db *store.Store, channels []model.Channel, policy *route.SubscriptionPolicy, now time.Time) (BalanceOccupancy, error) {
	if !balanceOccupancyOn(policy) {
		return BalanceOccupancy{PoolInFlight: map[string]int{}, PoolReserved: map[string]map[string]float64{}}, nil
	}
	grace := settleGraceOf(policy)
	maxAge := r.reserveMaxAge(grace)
	return r.projectBalanceOccupancyLiveWithMaxAge(ctx, db, channels, policy, maxAge, now)
}

// projectBalanceOccupancyLiveWithMaxAge projects live occupancy without reading
// config from disk, making it safe to call inside SQLite write transactions.
func (r *Runner) projectBalanceOccupancyLiveWithMaxAge(ctx context.Context, db *store.Store, channels []model.Channel, policy *route.SubscriptionPolicy, maxAge time.Duration, now time.Time) (BalanceOccupancy, error) {
	occ := BalanceOccupancy{PoolInFlight: map[string]int{}, PoolReserved: map[string]map[string]float64{}}
	if !balanceOccupancyOn(policy) {
		return occ, nil
	}
	if maxAge <= 0 {
		maxAge = reserveMaxAgeOf(settleGraceOf(policy), 0)
	}
	rows, err := listBalanceAttempts(ctx, db, now.Add(-maxAge))
	if err != nil {
		return occ, err
	}
	return projectBalanceOccupancyRowsWithStore(ctx, db, channels, rows, policy, maxAge, now), nil
}

func projectBalanceOccupancyRows(channels []model.Channel, rows []store.BalanceAttemptRow, policy *route.SubscriptionPolicy, now time.Time) BalanceOccupancy {
	return projectBalanceOccupancyRowsWithStore(context.Background(), nil, channels, rows, policy, reserveMaxAgeOf(settleGraceOf(policy), 0), now)
}

func projectBalanceOccupancyRowsWithStore(ctx context.Context, db *store.Store, channels []model.Channel, rows []store.BalanceAttemptRow, policy *route.SubscriptionPolicy, maxAge time.Duration, now time.Time) BalanceOccupancy {
	occ := BalanceOccupancy{PoolInFlight: map[string]int{}, PoolReserved: map[string]map[string]float64{}}
	if !balanceOccupancyOn(policy) {
		return occ
	}
	byChannel := make(map[string]model.Channel, len(channels))
	for _, ch := range channels {
		byChannel[ch.ID] = ch
	}
	grace := settleGraceOf(policy)
	attemptIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.AttemptID != "" && row.Outcome == model.OutcomeLaunchFailed {
			attemptIDs = append(attemptIDs, row.AttemptID)
		}
	}
	unsent := explicitlyUnsentIDs(ctx, db, attemptIDs)
	for _, row := range rows {
		var exitPtr *int
		if row.Exited {
			v := 0
			exitPtr = &v
		}
		attempt := model.Attempt{
			ID:          row.AttemptID,
			Card:        row.CardID,
			Route:       model.Route{Channel: row.Channel, Model: row.Model},
			RouteReason: row.RouteReason,
			Outcome:     row.Outcome,
			EndedAt:     row.EndedAt,
			Exit:        exitPtr,
			Usage:       model.Usage{Source: row.UsageSource},
		}
		if skipBalanceAttempt(attempt) || (attempt.Outcome == model.OutcomeLaunchFailed && unsent[attempt.ID]) {
			continue
		}
		if !row.CardFound {
			continue
		}
		if row.SingleShotEnabled && row.SingleShotStopped && !row.SingleShotHostClaimed {
			continue
		}
		poolID := attemptBalancePool(policy, attempt, byChannel)
		if poolID == "" {
			continue
		}
		sig := quota.SubscriptionSignal{}
		if policy != nil {
			sig = policy.Signals[attempt.Route.Channel]
		}
		open, reserve := balanceAttemptHold(attempt, sig, grace, maxAge, now)
		if !open && !reserve {
			continue
		}
		card := model.Card{ID: row.CardID, Kind: row.Kind, Tier: row.Tier}
		shot := model.SingleShot{}
		if row.SingleShotEnabled {
			shot.AttemptID = row.AttemptID
			shot.Route = attempt.Route
			shot.Stopped = row.SingleShotStopped
			shot.HostClaimed = row.SingleShotHostClaimed
		}
		reserved, costOK := attemptBalanceCosts(policy, poolID, card, attempt, shot)
		if open {
			occ.AddOpen(poolID)
		}
		if reserve && costOK {
			occ.AddReserve(poolID, reserved)
		}
	}
	return occ
}

func (r *Runner) projectBalanceOccupancy(ctx context.Context, db *store.Store, channels []model.Channel, attempts []model.Attempt, policy *route.SubscriptionPolicy, now time.Time) (BalanceOccupancy, error) {
	occ := BalanceOccupancy{PoolInFlight: map[string]int{}, PoolReserved: map[string]map[string]float64{}}
	if !balanceOccupancyOn(policy) {
		return occ, nil
	}
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return occ, err
	}
	byCard := make(map[string]model.Card, len(cards))
	for _, card := range cards {
		byCard[card.ID] = card
	}
	byChannel := make(map[string]model.Channel, len(channels))
	for _, ch := range channels {
		byChannel[ch.ID] = ch
	}
	shots := map[string]model.SingleShot{}
	grace := settleGraceOf(policy)
	maxAge := r.reserveMaxAge(grace)
	attemptIDs := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		if attempt.ID != "" && attempt.Outcome == model.OutcomeLaunchFailed {
			attemptIDs = append(attemptIDs, attempt.ID)
		}
	}
	unsent := explicitlyUnsentIDs(ctx, db, attemptIDs)
	for _, attempt := range attempts {
		if skipBalanceAttempt(attempt) || (attempt.Outcome == model.OutcomeLaunchFailed && unsent[attempt.ID]) {
			continue
		}
		card := byCard[attempt.Card]
		if card.ID == "" {
			got, getErr := db.GetCard(ctx, attempt.Card)
			if getErr != nil {
				continue
			}
			card = got
			byCard[card.ID] = card
		}
		shot, seen := shots[card.ID]
		if !seen {
			shot, err = db.SingleShot(ctx, card.ID)
			if err != nil {
				return occ, err
			}
			shots[card.ID] = shot
		}
		if shot.Enabled() && shot.Stopped && !shot.HostClaimed {
			continue
		}
		poolID := attemptBalancePool(policy, attempt, byChannel)
		if poolID == "" {
			continue
		}
		sig := quota.SubscriptionSignal{}
		if policy != nil {
			sig = policy.Signals[attempt.Route.Channel]
		}
		open, reserve := balanceAttemptHold(attempt, sig, grace, maxAge, now)
		if !open && !reserve {
			continue
		}
		reserved, costOK := attemptBalanceCosts(policy, poolID, card, attempt, shot)
		if open {
			occ.AddOpen(poolID)
		}
		if reserve && costOK {
			occ.AddReserve(poolID, reserved)
		}
	}
	return occ, nil
}

func skipBalanceAttempt(attempt model.Attempt) bool {
	return attempt.Usage.Source == "strict_budget_no_send"
}

// attemptExplicitlyUnsent reports whether attempt has durable proof that no
// request was sent (host_finish event with started: false). When the store is
// unavailable or the event is absent or ambiguous (including started: true),
// it returns false so balance reserve is retained.
func attemptExplicitlyUnsent(ctx context.Context, db *store.Store, attempt model.Attempt) bool {
	if attempt.Usage.Source == "strict_budget_no_send" {
		return true
	}
	return explicitlyUnsentIDs(ctx, db, []string{attempt.ID})[attempt.ID]
}

func explicitlyUnsentIDs(ctx context.Context, db *store.Store, attemptIDs []string) map[string]bool {
	if db == nil {
		return nil
	}
	unsent, err := db.UnsentAttemptIDs(ctx, attemptIDs)
	if err != nil {
		return nil
	}
	return unsent
}

func balanceAttemptHold(attempt model.Attempt, sig quota.SubscriptionSignal, grace, maxAge time.Duration, now time.Time) (open, reserve bool) {
	if attemptOpen(attempt) {
		return true, true
	}
	if attempt.EndedAt.IsZero() {
		return false, false
	}
	if maxAge > 0 && !now.Before(attempt.EndedAt.Add(maxAge)) {
		return false, false
	}
	if sig.State != quota.SignalUsable && sig.UnknownWhy == quota.ReasonStale {
		return false, false
	}
	if sig.CapturedAt.IsZero() {
		return false, now.Before(attempt.EndedAt.Add(grace))
	}
	if sig.State == quota.SignalUsable && sig.CapturedAt.After(attempt.EndedAt.Add(grace)) {
		return false, false
	}
	return false, true
}

func attemptBalancePool(policy *route.SubscriptionPolicy, attempt model.Attempt, channels map[string]model.Channel) string {
	if policy == nil || policy.Balance == nil {
		return ""
	}
	if rec := attempt.RouteReason.Balance; rec != nil && rec.Applied && rec.ChosenPool != "" && rec.ChosenPool != "unmanaged" {
		return rec.ChosenPool
	}
	ch := channels[attempt.Route.Channel]
	ch.ID = attempt.Route.Channel // Historical routes may lack a current channel row.
	return policy.BalancePoolID(ch, attempt.Route.Model)
}

func attemptBalanceCosts(policy *route.SubscriptionPolicy, poolID string, card model.Card, attempt model.Attempt, shot model.SingleShot) (map[string]float64, bool) {
	return attemptBalanceCostsForTier(policy, poolID, attemptBalanceTier(card, attempt, shot))
}

func attemptBalanceCostsForTier(policy *route.SubscriptionPolicy, poolID string, tier model.Tier) (map[string]float64, bool) {
	pool, ok := balancePoolByID(policy, poolID)
	if !ok {
		return nil, false
	}
	out := map[string]float64{}
	known := false
	for _, window := range pool.Windows {
		cost := windowBalanceCost(window, tier)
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

func attemptBalanceTier(card model.Card, attempt model.Attempt, shot model.SingleShot) model.Tier {
	return effectiveBalanceTier(card, attempt.Route, attempt.RouteReason, shot)
}

func effectiveBalanceTier(card model.Card, rt model.Route, reason model.RouteReason, shot model.SingleShot) model.Tier {
	if shot.Enabled() {
		if card.Tier.Valid() && card.Tier != model.TierNone {
			return card.Tier
		}
		return model.DefaultTier(model.KindSpike)
	}
	if selected := reason.SelectedTier(rt); selected.Valid() && selected != model.TierNone {
		return selected
	}
	if reason.ActualTier.Valid() && reason.ActualTier != model.TierNone {
		return reason.ActualTier
	}
	if dispatch := reason.Dispatch; dispatch != nil {
		if dispatch.ActualTier.Rank() > 0 {
			return dispatch.ActualTier
		}
		// The review floor can be unverified even when selection recorded
		// the model's tier. Prefer that tier over the requested dispatch tier.
		reason.Dispatch = nil
		if selected := reason.SelectedTier(rt); selected.Rank() > 0 {
			return selected
		}
		if dispatch.Tier.Rank() > 0 {
			return dispatch.Tier
		}
	}
	return effectiveRequestTier(card, model.TierNone)
}

func effectiveRequestTier(card model.Card, classified model.Tier) model.Tier {
	tier := model.DefaultTier(card.Kind)
	if card.Tier.Valid() && card.Tier != model.TierNone {
		tier = card.Tier
	} else if classified.Valid() && classified != model.TierNone {
		tier = classified
	}
	if card.Kind == model.KindResearch && tier == model.TierT1 && !card.StrictComparison() {
		return model.TierT2
	}
	return tier
}

func windowBalanceCost(window route.BalanceWindow, tier model.Tier) float64 {
	if window.CostByTier != nil {
		if cost, ok := window.CostByTier[string(tier)]; ok && cost > 0 {
			return cost
		}
	}
	return window.EstimatedCost
}

func balancePoolByID(policy *route.SubscriptionPolicy, id string) (route.BalancePool, bool) {
	if policy == nil || policy.Balance == nil {
		return route.BalancePool{}, false
	}
	for _, pool := range policy.Balance.Pools {
		if pool.ID == id {
			return pool, true
		}
	}
	return route.BalancePool{}, false
}

func (r *Runner) verifyPoolAdmissionTx(ctx context.Context, db *store.Store, channels []model.Channel, policy *route.SubscriptionPolicy, reserveMaxAge time.Duration, card model.Card, rt model.Route, reason model.RouteReason, now time.Time) error {
	if !balanceAdmissionOn(policy) {
		return nil
	}
	if budget, err := db.StrictAttemptPolicy(ctx, card.Objective); err != nil {
		return err
	} else if budget != nil {
		return nil
	}
	if skipBalanceAdmission(ctx, db, policy, card, rt, reason) {
		return nil
	}
	poolID := admissionPoolID(policy, channels, rt, reason)
	// Selection already ordered the fallbacks within the resolved tier.
	// Admission only rechecks a managed pool, never a shadow choice.
	if poolID == "" || poolID == "unmanaged" {
		return nil
	}
	pool, ok := balancePoolByID(policy, poolID)
	if !ok {
		return nil
	}
	occ, err := r.projectBalanceOccupancyLiveWithMaxAge(ctx, db, channels, policy, reserveMaxAge, now)
	if err != nil {
		return err
	}
	if pool.MaxInflight > 0 && occ.PoolInFlight[poolID] >= pool.MaxInflight {
		return errPoolReservationChanged
	}
	ch, found := channelByID(channels, rt.Channel)
	// Unmeasured pools have no window costs, but still require billing
	// evidence from the snapshot loaded before the write transaction.
	if pool.EffectiveUnknownPolicy() == "participate" {
		if !found || !route.ParticipateBillingAllowed(ch, policy, policy.ChannelBilling) {
			return errPoolReservationChanged
		}
		return nil
	}
	shot, err := db.SingleShot(ctx, card.ID)
	if err != nil {
		return err
	}
	tier := effectiveBalanceTier(card, rt, reason, shot)
	redline := ch.Redline
	if redline == 0 {
		redline = policy.DefaultRedline
	}
	sig := policy.Signals[rt.Channel]
	reserved := occ.PoolReserved[poolID]
	eval := quota.EvaluatePoolBalance(poolID, sig, redline, poolWindowSpecs(pool), reserved, tier, now)
	if eval.State != quota.SignalUsable {
		if pool.EffectiveUnknownPolicy() == "exclude" {
			return errPoolReservationChanged
		}
		return nil
	}
	costs, known := attemptBalanceCostsForTier(policy, poolID, tier)
	if !known {
		return errPoolReservationChanged
	}
	for _, window := range eval.Windows {
		if window.State != quota.WindowKnown || window.Remaining == nil {
			continue
		}
		cost := costs[window.ID]
		if cost <= 0 {
			cost = costs[window.Period]
		}
		if cost <= 0 {
			return errPoolReservationChanged
		}
		inFlight := 0.0
		if reserved != nil {
			if v, ok := reserved[window.ID]; ok {
				inFlight = v
			} else if v, ok := reserved[window.Period]; ok {
				inFlight = v
			}
		}
		available := *window.Remaining - window.HardReserve - inFlight
		if available < cost {
			return errPoolReservationChanged
		}
	}
	return nil
}

func balanceCandidateRefusal(policy *route.SubscriptionPolicy, ch model.Channel, modelName string, tier model.Tier, now time.Time) string {
	if !balanceAdmissionOn(policy) {
		return ""
	}
	poolID := policy.BalancePoolID(ch, modelName)
	if poolID == "" || poolID == "unmanaged" {
		return ""
	}
	pool, ok := balancePoolByID(policy, poolID)
	if !ok {
		return ""
	}
	if pool.MaxInflight > 0 && policy.PoolInFlight != nil && policy.PoolInFlight[poolID] >= pool.MaxInflight {
		return route.ReasonPoolConcurrency
	}
	if pool.EffectiveUnknownPolicy() == "participate" {
		if !route.ParticipateBillingAllowed(ch, policy, policy.ChannelBilling) {
			return route.ReasonUnknownQuota
		}
		return ""
	}
	redline := ch.Redline
	if redline == 0 {
		redline = policy.DefaultRedline
	}
	sig := quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
	if policy.Signals != nil {
		if got, ok := policy.Signals[ch.ID]; ok {
			sig = got
		}
	}
	var reserved map[string]float64
	if policy.PoolReserved != nil {
		reserved = policy.PoolReserved[poolID]
	}
	eval := quota.EvaluatePoolBalance(poolID, sig, redline, poolWindowSpecs(pool), reserved, tier, now)
	if eval.State != quota.SignalUsable {
		if pool.EffectiveUnknownPolicy() == "exclude" {
			if eval.Reason != "" {
				return eval.Reason
			}
			return quota.ReasonMissing
		}
		return ""
	}
	if !eval.Eligible {
		return route.ReasonBalanceReserve
	}
	return ""
}

func balanceRefusal(reason model.RouteReason, card model.Card, classified model.Tier) error {
	if route.HasBalanceRefusal(reason) {
		return newRouteRefusal(route.ErrNoCandidate, reason, card, classified)
	}
	return nil
}

func poolWindowSpecs(pool route.BalancePool) []quota.WindowReserveSpec {
	out := make([]quota.WindowReserveSpec, 0, len(pool.Windows))
	for _, window := range pool.Windows {
		out = append(out, quota.WindowReserveSpec{
			ID: window.ID, Period: window.Period, Reserve: window.Reserve, TailRampStart: window.TailRampStart,
			TailWithin: window.TailWithin, TailReserve: window.TailReserve, EstimatedCost: window.EstimatedCost,
			CostByTier: window.CostByTier, MinHorizon: window.MinHorizon,
		})
	}
	return out
}

func (r *Runner) noteBalanceLaunch(policy *route.SubscriptionPolicy, card model.Card, rt model.Route, reason model.RouteReason, channels []model.Channel) {
	if r == nil || !r.balanceOccReady || r.balanceOcc.Unavailable {
		return
	}
	if !balanceOccupancyOn(policy) {
		return
	}
	poolID := admissionPoolID(policy, channels, rt, reason)
	if poolID == "" || poolID == "unmanaged" {
		return
	}
	shot := model.SingleShot{}
	costs, _ := attemptBalanceCosts(policy, poolID, card, model.Attempt{Route: rt, RouteReason: reason}, shot)
	r.balanceOcc.Add(poolID, costs)
}

func (r *Runner) recordBalanceShadowDiverged(ctx context.Context, db *store.Store, cardID, attemptID string, reason model.RouteReason) {
	rec := reason.Balance
	if rec == nil || rec.Applied || rec.Baseline == "" || rec.Chosen == "" || rec.Baseline == rec.Chosen {
		return
	}
	if err := appendRouteEvent(ctx, db, model.Event{
		TS: r.now(), Entity: "card:" + cardID, Type: "route_balance_shadow_diverged",
		Data: balanceEventJSON(map[string]string{
			"attempt": attemptID, "baseline": rec.Baseline, "chosen": rec.Chosen, "mode": rec.Mode,
		}),
	}, cardID, rec.Baseline, rec.Chosen); err != nil {
		r.noteTickError(ctx, db, "subscription_routing", "card", cardID, err)
	}
}

func balanceEventJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func bypassStrictBudgetBalance(reason *model.RouteReason, mode string) {
	if reason == nil {
		return
	}
	if mode == "" {
		mode = "off"
	}
	reason.Balance = &model.BalanceRecord{
		Version: "v1", Mode: mode, Applied: false, FallbackReason: "strict_attempt_budget", Confidence: "unknown",
	}
}

func admissionPoolID(policy *route.SubscriptionPolicy, channels []model.Channel, rt model.Route, reason model.RouteReason) string {
	if rec := reason.Balance; rec != nil && rec.Applied && rec.ChosenPool != "" {
		return rec.ChosenPool
	}
	byChannel := map[string]model.Channel{}
	for _, ch := range channels {
		byChannel[ch.ID] = ch
	}
	return attemptBalancePool(policy, model.Attempt{Route: rt, RouteReason: reason}, byChannel)
}

func skipBalanceAdmission(ctx context.Context, db *store.Store, policy *route.SubscriptionPolicy, card model.Card, rt model.Route, reason model.RouteReason) bool {
	if policy == nil || policy.Balance == nil {
		return true
	}
	if reason.Profile != nil && reason.Profile.Applied {
		// Match profileBalanceRefusal. A cross-tier route records the request
		// after any review floor has been applied. Otherwise both tiers coincide.
		return !balanceCardEligible(policy, card, reason.RequestedTier) &&
			!balanceCardEligible(policy, card, effectiveBalanceTier(card, rt, reason, model.SingleShot{}))
	}
	pinSelected := reason.PinSelected != nil && *reason.PinSelected
	if balanceManualPin(ctx, db, card, rt, pinSelected) {
		return true
	}
	if reason.Balance != nil && reason.Balance.FallbackReason == "ineligible" {
		return true
	}
	tier := effectiveBalanceTier(card, rt, reason, model.SingleShot{})
	if !balanceCardEligible(policy, card, tier) {
		return true
	}
	return false
}

func balanceCardEligible(policy *route.SubscriptionPolicy, card model.Card, tier model.Tier) bool {
	if policy == nil || policy.Balance == nil {
		return false
	}
	if len(policy.Balance.EligibleKinds) > 0 && !slices.Contains(policy.Balance.EligibleKinds, string(card.Kind)) {
		return false
	}
	if len(policy.Balance.EligibleTiers) > 0 && !slices.Contains(policy.Balance.EligibleTiers, string(tier)) {
		return false
	}
	return true
}

func hasManualCardPin(card model.Card) bool {
	if card.StrictComparison() {
		return false
	}
	if card.ManualChannel == "" && card.ManualModel == "" {
		return false
	}
	if card.Channel == "" && card.Model == "" {
		return false
	}
	if card.ManualChannel != "" && card.Channel != card.ManualChannel {
		return false
	}
	if card.ManualModel != "" && card.Model != card.ManualModel {
		return false
	}
	return true
}

func routeMatchesModelPin(rt model.Route, pinModel string) bool {
	if pinModel == "" {
		return true
	}
	if rt.Model == "" {
		return false
	}
	return rt.Model == pinModel || route.SubscriptionModelName(rt.Model, rt.Channel) == route.SubscriptionModelName(pinModel, rt.Channel)
}

func routeMatchesPin(rt model.Route, pinChannel, pinModel string) bool {
	if pinChannel != "" && rt.Channel != pinChannel {
		return false
	}
	return routeMatchesModelPin(rt, pinModel)
}

// releasedModelPoolPin identifies an automatic replacement after a model-only
// pin was released or after a model pin was released on the same channel.
func releasedModelPoolPin(card model.Card, events []model.Event) (model.Route, bool) {
	if card.Channel == "" {
		return model.Route{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event.Type != eventPinReleased || event.Entity != "card:"+card.ID {
			continue
		}
		var data struct {
			PinChannel string `json:"pin_channel"`
			PinModel   string `json:"pin_model"`
			model.Route
		}
		if json.Unmarshal(event.Data, &data) != nil {
			continue
		}
		if data.PinModel != "" && data.Route == (model.Route{Channel: card.Channel, Model: card.Model}) &&
			(data.PinChannel == "" || (data.PinChannel == data.Channel && !routeMatchesModelPin(data.Route, data.PinModel))) {
			return model.Route{Channel: data.PinChannel, Model: data.PinModel}, true
		}
		break
	}
	return model.Route{}, false
}

func balanceInternalPoolPin(card model.Card, events []model.Event) bool {
	if _, released := releasedModelPoolPin(card, events); released && !hasManualCardPin(card) {
		_, approved := route.RecoveryPin(card, events)
		return !approved
	}
	return internalPoolPin(card, events)
}

func balanceManualPin(ctx context.Context, db *store.Store, card model.Card, rt model.Route, pinSelected bool) bool {
	if hasManualCardPin(card) {
		if card.ManualModel == "" {
			return false
		}
		return routeMatchesPin(rt, card.ManualChannel, card.ManualModel)
	}
	if db == nil {
		if card.Model == "" {
			return false
		}
		return (card.Channel != "" || card.Model != "") && routeMatchesPin(rt, card.Channel, card.Model)
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		if card.Model == "" {
			return false
		}
		return (card.Channel != "" || card.Model != "") && routeMatchesPin(rt, card.Channel, card.Model)
	}
	if rec, approved := route.RecoveryPin(card, events); approved {
		if rec.Model == "" {
			return false
		}
		return routeMatchesPin(rt, rec.Channel, rec.Model)
	}
	if balanceInternalPoolPin(card, events) {
		return false
	}
	if _, replaced := route.ReleasedPinForReplacement(card, events); replaced {
		return false
	}
	userCh := route.CardUserChannel(card, events)
	autoModel := route.CardAutomaticModel(card, events)
	if userCh != "" {
		return card.Model != "" && autoModel == "" && routeMatchesPin(rt, userCh, card.Model)
	}
	if card.Model != "" && autoModel == "" {
		if routeMatchesModelPin(rt, card.Model) {
			return true
		}
	}
	// A matching objective model is evidence only on the pin path. Review
	// policy or requirements can discard it before the same model is chosen.
	if pinSelected && (card.Model == "" || autoModel != "") && card.Objective != "" {
		obj, err := db.GetObjective(ctx, card.Objective)
		if err == nil && obj.Model != "" {
			return routeMatchesPin(rt, obj.Channel, obj.Model)
		}
	}
	return false
}

func (r *Runner) precheckPoolAdmission(ctx context.Context, db *store.Store, channels []model.Channel, card model.Card, rt model.Route, reason model.RouteReason) error {
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	return r.verifyPoolAdmissionTx(ctx, db, channels, policy, reserveMaxAge, card, rt, reason, r.now())
}

func (r *Runner) noteBalanceAdmissionConflict(ctx context.Context, db *store.Store, card model.Card, rt model.Route, reason model.RouteReason, channels []model.Channel) {
	if r == nil || db == nil || ctx.Err() != nil {
		return
	}
	policy := r.liveBalancePolicy(channels)
	poolID := admissionPoolID(policy, channels, rt, reason)
	if poolID == "" {
		poolID = "unmanaged"
	}
	if err := appendRouteEvent(ctx, db, model.Event{
		TS: r.now(), Entity: "card:" + card.ID, Type: "route_balance_admission_conflict",
		Data: balanceEventJSON(map[string]string{
			"pool": poolID, "channel": rt.Channel, "model": rt.Model,
			"error": errPoolReservationChanged.Error(), "reason": errPoolReservationChanged.Error(),
		}),
	}, card.ID, poolID, rt.Channel, rt.Model, errPoolReservationChanged.Error()); err != nil {
		r.noteTickError(ctx, db, "subscription_routing", "card", card.ID, err)
	}
}

func (r *Runner) strictBudgetBalanceBypass(ctx context.Context, db *store.Store, card model.Card, policy *route.SubscriptionPolicy) (*route.SubscriptionPolicy, bool, error) {
	if policy == nil || policy.Balance == nil || balanceMode(policy) == "off" {
		return policy, false, nil
	}
	budget, err := db.StrictAttemptPolicy(ctx, card.Objective)
	if err != nil || budget == nil {
		return policy, false, err
	}
	cloned := *policy
	cloned.Balance = nil
	return &cloned, true, nil
}
