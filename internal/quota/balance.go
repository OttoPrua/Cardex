package quota

import (
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// Window balance states. Unknown remaining is never coerced to 0 or 1.
const (
	WindowKnown        = "known"
	WindowUnknown      = "unknown"
	WindowResetUnknown = "reset_unknown"
)

// Window-level unknown reasons used by EvaluatePoolBalance.
const (
	ReasonWindowMissing                = "window_missing"
	ReasonAmbiguousWindow              = "ambiguous_window"
	ReasonWindowResetUnknown           = "window_reset_unknown"
	ReasonResetElapsedAwaitingSnapshot = "reset_elapsed_awaiting_snapshot"
	ReasonRemainingUnknown             = "remaining_unknown"
	ReasonEstimatedCostMissing         = "estimated_cost_missing"
)

// WindowReserveSpec is one declared quota window inside a logical balance pool.
// Matching uses ID and/or Period and never falls back to the channel floor window.
type WindowReserveSpec struct {
	ID            string
	Period        string
	Reserve       float64
	TailRampStart time.Duration
	TailWithin    time.Duration
	// TailReserve is nil when omitted. An omitted value keeps the family
	// reserve at Reserve for the whole window; it is never treated as 0.
	TailReserve   *float64
	EstimatedCost float64
	CostByTier    map[string]float64
	MinHorizon    time.Duration
}

// WindowBalance is the evaluated reserve state of one declared window.
// Remaining and Available stay nil unless State is WindowKnown.
type WindowBalance struct {
	ID             string
	Period         string
	State          string
	Reason         string
	Remaining      *float64
	Available      *float64
	HardReserve    float64
	EffectiveHours float64
	Throughput     float64
	EstimatedCost  float64
	Sufficient     bool
	ResetAt        time.Time
}

// PoolBalanceEval is the pure admission view of one logical quota pool.
// Remaining and Available stay nil when State is not a fully known evaluation.
type PoolBalanceEval struct {
	PoolID     string
	State      SignalState
	Reason     string
	Eligible   bool
	Remaining  *float64
	Available  *float64
	Bottleneck string
	Windows    []WindowBalance
}

// EffectiveHardReserve is max(channelRedline, rampedReserve(now)).
// When TailReserve is omitted, the family reserve stays at spec.Reserve.
// When TailReserve is set, the ramp is linear from spec.Reserve at
// TailRampStart to that tail reserve at TailWithin, and stays there inside
// TailWithin. A missing or zero TailRampStart or ResetAt leaves the reserve
// at spec.Reserve.
func EffectiveHardReserve(spec WindowReserveSpec, channelRedline float64, resetAt, now time.Time) float64 {
	ramped := rampedReserve(spec, resetAt, now)
	if channelRedline > ramped {
		return channelRedline
	}
	return ramped
}

func rampedReserve(spec WindowReserveSpec, resetAt, now time.Time) float64 {
	reserve := spec.Reserve
	if resetAt.IsZero() || spec.TailRampStart <= 0 {
		return reserve
	}
	ttl := resetAt.Sub(now)
	if ttl > spec.TailRampStart {
		return reserve
	}
	tailWithin := spec.TailWithin
	if tailWithin < 0 {
		tailWithin = 0
	}
	tail := reserve
	if spec.TailReserve != nil {
		tail = *spec.TailReserve
	}
	if ttl <= tailWithin {
		return tail
	}
	span := spec.TailRampStart - tailWithin
	if span <= 0 {
		return tail
	}
	frac := float64(spec.TailRampStart-ttl) / float64(span)
	if frac < 0 {
		frac = 0
	}
	if frac > 1 {
		frac = 1
	}
	return reserve + frac*(tail-reserve)
}

// EvaluatePoolBalance is a pure function. Unknown, missing, stale, unconfirmed,
// mapping_changed, provider_mismatch, reset_elapsed, and missing ResetAt quota
// keep Remaining and Available nil. It never substitutes 0 or 1.0.
func EvaluatePoolBalance(poolID string, sig SubscriptionSignal, channelRedline float64, specs []WindowReserveSpec, inFlightByWindow map[string]float64, tier model.Tier, now time.Time) PoolBalanceEval {
	eval := PoolBalanceEval{PoolID: poolID, State: SignalUnknown, Windows: make([]WindowBalance, 0, len(specs))}
	if sig.State != SignalUsable {
		eval.Reason = sig.UnknownWhy
		if eval.Reason == "" {
			eval.Reason = ReasonMissing
		}
		return eval
	}
	eval.State = SignalUsable
	allKnown := true
	allSufficient := true
	var bottleneck *WindowBalance
	for _, spec := range specs {
		window := evaluateWindow(spec, sig, channelRedline, inFlightByWindow, tier, now)
		eval.Windows = append(eval.Windows, window)
		if window.State != WindowKnown {
			allKnown = false
			allSufficient = false
			if eval.Reason == "" {
				eval.Reason = window.Reason
			}
			continue
		}
		if !window.Sufficient {
			allSufficient = false
		}
		if bottleneck == nil || window.Throughput < bottleneck.Throughput ||
			(!window.Sufficient && bottleneck.Sufficient) {
			copy := window
			bottleneck = &copy
		}
	}
	if !allKnown {
		eval.State = SignalUnknown
		eval.Eligible = false
		eval.Remaining = nil
		eval.Available = nil
		return eval
	}
	eval.Eligible = allSufficient && len(specs) > 0
	if bottleneck != nil {
		eval.Bottleneck = bottleneck.ID
		if eval.Bottleneck == "" {
			eval.Bottleneck = bottleneck.Period
		}
		eval.Remaining = cloneFloat(bottleneck.Remaining)
		eval.Available = cloneFloat(bottleneck.Available)
	}
	return eval
}

func evaluateWindow(spec WindowReserveSpec, sig SubscriptionSignal, channelRedline float64, inFlightByWindow map[string]float64, tier model.Tier, now time.Time) WindowBalance {
	out := WindowBalance{ID: spec.ID, Period: spec.Period, State: WindowUnknown}
	matched, reason := matchDeclaredWindow(spec, sig.Windows)
	if reason != "" {
		out.Reason = reason
		return out
	}
	if matched.ID != "" {
		out.ID = matched.ID
	}
	if matched.Period != "" {
		out.Period = matched.Period
	}
	out.ResetAt = matched.ResetAt
	if matched.ResetAt.IsZero() {
		out.State = WindowResetUnknown
		out.Reason = ReasonWindowResetUnknown
		return out
	}
	if !matched.ResetAt.After(now) {
		out.Reason = ReasonResetElapsedAwaitingSnapshot
		return out
	}
	if matched.Remaining == nil || !finite(*matched.Remaining) || *matched.Remaining < 0 || *matched.Remaining > 1 {
		out.Reason = ReasonRemainingUnknown
		return out
	}
	cost := windowCost(spec, tier)
	if cost <= 0 {
		out.Reason = ReasonEstimatedCostMissing
		return out
	}
	remaining := *matched.Remaining
	hard := EffectiveHardReserve(spec, channelRedline, matched.ResetAt, now)
	inFlight := windowInFlight(inFlightByWindow, spec, matched)
	available := remaining - hard - inFlight
	if available < 0 {
		available = 0
	}
	hours := matched.ResetAt.Sub(now).Hours()
	minHorizon := spec.MinHorizon.Hours()
	effective := hours
	if minHorizon > effective {
		effective = minHorizon
	}
	out.State = WindowKnown
	out.Remaining = cloneFloat(&remaining)
	out.Available = cloneFloat(&available)
	out.HardReserve = hard
	out.EffectiveHours = effective
	out.EstimatedCost = cost
	if effective > 0 {
		out.Throughput = available / (cost * effective)
	}
	out.Sufficient = available >= cost
	return out
}

func matchDeclaredWindow(spec WindowReserveSpec, windows []SubscriptionWindow) (SubscriptionWindow, string) {
	if spec.ID == "" && spec.Period == "" {
		return SubscriptionWindow{}, ReasonWindowMissing
	}
	var matches []SubscriptionWindow
	for _, window := range windows {
		if spec.ID != "" && spec.ID != window.ID {
			continue
		}
		if spec.Period != "" && spec.Period != window.Period {
			continue
		}
		matches = append(matches, window)
	}
	switch len(matches) {
	case 0:
		return SubscriptionWindow{}, ReasonWindowMissing
	case 1:
		return matches[0], ""
	default:
		return SubscriptionWindow{}, ReasonAmbiguousWindow
	}
}

func windowCost(spec WindowReserveSpec, tier model.Tier) float64 {
	if spec.CostByTier != nil {
		if cost, ok := spec.CostByTier[string(tier)]; ok && cost > 0 {
			return cost
		}
	}
	return spec.EstimatedCost
}

func windowInFlight(inFlightByWindow map[string]float64, spec WindowReserveSpec, matched SubscriptionWindow) float64 {
	if len(inFlightByWindow) == 0 {
		return 0
	}
	for _, key := range []string{spec.ID, matched.ID, spec.Period, matched.Period} {
		if key == "" {
			continue
		}
		if v, ok := inFlightByWindow[key]; ok {
			return v
		}
	}
	return 0
}

func cloneFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// BalancePoolMatch declares which channels, provider, and models participate
// in one logical pool. Empty Channels or Models match every value.
type BalancePoolMatch struct {
	Channels []string
	Provider string
	Models   []string
}

// MatchBalancePool reports whether a channel/model/provider participates in
// the pool. Two pools on the same channel stay independent because each call
// uses that pool's own match and window IDs.
func MatchBalancePool(match BalancePoolMatch, channelID, provider, modelName string) bool {
	if match.Provider == "" && len(match.Channels) == 0 && len(match.Models) == 0 {
		return false
	}
	if match.Provider != "" && match.Provider != provider {
		return false
	}
	if len(match.Channels) > 0 && !containsString(match.Channels, channelID) {
		return false
	}
	if len(match.Models) == 0 {
		return true
	}
	return model.MatchAnyModelPattern(match.Models, modelName)
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
