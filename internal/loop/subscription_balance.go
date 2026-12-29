package loop

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

// BalanceConfig is the opt-in balanced-consumption policy.
// Mode defaults to "off". Empty pools or an omitted mode keep the existing
// sequential availability order. Participating sources are an allowlist:
// channels and models outside balance.pools stay on normal ordering.
//
// Future dispatch (PR 2) keeps boost priority above balanced weighting.
// Hard excludes and family reserve remain the non-negotiable floor.
// release_within can never release family reserve.
type BalanceConfig struct {
	Mode            string
	EligibleKinds   []string
	EligibleTiers   []string
	InflightPenalty float64
	SettleGrace     time.Duration
	UnmanagedPolicy string
	MinHorizonHours map[string]float64
	DemoteBehavior  string
	DemoteFactor    float64
	Pools           []BalancePoolConfig
}

// BalancePoolConfig is one logical quota pool. Two pools on the same channel
// resolve independently through Match.Models and window IDs.
type BalancePoolConfig struct {
	ID            string
	Weight        float64
	MaxInflight   int
	UnknownPolicy string
	Match         BalancePoolMatch
	Windows       []BalanceWindowConfig
}

// BalancePoolMatch selects participating channels, provider, and models.
// Models accept exact IDs and path.Match globs.
type BalancePoolMatch struct {
	Channels []string `json:"channels"`
	Provider string   `json:"provider"`
	Models   []string `json:"models"`
}

// BalanceWindowConfig is one declared window inside a logical pool.
type BalanceWindowConfig struct {
	ID            string
	Period        string
	Reserve       float64
	TailRampStart time.Duration
	TailWithin    time.Duration
	// TailReserve is nil when the JSON field is omitted. Omitted means the
	// family reserve stays at Reserve; it is not coerced to 0.
	TailReserve   *float64
	EstimatedCost float64
	CostByTier    map[string]float64
	MinHorizon    time.Duration
}

const defaultIDOnlyMinHorizon = time.Hour

func defaultBalanceConfig() BalanceConfig {
	return BalanceConfig{
		Mode:            "off",
		UnmanagedPolicy: "fallback_only",
		MinHorizonHours: map[string]float64{"5h": 1, "daily": 2, "weekly": 6, "monthly": 24},
		InflightPenalty: 0.2,
		DemoteBehavior:  "factor",
		DemoteFactor:    0.25,
	}
}

func parseManualOnlyModels(raw []string, warnings *[]string) []string {
	var out []string
	seen := map[string]bool{}
	for i, pattern := range raw {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" || !model.ValidModelPattern(pattern) {
			*warnings = append(*warnings, fmt.Sprintf("invalid subscription_routing.manual_only_models[%d]", i))
			continue
		}
		if seen[pattern] {
			continue
		}
		seen[pattern] = true
		out = append(out, pattern)
	}
	return out
}

