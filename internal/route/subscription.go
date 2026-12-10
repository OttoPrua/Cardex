package route

import (
	"slices"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

type SubscriptionPolicy struct {
	EnforceRedline, ShadowRedline     bool
	DefaultRedline                    float64
	Holds                             map[string]*quota.RedlineHold
	Confirmations                     map[string]*quota.MappingConfirmation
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
}

type subscriptionRank struct {
	blocked, softDemoted, shadowDemoted, boosted bool
	cycleReset                                   time.Time
	cycleRemaining                               float64
}

type subscriptionSelection struct {
	policy    *SubscriptionPolicy
	evaluated map[string]subscriptionRank
	evidence  []model.SubscriptionEvidence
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
