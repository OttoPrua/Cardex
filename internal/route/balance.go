package route

import (
	"crypto/sha256"
	"encoding/binary"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

const (
	balanceRecordVersion = "v1"
	balanceHashPrefix    = "cardex-balance-v1:"
	defaultDemoteFactor  = 0.25
)

func applyBalance(req Request, kept []ranked, reason *model.RouteReason, now time.Time) ([]ranked, error) {
	policy := balancePolicy(req)
	if policy == nil || policy.Mode == "" || policy.Mode == "off" {
		return kept, nil
	}
	baseline := slices.Clone(kept)
	if policy.Mode == "shadow" && req.SubscriptionPolicy != nil && req.SubscriptionPolicy.BalanceOccupancyUnavailable {
		reason.Balance = &model.BalanceRecord{
			Version:        balanceRecordVersion,
			Mode:           policy.Mode,
			Applied:        false,
			AttemptIndex:   req.AttemptIndex,
			Baseline:       rankedKey(baseline[0]),
			FallbackReason: "occupancy_unavailable",
			Confidence:     "unknown",
		}
		return baseline, nil
	}
	record, chosen, filtered, applied := trialBalance(req, policy, baseline, now)
	record.Mode = policy.Mode
	record.AttemptIndex = req.AttemptIndex
	record.Baseline = rankedKey(baseline[0])
	if !balanceEligible(policy, req.Card, baseline[0].tier) {
		record.Applied = false
		record.Chosen = record.Baseline
		record.FallbackReason = "ineligible"
		alignChosenToRoute(req, policy, record, baseline, baseline[0], now)
		reason.Balance = record
		return baseline, nil
	}
	if policy.Mode == "shadow" {
		record.Applied = false
		if chosen.ch.ID == "" {
			record.Chosen = ""
		} else {
			record.Chosen = rankedKey(chosen)
		}
		reason.Balance = record
		return baseline, nil
	}
	if len(filtered) > 0 {
		reason.Filtered = append(reason.Filtered, filtered...)
	}
	if chosen.ch.ID == "" {
		record.Applied = false
		record.Chosen = ""
		reason.Balance = record
		return nil, ErrNoCandidate
	}
	record.Applied = applied
	record.Chosen = rankedKey(chosen)
	reason.Balance = record
	return reorderKept(baseline, chosen, filtered), nil
}

func balancePolicy(req Request) *BalancePolicy {
	if req.SubscriptionPolicy == nil {
		return nil
	}
	return req.SubscriptionPolicy.Balance
}

func trialBalance(req Request, policy *BalancePolicy, kept []ranked, now time.Time) (*model.BalanceRecord, ranked, []model.FilteredCandidate, bool) {
	record := &model.BalanceRecord{Version: balanceRecordVersion, Confidence: "unknown"}
	boosted, ordinary := splitBoost(kept)
	var filtered []model.FilteredCandidate
	if winner, pools, groupFiltered, ok := balanceGroup(req, policy, boosted, now); ok {
		record.Pools = pools
		fillChosen(req, policy, record, winner, pools, now)
		return record, winner, groupFiltered, true
	} else if len(boosted) > 0 {
		record.Pools = pools
		filtered = append(filtered, groupFiltered...)
		winner, fallbackPools, fallbackFiltered, ok := fallbackGroup(req, policy, boosted, now)
		filtered = append(filtered, fallbackFiltered...)
		record.Pools = mergePoolRecords(record.Pools, fallbackPools)
		if ok {
			record.FallbackReason = balanceFallbackReason(req, policy, winner, record.Pools, now)
			fillChosen(req, policy, record, winner, record.Pools, now)
			return record, winner, uniqueFiltered(filtered), false
		}
	}
	if winner, pools, groupFiltered, ok := balanceGroup(req, policy, ordinary, now); ok {
		record.Pools = mergePoolRecords(record.Pools, pools)
		fillChosen(req, policy, record, winner, record.Pools, now)
		return record, winner, uniqueFiltered(append(filtered, groupFiltered...)), true
	} else if len(ordinary) > 0 {
		record.Pools = mergePoolRecords(record.Pools, pools)
		filtered = append(filtered, groupFiltered...)
	}
	winner, pools, fallbackFiltered, applied, fallback := fallbackBalance(req, policy, ordinaryOrKept(ordinary, kept), now)
	filtered = append(filtered, fallbackFiltered...)
	if len(record.Pools) == 0 {
		record.Pools = pools
	} else {
		record.Pools = mergePoolRecords(record.Pools, pools)
	}
	record.FallbackReason = fallback
	if winner.ch.ID != "" {
		fillChosen(req, policy, record, winner, record.Pools, now)
	}
	return record, winner, uniqueFiltered(filtered), applied
}

func ordinaryOrKept(ordinary, kept []ranked) []ranked {
	if len(ordinary) > 0 {
		return ordinary
	}
	return kept
}

func fallbackGroup(req Request, policy *BalancePolicy, group []ranked, now time.Time) (ranked, []model.BalancePoolCandidate, []model.FilteredCandidate, bool) {
	if len(group) == 0 {
		return ranked{}, nil, nil, false
	}
	var pools []model.BalancePoolCandidate
	var filtered []model.FilteredCandidate
	for _, band := range preferenceBands(group) {
		bandPools, bandFiltered := aggregatePools(req, policy, band, now, true)
		pools = mergePoolRecords(pools, bandPools)
		filtered = append(filtered, bandFiltered...)
		excluded := filteredKeys(bandFiltered)
		for _, item := range band {
			if excluded[rankedKey(item)] {
				continue
			}
			id := poolIDFor(req, policy, item)
			if id == "" {
				return item, pools, uniqueFiltered(filtered), true
			}
			pool := poolByID(bandPools, id)
			if pool != nil && pool.State == "unknown" && unknownPolicy(policy, id) == "fallback_only" {
				return item, pools, uniqueFiltered(filtered), true
			}
		}
	}
	return ranked{}, pools, uniqueFiltered(filtered), false
}

func balanceGroup(req Request, policy *BalancePolicy, group []ranked, now time.Time) (ranked, []model.BalancePoolCandidate, []model.FilteredCandidate, bool) {
	if len(group) == 0 {
		return ranked{}, nil, nil, false
	}
	var pools []model.BalancePoolCandidate
	var filtered []model.FilteredCandidate
	for _, band := range preferenceBands(group) {
		bandPools, bandFiltered := aggregatePools(req, policy, band, now, true)
		pools = mergePoolRecords(pools, bandPools)
		filtered = append(filtered, bandFiltered...)
		winnerPool, ok := pickWeightedPool(req, bandPools)
		if !ok {
			continue
		}
		excluded := filteredKeys(bandFiltered)
		if pool := poolByID(bandPools, winnerPool); pool != nil {
			for _, item := range band {
				if !excluded[rankedKey(item)] && rankedKey(item) == pool.TopCandidate {
					return item, pools, uniqueFiltered(filtered), true
				}
			}
		}
		for _, item := range band {
			if excluded[rankedKey(item)] {
				continue
			}
			if poolIDFor(req, policy, item) == winnerPool {
				return item, pools, uniqueFiltered(filtered), true
			}
		}
	}
	return ranked{}, pools, uniqueFiltered(filtered), false
}

func fallbackBalance(req Request, policy *BalancePolicy, kept []ranked, now time.Time) (ranked, []model.BalancePoolCandidate, []model.FilteredCandidate, bool, string) {
	pools, filtered := aggregatePools(req, policy, kept, now, true)
	excluded := filteredKeys(filtered)
	var fallback ranked
	found := false
	for _, item := range kept {
		if excluded[rankedKey(item)] {
			continue
		}
		id := poolIDFor(req, policy, item)
		if id == "" {
			fallback, found = item, true
			break
		}
		pool := poolByID(pools, id)
		if pool != nil && pool.State == "unknown" && unknownPolicy(policy, id) == "fallback_only" {
			fallback, found = item, true
			break
		}
	}
	if found {
		return fallback, pools, filtered, false, balanceFallbackReason(req, policy, fallback, pools, now)
	}
	for _, item := range kept {
		if excluded[rankedKey(item)] {
			continue
		}
		return item, pools, filtered, false, balanceFallbackReason(req, policy, item, pools, now)
	}
	if len(kept) > 0 {
		return ranked{}, pools, filtered, false, exclusionFallbackReason(filtered, pools)
	}
	return ranked{}, pools, filtered, false, "known_pools_unavailable"
}

func exclusionFallbackReason(filtered []model.FilteredCandidate, pools []model.BalancePoolCandidate) string {
	if len(filtered) == 0 {
		return "reserve"
	}
	reason := filtered[0].Reason
	for _, item := range filtered[1:] {
		if item.Reason != reason {
			if reason == ReasonBalanceReserve || item.Reason == ReasonBalanceReserve {
				return "reserve"
			}
			return normalizeBalanceReason(reason)
		}
	}
	if reason == ReasonBalanceReserve {
		poolReason := ""
		for _, pool := range pools {
			if pool.State != "excluded" || (pool.ExcludeReason != ReasonBalanceReserve && pool.ExcludeReason != "in_flight") {
				continue
			}
			if poolReason == "" {
				poolReason = pool.ExcludeReason
			} else if poolReason != pool.ExcludeReason {
				return "reserve"
			}
		}
		if poolReason != "" {
			return normalizeBalanceReason(poolReason)
		}
	}
	return normalizeBalanceReason(reason)
}

func balanceFallbackReason(req Request, policy *BalancePolicy, chosen ranked, pools []model.BalancePoolCandidate, now time.Time) string {
	if chosen.ch.ID != "" {
		if id := poolIDFor(req, policy, chosen); id != "" {
			eval, reserved := evaluatePool(req, poolConfig(policy, id), chosen, now)
			if eval.State != quota.SignalUsable {
				return normalizeBalanceReason(eval.Reason)
			}
			if !eval.Eligible {
				return reservationBalanceReason(eval, reserved)
			}
		}
	}
	for _, wanted := range []string{ReasonPoolConcurrency, "in_flight", ReasonBalanceReserve} {
		for _, pool := range pools {
			if pool.ExcludeReason == wanted {
				return normalizeBalanceReason(wanted)
			}
		}
	}
	for _, pool := range pools {
		if pool.State == "unknown" || pool.State == "excluded" {
			if reason := normalizeBalanceReason(pool.ExcludeReason); reason != "" {
				return reason
			}
		}
	}
	return "known_pools_unavailable"
}

func normalizeBalanceReason(reason string) string {
	switch reason {
	case "":
		return ""
	case ReasonBalanceReserve:
		return "reserve"
	case quota.ReasonWindowMissing, quota.ReasonAmbiguousWindow, quota.ReasonWindowResetUnknown,
		quota.ReasonRemainingUnknown, quota.ReasonEstimatedCostMissing:
		return "partial"
	default:
		return reason
	}
}

func reservationBalanceReason(eval quota.PoolBalanceEval, reserved float64) string {
	if reserved > 0 {
		for _, window := range eval.Windows {
			if window.ID != eval.Bottleneck && window.Period != eval.Bottleneck {
				continue
			}
			if window.Remaining != nil && window.Available != nil &&
				*window.Remaining-window.HardReserve >= window.EstimatedCost && *window.Available < window.EstimatedCost {
				return "in_flight"
			}
		}
	}
	return "reserve"
}

func aggregatePools(req Request, policy *BalancePolicy, items []ranked, now time.Time, enforce bool) ([]model.BalancePoolCandidate, []model.FilteredCandidate) {
	order := []string{}
	members := map[string][]ranked{}
	unmanaged := []ranked{}
	for _, item := range items {
		id := poolIDFor(req, policy, item)
		if id == "" {
			unmanaged = append(unmanaged, item)
			continue
		}
		if _, ok := members[id]; !ok {
			order = append(order, id)
		}
		members[id] = append(members[id], item)
	}
	slices.Sort(order)
	var pools []model.BalancePoolCandidate
	var filtered []model.FilteredCandidate
	for _, id := range order {
		pool := poolConfig(policy, id)
		group := members[id]
		type memberEval struct {
			item     ranked
			eval     quota.PoolBalanceEval
			reserved float64
		}
		evals := make([]memberEval, 0, len(group))
		representative := 0
		for i, item := range group {
			eval, reserved := evaluatePool(req, pool, item, now)
			evals = append(evals, memberEval{item: item, eval: eval, reserved: reserved})
			if balanceRepresentativeRank(eval) > balanceRepresentativeRank(evals[representative].eval) {
				representative = i
			}
		}
		chosen := evals[representative]
		cand := model.BalancePoolCandidate{
			PoolID: id, TopCandidate: rankedKey(chosen.item), InFlightCount: poolInFlight(req, id),
		}
		fillPoolEval(&cand, chosen.eval, chosen.reserved)
		concurrencyExcluded := pool.MaxInflight > 0 && cand.InFlightCount >= pool.MaxInflight
		switch {
		case concurrencyExcluded:
			cand.State = "excluded"
			cand.ExcludeReason = ReasonPoolConcurrency
		case chosen.eval.State != quota.SignalUsable || chosen.eval.Remaining == nil || chosen.eval.Available == nil:
			cand.State = "unknown"
			cand.ExcludeReason = normalizeBalanceReason(chosen.eval.Reason)
			if cand.ExcludeReason == "" {
				cand.ExcludeReason = quota.ReasonMissing
			}
			cand.Remaining, cand.Available, cand.HardReserve = nil, nil, nil
			if unknownPolicy(policy, id) == "exclude" && enforce {
				cand.State = "excluded"
			}
		case !chosen.eval.Eligible:
			cand.State = "excluded"
			cand.ExcludeReason = ReasonBalanceReserve
			if reservationBalanceReason(chosen.eval, chosen.reserved) == "in_flight" {
				cand.ExcludeReason = "in_flight"
			}
		default:
			cand.State = "known"
			cand.Weight = poolWeight(policy, pool, chosen.eval, chosen.item, cand.InFlightCount)
		}
		if enforce {
			for _, member := range evals {
				reason := ""
				switch {
				case concurrencyExcluded:
					reason = ReasonPoolConcurrency
				case member.eval.State != quota.SignalUsable || member.eval.Remaining == nil || member.eval.Available == nil:
					if unknownPolicy(policy, id) == "exclude" {
						reason = normalizeBalanceReason(member.eval.Reason)
						if reason == "" {
							reason = quota.ReasonMissing
						}
					}
				case !member.eval.Eligible:
					reason = ReasonBalanceReserve
				}
				if reason != "" {
					filtered = append(filtered, model.FilteredCandidate{Channel: member.item.ch.ID, Model: member.item.modelName, Reason: reason})
				}
			}
		}
		pools = append(pools, cand)
	}
	if len(unmanaged) > 0 {
		pools = append(pools, model.BalancePoolCandidate{
			PoolID: "unmanaged", State: "unmanaged", TopCandidate: rankedKey(unmanaged[0]),
		})
	}
	assignShares(pools)
	return pools, filtered
}

func evaluatePool(req Request, pool BalancePool, top ranked, now time.Time) (quota.PoolBalanceEval, float64) {
	sig := quota.SubscriptionSignal{State: quota.SignalUnknown, UnknownWhy: quota.ReasonMissing}
	if req.SubscriptionPolicy != nil {
		if got, ok := req.SubscriptionPolicy.Signals[top.ch.ID]; ok {
			sig = got
		}
	}
	redline := top.ch.Redline
	if redline == 0 && req.SubscriptionPolicy != nil {
		redline = req.SubscriptionPolicy.DefaultRedline
	}
	reserved := poolReserved(req, pool.ID)
	eval := quota.EvaluatePoolBalance(pool.ID, sig, redline, poolSpecs(pool), reserved, top.tier, now)
	return eval, bottleneckReserved(reserved, eval)
}

func balanceRepresentativeRank(eval quota.PoolBalanceEval) int {
	switch {
	case eval.State == quota.SignalUsable && eval.Eligible:
		return 3
	case eval.State != quota.SignalUsable:
		return 2
	default:
		return 1
	}
}

func poolWeight(policy *BalancePolicy, pool BalancePool, eval quota.PoolBalanceEval, representative ranked, inflight int) float64 {
	base := pool.Weight
	if base <= 0 {
		base = 1
	}
	demote := 1.0
	if representative.ruleAction == RuleDemote {
		demote = policy.DemoteFactor
		if demote <= 0 {
			demote = defaultDemoteFactor
		}
	}
	minV := math.Inf(1)
	for _, window := range eval.Windows {
		if window.State != quota.WindowKnown {
			return 0
		}
		if window.Throughput < minV {
			minV = window.Throughput
		}
	}
	if math.IsInf(minV, 1) || minV <= 0 {
		return 0
	}
	lambda := policy.InflightPenalty
	return base * demote * minV * (1 / (1 + lambda*float64(inflight)))
}

func pickWeightedPool(req Request, pools []model.BalancePoolCandidate) (string, bool) {
	bestID := ""
	bestKey := math.Inf(1)
	total := 0.0
	for i := range pools {
		if pools[i].State != "known" || pools[i].Weight <= 0 {
			continue
		}
		total += pools[i].Weight
		u := balanceUnit(req.Card.ID, req.AttemptIndex, pools[i].PoolID)
		key := -math.Log(u) / pools[i].Weight
		pools[i].HashKey = cloneFloat64(key)
		if key < bestKey || (key == bestKey && (bestID == "" || pools[i].PoolID < bestID)) {
			bestKey, bestID = key, pools[i].PoolID
		}
	}
	if bestID == "" || total <= 0 {
		return "", false
	}
	assignShares(pools)
	return bestID, true
}

func balanceUnit(cardID string, attempt int, poolID string) float64 {
	sum := sha256.Sum256([]byte(balanceHashPrefix + cardID + ":" + strconv.Itoa(attempt) + ":" + poolID))
	u := binary.BigEndian.Uint64(sum[:8])
	return (float64(u) + 1.0) / (float64(^uint64(0)) + 2.0)
}

func assignShares(pools []model.BalancePoolCandidate) {
	total := 0.0
	for _, pool := range pools {
		if pool.State == "known" && pool.Weight > 0 {
			total += pool.Weight
		}
	}
	if total <= 0 {
		return
	}
	for i := range pools {
		if pools[i].State == "known" && pools[i].Weight > 0 {
			pools[i].Share = pools[i].Weight / total
		}
	}
}

func fillChosen(req Request, policy *BalancePolicy, record *model.BalanceRecord, chosen ranked, pools []model.BalancePoolCandidate, now time.Time) {
	clearChosenBottleneck(record)
	record.Chosen = rankedKey(chosen)
	id := poolIDFor(req, policy, chosen)
	if id == "" {
		id = "unmanaged"
	}
	record.ChosenPool = id
	for _, pool := range pools {
		if pool.PoolID != id {
			continue
		}
		record.BottleneckWindow = pool.BottleneckWindow
		record.Remaining = cloneFloatPtr(pool.Remaining)
		record.HardReserve = cloneFloatPtr(pool.HardReserve)
		record.InFlightReserved = cloneFloatPtr(pool.InFlightReserved)
		record.Available = cloneFloatPtr(pool.Available)
		if pool.Weight > 0 {
			record.Weight = cloneFloat64(pool.Weight)
		}
		if pool.Share > 0 {
			record.Share = cloneFloat64(pool.Share)
		}
		if pool.State == "known" {
			record.Confidence = "confirmed"
		} else {
			record.Confidence = "unknown"
			record.Remaining, record.Available = nil, nil
		}
		break
	}
	if id == "unmanaged" || policy == nil {
		return
	}
	eval, _ := evaluatePool(req, poolConfig(policy, id), chosen, now)
	for _, window := range eval.Windows {
		if window.ID != eval.Bottleneck && window.Period != eval.Bottleneck {
			continue
		}
		if window.State == quota.WindowKnown {
			record.EstimatedCost = cloneFloat64(window.EstimatedCost)
			if !window.ResetAt.IsZero() {
				record.HoursUntilReset = cloneFloat64(window.ResetAt.Sub(now).Hours())
			}
		}
		break
	}
}

func uniqueFiltered(filtered []model.FilteredCandidate) []model.FilteredCandidate {
	seen := map[string]bool{}
	var out []model.FilteredCandidate
	for _, item := range filtered {
		key := item.Channel + "/" + item.Model + "/" + item.Reason
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}

func fillPoolEval(cand *model.BalancePoolCandidate, eval quota.PoolBalanceEval, reserved float64) {
	cand.BottleneckWindow = eval.Bottleneck
	cand.Remaining = cloneFloatPtr(eval.Remaining)
	cand.Available = cloneFloatPtr(eval.Available)
	if reserved != 0 {
		cand.InFlightReserved = cloneFloat64(reserved)
	}
	for _, window := range eval.Windows {
		if window.ID == eval.Bottleneck || window.Period == eval.Bottleneck {
			if window.State == quota.WindowKnown {
				cand.HardReserve = cloneFloat64(window.HardReserve)
			}
			break
		}
	}
}

func reorderKept(baseline []ranked, chosen ranked, filtered []model.FilteredCandidate) []ranked {
	skip := filteredKeys(filtered)
	out := make([]ranked, 0, len(baseline))
	if chosen.ch.ID != "" && !skip[rankedKey(chosen)] {
		out = append(out, chosen)
	}
	for _, item := range baseline {
		key := rankedKey(item)
		if key == rankedKey(chosen) || skip[key] {
			continue
		}
		out = append(out, item)
	}
	return out
}

func splitBoost(kept []ranked) (boosted, ordinary []ranked) {
	for _, item := range kept {
		if item.boosted || item.ruleAction == RuleBoost {
			boosted = append(boosted, item)
		} else {
			ordinary = append(ordinary, item)
		}
	}
	return boosted, ordinary
}

func preferenceBand(items []ranked) []ranked {
	bands := preferenceBands(items)
	if len(bands) == 0 {
		return nil
	}
	return bands[0]
}

func preferenceBands(items []ranked) [][]ranked {
	if len(items) == 0 {
		return nil
	}
	order := []int{}
	seen := map[int]bool{}
	for _, item := range items {
		if seen[item.pref] {
			continue
		}
		seen[item.pref] = true
		order = append(order, item.pref)
	}
	slices.Sort(order)
	out := make([][]ranked, 0, len(order))
	for _, pref := range order {
		var band []ranked
		for _, item := range items {
			if item.pref == pref {
				band = append(band, item)
			}
		}
		out = append(out, band)
	}
	return out
}

func alignChosenToRoute(req Request, policy *BalancePolicy, record *model.BalanceRecord, kept []ranked, chosen ranked, now time.Time) {
	pools := record.Pools
	id := poolIDFor(req, policy, chosen)
	if id == "" {
		id = "unmanaged"
	}
	if poolByID(pools, id) == nil {
		extra, _ := aggregatePools(req, policy, []ranked{chosen}, now, false)
		pools = mergePoolRecords(pools, extra)
		record.Pools = pools
	} else if len(pools) == 0 && len(kept) > 0 {
		pools, _ = aggregatePools(req, policy, kept, now, false)
		record.Pools = pools
	}
	fillChosen(req, policy, record, chosen, pools, now)
}

func clearChosenBottleneck(record *model.BalanceRecord) {
	if record == nil {
		return
	}
	record.ChosenPool = ""
	record.BottleneckWindow = ""
	record.Remaining = nil
	record.HardReserve = nil
	record.InFlightReserved = nil
	record.Available = nil
	record.EstimatedCost = nil
	record.HoursUntilReset = nil
	record.Weight = nil
	record.Share = nil
	record.Confidence = "unknown"
}

func poolIDFor(req Request, policy *BalancePolicy, item ranked) string {
	provider := candidateProvider(req, item.ch)
	name := SubscriptionModelName(item.modelName, item.ch.ID)
	for _, pool := range policy.Pools {
		if quota.MatchBalancePool(quota.BalancePoolMatch{
			Channels: pool.Match.Channels, Provider: pool.Match.Provider, Models: pool.Match.Models,
		}, item.ch.ID, provider, name) {
			return pool.ID
		}
	}
	return ""
}

func candidateProvider(req Request, ch model.Channel) string {
	if req.SubscriptionPolicy == nil {
		return ""
	}
	if sig, ok := req.SubscriptionPolicy.Signals[ch.ID]; ok {
		return sig.Provider
	}
	return ""
}

func poolConfig(policy *BalancePolicy, id string) BalancePool {
	for _, pool := range policy.Pools {
		if pool.ID == id {
			return pool
		}
	}
	return BalancePool{ID: id, Weight: 1, UnknownPolicy: "fallback_only"}
}

func unknownPolicy(policy *BalancePolicy, id string) string {
	pool := poolConfig(policy, id)
	if pool.UnknownPolicy == "" {
		return "fallback_only"
	}
	return pool.UnknownPolicy
}

func poolSpecs(pool BalancePool) []quota.WindowReserveSpec {
	out := make([]quota.WindowReserveSpec, 0, len(pool.Windows))
	for _, window := range pool.Windows {
		out = append(out, quota.WindowReserveSpec{
			ID: window.ID, Period: window.Period, Reserve: window.Reserve, TailRampStart: window.TailRampStart,
			TailWithin: window.TailWithin, TailReserve: cloneFloatPtr(window.TailReserve), EstimatedCost: window.EstimatedCost,
			CostByTier: window.CostByTier, MinHorizon: window.MinHorizon,
		})
	}
	return out
}

func poolInFlight(req Request, poolID string) int {
	if req.SubscriptionPolicy == nil || req.SubscriptionPolicy.PoolInFlight == nil {
		return 0
	}
	return req.SubscriptionPolicy.PoolInFlight[poolID]
}

func poolReserved(req Request, poolID string) map[string]float64 {
	if req.SubscriptionPolicy == nil || req.SubscriptionPolicy.PoolReserved == nil {
		return nil
	}
	return req.SubscriptionPolicy.PoolReserved[poolID]
}

func bottleneckReserved(reserved map[string]float64, eval quota.PoolBalanceEval) float64 {
	if len(reserved) == 0 || eval.Bottleneck == "" {
		return 0
	}
	for _, window := range eval.Windows {
		if window.ID != eval.Bottleneck && window.Period != eval.Bottleneck {
			continue
		}
		for _, key := range []string{window.ID, window.Period} {
			if key == "" {
				continue
			}
			if v, ok := reserved[key]; ok {
				return v
			}
		}
	}
	return 0
}

func balanceEligible(policy *BalancePolicy, card model.Card, tier model.Tier) bool {
	if len(policy.EligibleKinds) > 0 && !slices.Contains(policy.EligibleKinds, string(card.Kind)) {
		return false
	}
	if len(policy.EligibleTiers) > 0 && !slices.Contains(policy.EligibleTiers, string(tier)) {
		return false
	}
	return true
}

func rankedKey(item ranked) string {
	return item.ch.ID + "/" + item.modelName
}

func filteredKeys(filtered []model.FilteredCandidate) map[string]bool {
	out := map[string]bool{}
	for _, item := range filtered {
		out[item.Channel+"/"+item.Model] = true
	}
	return out
}

func uniqueKeys(items []ranked) map[string]bool {
	out := map[string]bool{}
	for _, item := range items {
		out[rankedKey(item)] = true
	}
	return out
}

func poolByID(pools []model.BalancePoolCandidate, id string) *model.BalancePoolCandidate {
	for i := range pools {
		if pools[i].PoolID == id {
			return &pools[i]
		}
	}
	return nil
}

func mergePoolRecords(a, b []model.BalancePoolCandidate) []model.BalancePoolCandidate {
	seen := map[string]bool{}
	var out []model.BalancePoolCandidate
	for _, pool := range append(a, b...) {
		if seen[pool.PoolID] {
			continue
		}
		seen[pool.PoolID] = true
		out = append(out, pool)
	}
	return out
}

func cloneFloat64(v float64) *float64 {
	copied := v
	return &copied
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}
