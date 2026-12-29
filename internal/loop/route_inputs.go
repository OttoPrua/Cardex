package loop

import (
	"context"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/runner"
)

type RouteInputs struct {
	Profile            *route.DispatchProfile
	Objective          model.Objective
	Channels           []model.Channel
	Positioning        []model.Positioning
	InUse              map[string]int
	Quota              route.Quotas
	Classified         model.Tier
	AvoidChannels      map[string]bool
	SubscriptionPolicy *route.SubscriptionPolicy
	AttemptIndex       int
	UnknownQuota       string
	ChannelBilling     map[string]string
	ChannelSpeedArgs   runner.ChannelSpeedArgs
}

func BuildRouteRequest(view RouteInputs, card model.Card, now time.Time) route.Request {
	req := route.Request{Card: card, Objective: view.Objective, AuthorFamily: card.AuthorFamily, Profile: view.Profile,
		Channels: view.Channels, Positioning: view.Positioning, InUse: view.InUse, Quota: view.Quota,
		Classified: view.Classified, AvoidChannels: view.AvoidChannels, Now: now, AttemptIndex: view.AttemptIndex,
		SubscriptionPolicy: view.SubscriptionPolicy,
		UnknownQuota:       view.UnknownQuota, ChannelBilling: view.ChannelBilling}
	return BindSpeed(req, view.ChannelSpeedArgs)
}

type subscriptionTickKey struct{}

type subscriptionTick struct {
	home   string
	loaded bool
	policy *route.SubscriptionPolicy
}

func WithSubscriptionTick(ctx context.Context, home string) context.Context {
	if ctx.Value(subscriptionTickKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, subscriptionTickKey{}, &subscriptionTick{home: home})
}

func InvalidateSubscriptionTick(ctx context.Context) {
	if tick, ok := ctx.Value(subscriptionTickKey{}).(*subscriptionTick); ok {
		tick.loaded = false
		tick.policy = nil
	}
}

func TickSubscriptionPolicy(ctx context.Context) *route.SubscriptionPolicy {
	if tick, ok := ctx.Value(subscriptionTickKey{}).(*subscriptionTick); ok {
		return tick.policy
	}
	return nil
}

func LoadSubscriptionPolicy(ctx context.Context, channels []model.Channel, now time.Time) *route.SubscriptionPolicy {
	if tick, ok := ctx.Value(subscriptionTickKey{}).(*subscriptionTick); ok {
		if !tick.loaded {
			tick.policy = loadSubscriptionPolicy(tick.home, channels, now)
			tick.loaded = true
		}
		return tick.policy
	}
	return loadSubscriptionPolicy(rankingDir(ctx), channels, now)
}

func loadSubscriptionPolicy(home string, channels []model.Channel, now time.Time) *route.SubscriptionPolicy {
	if home == "" {
		return nil
	}
	return SubscriptionPolicyFor(home, channels, now, LoadConfig(home).SubscriptionRouting)
}

func SubscriptionPolicyFor(home string, channels []model.Channel, now time.Time, c SubscriptionRoutingConfig) *route.SubscriptionPolicy {
	var blocks map[string]route.PoolBlock
	if home != "" {
		pools := make(map[quota.ExhaustionPool]quota.ExhaustionScopes)
		for _, ch := range channels {
			pool := quota.PoolForChannel(home, ch)
			scopes, read := pools[pool]
			if !read {
				scopes = quota.ActiveExhaustion(home, pool, now)
				for scope := range quota.SuspectedExhaustionBlocks(home, pool, now, true) {
					if scopes == nil {
						scopes = make(quota.ExhaustionScopes)
					}
					scopes[scope] = true
				}
				pools[pool] = scopes
			}
			if len(scopes) != 0 {
				if blocks == nil {
					blocks = make(map[string]route.PoolBlock)
				}
				blocks[ch.ID] = route.PoolBlock{Pool: pool, Scopes: scopes}
			}
		}
	}
	legacy := c.Mode != "off" || c.RedlineMode != "off" || c.ResetBoostMode != "off"
	balanceOn := c.Balance.enabled()
	manualOn := len(c.ManualOnlyModels) > 0
	if !legacy && len(c.Rules) == 0 {
		p := &route.SubscriptionPolicy{
			PoolBlocks: blocks, ProtectedChannels: c.ProtectedChannels,
			ChannelBilling:   c.channelBilling,
			DefaultRedline:   c.DefaultRedline,
			ManualOnlyModels: append([]string(nil), c.ManualOnlyModels...),
			Balance:          balancePolicyFrom(c.Balance),
		}
		// Auto billing needs the mapping even with routing off. Keep the
		// signal alongside it so a conflicting snapshot cannot prove billing.
		if home != "" {
			p.Signals, p.Confirmations = quota.LoadSignalsWithConfirmations(home, channels, now, c.MaxAge)
		}
		if len(p.Confirmations) == 0 && len(blocks) == 0 && len(c.ProtectedChannels) == 0 && !balanceOn && !manualOn {
			return nil
		}
		return p
	}
	groups := c.Groups
	if len(groups) == 0 && (c.RedlineMode != "off" || c.ResetBoostMode != "off") {
		groups = map[string]bool{"*": true}
	}
	p := &route.SubscriptionPolicy{
		PoolBlocks: blocks, ProtectedChannels: c.ProtectedChannels,
		ChannelBilling: c.channelBilling,
		EnforceRedline: c.RedlineMode == "enforce", ShadowRedline: c.RedlineMode == "shadow",
		ApplySoftAvoid: c.Mode == "soft", ShadowSoftAvoid: c.Mode != "off",
		ApplyResetBoost: c.ResetBoostMode == "on", ShadowResetBoost: c.ResetBoostMode == "shadow",
		DefaultRedline: c.DefaultRedline, SoftFloor: c.Floor, ResetGrace: c.ResetGrace, Groups: groups,
		Holds: make(map[string]*quota.RedlineHold), RecordSignals: legacy,
		ManualOnlyModels: append([]string(nil), c.ManualOnlyModels...),
		Balance:          balancePolicyFrom(c.Balance),
	}
	if c.Mode != "off" {
		p.SoftGroups = c.Groups
		if len(c.Groups) == 0 {
			p.SoftGroups = map[string]bool{}
		}
		p.ShadowSoftGroups = map[string]bool{"*": true}
	}
	p.Signals, p.Confirmations = quota.LoadSignalsWithConfirmations(home, channels, now, c.MaxAge)
	if p.EnforceRedline || p.ShadowRedline {
		p.Exhausted = make(map[string]bool)
		for _, ch := range channels {
			key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
			if _, loaded := p.Holds[key]; !loaded && (groups[key] || groups["*"]) {
				p.Holds[key], _ = quota.ReadRedlineHold(home, key)
			}
			if groups[key] || groups["*"] {
				active, recovered := quota.GrokExhaustion(home, ch, p.Signals[ch.ID])
				if active {
					p.Exhausted[ch.ID] = true
				}
				if recovered {
					p.RecoveredExhaustion = append(p.RecoveredExhaustion, ch.ID)
				}
			}
		}
	}
	buildSubscriptionRules(home, channels, c.Rules, p, now)
	return p
}
