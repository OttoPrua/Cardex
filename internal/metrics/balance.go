package metrics

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	balanceShadowEvent         = "route_balance_shadow_diverged"
	reasonManualOnly           = "manual_only"
	reasonBalanceReserve       = "balance_reserve"
	reasonIneligible           = "ineligible"
	reasonOccupancyUnavailable = "occupancy_unavailable"
	poolUnmanaged              = "unmanaged"
	modeOff                    = "off"
	modeShadow                 = "shadow"
	modeBalanced               = "balanced"
	rolloutMinDays             = 7.0
	rolloutMinDivergences      = 30
	reservationChangedText     = "balance pool concurrency or reserve changed"
)

// BalanceDefinitions documents each balanced-consumption metric.
type BalanceDefinitions struct {
	ByMode                    string `json:"by_mode"`
	ManagedVsUnmanaged        string `json:"managed_vs_unmanaged"`
	BoostPriorityWins         string `json:"boost_priority_wins"`
	UnknownOrFallback         string `json:"unknown_or_fallback"`
	FamilyReserve             string `json:"family_reserve"`
	ManualOnly                string `json:"manual_only"`
	AdmissionRecheckConflicts string `json:"admission_recheck_conflicts"`
	ShadowRollout             string `json:"shadow_rollout"`
	EligibleCards             string `json:"eligible_cards"`
	UnknownQuotaRatio         string `json:"unknown_quota_ratio"`
	QualityGate               string `json:"quality_gate"`
	RolloutReady              string `json:"rollout_ready"`
	UnknownValues             string `json:"unknown_values"`
}

// BalanceReport is the read-only balanced-consumption and shadow-rollout view.
// Unknown ratios, spans, and unlogged counters stay nil.
type BalanceReport struct {
	Definitions               BalanceDefinitions  `json:"definitions"`
	Objective                 string              `json:"objective,omitempty"`
	Since                     string              `json:"since,omitempty"`
	Until                     string              `json:"until,omitempty"`
	Attempts                  int                 `json:"attempts"`
	BalanceRecords            int                 `json:"balance_records"`
	ByMode                    map[string]int      `json:"by_mode"`
	Managed                   int                 `json:"managed"`
	Unmanaged                 int                 `json:"unmanaged"`
	BoostPriorityWins         int                 `json:"boost_priority_wins"`
	UnknownOrFallback         int                 `json:"unknown_or_fallback"`
	FamilyReserveBlocks       int                 `json:"family_reserve_blocks"`
	FamilyReserveBreaches     int                 `json:"family_reserve_breaches"`
	ManualOnlyExclusions      int                 `json:"manual_only_exclusions"`
	ManualOnlyMisSelections   int                 `json:"manual_only_mis_selections"`
	AdmissionRecheckConflicts *int                `json:"admission_recheck_conflicts"`
	AdmissionRecheckStatus    string              `json:"admission_recheck_status,omitempty"`
	Shadow                    ShadowRollout       `json:"shadow"`
	QualityGate               QualityGateLink     `json:"quality_gate"`
	RolloutReady              *bool               `json:"rollout_ready"`
	RolloutNotes              []string            `json:"rollout_notes,omitempty"`
	PoolUnknownQuotaRatio     map[string]*float64 `json:"pool_unknown_quota_ratio"`
	EligibleCardsByPool       map[string]int      `json:"eligible_cards_by_pool"`
}

// ShadowRollout summarizes recorded balanced-consumption shadow trials.
type ShadowRollout struct {
	DivergenceCount         int                 `json:"divergence_count"`
	DivergenceEvents        int                 `json:"divergence_events"`
	ObservedFrom            *time.Time          `json:"observed_from"`
	ObservedTo              *time.Time          `json:"observed_to"`
	ObservedDays            *float64            `json:"observed_days"`
	BaselineDistribution    map[string]int      `json:"baseline_distribution"`
	BalancedDistribution    map[string]int      `json:"balanced_distribution"`
	EligibleCardsByPool     map[string]int      `json:"eligible_cards_by_pool"`
	FamilyReserveBreaches   int                 `json:"family_reserve_breaches"`
	ManualOnlyMisSelections int                 `json:"manual_only_mis_selections"`
	UnknownQuotaRatioByPool map[string]*float64 `json:"unknown_quota_ratio_by_pool"`
}

