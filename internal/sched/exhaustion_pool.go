package sched

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/roots"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/store"
)

func (r *Runner) observePoolFailure(ctx context.Context, db *store.Store, a model.Attempt) error {
	if (a.ErrorClass != model.ErrorQuotaHit && a.ErrorClass != model.ErrorSubscriptionExhausted) || a.EndedAt.IsZero() {
		return nil
	}
	cfg := loop.LoadConfig(r.Home).SubscriptionRouting
	var output, prompt []byte
	if r.Home != "" || a.PromptPath != "" {
		output, _ = os.ReadFile(filepath.Join(roots.AttemptDir(r.Home, a.ID, a.PromptPath), "output.log"))
	}
	if a.PromptPath != "" {
		prompt, _ = os.ReadFile(roots.ResolveStored(r.Home, a.PromptPath))
	}
	modelExhausted := strings.TrimSpace(a.Route.Model) != "" && runner.ModelSubscriptionExhaustion(a.ErrorClass, a.ErrorExcerpt, output, string(prompt))
	confirmed := runner.ConfirmedSubscriptionExhaustion(a.ErrorClass, a.ErrorExcerpt, output)
	if !modelExhausted && !confirmed {
		return nil
	}
	reset, ok := quotaReset(r.Home, a)
	if !ok || !reset.After(a.EndedAt) {
		reset = time.Time{}
	}
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pool := quota.PoolForChannel(r.Home, ch)
		if d := a.RouteReason.Dispatch; d != nil {
			if d.Runner != "" && d.Runner != ch.Runner {
				return nil
			}
			if d.ExhaustionPoolID != "" && d.ExhaustionPoolID != pool.Identity() {
				// A running attempt cannot report against a newly selected account.
				return nil
			}
		}
		if modelExhausted {
			if reset.IsZero() {
				interval := cfg.SuspectedRecheck
				return quota.ObserveModelExhaustionForRecheck(r.Home, pool, a.Route.Model, a.ID, a.EndedAt, interval)
			}
			return quota.ObserveModelExhaustion(r.Home, pool, a.Route.Model, a.EndedAt, reset)
		}
		return quota.ObserveAttemptExhaustion(r.Home, pool, a.ID, a.EndedAt, reset, r.now())
	})
	if err == nil {
		loop.InvalidateSubscriptionTick(ctx)
	}
	return err
}

func poolRefusal(channel, name string) model.RouteReason {
	return model.RouteReason{Filtered: []model.FilteredCandidate{{Channel: channel, Model: name, Reason: route.ReasonExhaustionPool}}}
}

func pinnedModel(channels []model.Channel, channel, name string) string {
	return pinnedAutomaticModel(channels, channel, name, nil)
}

// pinnedAutomaticModel fills an empty model from the channel list. When
// manual-only models are configured it skips them; otherwise it keeps the
// previous first-listed fallback.
func pinnedAutomaticModel(channels []model.Channel, channel, name string, policy *route.SubscriptionPolicy) string {
	if name != "" {
		return name
	}
	ch, ok := channelByID(channels, channel)
	if !ok || len(ch.Models) == 0 {
		return name
	}
	if policy == nil || len(policy.ManualOnlyModels) == 0 {
		return ch.Models[0]
	}
	for _, candidate := range ch.Models {
		if !policy.ManualOnly(route.SubscriptionModelName(candidate, ch.ID)) {
			return candidate
		}
	}
	return ""
}

func (r *Runner) preparedPoolRefusal(ctx context.Context, db *store.Store, card model.Card, ch model.Channel, a model.Attempt) error {
	pool := quota.PoolForChannel(r.Home, ch)
	modelName := route.SubscriptionModelName(a.Route.Model, ch.ID)
	now := r.now()
	blocked := quota.ActiveExhaustionForAttempt(r.Home, pool, a.ID, now).Blocks(pool, modelName)
	if !blocked &&
		(!quota.SuspectedExhaustionBlocks(r.Home, pool, now, true).Blocks(pool, modelName) ||
			quota.OwnsSuspectedExhaustionRecheck(r.Home, pool, modelName, a.ID, now)) {
		return nil
	}
	if ch.HealthBlocksModel(a.Route.Model) {
		// A probe cannot use a pin to bypass the pool. If health itself
		// blocks resume, let the writer confirm and close the preparation.
		state, err := loop.HealthProbeStateTx(ctx, db, ch, a.Route.Model, now)
		if err != nil || !canClaimHealthProbe(state, a.ID) {
			return err
		}
	} else {
		pinned, err := adoptedPoolPin(ctx, db, a, ch, blocked)
		if err != nil || pinned {
			return err
		}
	}
	return subscriptionRefusal(poolRefusal(ch.ID, a.Route.Model), card, "")
}

