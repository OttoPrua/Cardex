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
	output, _ := os.ReadFile(filepath.Join(roots.AttemptDir(r.Home, a.ID, a.PromptPath), "output.log"))
	cursorExhausted := false
	if a.ErrorClass == model.ErrorQuotaHit && runner.CursorUsageExhaustion([]byte(a.ErrorExcerpt), "") != "" {
		prompt, err := os.ReadFile(roots.ResolveStored(r.Home, a.PromptPath))
		cursorExhausted = err == nil && runner.CursorUsageExhaustion(output, string(prompt)) != ""
	}
	confirmed := runner.ConfirmedSubscriptionExhaustion(a.ErrorClass, a.ErrorExcerpt, output)
	if !cursorExhausted && !confirmed {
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
		if ch.Runner == model.RunnerCursor && cursorExhausted {
			if name := strings.TrimSpace(a.Route.Model); name == "" || strings.EqualFold(name, "auto") {
				return nil
			}
			if reset.IsZero() {
				interval := loop.LoadConfig(r.Home).SubscriptionRouting.SuspectedRecheck
				return quota.ObserveModelExhaustionForRecheck(r.Home, pool, a.Route.Model, a.ID, a.EndedAt, interval)
			}
			return quota.ObserveModelExhaustion(r.Home, pool, a.Route.Model, a.EndedAt, reset)
		}
		if !confirmed {
			return nil
		}
		return quota.ObserveRuntimeExhaustion(r.Home, pool, a.Route.Model, a.EndedAt, reset)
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
	if name == "" {
		if ch, ok := channelByID(channels, channel); ok && len(ch.Models) != 0 {
			return ch.Models[0]
		}
	}
	return name
}

func (r *Runner) preparedPoolRefusal(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, ch model.Channel, name, attempt string) error {
	pool := quota.PoolForChannel(r.Home, ch)
	modelName := route.SubscriptionModelName(name, ch.ID)
	if !quota.ActiveExhaustion(r.Home, pool, r.now()).Blocks(pool, modelName) &&
		(!quota.SuspectedExhaustionBlocks(r.Home, pool, r.now(), true).Blocks(pool, modelName) ||
			quota.OwnsSuspectedExhaustionRecheck(r.Home, pool, modelName, attempt, r.now())) {
		return nil
	}
	pinned, err := r.explicitPoolPin(ctx, db, card, obj, ch, name)
	if err != nil || pinned {
		return err
	}
	return subscriptionRefusal(poolRefusal(ch.ID, name), card, "")
}

func (r *Runner) explicitPoolPin(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, ch model.Channel, name string) (bool, error) {
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil || internalPoolPin(card, events) {
		return false, err
	}
	var pos []model.Positioning
	channels := []model.Channel{ch}
	if card.Channel == "" && card.Model == "" && (obj.Channel != "" || obj.Model != "") {
		pos, err = db.ListPositioning(ctx)
		if err != nil {
			return false, err
		}
		channels, err = db.ListChannels(ctx)
		if err != nil {
			return false, err
		}
	}
	req := launchRequest(card, obj, channels, pos, nil, nil, "", r.now())
	if pin, modelPin := route.EffectivePin(req); pin == "" && modelPin == "" {
		return false, nil
	}
	target, _, err := route.Select(ctx, req)
	return err == nil && target.Channel == ch.ID &&
		route.SubscriptionModelName(target.Model, ch.ID) == route.SubscriptionModelName(pinnedModel([]model.Channel{ch}, ch.ID, name), ch.ID), nil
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
		return p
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
		name := route.SubscriptionModelName(rt.Model, rt.Channel)
		block.Scopes["model:"+strings.ToLower(strings.TrimSpace(name))] = true
		policy.PoolBlocks[rt.Channel] = block
	}
	return &policy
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
		if a.Outcome == model.OutcomeQuotaHit && a.ErrorClass == model.ErrorQuotaHit {
			dir := roots.AttemptDir(r.Home, a.ID, a.PromptPath)
			output, _ := os.ReadFile(filepath.Join(dir, "output.log"))
			prompt, _ := os.ReadFile(a.PromptPath)
			suspect = !(ch.Runner == model.RunnerCursor && runner.CursorUsageExhaustion(output, string(prompt)) != "") &&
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

func (r *Runner) reservePoolRecheck(ctx context.Context, db *store.Store, a model.Attempt) (bool, func(), error) {
	allowed := false
	var release func()
	err := db.WithWriteTx(ctx, func(tx context.Context) error {
		ch, err := db.GetChannel(tx, a.Route.Channel)
		if errors.Is(err, sql.ErrNoRows) {
			allowed = true
			return nil
		}
		if err != nil {
			return err
		}
		pool := quota.PoolForChannel(r.Home, ch)
		if len(quota.SuspectedExhaustions(r.Home, pool)) == 0 {
			allowed = true
			return nil
		}
		card, err := db.GetCard(tx, a.Card)
		if err != nil {
			return err
		}
		obj, err := db.GetObjective(tx, card.Objective)
		if err != nil {
			return err
		}
		allowed, err = r.explicitPoolPin(tx, db, card, obj, ch, a.Route.Model)
		if err != nil || allowed {
			return err
		}
		cfg := loop.LoadConfig(r.Home)
		native := false
		if ch.Runner != model.RunnerCursor && cfg.ScheduledJobs.UsageImport.Enabled && !cfg.ScheduledJobs.UsageImportInvalid && pool.Mapping != "" && cfg.ScheduledJobs.NativeUsageEnabled(pool.Provider) {
			channels, err := db.ListChannels(tx)
			if err != nil {
				return err
			}
			targets, err := usageTargets(r.Home, channels)
			if err != nil {
				return err
			}
			native = len(targets[pool.Provider]) == 1
		}
		name := route.SubscriptionModelName(pinnedModel([]model.Channel{ch}, ch.ID, a.Route.Model), ch.ID)
		allowed, err = quota.ClaimSuspectedExhaustion(r.Home, pool, name, a.ID, r.now(), 2*time.Hour, !native)
		if err == nil && allowed {
			release = func() {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				if err := db.WithWriteTx(cleanup, func(tx context.Context) error {
					return quota.ReleaseSuspectedExhaustionRecheck(r.Home, pool, name, a.ID)
				}); err != nil {
					r.noteTickError(cleanup, db, "subscription_routing", "attempt", a.ID, err)
				}
			}
		}
		return err
	})
	return allowed, release, err
}
