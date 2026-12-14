package quota

import (
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

type SubscriptionStatus struct {
	model.SubscriptionEvidence
	Mapping          string     `json:"mapping"`
	HoldUntil        *time.Time `json:"hold_until,omitempty"`
	HoldReason       string     `json:"hold_reason,omitempty"`
	HasMappingOrHold bool       `json:"-"`
}

func SubscriptionStatuses(home string, channels []model.Channel, now time.Time, maxAge time.Duration, defaultRedline float64) []SubscriptionStatus {
	signals, confirmations := LoadSignalsWithConfirmations(home, channels, now, maxAge)
	holds := map[string]*RedlineHold{}
	status := make([]SubscriptionStatus, 0, len(channels))
	for _, ch := range channels {
		s := signals[ch.ID]
		m := confirmations[s.Key]
		provider := s.Provider
		if provider == "" && m != nil {
			provider = m.Provider
		}
		mapping := mappingDecision(m, s.Key, provider, ch)
		if mapping == "" {
			mapping = "confirmed"
		}
		if _, ok := holds[s.Key]; !ok {
			holds[s.Key], _ = ReadRedlineHold(home, s.Key)
		}
		redline := ch.Redline
		if redline == 0 {
			redline = defaultRedline
		}
		e := EvaluateRedline(s, holds[s.Key], m, ch, redline, now)
		h := EvaluateRedline(SubscriptionSignal{}, holds[s.Key], m, ch, redline, now)
		var holdReason string
		if active, _ := GrokExhaustion(home, ch, s); active {
			e = RedlineEval{Active: true, Source: GrokBalanceExhausted}
			holdReason = GrokBalanceExhausted
		}
		status = append(status, SubscriptionStatus{
			SubscriptionEvidence: model.SubscriptionEvidence{Channel: ch.ID, Key: s.Key, Provider: provider,
				State: string(s.State), UnknownWhy: s.UnknownWhy, Floor: s.Floor, FloorWindow: s.FloorWindow,
				CapturedAt: statusTime(s.CapturedAt), FloorReset: statusTime(s.FloorReset),
				RedlineHeld: e.Active, RedlineSource: e.Source, RedlineUntil: statusTime(e.Until)},
			Mapping: mapping, HoldUntil: statusTime(h.Until), HoldReason: holdReason, HasMappingOrHold: m != nil || holds[s.Key] != nil,
		})
	}
	return status
}

func statusTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}