func adoptedPoolPin(ctx context.Context, db *store.Store, a model.Attempt, ch model.Channel, requireChannel bool) (bool, error) {
	selected := a.RouteReason.PinSelected
	if selected != nil && (!requireChannel || !*selected) {
		return *selected, nil
	}
	card, err := db.GetCard(ctx, a.Card)
	if err != nil {
		return false, err
	}
	if card.Channel != "" && card.Channel != ch.ID {
		return false, nil
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil || internalPoolPin(card, events) {
		return false, err
	}
	channel, name := card.Channel, card.Model
	if channel == "" && name == "" {
		d := a.RouteReason.Dispatch
		if selected == nil && (d == nil || d.Channel == "" && d.Model == "") {
			return false, nil
		}
		obj, err := db.GetObjective(ctx, card.Objective)
		if err != nil {
			return false, err
		}
		if d != nil && (obj.Channel != d.Channel || obj.Model != d.Model) {
			return false, nil
		}
		channel, name = obj.Channel, obj.Model
		if channel != "" && channel != ch.ID {
			return false, nil
		}
	}
	if requireChannel && !hasManualCardPin(card) && (channel != ch.ID || card.Kind == model.KindSpike && name == "") {
		return false, nil
	}
	if name == "" {
		return channel == ch.ID, nil
	}
	return route.SubscriptionModelName(name, ch.ID) ==
		route.SubscriptionModelName(pinnedModel([]model.Channel{ch}, ch.ID, a.Route.Model), ch.ID), nil
}

func internalPoolPin(card model.Card, events []model.Event) bool {
	if _, approved := route.RecoveryPin(card, events); approved {
		return false
	}
	if floor, channel, name, held := loop.ReviewHold(card); held && floor.Valid() &&
		(channel != "" || name != "") && (card.Channel == "" || card.Channel == channel) &&
		(card.Model == "" || card.Model == name) {
		return true
	}
	return card.Channel != "" && route.CardUserChannel(card, events) != card.Channel
}

type recheckExclusionsKey struct{}

func (r *Runner) poolPolicy(ctx context.Context, channels []model.Channel) *route.SubscriptionPolicy {
	if r.Home == "" {
		return nil
	}
	p := loop.TickSubscriptionPolicy(ctx)
	if p == nil {
		p = loop.SubscriptionPolicyFor(r.Home, channels, r.now(), loop.LoadConfig(r.Home).SubscriptionRouting)
	}
	excluded, _ := ctx.Value(recheckExclusionsKey{}).(map[model.Route]bool)
	if len(excluded) == 0 {
		return r.attachBalanceOccupancy(p)
	}
	policy := route.SubscriptionPolicy{}
	if p != nil {
		policy = *p
		policy.PoolBlocks = maps.Clone(p.PoolBlocks)
	}
	if policy.PoolBlocks == nil {
		policy.PoolBlocks = make(map[string]route.PoolBlock)
	}
	for rt := range excluded {
		block := policy.PoolBlocks[rt.Channel]
		block.Scopes = maps.Clone(block.Scopes)
		if block.Scopes == nil {
			block.Scopes = make(quota.ExhaustionScopes)
		}
		// A competing claim may have raced a cached route. Carry the actual
		// scope into the retry so a shared window excludes its siblings too.
		if ch, ok := channelByID(channels, rt.Channel); ok {
			block.Pool = quota.PoolForChannel(r.Home, ch)
			maps.Copy(block.Scopes, quota.ActiveExhaustion(r.Home, block.Pool, r.now()))
		}
		name := route.SubscriptionModelName(rt.Model, rt.Channel)
		block.Scopes["model:"+strings.ToLower(strings.TrimSpace(name))] = true
		policy.PoolBlocks[rt.Channel] = block
	}
	return r.attachBalanceOccupancy(&policy)
}

// adoptedModelPinPoolPolicy lets an effective model pin reach reservePoolRecheck.
// Confirmed exhaustion and synthetic recheck exclusions stay enforced.
func (r *Runner) adoptedModelPinPoolPolicy(ctx context.Context, policy *route.SubscriptionPolicy) *route.SubscriptionPolicy {
	if policy == nil || len(policy.PoolBlocks) == 0 {
		return policy
	}
	now := r.now()
	excluded, _ := ctx.Value(recheckExclusionsKey{}).(map[model.Route]bool)
	cloned := *policy
	cloned.PoolBlocks = make(map[string]route.PoolBlock, len(policy.PoolBlocks))
	for channel, block := range policy.PoolBlocks {
		block.Scopes = maps.Clone(block.Scopes)
		suspected := quota.UnconfirmedSuspectedExhaustionBlocks(r.Home, block.Pool, now, true)
		if len(suspected) > 0 {
			active := quota.ActiveExhaustion(r.Home, block.Pool, now)
			for scope := range suspected {
				if !active[scope] {
					delete(block.Scopes, scope)
				}
			}
		}
		for rt := range excluded {
			if rt.Channel == channel {
				name := route.SubscriptionModelName(rt.Model, rt.Channel)
				if block.Scopes == nil {
					block.Scopes = make(quota.ExhaustionScopes)
				}
				block.Scopes["model:"+strings.ToLower(strings.TrimSpace(name))] = true
			}
		}
		cloned.PoolBlocks[channel] = block
	}
	return &cloned
}

func (r *Runner) observeSuspectedPoolResult(ctx context.Context, db *store.Store, a model.Attempt) error {
	if a.EndedAt.IsZero() || a.Route.Channel == "" || a.StrictComparison() {
		return nil
	}
	cfg := loop.LoadConfig(r.Home).SubscriptionRouting
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		pool := quota.PoolForChannel(r.Home, ch)
		if d := a.RouteReason.Dispatch; d != nil &&
			(d.Runner != "" && d.Runner != ch.Runner || d.ExhaustionPoolID != "" && d.ExhaustionPoolID != pool.Identity()) {
			return nil
		}
		name := route.SubscriptionModelName(pinnedModel([]model.Channel{ch}, ch.ID, a.Route.Model), ch.ID)
		suspect := false
		if (a.Outcome == model.OutcomeQuotaHit || a.Outcome == model.OutcomeViolation) && a.ErrorClass == model.ErrorQuotaHit {
			var output, prompt []byte
			if r.Home != "" || a.PromptPath != "" {
				dir := roots.AttemptDir(r.Home, a.ID, a.PromptPath)
				output, _ = os.ReadFile(filepath.Join(dir, "output.log"))
			}
			if a.PromptPath != "" {
				prompt, _ = os.ReadFile(roots.ResolveStored(r.Home, a.PromptPath))
			}
			suspect = !runner.ModelSubscriptionExhaustion(a.ErrorClass, a.ErrorExcerpt, output, string(prompt)) &&
				!runner.ConfirmedSubscriptionExhaustion(a.ErrorClass, a.ErrorExcerpt, output) &&
				runner.SuspectedSubscriptionExhaustion(output, string(prompt))
		}
		return quota.ObserveSuspectedExhaustion(r.Home, pool, name, a.ID, a.EndedAt, suspect,
			a.Outcome == model.OutcomePassed, cfg.SuspectedFailures, cfg.SuspectedRecheck)
	})
	if err == nil {
		loop.InvalidateSubscriptionTick(ctx)
	}
	return err
}