func parseBalanceConfig(raw json.RawMessage, warnings *[]string) BalanceConfig {
	c := defaultBalanceConfig()
	if len(raw) == 0 || string(raw) == "null" {
		return c
	}
	body := struct {
		Mode            string             `json:"mode"`
		EligibleKinds   []string           `json:"eligible_kinds"`
		EligibleTiers   []string           `json:"eligible_tiers"`
		InflightPenalty *float64           `json:"inflight_penalty"`
		SettleGrace     string             `json:"settle_grace"`
		UnmanagedPolicy string             `json:"unmanaged_policy"`
		MinHorizonHours map[string]float64 `json:"min_horizon_hours"`
		DemoteBehavior  string             `json:"demote_behavior"`
		DemoteFactor    *float64           `json:"demote_factor"`
		Pools           []json.RawMessage  `json:"pools"`
	}{Mode: "off", UnmanagedPolicy: "fallback_only"}
	if err := json.Unmarshal(raw, &body); err != nil {
		*warnings = append(*warnings, "invalid "+balanceJSONFieldPath("subscription_routing.balance", err))
		return defaultBalanceConfig()
	}
	fail := false
	warn := func(msg string) {
		*warnings = append(*warnings, msg)
		fail = true
	}
	if body.Mode == "" {
		body.Mode = "off"
	}
	if !slices.Contains([]string{"off", "shadow", "balanced"}, body.Mode) {
		warn("invalid subscription_routing.balance.mode")
		body.Mode = "off"
	}
	c.Mode = body.Mode
	for _, kind := range body.EligibleKinds {
		if !validBalanceKind(kind) {
			warn("invalid subscription_routing.balance.eligible_kinds")
			continue
		}
		c.EligibleKinds = append(c.EligibleKinds, kind)
	}
	for _, tier := range body.EligibleTiers {
		if tier != string(model.TierT1) && tier != string(model.TierT2) && tier != string(model.TierT3) {
			warn("invalid subscription_routing.balance.eligible_tiers")
			continue
		}
		c.EligibleTiers = append(c.EligibleTiers, tier)
	}
	if body.InflightPenalty != nil {
		if *body.InflightPenalty < 0 {
			warn("invalid subscription_routing.balance.inflight_penalty")
		} else {
			c.InflightPenalty = *body.InflightPenalty
		}
	}
	if body.SettleGrace != "" {
		d, err := time.ParseDuration(body.SettleGrace)
		if err != nil || d < 0 {
			warn("invalid subscription_routing.balance.settle_grace")
		} else {
			c.SettleGrace = d
		}
	}
	if body.UnmanagedPolicy == "" {
		body.UnmanagedPolicy = "fallback_only"
	}
	if body.UnmanagedPolicy != "fallback_only" {
		warn("invalid subscription_routing.balance.unmanaged_policy")
		body.UnmanagedPolicy = "fallback_only"
	}
	c.UnmanagedPolicy = body.UnmanagedPolicy
	if body.DemoteBehavior == "" {
		body.DemoteBehavior = "factor"
	}
	if body.DemoteBehavior != "factor" {
		warn("invalid subscription_routing.balance.demote_behavior")
		body.DemoteBehavior = "factor"
	}
	c.DemoteBehavior = body.DemoteBehavior
	if body.DemoteFactor != nil {
		if *body.DemoteFactor <= 0 || *body.DemoteFactor > 1 {
			warn("invalid subscription_routing.balance.demote_factor")
		} else {
			c.DemoteFactor = *body.DemoteFactor
		}
	}
	if len(body.MinHorizonHours) > 0 {
		for period, hours := range body.MinHorizonHours {
			if !slices.Contains([]string{"5h", "daily", "weekly", "monthly"}, period) || hours <= 0 {
				warn("invalid subscription_routing.balance.min_horizon_hours")
				continue
			}
			c.MinHorizonHours[period] = hours
		}
	}
	ids := map[string]int{}
	for i, value := range body.Pools {
		path := fmt.Sprintf("subscription_routing.balance.pools[%d]", i)
		pool, ok := parseBalancePool(value, c.MinHorizonHours, warnings, path)
		if !ok {
			fail = true
			continue
		}
		c.Pools = append(c.Pools, pool)
		ids[pool.ID]++
	}
	c.Pools = slices.DeleteFunc(c.Pools, func(pool BalancePoolConfig) bool {
		if ids[pool.ID] > 1 {
			*warnings = append(*warnings, "duplicate subscription_routing.balance pool ID")
			fail = true
			return true
		}
		return false
	})
	if fail {
		off := defaultBalanceConfig()
		off.Pools = nil
		return off
	}
	return c
}