// QualityGateLink surfaces the existing node-level metrics used as rollout
// guards. Values come from Compute; this report does not recompute them.
type QualityGateLink struct {
	Source      string                 `json:"source"`
	Definitions Definitions            `json:"definitions"`
	Objectives  []QualityGateObjective `json:"objectives"`
}

// QualityGateObjective is one objective's linked quality-gate metrics.
type QualityGateObjective struct {
	Objective             string   `json:"objective"`
	TokensPerFrozenNode   *float64 `json:"tokens_per_frozen_node"`
	TokensPerFrozenStatus string   `json:"tokens_per_frozen_node_status,omitempty"`
	NoProgressAttempts    Rate     `json:"no_progress_attempts"`
	TierBorrow            Rate     `json:"tier_borrow"`
}

// BalanceMetricDefinitions is the help text for balanced-consumption metrics.
func BalanceMetricDefinitions() BalanceDefinitions {
	return BalanceDefinitions{
		ByMode:                    "attempts whose stored RouteReason.Balance.mode is off, shadow, or balanced. Attempts with no BalanceRecord are counted as off.",
		ManagedVsUnmanaged:        "managed counts BalanceRecord.chosen_pool values other than unmanaged. unmanaged counts chosen_pool unmanaged or a balance record with an empty pool.",
		BoostPriorityWins:         "balance records whose chosen channel/model is a stored reset-boost or subscription-rule boost winner. Boost stays above balanced weighting.",
		UnknownOrFallback:         "balance records whose confidence is unknown, chosen pool is unmanaged, or fallback_reason is set.",
		FamilyReserve:             "blocks count filtered candidates or excluded pools with reason balance_reserve. breaches count a chosen managed pool whose known remaining minus hard reserve is below the recorded estimated cost, or whose chosen pool is excluded for balance_reserve.",
		ManualOnly:                "exclusions count filtered candidates with reason manual_only. mis-selections count a chosen route that was also filtered as manual_only.",
		AdmissionRecheckConflicts: "counts stored events whose type or payload records a balance pool reservation change. The counter stays null when no such event exists.",
		ShadowRollout:             "Shadow divergence counts BalanceRecord trials in mode shadow whose baseline and chosen routes differ, plus route_balance_shadow_diverged events. Observed days spans shadow trials with occupancy available. Distributions count recorded baseline and hypothetical routes, using unmanaged for routes outside the pool mapping.",
		EligibleCards:             "for each pool, eligible_cards_by_pool counts distinct cards eligible for balanced routing with a known eligible candidate in that pool. Repeated attempts by one card count once; ineligible cards and unavailable pools are excluded.",
		UnknownQuotaRatio:         "for each pool, unknown, unmeasured or excluded-unknown observations divided by observations of that pool. The ratio stays null when the pool has no observations.",
		QualityGate:               "tier_borrow_rate, tokens_per_frozen_node, and no_progress_attempt_rate are copied from Compute. Unavailable values stay null.",
		RolloutReady:              "true only when shadow observation covers at least 7 days or 30 divergences, family-reserve breaches and manual_only mis-selections are 0, and linked quality-gate values are present. Otherwise false when a hard guard failed, or null when observation is incomplete.",
		UnknownValues:             "unknown quota, cost, reset, ratios, spans, and unlogged counters stay null. They are never coerced to 0 or 1.",
	}
}