func (r *Runner) claimPoolRecheck(ctx context.Context, db *store.Store, a model.Attempt) (bool, error) {
	allowed, _, err := r.reservePoolRecheck(ctx, db, a)
	return allowed, err
}

// A stale routing snapshot can lose a health claim independently of a pool
// claim. Keep these refusals out of the subscription pool exclusion set.
type healthExclusionsKey struct{}

var errLaunchHealthBlocked = errors.New("channel health or probe ownership changed before host start")

func canClaimHealthProbe(state model.ModelHealthRecoveryState, attemptID string) bool {
	return attemptID != "" && (state.Status == model.HealthProbeEligible ||
		state.Status == model.HealthProbing && state.ProbeAttempt == attemptID)
}

func (r *Runner) reservePoolRecheck(ctx context.Context, db *store.Store, a model.Attempt) (bool, func(), error) {
	var allowed, healthClaim, poolClaim bool
	var pool quota.ExhaustionPool
	var name string
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			allowed = true
			return nil
		}
		if err != nil {
			return err
		}
		now := r.now().UTC()
		var state model.ModelHealthRecoveryState
		if ch.HealthBlocksModel(a.Route.Model) {
			state, err = loop.HealthProbeStateTx(tx, db, ch, a.Route.Model, now)
			if err != nil {
				return err
			}
			if !canClaimHealthProbe(state, a.ID) {
				if excluded, ok := ctx.Value(healthExclusionsKey{}).(map[model.Route]bool); ok {
					excluded[routeIdentity(a.Route)] = true
				}
				return nil
			}
			healthClaim = true
			// A health probe must not use an explicit pin to skip a pool hold.
			pinned := false
			a.RouteReason.PinSelected = &pinned
		}
		pool = quota.PoolForChannel(r.Home, ch)
		name = route.SubscriptionModelName(pinnedModel([]model.Channel{ch}, ch.ID, a.Route.Model), ch.ID)
		allowed, poolClaim, err = r.claimRecheckFiles(tx, db, a, ch, pool, name, now)
		if err != nil || !allowed || !healthClaim {
			return err
		}
		return claimHealthProbeTx(tx, db, a, state, now)
	})
	committed := err == nil && allowed
	var release func()
	if poolClaim || committed && healthClaim {
		release = func() {
			r.cleanupRecheck(ctx, db, a.ID, func(tx context.Context) error {
				current, err := db.GetAttempt(tx, a.ID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if current.PID > 0 && current.EndedAt.IsZero() {
					return nil
				}
				if poolClaim {
					if err := errors.Join(quota.ReleasePoolProbe(r.Home, pool, a.ID), quota.ReleaseSuspectedExhaustionRecheck(r.Home, pool, name, a.ID)); err != nil {
						return err
					}
				}
				if committed && healthClaim {
					return loop.ReleaseHealthProbeTx(tx, db, a, r.now(), true)
				}
				return nil
			})
		}
	}
	// File renames survive a rejected second claim or failed SQLite commit.
	if !committed && release != nil {
		release()
		release = nil
	}
	return committed, release, err
}

