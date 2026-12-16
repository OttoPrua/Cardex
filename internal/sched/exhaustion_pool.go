package sched

import (
	"context"
	"database/sql"
	"errors"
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

func (r *Runner) preparedPoolRefusal(ctx context.Context, db *store.Store, card model.Card, obj model.Objective, ch model.Channel, name string) error {
	pool := quota.PoolForChannel(r.Home, ch)
	if !quota.ActiveExhaustion(r.Home, pool, r.now()).Blocks(pool, route.SubscriptionModelName(name, ch.ID)) {
		return nil
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return err
	}
	if !internalPoolPin(card, events) {
		pinChannel, pinModel := route.EffectivePin(launchRequest(card, obj, []model.Channel{ch}, nil, nil, nil, "", r.now()))
		if pinChannel == ch.ID || (pinChannel == "" && pinModel != "" && pinModel == name) {
			return nil
		}
	}
	return subscriptionRefusal(poolRefusal(ch.ID, name), card, "")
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

func (r *Runner) poolPolicy(ctx context.Context, channels []model.Channel) *route.SubscriptionPolicy {
	if r.Home == "" {
		return nil
	}
	if p := loop.TickSubscriptionPolicy(ctx); p != nil {
		return p
	}
	return loop.SubscriptionPolicyFor(r.Home, channels, r.now(), loop.LoadConfig(r.Home).SubscriptionRouting)
}