// ComputeBalance reads stored attempts and events and returns balanced-consumption
// metrics. It does not write. Quality-gate fields are linked from Compute.
func ComputeBalance(ctx context.Context, db *store.Store, filter Filter) (BalanceReport, error) {
	report := emptyBalanceReport(filter)
	if _, err := db.SchemaVersion(ctx); err != nil {
		return report, err
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return report, err
	}
	cards, err := db.ListCardIndex(ctx, filter.Objective)
	if err != nil {
		return report, err
	}
	cardByID := make(map[string]store.CardIndex, len(cards))
	for _, card := range cards {
		cardByID[card.ID] = card
	}
	events, err := db.ListEventsByTypes(ctx, balanceShadowEvent)
	if err != nil {
		return report, err
	}
	allEvents, err := db.ListEvents(ctx, "")
	if err != nil {
		return report, err
	}

	poolObs := map[string]int{}
	poolUnknown := map[string]int{}
	eligibleCards := map[string]map[string]bool{}
	shadowEligibleCards := map[string]map[string]bool{}
	var shadowFrom, shadowTo time.Time
	haveShadowTime := false

	for _, attempt := range attempts {
		card, ok := cardByID[attempt.Card]
		if filter.Objective != "" && (!ok || card.Objective != filter.Objective) {
			continue
		}
		if !inTimeRange(attempt.StartedAt, filter.Since, filter.Until) {
			continue
		}
		report.Attempts++
		rec := attempt.RouteReason.Balance
		mode := modeOff
		if rec != nil && rec.Mode != "" {
			mode = rec.Mode
		}
		report.ByMode[mode]++
		countFiltered(&report, attempt.RouteReason)
		countReservePools(&report, attempt.RouteReason)
		if rec == nil {
			continue
		}
		report.BalanceRecords++
		pool := rec.ChosenPool
		if pool == "" || pool == poolUnmanaged {
			report.Unmanaged++
			pool = poolUnmanaged
		} else {
			report.Managed++
		}
		if boostPriorityWin(attempt) {
			report.BoostPriorityWins++
		}
		if rec.Confidence == "unknown" || rec.FallbackReason != "" || pool == poolUnmanaged {
			report.UnknownOrFallback++
		}
		if familyReserveBreach(attempt, rec) {
			report.FamilyReserveBreaches++
		}
		if manualOnlyMisSelected(attempt) {
			report.ManualOnlyMisSelections++
		}
		observePools(rec, poolObs, poolUnknown)
		if rec.Mode == modeShadow || rec.Mode == modeBalanced {
			observeEligibleCards(rec, attempt.Card, eligibleCards)
		}

		if rec.Mode == modeShadow && rec.FallbackReason != reasonOccupancyUnavailable {
			observeEligibleCards(rec, attempt.Card, shadowEligibleCards)
			if !attempt.StartedAt.IsZero() {
				if !haveShadowTime || attempt.StartedAt.Before(shadowFrom) {
					shadowFrom = attempt.StartedAt
				}
				if !haveShadowTime || attempt.StartedAt.After(shadowTo) {
					shadowTo = attempt.StartedAt
				}
				haveShadowTime = true
			}
			if rec.Baseline != "" {
				report.Shadow.BaselineDistribution[poolForRoute(rec, rec.Baseline)]++
			}
			if rec.Chosen != "" {
				report.Shadow.BalancedDistribution[poolForRoute(rec, rec.Chosen)]++
			}
			if rec.Baseline != "" && rec.Chosen != "" && rec.Baseline != rec.Chosen {
				report.Shadow.DivergenceCount++
			}
			if familyReserveBreach(attempt, rec) {
				report.Shadow.FamilyReserveBreaches++
			}
			if manualOnlyMisSelected(attempt) {
				report.Shadow.ManualOnlyMisSelections++
			}
		}
	}

	for _, event := range events {
		if !inTimeRange(event.TS, filter.Since, filter.Until) {
			continue
		}
		if filter.Objective != "" {
			cardID := strings.TrimPrefix(event.Entity, "card:")
			card, ok := cardByID[cardID]
			if !ok || card.Objective != filter.Objective {
				continue
			}
		}
		report.Shadow.DivergenceEvents++
	}

	conflicts, logged := countReservationConflicts(allEvents, filter, cardByID)
	if logged {
		report.AdmissionRecheckConflicts = &conflicts
	} else {
		report.AdmissionRecheckStatus = "unlogged"
	}

	if haveShadowTime {
		from, to := shadowFrom.UTC(), shadowTo.UTC()
		report.Shadow.ObservedFrom = &from
		report.Shadow.ObservedTo = &to
		days := to.Sub(from).Hours() / 24
		report.Shadow.ObservedDays = &days
	}
	report.PoolUnknownQuotaRatio = unknownRatios(poolObs, poolUnknown)
	report.Shadow.UnknownQuotaRatioByPool = report.PoolUnknownQuotaRatio
	report.EligibleCardsByPool = eligibleCardCounts(eligibleCards)
	report.Shadow.EligibleCardsByPool = eligibleCardCounts(shadowEligibleCards)

	quality, err := Compute(ctx, db, filter)
	if err != nil {
		return report, err
	}
	report.QualityGate = linkQualityGate(quality)
	report.RolloutReady, report.RolloutNotes = rolloutReadiness(report)
	return report, nil
}

