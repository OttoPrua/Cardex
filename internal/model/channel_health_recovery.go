package model

import (
	"encoding/json"
	"time"
)

const (
	EventModelHealthRecovery = "model_health_recovery"

	ModelDegradedBaseCooldown    = time.Hour
	ModelDegradedMaxCooldown     = 6 * time.Hour
	ModelDegradedProbeLeaseTTL   = 15 * time.Minute
	ModelDegradedProbeHardGrace  = 65 * time.Minute
	ModelDegradedReleaseCooldown = 5 * time.Minute

	HealthCooldown       = "cooldown"
	HealthProbeEligible  = "probe_eligible"
	HealthProbing        = "probing"
	HealthManualRecovery = "manual_recovery_required"
)

type ModelHealthRecoveryEvent struct {
	Action      string    `json:"action"`
	Model       string    `json:"model,omitempty"`
	AttemptID   string    `json:"attempt_id,omitempty"`
	NextProbeAt time.Time `json:"next_probe_at,omitzero"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	BackoffStep int       `json:"backoff_step,omitempty"`
	Outcome     string    `json:"outcome,omitempty"`
}

func ModelDegradedCooldown(step int) time.Duration {
	return min(ModelDegradedBaseCooldown<<min(max(step, 0), 3), ModelDegradedMaxCooldown)
}

type ModelHealthRecoveryState struct {
	Channel      string        `json:"channel"`
	Model        string        `json:"model"`
	Status       string        `json:"status"`
	DegradedAt   time.Time     `json:"degraded_at,omitzero"`
	NextProbeAt  time.Time     `json:"next_probe_at,omitzero"`
	Remaining    time.Duration `json:"remaining"`
	ProbeAttempt string        `json:"probe_attempt,omitempty"`
	ExpiresAt    time.Time     `json:"expires_at,omitzero"`
	BackoffStep  int           `json:"backoff_step"`
}

type ChannelHealthRecoveryView []ModelHealthRecoveryState

func (view ChannelHealthRecoveryView) ForModel(name string) ModelHealthRecoveryState {
	for _, s := range view {
		if s.Model == name {
			return s
		}
	}
	return ModelHealthRecoveryState{}
}

func HealthProbeEligibleSet(view ChannelHealthRecoveryView) map[Route]bool {
	eligible := make(map[Route]bool)
	for _, s := range view {
		if s.Status == HealthProbeEligible {
			eligible[Route{Channel: s.Channel, Model: s.Model}] = true
		}
	}
	return eligible
}

// EvaluateChannelHealthRecovery replays events in store order. A clear or
// recovery is a barrier: strikes from before it cannot re-arm a quarantine.
func EvaluateChannelHealthRecovery(ch Channel, events, strikes []Event, openAttempts map[string]Attempt, now time.Time) ChannelHealthRecoveryView {
	if ch.Health == "" || ch.Health == HealthOK {
		return nil
	}
	names := QuarantinedModels(ch.LastError)
	if ch.Health != HealthDegraded || len(names) == 0 {
		return ChannelHealthRecoveryView{{Channel: ch.ID, Status: HealthManualRecovery}}
	}
	entity := "channel:" + ch.ID
	states := make(map[string]ModelHealthRecoveryState)
	for _, e := range strikes {
		var d struct {
			Model string `json:"model"`
		}
		if e.Entity != entity || e.Type != "unavailable_strike" || json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		if e.TS.After(states[d.Model].DegradedAt) {
			states[d.Model] = ModelHealthRecoveryState{DegradedAt: e.TS.UTC(), NextProbeAt: e.TS.UTC().Add(ModelDegradedBaseCooldown)}
		}
	}
	for _, e := range events {
		var d ModelHealthRecoveryEvent
		if e.Entity != entity || e.Type != EventModelHealthRecovery || json.Unmarshal(e.Data, &d) != nil {
			continue
		}
		s := states[d.Model]
		switch d.Action {
		case "cleared":
			clear(states)
		case "recovered":
			delete(states, d.Model)
		case "degraded":
			states[d.Model] = ModelHealthRecoveryState{DegradedAt: e.TS.UTC(), NextProbeAt: d.NextProbeAt.UTC(), BackoffStep: d.BackoffStep}
		case "probe_claimed":
			s.ProbeAttempt, s.ExpiresAt = d.AttemptID, d.ExpiresAt.UTC()
			states[d.Model] = s
		case "probe_released":
			if s.ProbeAttempt == d.AttemptID {
				s.ProbeAttempt, s.ExpiresAt = "", time.Time{}
				if !d.NextProbeAt.IsZero() {
					s.NextProbeAt = d.NextProbeAt.UTC()
				}
				states[d.Model] = s
			}
		}
	}
	view := make(ChannelHealthRecoveryView, 0, len(names))
	for _, name := range names {
		s := states[name]
		s.Channel, s.Model = ch.ID, name
		// Keep the recorded holder for settlement until another claim actually
		// replaces it. Expiry alone permits takeover, it does not write events.
		until := s.ExpiresAt
		if a, ok := openAttempts[s.ProbeAttempt]; ok && !now.Before(until) &&
			a.Outcome == "" && a.PID > 0 && a.Exit == nil && a.EndedAt.IsZero() {
			until = a.StartedAt.Add(ModelDegradedProbeHardGrace)
		}
		switch {
		case s.DegradedAt.IsZero() || s.NextProbeAt.IsZero():
			s.Status = HealthManualRecovery
			s.ProbeAttempt = ""
		case s.ProbeAttempt != "" && now.Before(until):
			s.Status, s.Remaining = HealthProbing, until.Sub(now)
		case now.Before(s.NextProbeAt):
			s.Status, s.Remaining = HealthCooldown, s.NextProbeAt.Sub(now)
		default:
			s.Status = HealthProbeEligible
		}
		view = append(view, s)
	}
	return view
}