func claimHealthProbeTx(tx context.Context, db *store.Store, a model.Attempt, state model.ModelHealthRecoveryState, now time.Time) error {
	// Expiry preserves the holder for settlement, but no longer fences a
	// challenger while the host has yet to record its PID.
	if state.ProbeAttempt == a.ID && state.Status == model.HealthProbing {
		return nil
	}
	return loop.AppendHealthRecoveryTx(tx, db, a.Route.Channel, now, model.ModelHealthRecoveryEvent{
		Action: "probe_claimed", Model: a.Route.Model, AttemptID: a.ID,
		ExpiresAt: now.Add(model.ModelDegradedProbeLeaseTTL), BackoffStep: state.BackoffStep,
	})
}

// Preparation may outlast the lease. Only renew our own claim here, never
// take over a different holder or a new degradation after a manual reset.
func (r *Runner) confirmHealthProbe(ctx context.Context, db *store.Store, a model.Attempt, singleShot bool) (bool, error) {
	var allowed bool
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if err != nil {
			return err
		}
		// Single-shot authorization requires the whole channel to be healthy,
		// including siblings that may have degraded during preparation.
		if singleShot {
			allowed = ch.Health == model.HealthOK
			return nil
		}
		if !ch.HealthBlocksModel(a.Route.Model) {
			allowed = true
			return nil
		}
		now := r.now().UTC()
		state, err := loop.HealthProbeStateTx(tx, db, ch, a.Route.Model, now)
		if err != nil || state.ProbeAttempt != a.ID {
			return err
		}
		allowed = state.Status == model.HealthProbing || state.Status == model.HealthProbeEligible
		if !allowed {
			return nil
		}
		return claimHealthProbeTx(tx, db, a, state, now)
	})
	return allowed, err
}