func emptyBalanceReport(filter Filter) BalanceReport {
	report := BalanceReport{
		Definitions:           BalanceMetricDefinitions(),
		Objective:             filter.Objective,
		ByMode:                map[string]int{modeOff: 0, modeShadow: 0, modeBalanced: 0},
		PoolUnknownQuotaRatio: map[string]*float64{},
		EligibleCardsByPool:   map[string]int{},
		Shadow: ShadowRollout{
			BaselineDistribution:    map[string]int{},
			BalancedDistribution:    map[string]int{},
			EligibleCardsByPool:     map[string]int{},
			UnknownQuotaRatioByPool: map[string]*float64{},
		},
		QualityGate: QualityGateLink{
			Source:      "metrics.Compute",
			Definitions: MetricDefinitions(),
			Objectives:  []QualityGateObjective{},
		},
	}
	if filter.Since != nil {
		report.Since = filter.Since.UTC().Format(time.RFC3339Nano)
	}
	if filter.Until != nil {
		report.Until = filter.Until.UTC().Format(time.RFC3339Nano)
	}
	return report
}

func countFiltered(report *BalanceReport, reason model.RouteReason) {
	for _, filtered := range reason.Filtered {
		switch filtered.Reason {
		case reasonManualOnly:
			report.ManualOnlyExclusions++
		case reasonBalanceReserve:
			report.FamilyReserveBlocks++
		}
	}
}

func countReservePools(report *BalanceReport, reason model.RouteReason) {
	rec := reason.Balance
	if rec == nil || rec.FallbackReason == reasonIneligible {
		return
	}
	seen := map[string]bool{}
	for _, filtered := range reason.Filtered {
		if filtered.Reason == reasonBalanceReserve {
			seen[filtered.Channel+"/"+filtered.Model] = true
		}
	}
	for _, pool := range rec.Pools {
		if pool.ExcludeReason != reasonBalanceReserve {
			continue
		}
		if pool.TopCandidate != "" && seen[pool.TopCandidate] {
			continue
		}
		report.FamilyReserveBlocks++
	}
}

func observePools(rec *model.BalanceRecord, obs, unknown map[string]int) {
	for _, pool := range rec.Pools {
		id := pool.PoolID
		if id == "" {
			continue
		}
		obs[id]++
		if pool.State == "unknown" || pool.State == "unmeasured" || (pool.State == "excluded" && pool.Remaining == nil && pool.Available == nil) {
			unknown[id]++
		}
	}
}

