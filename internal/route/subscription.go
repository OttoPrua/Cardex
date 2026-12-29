package route

import (
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

type SubscriptionPolicy struct {
	ProtectedChannels                 map[string]bool
	PoolBlocks                        map[string]PoolBlock
	Exhausted                         map[string]bool
	RecoveredExhaustion               []string
	RuleHits                          map[string]map[string][]model.SubscriptionRuleHit
	RuleHoldChanges                   map[string]*quota.SubscriptionRuleHold
	IgnoreRuleExclusions              bool
	EnforceRedline, ShadowRedline     bool
	DefaultRedline                    float64
	Holds                             map[string]*quota.RedlineHold
	Confirmations                     map[string]*quota.MappingConfirmation
	ChannelBilling                    map[string]string
	ApplySoftAvoid, ShadowSoftAvoid   bool
	SoftFloor                         float64
	ResetGrace                        time.Duration
	ApplyResetBoost, ShadowResetBoost bool
	ResetSoonWindow                   time.Duration
	ResetSoonRatio                    float64
	ResetSoonMinWindowMins            int
	ResetSoonMinRemaining             float64
	Groups                            map[string]bool
	SoftGroups, ShadowSoftGroups      map[string]bool
	RecordSignals                     bool
	Signals                           map[string]quota.SubscriptionSignal
	// ManualOnlyModels are exact IDs or path.Match globs withheld from
	// automatic routing. A manual operator card pin that names the model
	// explicitly is the only admission path.
	ManualOnlyModels []string
	// Balance is attached when balance.mode is shadow or balanced.
	// Boost priority stays above balanced weighting. Hard excludes and
	// family reserve remain the floor; release_within can never release
	// family reserve.
	Balance *BalancePolicy
	// PoolInFlight and PoolReserved are live occupancy inputs for PR 3.
	// PR 2 accepts empty maps and treats missing keys as zero.
	PoolInFlight map[string]int
	PoolReserved map[string]map[string]float64
	// BalanceOccupancyUnavailable records that live occupancy projection failed
	// in shadow mode, so shadow trials record unavailability instead of
	// fabricating zero-occupancy choices.
	BalanceOccupancyUnavailable bool
}

// BalancePolicy is the parsed opt-in balanced-consumption allowlist.
// Channels and models outside Pools stay on sequential availability order.
type BalancePolicy struct {
	Mode            string
	EligibleKinds   []string
	EligibleTiers   []string
	InflightPenalty float64
	SettleGrace     time.Duration
	UnmanagedPolicy string
	MinHorizonHours map[string]float64
	DemoteBehavior  string
	DemoteFactor    float64
	Pools           []BalancePool
}

// BalancePool is one logical quota pool.
type BalancePool struct {
	ID            string
	Weight        float64
	MaxInflight   int
	UnknownPolicy string
	Match         BalancePoolMatch
	Windows       []BalanceWindow
}

// BalancePoolMatch selects participating channels, provider, and models.
type BalancePoolMatch struct {
	Channels []string
	Provider string
	Models   []string
}

// BalanceWindow is one declared window inside a logical pool.
type BalanceWindow struct {
	ID            string
	Period        string
	Reserve       float64
	TailRampStart time.Duration
	TailWithin    time.Duration
	// TailReserve is nil when omitted so an unset tail floor is not read as 0.
	TailReserve   *float64
	EstimatedCost float64
	CostByTier    map[string]float64
	MinHorizon    time.Duration
}

// ManualOnly reports whether automatic routing must withhold modelName.
func (p *SubscriptionPolicy) ManualOnly(modelName string) bool {
	if p == nil || modelName == "" {
		return false
	}
	return model.MatchAnyModelPattern(p.ManualOnlyModels, modelName)
}

type PoolBlock struct {
	Pool   quota.ExhaustionPool
	Scopes quota.ExhaustionScopes
}

func (p *SubscriptionPolicy) PoolBlocked(channel, name string) bool {
	if p == nil {
		return false
	}
	block := p.PoolBlocks[channel]
	return block.Scopes.Blocks(block.Pool, SubscriptionModelName(name, channel))
}

type subscriptionRank struct {
	ruleAction                                   string
	blocked, softDemoted, shadowDemoted, boosted bool
	cycleReset                                   time.Time
	cycleRemaining                               float64
}

type subscriptionSelection struct {
	policy       *SubscriptionPolicy
	evaluated    map[string]subscriptionRank
	evidence     []model.SubscriptionEvidence
	ruleEvidence []model.SubscriptionRuleHit
	rulesSeen    map[[2]string]bool
}

const (
	RuleExclude           = "exclude"
	RuleDemote            = "demote"
	RuleBoost             = "boost"
	RuleReleased          = "released"
	ChannelModelSeparator = "\x1f"
)

func SubscriptionModelName(name, channel string) string {
	return strings.TrimSuffix(name, ChannelModelSeparator+channel)
}

func (s *subscriptionSelection) evaluateRules(ch model.Channel, name string) string {
	if s.policy == nil || len(s.policy.RuleHits) == 0 {
		return ""
	}
	name = SubscriptionModelName(name, ch.ID)
	hits := s.policy.RuleHits[ch.ID][name]
	if len(hits) == 0 {
		return ""
	}
	key := [2]string{ch.ID, name}
	if !s.rulesSeen[key] {
		if s.rulesSeen == nil {
			s.rulesSeen = make(map[[2]string]bool)
		}
		s.rulesSeen[key] = true
		s.ruleEvidence = append(s.ruleEvidence, hits...)
	}
	action := ""
	for _, h := range hits {
		if h.Mode != "on" {
			continue
		}
		switch h.Action {
		case RuleExclude:
			if !s.policy.IgnoreRuleExclusions {
				return RuleExclude
			}
		case RuleDemote:
			action = RuleDemote
		case RuleBoost:
			if action == "" {
				action = RuleBoost
			}
		}
	}
	return action
}

func (p *SubscriptionPolicy) HasRuleExclusions() bool {
	if p == nil {
		return false
	}
	for _, models := range p.RuleHits {
		for _, hits := range models {
			for _, hit := range hits {
				if hit.Mode == "on" && hit.Action == RuleExclude {
					return true
				}
			}
		}
	}
	return false
}

func (s *subscriptionSelection) evaluate(ch model.Channel, now time.Time) (r subscriptionRank) {
	p := s.policy
	if p == nil {
		return r
	}
	if cached, ok := s.evaluated[ch.ID]; ok {
		return cached
	}
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	inGroup := p.Groups[key] || p.Groups["*"]
	softGroup := inGroup
	if p.SoftGroups != nil {
		softGroup = p.SoftGroups[key] || p.SoftGroups["*"]
	}
	shadowGroup := softGroup
	if p.ShadowSoftGroups != nil {
		shadowGroup = p.ShadowSoftGroups[key] || p.ShadowSoftGroups["*"]
	}
	if !inGroup && !softGroup && !shadowGroup {
		return r
	}
	sig, ok := p.Signals[ch.ID]
	if !ok {
		sig = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
	} else if sig.Key != "" && sig.Key != key {
		sig = quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMappingChanged}
	}
	redline := ch.Redline
	if redline == 0 {
		redline = p.DefaultRedline
	}
	var eval quota.RedlineEval
	if inGroup && (p.EnforceRedline || p.ShadowRedline) {
		eval = quota.EvaluateRedline(sig, p.Holds[key], p.Confirmations[key], ch, redline, now)
		if p.Exhausted[ch.ID] {
			eval = quota.RedlineEval{Active: true, Source: quota.GrokBalanceExhausted}
		}
		r.blocked = p.EnforceRedline && eval.Active
	}
	if p.RecordSignals || (inGroup && (p.EnforceRedline || p.ShadowRedline)) {
		e := model.SubscriptionEvidence{
			Channel: ch.ID, Key: key, Provider: sig.Provider, State: string(sig.State), UnknownWhy: sig.UnknownWhy,
			CapturedAt: optionalTime(sig.CapturedAt), FloorWindow: sig.FloorWindow, FloorReset: optionalTime(sig.FloorReset),
			RedlineHeld: eval.Active, RedlineUntil: optionalTime(eval.Until), RedlineSource: eval.Source,
		}
		if sig.Floor != nil {
			floor := *sig.Floor
			e.Floor = &floor
		}
		s.evidence = append(s.evidence, e)
	}
	if sig.State == quota.SignalUsable {
		demoted := sig.Floor != nil && *sig.Floor <= p.SoftFloor &&
			(sig.FloorReset.IsZero() || sig.FloorReset.Sub(now) > p.ResetGrace)
		r.softDemoted, r.shadowDemoted = demoted && softGroup, demoted && shadowGroup
		if inGroup && (p.ApplyResetBoost || p.ShadowResetBoost) && !demoted && p.resetSoon(sig, redline, now) {
			r.boosted, r.cycleReset, r.cycleRemaining = true, sig.CycleReset, *sig.CycleRemaining
		}
	}
	if s.evaluated == nil {
		s.evaluated = make(map[string]subscriptionRank)
	}
	s.evaluated[ch.ID] = r
	return r
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (p *SubscriptionPolicy) resetSoon(sig quota.SubscriptionSignal, redline float64, now time.Time) bool {
	window, ratio := p.ResetSoonWindow, p.ResetSoonRatio
	minWindow, minRemaining := p.ResetSoonMinWindowMins, p.ResetSoonMinRemaining
	if window <= 0 {
		window = 24 * time.Hour
	}
	if ratio <= 0 {
		ratio = .25
	}
	if minWindow <= 0 {
		minWindow = 1440
	}
	if minRemaining <= 0 {
		minRemaining = .20
	}
	ttl := sig.CycleReset.Sub(now)
	return sig.CycleRemaining != nil && !sig.CycleReset.IsZero() && sig.CycleMinutes >= minWindow && ttl > 0 &&
		ttl.Minutes() <= min(window.Minutes(), float64(sig.CycleMinutes)*ratio) &&
		*sig.CycleRemaining >= max(redline+.05, minRemaining)
}

func (s *subscriptionSelection) order(kept []ranked, reason *model.RouteReason) []ranked {
	p := s.policy
	if p == nil {
		return kept
	}
	winner := func(r ranked) string { return r.ch.ID + "/" + r.modelName }
	if p.ShadowSoftAvoid {
		shadow := slices.Clone(kept)
		for i := range shadow {
			shadow[i].softDemoted = shadow[i].shadowDemoted
		}
		sortRanked(shadow, true, false)
		reason.Shadow = &model.SoftAvoidRecord{Baseline: winner(kept[0]), Chosen: winner(shadow[0]),
			Floor: p.SoftFloor, Demoted: subscriptionChannelIDs(shadow, false)}
	}
	if p.ApplySoftAvoid {
		soft := slices.Clone(kept)
		sortRanked(soft, true, false)
		record := model.SoftAvoidRecord{
			Baseline: winner(kept[0]), Chosen: winner(soft[0]), Floor: p.SoftFloor, Demoted: subscriptionChannelIDs(soft, false),
		}
		record.Applied = true
		reason.Soft, kept = &record, soft
	}
	if p.ApplyResetBoost || p.ShadowResetBoost {
		boost := slices.Clone(kept)
		sortRanked(boost, p.ApplySoftAvoid, true)
		reason.ResetBoost = &model.ResetBoostRecord{Applied: p.ApplyResetBoost, Baseline: winner(kept[0]),
			Chosen: winner(boost[0]), Boosted: subscriptionChannelIDs(boost, true)}
		if p.ApplyResetBoost {
			kept = boost
		}
	}
	if len(s.ruleEvidence) > 0 {
		priority := func(a string) int {
			switch a {
			case RuleBoost:
				return -1
			case RuleDemote:
				return 1
			default:
				return 0
			}
		}
		slices.SortStableFunc(kept, func(a, b ranked) int {
			return priority(a.ruleAction) - priority(b.ruleAction)
		})
	}
	return kept
}

func subscriptionChannelIDs(ordered []ranked, boost bool) []string {
	ids := []string{}
	for _, r := range ordered {
		if ((!boost && r.softDemoted) || (boost && r.boosted)) && !slices.Contains(ids, r.ch.ID) {
			ids = append(ids, r.ch.ID)
		}
	}
	return ids
}