func (r *Runner) claimRecheckFiles(tx context.Context, db *store.Store, a model.Attempt, ch model.Channel, pool quota.ExhaustionPool, name string, now time.Time) (allowed, claimed bool, err error) {
	claimed, held, err := quota.ClaimPoolProbe(r.Home, pool, name, a.ID, now)
	if err != nil {
		return false, claimed, err
	}
	// A new cooldown between selection and admission yields neither a
	// lease nor a competing owner. Only a channel pin may bypass it.
	blocked := held || !claimed && quota.ActiveExhaustion(r.Home, pool, now).Blocks(pool, name)
	if claimed || blocked {
		loop.InvalidateSubscriptionTick(tx)
	}
	if blocked {
		allowed, err = adoptedPoolPin(tx, db, a, ch, true)
		return allowed, claimed, err
	}
	if len(quota.SuspectedExhaustions(r.Home, pool)) == 0 {
		return true, claimed, nil
	}
	allowed, err = adoptedPoolPin(tx, db, a, ch, false)
	if err != nil || allowed {
		return allowed, claimed, err
	}
	cfg := loop.LoadConfig(r.Home)
	native := false
	if cfg.ScheduledJobs.UsageImport.Enabled && !cfg.ScheduledJobs.UsageImportInvalid && pool.Mapping != "" && cfg.ScheduledJobs.NativeUsageEnabled(pool.Provider) {
		channels, err := db.ListChannels(tx)
		if err != nil {
			return allowed, claimed, err
		}
		targets, err := usageTargets(r.Home, channels)
		if err != nil {
			return allowed, claimed, err
		}
		native = len(targets[pool.Provider]) == 1
	}
	allowed, err = quota.ClaimSuspectedExhaustion(r.Home, pool, name, a.ID, now, 2*time.Hour, !native)
	if err == nil && allowed {
		loop.InvalidateSubscriptionTick(tx)
		claimed = true
	}
	return allowed, claimed, err
}

func (r *Runner) cleanupRecheck(ctx context.Context, db *store.Store, id string, release func(context.Context) error) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := db.WithWriteTx(cleanup, release)
	loop.InvalidateSubscriptionTick(ctx)
	if err != nil {
		r.noteTickError(cleanup, db, "subscription_routing", "attempt", id, err)
	}
}

func (r *Runner) releaseAttemptRechecks(ctx context.Context, db *store.Store, id string) {
	if id == "" || r.Home == "" {
		return
	}
	r.cleanupRecheck(ctx, db, id, func(tx context.Context) error {
		if err := quota.ReleasePoolProbeAll(r.Home, id); err != nil {
			return err
		}
		a, err := db.GetAttempt(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || a.PID > 0 && a.EndedAt.IsZero() {
			return err
		}
		return loop.ReleaseHealthProbeTx(tx, db, a, r.now(), false)
	})
}

func (r *Runner) observePoolProbeResult(ctx context.Context, db *store.Store, a model.Attempt) error {
	if a.ID == "" || a.Route.Channel == "" || a.StrictComparison() || r.Home == "" {
		return nil
	}
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		pool := quota.PoolForChannel(r.Home, ch)
		defer loop.InvalidateSubscriptionTick(ctx)
		if d := a.RouteReason.Dispatch; err != nil || d != nil && (d.Runner != "" && d.Runner != ch.Runner || d.ExhaustionPoolID != "" && d.ExhaustionPoolID != pool.Identity()) {
			return quota.ReleasePoolProbeAll(r.Home, a.ID)
		}
		return quota.ObservePoolProbeResult(r.Home, pool, a.ID, a.Outcome == model.OutcomePassed, a.EndedAt)
	})
}