func observeEligibleCards(rec *model.BalanceRecord, cardID string, cards map[string]map[string]bool) {
	if rec == nil || cardID == "" || rec.FallbackReason == reasonIneligible {
		return
	}
	for _, pool := range rec.Pools {
		if pool.PoolID == "" || pool.State != "known" {
			continue
		}
		if cards[pool.PoolID] == nil {
			cards[pool.PoolID] = map[string]bool{}
		}
		cards[pool.PoolID][cardID] = true
	}
}

func eligibleCardCounts(cards map[string]map[string]bool) map[string]int {
	out := map[string]int{}
	for pool, ids := range cards {
		out[pool] = len(ids)
	}
	return out
}

func unknownRatios(obs, unknown map[string]int) map[string]*float64 {
	out := map[string]*float64{}
	for id, n := range obs {
		if n <= 0 {
			out[id] = nil
			continue
		}
		ratio := float64(unknown[id]) / float64(n)
		out[id] = &ratio
	}
	return out
}

func familyReserveBreach(attempt model.Attempt, rec *model.BalanceRecord) bool {
	if rec == nil || rec.FallbackReason == reasonIneligible {
		return false
	}
	chosen := attempt.Route.Channel + "/" + attempt.Route.Model
	for _, filtered := range attempt.RouteReason.Filtered {
		if filtered.Reason == reasonBalanceReserve && filtered.Channel+"/"+filtered.Model == chosen {
			return true
		}
	}
	for _, pool := range rec.Pools {
		if pool.PoolID != rec.ChosenPool {
			continue
		}
		if pool.ExcludeReason == reasonBalanceReserve {
			return true
		}
		if pool.Remaining != nil && pool.HardReserve != nil && rec.EstimatedCost != nil {
			if *pool.Remaining-*pool.HardReserve < *rec.EstimatedCost {
				return true
			}
		}
	}
	if rec.ChosenPool != "" && rec.ChosenPool != poolUnmanaged &&
		rec.Remaining != nil && rec.HardReserve != nil && rec.EstimatedCost != nil {
		if *rec.Remaining-*rec.HardReserve < *rec.EstimatedCost {
			return true
		}
	}
	return false
}

func manualOnlyMisSelected(attempt model.Attempt) bool {
	chosen := attempt.Route.Channel + "/" + attempt.Route.Model
	for _, filtered := range attempt.RouteReason.Filtered {
		if filtered.Reason == reasonManualOnly && filtered.Channel+"/"+filtered.Model == chosen {
			return true
		}
	}
	return false
}

func boostPriorityWin(attempt model.Attempt) bool {
	chosen := attempt.Route.Channel + "/" + attempt.Route.Model
	if boost := attempt.RouteReason.ResetBoost; boost != nil && boost.Applied {
		if boost.Chosen == chosen {
			return true
		}
		for _, item := range boost.Boosted {
			if item == chosen {
				return true
			}
		}
	}
	for _, rule := range attempt.RouteReason.SubscriptionRules {
		if rule.Action != "boost" {
			continue
		}
		if rule.Channel == attempt.Route.Channel && (rule.Model == "" || rule.Model == attempt.Route.Model) {
			return true
		}
	}
	return false
}

func poolForRoute(rec *model.BalanceRecord, routeKey string) string {
	if rec == nil {
		return poolUnmanaged
	}
	if routeKey != "" && routeKey == rec.Chosen && rec.ChosenPool != "" {
		return rec.ChosenPool
	}
	for _, pool := range rec.Pools {
		if pool.TopCandidate == routeKey && pool.PoolID != "" {
			return pool.PoolID
		}
	}
	if routeKey != "" && routeKey == rec.Baseline && rec.ChosenPool != "" && rec.Baseline == rec.Chosen {
		return rec.ChosenPool
	}
	return poolUnmanaged
}

