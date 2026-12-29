package sched

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

type RouteInputs = loop.RouteInputs

func BuildRouteRequest(view RouteInputs, card model.Card, now time.Time) route.Request {
	return loop.BuildRouteRequest(view, card, now)
}

type healthEligibilityKey struct{}

func healthEligibility(ctx context.Context) map[model.Route]bool {
	eligible, _ := ctx.Value(healthEligibilityKey{}).(map[model.Route]bool)
	return eligible
}

func withHealthEligibility(ctx context.Context, db *store.Store, channels []model.Channel, now time.Time) (context.Context, error) {
	if db == nil || healthEligibility(ctx) != nil {
		return ctx, nil
	}
	view, err := loop.LoadHealthRecovery(ctx, db, channels, now)
	if err != nil {
		return ctx, err
	}
	eligible := model.HealthProbeEligibleSet(view)
	// A known false entry is a temporary refusal. Manual and unscoped
	// holds stay absent so they keep the existing operator handoff.
	for _, state := range view {
		if state.Status == model.HealthCooldown || state.Status == model.HealthProbing {
			eligible[model.Route{Channel: state.Channel, Model: state.Model}] = false
		}
	}
	return context.WithValue(ctx, healthEligibilityKey{}, eligible), nil
}

func (r *Runner) prepareRouteInputs(ctx context.Context, db *store.Store, channels []model.Channel) (context.Context, error) {
	ctx, err := withHealthEligibility(ctx, db, channels, r.now())
	if err != nil {
		return ctx, err
	}
	r.prepareSubscriptionInputs(ctx, db, channels)
	return ctx, nil
}

func (r *Runner) prepareSubscriptionInputs(ctx context.Context, db *store.Store, channels []model.Channel) {
	now := r.now()
	p := loop.LoadSubscriptionPolicy(ctx, channels, now)
	if p == nil {
		return
	}
	for _, channel := range p.RecoveredExhaustion {
		if err := quota.ClearGrokExhaustion(r.Home, channel); err != nil {
			r.noteTickError(ctx, db, "subscription_routing", channel, "", err)
		}
	}
	for key, hold := range p.RuleHoldChanges {
		if err := quota.WriteSubscriptionRuleHold(r.Home, key, hold); err != nil {
			r.noteTickError(ctx, db, "subscription_routing", "", "", err)
		}
	}
	if !p.EnforceRedline {
		return
	}
	type holdChange struct {
		next          *quota.RedlineHold
		clear, active bool
	}
	changes := make(map[string]holdChange, len(p.Holds))
	for _, ch := range channels {
		key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
		old, included := p.Holds[key]
		if !included {
			continue
		}
		redline := ch.Redline
		if redline == 0 {
			redline = p.DefaultRedline
		}
		sig := p.Signals[ch.ID]
		eval := quota.EvaluateRedline(sig, old, p.Confirmations[key], ch, redline, now)
		change := changes[key]
		change.clear = change.clear || eval.ShouldClearHold || (old != nil && !old.ResetAt.After(now))
		change.active = change.active || eval.Active
		fingerprint := quota.MappingFingerprint(ch, sig.Provider)
		if eval.ShouldPersistHold && (old == nil || !old.ResetAt.After(now) || sig.CapturedAt.After(old.CapturedAt) ||
			(sig.CapturedAt.Equal(old.CapturedAt) && (fingerprint != old.Fingerprint || !sig.FloorReset.Equal(old.ResetAt) || *sig.Floor != old.Floor))) &&
			(change.next == nil || redline > change.next.Redline) {
			change.next = &quota.RedlineHold{Key: key, Provider: sig.Provider, Fingerprint: fingerprint,
				Window: sig.FloorWindow, Floor: *sig.Floor, Redline: redline, ResetAt: sig.FloorReset, CapturedAt: sig.CapturedAt, HeldAt: now}
		}
		changes[key] = change
	}
	for key, change := range changes {
		hold, typ := change.next, "subscription_redline_hold"
		var err error
		switch {
		case hold != nil:
			err = quota.SaveRedlineHold(r.Home, *hold)
		case change.clear && (!change.active || !p.Holds[key].ResetAt.After(now)):
			hold, typ = p.Holds[key], "subscription_redline_released"
			err = quota.DeleteRedlineHold(r.Home, key)
		default:
			continue
		}
		if err == nil {
			p.Holds[key] = change.next
			data, _ := json.Marshal(hold)
			err = appendRouteEvent(ctx, db, model.Event{TS: now, Entity: key, Type: typ, Data: data},
				key, hold.CapturedAt.String(), hold.ResetAt.String(), hold.HeldAt.String())
		}
		if err != nil {
			r.noteTickError(ctx, db, "subscription_routing", "", "", err)
		}
	}
}

func appendRouteEvent(ctx context.Context, db *store.Store, event model.Event, key ...string) error {
	data, _ := json.Marshal(key)
	event.ID = fmt.Sprintf("%s:%x", event.Type, sha256.Sum256(data))
	if _, err := db.GetEvent(ctx, event.ID); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return db.AppendEvent(ctx, &event)
}