func parseBalancePool(raw json.RawMessage, horizons map[string]float64, warnings *[]string, path string) (BalancePoolConfig, bool) {
	fail := func(field string) (BalancePoolConfig, bool) {
		if field != "" {
			path += "." + field
		}
		*warnings = append(*warnings, "invalid "+path)
		return BalancePoolConfig{}, false
	}
	body := struct {
		ID            string            `json:"id"`
		Weight        *float64          `json:"weight"`
		MaxInflight   *int              `json:"max_inflight"`
		UnknownPolicy string            `json:"unknown_policy"`
		FallbackOnly  json.RawMessage   `json:"fallback_only"` // Diagnostic only. The policy is set by unknown_policy.
		Match         BalancePoolMatch  `json:"match"`
		Windows       []json.RawMessage `json:"windows"`
	}{}
	if err := json.Unmarshal(raw, &body); err != nil {
		*warnings = append(*warnings, "invalid "+balanceJSONFieldPath(path, err))
		return BalancePoolConfig{}, false
	}
	pool := BalancePoolConfig{ID: strings.TrimSpace(body.ID), Weight: 1, UnknownPolicy: "fallback_only", Match: body.Match}
	if pool.ID == "" {
		return fail("id")
	}
	if body.Weight != nil {
		if *body.Weight <= 0 {
			return fail("weight")
		}
		pool.Weight = *body.Weight
	}
	if body.MaxInflight != nil {
		if *body.MaxInflight < 0 {
			return fail("max_inflight")
		}
		pool.MaxInflight = *body.MaxInflight
	}
	switch {
	case body.UnknownPolicy == "participate":
		// JSON null and omitted windows are not an explicit empty array.
		if body.Windows == nil || len(body.Windows) != 0 {
			return fail("unknown_policy=participate requires explicit windows: []")
		}
		pool.UnknownPolicy = body.UnknownPolicy
	case len(body.Windows) == 0:
		return fail("windows must be nonempty unless unknown_policy=participate")
	case body.UnknownPolicy == "fallback_only" || body.UnknownPolicy == "exclude":
		pool.UnknownPolicy = body.UnknownPolicy
	case body.UnknownPolicy != "":
		return fail("unknown_policy")
	}
	for i, pattern := range pool.Match.Models {
		if !model.ValidModelPattern(pattern) {
			return fail(fmt.Sprintf("match.models[%d]", i))
		}
	}
	if !balanceMatchHasCriterion(pool.Match) {
		return fail("match")
	}
	seen := map[string]bool{}
	reserved := false
	for i, value := range body.Windows {
		windowPath := fmt.Sprintf("%s.windows[%d]", path, i)
		window, ok := parseBalanceWindow(value, horizons, warnings, windowPath)
		if !ok {
			return BalancePoolConfig{}, false
		}
		key := window.ID + "\x00" + window.Period
		if seen[key] {
			return fail(fmt.Sprintf("windows[%d]", i))
		}
		seen[key] = true
		pool.Windows = append(pool.Windows, window)
		reserved = reserved || window.Reserve > 0
	}
	// A single reserved window protects the whole pool unless explicitly overridden.
	if reserved {
		if body.UnknownPolicy == "" {
			pool.UnknownPolicy = "exclude"
		}
		if pool.UnknownPolicy == "fallback_only" {
			*warnings = append(*warnings, path+".unknown_policy=fallback_only permits fallback when quota is unknown and reserve > 0 cannot be verified")
		} else if string(body.FallbackOnly) == "true" {
			*warnings = append(*warnings, path+".fallback_only=true is ignored (reserve > 0 uses unknown_policy=exclude)")
		}
	}
	return pool, true
}

func balanceJSONFieldPath(path string, err error) string {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		return path + "." + typeErr.Field
	}
	return path
}

func parseBalanceWindow(raw json.RawMessage, horizons map[string]float64, warnings *[]string, path string) (BalanceWindowConfig, bool) {
	fail := func(field string) (BalanceWindowConfig, bool) {
		*warnings = append(*warnings, "invalid "+path+"."+field)
		return BalanceWindowConfig{}, false
	}
	body := struct {
		ID            string             `json:"id"`
		Period        string             `json:"period"`
		Reserve       *float64           `json:"reserve"`
		TailRampStart string             `json:"tail_ramp_start"`
		TailWithin    string             `json:"tail_within"`
		TailReserve   *float64           `json:"tail_reserve"`
		EstimatedCost *float64           `json:"estimated_cost"`
		CostByTier    map[string]float64 `json:"cost_by_tier"`
		MinHorizon    string             `json:"min_horizon"`
	}{}
	if err := json.Unmarshal(raw, &body); err != nil {
		*warnings = append(*warnings, "invalid "+balanceJSONFieldPath(path, err))
		return BalanceWindowConfig{}, false
	}
	w := BalanceWindowConfig{ID: strings.TrimSpace(body.ID), Period: body.Period}
	if w.ID == "" && w.Period == "" {
		return fail("id")
	}
	if w.Period != "" && !slices.Contains([]string{"5h", "daily", "weekly", "monthly"}, w.Period) {
		return fail("period")
	}
	if body.Reserve != nil {
		if *body.Reserve < 0 || *body.Reserve > 1 {
			return fail("reserve")
		}
		w.Reserve = *body.Reserve
	}
	if body.TailReserve != nil {
		if *body.TailReserve < 0 || *body.TailReserve > w.Reserve {
			return fail("tail_reserve")
		}
		tail := *body.TailReserve
		w.TailReserve = &tail
	}
	if body.TailRampStart != "" {
		d, err := time.ParseDuration(body.TailRampStart)
		if err != nil || d < 0 {
			return fail("tail_ramp_start")
		}
		w.TailRampStart = d
	}
	if body.TailWithin != "" {
		d, err := time.ParseDuration(body.TailWithin)
		if err != nil || d < 0 {
			return fail("tail_within")
		}
		w.TailWithin = d
	}
	if w.TailRampStart > 0 && w.TailWithin > w.TailRampStart {
		return fail("tail_within")
	}
	if body.EstimatedCost != nil {
		if *body.EstimatedCost <= 0 || *body.EstimatedCost > 1 {
			return fail("estimated_cost")
		}
		w.EstimatedCost = *body.EstimatedCost
	} else {
		return fail("estimated_cost")
	}
	for tier, cost := range body.CostByTier {
		if (tier != "T1" && tier != "T2" && tier != "T3") || cost <= 0 || cost > 1 {
			return fail("cost_by_tier." + tier)
		}
	}
	w.CostByTier = body.CostByTier
	if body.MinHorizon != "" {
		d, err := time.ParseDuration(body.MinHorizon)
		if err != nil || d <= 0 {
			return fail("min_horizon")
		}
		w.MinHorizon = d
	} else if hours, ok := horizons[w.Period]; ok && hours > 0 {
		w.MinHorizon = time.Duration(hours * float64(time.Hour))
	} else if w.ID != "" && w.Period == "" {
		w.MinHorizon = defaultIDOnlyMinHorizon
	}
	return w, true
}