func countReservationConflicts(events []model.Event, filter Filter, cards map[string]store.CardIndex) (int, bool) {
	n := 0
	logged := false
	for _, event := range events {
		if !inTimeRange(event.TS, filter.Since, filter.Until) {
			continue
		}
		if filter.Objective != "" {
			cardID := strings.TrimPrefix(event.Entity, "card:")
			card, ok := cards[cardID]
			if event.Entity != "" && strings.HasPrefix(event.Entity, "card:") && (!ok || card.Objective != filter.Objective) {
				continue
			}
		}
		if reservationConflictEvent(event) {
			logged = true
			n++
		}
	}
	return n, logged
}

func reservationConflictEvent(event model.Event) bool {
	if strings.Contains(event.Type, "reservation_changed") || strings.Contains(event.Type, "pool_reservation") || strings.Contains(event.Type, "admission_conflict") {
		return true
	}
	payload := strings.ToLower(string(event.Data))
	if strings.Contains(payload, reservationChangedText) || strings.Contains(payload, "errpoolreservationchanged") {
		return true
	}
	var body map[string]any
	if json.Unmarshal(event.Data, &body) != nil {
		return false
	}
	for _, key := range []string{"error", "reason", "hint"} {
		text, _ := body[key].(string)
		lower := strings.ToLower(text)
		if strings.Contains(lower, reservationChangedText) || strings.Contains(lower, "reservation changed") {
			return true
		}
	}
	return false
}

func linkQualityGate(report Report) QualityGateLink {
	out := QualityGateLink{
		Source:      "metrics.Compute",
		Definitions: report.Definitions,
		Objectives:  make([]QualityGateObjective, 0, len(report.Objectives)),
	}
	for _, row := range report.Objectives {
		out.Objectives = append(out.Objectives, QualityGateObjective{
			Objective:             row.Objective,
			TokensPerFrozenNode:   row.TokensPerFrozenNode,
			TokensPerFrozenStatus: row.TokensPerFrozenStatus,
			NoProgressAttempts:    row.NoProgressAttempts,
			TierBorrow:            row.TierBorrow,
		})
	}
	return out
}

func rolloutReadiness(report BalanceReport) (*bool, []string) {
	var notes []string
	observed := report.Shadow.ObservedDays != nil && *report.Shadow.ObservedDays >= rolloutMinDays
	enoughDiverged := report.Shadow.DivergenceCount >= rolloutMinDivergences || report.Shadow.DivergenceEvents >= rolloutMinDivergences
	if report.FamilyReserveBreaches > 0 || report.Shadow.FamilyReserveBreaches > 0 {
		notes = append(notes, "family reserve breach")
		ready := false
		return &ready, notes
	}
	if report.ManualOnlyMisSelections > 0 || report.Shadow.ManualOnlyMisSelections > 0 {
		notes = append(notes, "manual_only mis-selection")
		ready := false
		return &ready, notes
	}
	if report.BalanceRecords == 0 && report.Shadow.DivergenceEvents == 0 {
		notes = append(notes, "no balanced-consumption records")
		return nil, notes
	}
	if !observed && !enoughDiverged {
		notes = append(notes, "shadow observation is under 7 days and under 30 divergences")
		return nil, notes
	}
	if !qualityGatePresent(report.QualityGate) {
		notes = append(notes, "quality-gate metrics unavailable")
		return nil, notes
	}
	ready := true
	return &ready, notes
}

func qualityGatePresent(gate QualityGateLink) bool {
	if len(gate.Objectives) == 0 {
		return false
	}
	for _, row := range gate.Objectives {
		if row.TokensPerFrozenNode != nil || row.NoProgressAttempts.Value != nil || row.TierBorrow.Value != nil {
			return true
		}
	}
	return false
}

// BalanceObserved reports whether the balance report saw any balance records
// or shadow-divergence events. Callers can keep unrelated CLI output unchanged.
func BalanceObserved(report BalanceReport) bool {
	return report.BalanceRecords > 0 || report.Shadow.DivergenceEvents > 0
}