func balanceMatchHasCriterion(match BalancePoolMatch) bool {
	if strings.TrimSpace(match.Provider) != "" {
		return true
	}
	for _, channel := range match.Channels {
		if strings.TrimSpace(channel) != "" {
			return true
		}
	}
	for _, pattern := range match.Models {
		if strings.TrimSpace(pattern) != "" {
			return true
		}
	}
	return false
}

func validBalanceKind(kind string) bool {
	for _, known := range model.AllCardKinds() {
		if string(known) == kind {
			return true
		}
	}
	return false
}

func (c BalanceConfig) enabled() bool {
	return c.Mode == "shadow" || c.Mode == "balanced"
}

func (c SubscriptionRoutingConfig) ManualOnly(modelName string) bool {
	return model.MatchAnyModelPattern(c.ManualOnlyModels, modelName)
}

func (c BalancePoolConfig) specs() []quota.WindowReserveSpec {
	out := make([]quota.WindowReserveSpec, 0, len(c.Windows))
	for _, w := range c.Windows {
		out = append(out, quota.WindowReserveSpec{
			ID: w.ID, Period: w.Period, Reserve: w.Reserve, TailRampStart: w.TailRampStart,
			TailWithin: w.TailWithin, TailReserve: cloneFloatPtr(w.TailReserve), EstimatedCost: w.EstimatedCost,
			CostByTier: w.CostByTier, MinHorizon: w.MinHorizon,
		})
	}
	return out
}

func balancePolicyFrom(c BalanceConfig) *route.BalancePolicy {
	if !c.enabled() {
		return nil
	}
	p := &route.BalancePolicy{
		Mode: c.Mode, EligibleKinds: append([]string(nil), c.EligibleKinds...),
		EligibleTiers: append([]string(nil), c.EligibleTiers...), InflightPenalty: c.InflightPenalty,
		SettleGrace: c.SettleGrace, UnmanagedPolicy: c.UnmanagedPolicy,
		MinHorizonHours: mapsCloneFloat(c.MinHorizonHours),
		DemoteBehavior:  c.DemoteBehavior, DemoteFactor: c.DemoteFactor,
	}
	for _, pool := range c.Pools {
		item := route.BalancePool{
			ID: pool.ID, Weight: pool.Weight, MaxInflight: pool.MaxInflight, UnknownPolicy: pool.UnknownPolicy,
			Match: route.BalancePoolMatch{Channels: append([]string(nil), pool.Match.Channels...), Provider: pool.Match.Provider, Models: append([]string(nil), pool.Match.Models...)},
		}
		for _, w := range pool.Windows {
			item.Windows = append(item.Windows, route.BalanceWindow{
				ID: w.ID, Period: w.Period, Reserve: w.Reserve, TailRampStart: w.TailRampStart,
				TailWithin: w.TailWithin, TailReserve: cloneFloatPtr(w.TailReserve), EstimatedCost: w.EstimatedCost,
				CostByTier: mapsCloneFloat(w.CostByTier), MinHorizon: w.MinHorizon,
			})
		}
		p.Pools = append(p.Pools, item)
	}
	return p
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

func mapsCloneFloat(in map[string]float64) map[string]float64 {
	if in == nil {
		return nil
	}
	out := make(map[string]float64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// PoolsFor returns the logical pools that independently match this channel model.
func (c BalanceConfig) PoolsFor(channelID, provider, modelName string) []BalancePoolConfig {
	var out []BalancePoolConfig
	for _, pool := range c.Pools {
		if quota.MatchBalancePool(quota.BalancePoolMatch{
			Channels: pool.Match.Channels, Provider: pool.Match.Provider, Models: pool.Match.Models,
		}, channelID, provider, modelName) {
			out = append(out, pool)
		}
	}
	return out
}
