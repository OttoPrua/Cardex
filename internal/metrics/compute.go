// Package metrics computes read-only node-level observability from stored
// attempts, design nodes, design-round events, and shared research facts.
package metrics

import (
	"context"
	"errors"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// Filter narrows the report. Empty Objective includes every objective.
// Since and Until bound attempt StartedAt. A nil bound is open.
type Filter struct {
	Objective string
	Since     *time.Time
	Until     *time.Time
}

// Definitions documents each metric and its denominator.
type Definitions struct {
	TokensPerFrozenNode   string `json:"tokens_per_frozen_node"`
	NoProgressAttemptRate string `json:"no_progress_attempt_rate"`
	ResearchReuseRate     string `json:"research_reuse_rate"`
	TierBorrowRate        string `json:"tier_borrow_rate"`
	UnknownUsage          string `json:"unknown_usage"`
	TimeRange             string `json:"time_range"`
}

// Report is the compact metrics view.
type Report struct {
	Definitions Definitions    `json:"definitions"`
	Objective   string         `json:"objective,omitempty"`
	Since       string         `json:"since,omitempty"`
	Until       string         `json:"until,omitempty"`
	Objectives  []ObjectiveRow `json:"objectives"`
	Nodes       []NodeRow      `json:"nodes"`
}

// TokenTotals separates known usage from attempts whose usage is unknown.
// Unknown usage is never added as zero.
type TokenTotals struct {
	KnownTokens          *int64 `json:"known_tokens"`
	UnknownUsageAttempts int    `json:"unknown_usage_attempts"`
	KnownUsageAttempts   int    `json:"known_usage_attempts"`
	Attempts             int    `json:"attempts"`
	Overflow             bool   `json:"overflow,omitempty"`
}

// Rate is a ratio with an explicit denominator. Value is null when the
// metric cannot be computed.
type Rate struct {
	Value       *float64 `json:"value"`
	Numerator   int      `json:"numerator"`
	Denominator int      `json:"denominator"`
	Unknown     int      `json:"unknown,omitempty"`
	Unavailable string   `json:"unavailable,omitempty"`
}

// ObjectiveRow is one objective aggregate.
type ObjectiveRow struct {
	Objective             string      `json:"objective"`
	FrozenNodes           int         `json:"frozen_nodes"`
	Tokens                TokenTotals `json:"tokens"`
	FrozenTokens          TokenTotals `json:"frozen_tokens"`
	TokensPerFrozenNode   *float64    `json:"tokens_per_frozen_node"`
	TokensPerFrozenStatus string      `json:"tokens_per_frozen_node_status,omitempty"`
	NoProgressAttempts    Rate        `json:"no_progress_attempts"`
	ResearchReuse         Rate        `json:"research_reuse"`
	TierBorrow            Rate        `json:"tier_borrow"`
}

// NodeRow is one design-node aggregate.
type NodeRow struct {
	Node               string      `json:"node"`
	Objective          string      `json:"objective"`
	Status             string      `json:"status"`
	Tokens             TokenTotals `json:"tokens"`
	NoProgressAttempts Rate        `json:"no_progress_attempts"`
	ResearchReuse      Rate        `json:"research_reuse"`
	TierBorrow         Rate        `json:"tier_borrow"`
}

// MetricDefinitions is the help and output text for each metric.
func MetricDefinitions() Definitions {
	return Definitions{
		TokensPerFrozenNode:   "known token total on cards of currently frozen nodes, divided by the number of frozen nodes. Unknown usage is excluded from the numerator and counted separately. Unavailable when there are no frozen nodes or the known total overflowed.",
		NoProgressAttemptRate: "attempts on cards that have a stored loop.design_round with progress=false, divided by attempts on cards that have a stored loop.design_round. Progress is the existing design-round flag: open questions changed, a child node was created, a design file was recorded, or an unblocked freeze was proposed. Attempts whose card has no design-round record are unclassified and excluded from both sides. Unavailable when the denominator is 0.",
		ResearchReuseRate:     "answered fact questions whose matching objective_facts row has a different source_node_id, divided by answered fact questions. Unavailable when the objective_facts table is missing or the denominator is 0.",
		TierBorrowRate:        "classified attempts whose requested tier differs from the stored actual tier, or whose route recorded a borrow_reason, divided by attempts whose requested and actual tiers are both known. Requested tier is route_reason.requested_tier, otherwise the card tier. Actual tier is route_reason.actual_tier, otherwise RouteReason.SelectedTier. Attempts with unknown tiers are counted separately and excluded from the denominator. Unavailable when the denominator is 0.",
		UnknownUsage:          "an attempt has unknown usage when source is empty, confidence is <= 0, or tokens < 0, matching store.SummarizeCardUsage. Unknown usage is not treated as zero.",
		TimeRange:             "when --since or --until is set, attempt metrics include attempts whose started_at is in [since, until). Design-round classification still uses the stored round for that card. Freeze status and research reuse use current stored node and fact rows.",
	}
}

// Compute reads stored rows and returns the metrics report. It does not write.
func Compute(ctx context.Context, db *store.Store, filter Filter) (Report, error) {
	report := Report{
		Definitions: MetricDefinitions(),
		Objective:   filter.Objective,
		Objectives:  []ObjectiveRow{},
		Nodes:       []NodeRow{},
	}
	if filter.Since != nil {
		report.Since = filter.Since.UTC().Format(time.RFC3339Nano)
	}
	if filter.Until != nil {
		report.Until = filter.Until.UTC().Format(time.RFC3339Nano)
	}
	if _, err := db.SchemaVersion(ctx); err != nil {
		return report, err
	}
	objectives, err := db.ListObjectives(ctx, "")
	if err != nil {
		return report, err
	}
	if filter.Objective != "" {
		found := false
		for _, obj := range objectives {
			if obj.ID == filter.Objective {
				found = true
				break
			}
		}
		if !found {
			return report, errObjectiveNotFound(filter.Objective)
		}
	}
	nodes, err := db.ListNodes(ctx, filter.Objective)
	if err != nil {
		return report, err
	}
	cards, err := db.ListCardIndex(ctx, filter.Objective)
	if err != nil {
		return report, err
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return report, err
	}
	rounds, err := db.ListDesignRoundNotes(ctx)
	if err != nil {
		return report, err
	}
	facts, factErr := db.ListObjectiveFacts(ctx, filter.Objective)
	factsAvailable := factErr == nil
	if factErr != nil && !errors.Is(factErr, store.ErrObjectiveFactsUnavailable) {
		return report, factErr
	}

	cardByID := make(map[string]store.CardIndex, len(cards))
	for _, card := range cards {
		cardByID[card.ID] = card
	}
	roundByCard := map[string]store.DesignRoundNote{}
	for _, round := range rounds {
		roundByCard[round.Card] = round
	}
	factsByObjective := map[string][]model.ObjectiveFact{}
	for _, fact := range facts {
		factsByObjective[fact.ObjectiveID] = append(factsByObjective[fact.ObjectiveID], fact)
	}

	type nodeAcc struct {
		node     model.DesignNode
		tokens   tokenAcc
		progress progressAcc
		reuse    reuseAcc
		borrow   borrowAcc
	}
	nodeAccs := map[string]*nodeAcc{}
	for _, node := range nodes {
		if filter.Objective != "" && node.Objective != filter.Objective {
			continue
		}
		nodeAccs[node.ID] = &nodeAcc{node: node}
	}
	objIDs := map[string]bool{}
	for _, obj := range objectives {
		if filter.Objective != "" && obj.ID != filter.Objective {
			continue
		}
		objIDs[obj.ID] = true
	}

	objTokens := map[string]*tokenAcc{}
	objFrozenTokens := map[string]*tokenAcc{}
	objProgress := map[string]*progressAcc{}
	objBorrow := map[string]*borrowAcc{}
	objReuse := map[string]*reuseAcc{}
	frozenCount := map[string]int{}
	ensureObj := func(id string) {
		if objTokens[id] == nil {
			objTokens[id] = &tokenAcc{}
			objFrozenTokens[id] = &tokenAcc{}
			objProgress[id] = &progressAcc{}
			objBorrow[id] = &borrowAcc{}
			objReuse[id] = &reuseAcc{}
		}
	}
	for id := range objIDs {
		ensureObj(id)
	}

	for _, node := range nodes {
		acc := nodeAccs[node.ID]
		if acc == nil {
			continue
		}
		ensureObj(node.Objective)
		if node.Status == model.NodeFrozen {
			frozenCount[node.Objective]++
		}
		reuse := researchReuse(node, factsByObjective[node.Objective], factsAvailable)
		acc.reuse = reuse
		objReuse[node.Objective].add(reuse)
	}

	for _, attempt := range attempts {
		card, ok := cardByID[attempt.Card]
		if !ok {
			continue
		}
		if filter.Objective != "" && card.Objective != filter.Objective {
			continue
		}
		if !inTimeRange(attempt.StartedAt, filter.Since, filter.Until) {
			continue
		}
		ensureObj(card.Objective)
		known, tokens := usageKnown(attempt.Usage)
		objTokens[card.Objective].add(known, tokens)
		objBorrow[card.Objective].add(classifyBorrow(card, attempt))
		if round, ok := roundByCard[card.ID]; ok {
			objProgress[card.Objective].add(round.Progress)
		} else {
			objProgress[card.Objective].unclassified++
		}
		if card.Node == "" {
			continue
		}
		acc := nodeAccs[card.Node]
		if acc == nil {
			continue
		}
		acc.tokens.add(known, tokens)
		acc.borrow.add(classifyBorrow(card, attempt))
		if round, ok := roundByCard[card.ID]; ok {
			acc.progress.add(round.Progress)
		} else {
			acc.progress.unclassified++
		}
		if acc.node.Status == model.NodeFrozen {
			objFrozenTokens[card.Objective].add(known, tokens)
		}
	}

	for _, obj := range objectives {
		if !objIDs[obj.ID] {
			continue
		}
		ensureObj(obj.ID)
		row := ObjectiveRow{
			Objective:          obj.ID,
			FrozenNodes:        frozenCount[obj.ID],
			Tokens:             objTokens[obj.ID].totals(),
			FrozenTokens:       objFrozenTokens[obj.ID].totals(),
			NoProgressAttempts: objProgress[obj.ID].rate(),
			ResearchReuse:      objReuse[obj.ID].rate(factsAvailable),
			TierBorrow:         objBorrow[obj.ID].rate(),
		}
		row.TokensPerFrozenNode, row.TokensPerFrozenStatus = tokensPerFrozen(row.FrozenTokens, row.FrozenNodes)
		report.Objectives = append(report.Objectives, row)
	}
	sort.Slice(report.Objectives, func(i, j int) bool {
		return report.Objectives[i].Objective < report.Objectives[j].Objective
	})

	for _, node := range nodes {
		acc := nodeAccs[node.ID]
		if acc == nil {
			continue
		}
		report.Nodes = append(report.Nodes, NodeRow{
			Node:               node.ID,
			Objective:          node.Objective,
			Status:             string(node.Status),
			Tokens:             acc.tokens.totals(),
			NoProgressAttempts: acc.progress.rate(),
			ResearchReuse:      acc.reuse.rate(factsAvailable),
			TierBorrow:         acc.borrow.rate(),
		})
	}
	sort.Slice(report.Nodes, func(i, j int) bool {
		if report.Nodes[i].Objective != report.Nodes[j].Objective {
			return report.Nodes[i].Objective < report.Nodes[j].Objective
		}
		return report.Nodes[i].Node < report.Nodes[j].Node
	})
	return report, nil
}

type objectiveNotFoundError struct{ id string }

func (e objectiveNotFoundError) Error() string { return `objective "` + e.id + `" not found` }

func errObjectiveNotFound(id string) error { return objectiveNotFoundError{id: id} }

// IsObjectiveNotFound reports a missing --objective filter.
func IsObjectiveNotFound(err error) bool {
	var target objectiveNotFoundError
	return errors.As(err, &target)
}

func usageKnown(u model.Usage) (bool, int64) {
	if u.Source == "" || u.Confidence <= 0 || u.Tokens < 0 {
		return false, 0
	}
	return true, u.Tokens
}

func inTimeRange(at time.Time, since, until *time.Time) bool {
	if since == nil && until == nil {
		return true
	}
	if at.IsZero() {
		return false
	}
	if since != nil && at.Before(*since) {
		return false
	}
	if until != nil && !at.Before(*until) {
		return false
	}
	return true
}

type tokenAcc struct {
	known     int64
	knownN    int
	unknownN  int
	attempts  int
	overflow  bool
	haveKnown bool
}

func (a *tokenAcc) add(known bool, tokens int64) {
	a.attempts++
	if !known {
		a.unknownN++
		return
	}
	a.knownN++
	a.haveKnown = true
	if tokens > math.MaxInt64-a.known {
		a.overflow = true
		return
	}
	a.known += tokens
}

func (a tokenAcc) totals() TokenTotals {
	out := TokenTotals{
		UnknownUsageAttempts: a.unknownN,
		KnownUsageAttempts:   a.knownN,
		Attempts:             a.attempts,
		Overflow:             a.overflow,
	}
	if !a.overflow && (a.haveKnown || a.attempts == 0) {
		n := a.known
		out.KnownTokens = &n
	}
	return out
}

func tokensPerFrozen(tokens TokenTotals, frozen int) (*float64, string) {
	if frozen == 0 {
		return nil, "unavailable: no frozen nodes"
	}
	if tokens.Overflow || tokens.KnownTokens == nil {
		return nil, "unavailable: known token total overflowed or is missing"
	}
	v := float64(*tokens.KnownTokens) / float64(frozen)
	return &v, ""
}

type progressAcc struct {
	noProgress   int
	classified   int
	unclassified int
}

func (a *progressAcc) add(progress bool) {
	a.classified++
	if !progress {
		a.noProgress++
	}
}

func (a progressAcc) rate() Rate {
	r := Rate{Numerator: a.noProgress, Denominator: a.classified, Unknown: a.unclassified}
	if a.classified == 0 {
		r.Unavailable = "unavailable: no attempts with a stored loop.design_round"
		return r
	}
	v := float64(a.noProgress) / float64(a.classified)
	r.Value = &v
	return r
}

type reuseAcc struct {
	reused   int
	answered int
}

func (a *reuseAcc) add(other reuseAcc) {
	a.reused += other.reused
	a.answered += other.answered
}

func (a reuseAcc) rate(factsAvailable bool) Rate {
	r := Rate{Numerator: a.reused, Denominator: a.answered}
	if !factsAvailable {
		r.Unavailable = "unavailable: objective_facts table is missing"
		r.Numerator = 0
		r.Denominator = 0
		return r
	}
	if a.answered == 0 {
		r.Unavailable = "unavailable: no answered fact questions"
		return r
	}
	v := float64(a.reused) / float64(a.answered)
	r.Value = &v
	return r
}

func researchReuse(node model.DesignNode, facts []model.ObjectiveFact, factsAvailable bool) reuseAcc {
	var acc reuseAcc
	if !factsAvailable {
		return acc
	}
	for _, q := range node.OpenQuestions {
		if q.Type != model.OQFact || q.Status != model.OQAnswered {
			continue
		}
		acc.answered++
		if fact, ok := matchFact(q, facts); ok && fact.SourceNodeID != "" && fact.SourceNodeID != node.ID {
			acc.reused++
		}
	}
	return acc
}

func matchFact(q model.OpenQuestion, facts []model.ObjectiveFact) (model.ObjectiveFact, bool) {
	text := strings.TrimSpace(q.Text)
	for _, fact := range facts {
		if strings.TrimSpace(fact.QuestionText) == text {
			return fact, true
		}
	}
	return model.ObjectiveFact{}, false
}

type borrowAcc struct {
	borrowed   int
	classified int
	unknown    int
}

func (a *borrowAcc) add(state borrowState) {
	switch state {
	case borrowYes:
		a.classified++
		a.borrowed++
	case borrowNo:
		a.classified++
	default:
		a.unknown++
	}
}

func (a borrowAcc) rate() Rate {
	r := Rate{Numerator: a.borrowed, Denominator: a.classified, Unknown: a.unknown}
	if a.classified == 0 {
		r.Unavailable = "unavailable: no attempts with known requested and actual tiers"
		return r
	}
	v := float64(a.borrowed) / float64(a.classified)
	r.Value = &v
	return r
}

type borrowState int

const (
	borrowUnknown borrowState = iota
	borrowNo
	borrowYes
)

func classifyBorrow(card store.CardIndex, attempt model.Attempt) borrowState {
	requested := attempt.RouteReason.RequestedTier
	if requested == model.TierNone {
		requested = card.Tier
	}
	actual := attempt.RouteReason.ActualTier
	if actual == model.TierNone {
		actual = attempt.RouteReason.SelectedTier(attempt.Route)
	}
	if attempt.RouteReason.BorrowReason != "" {
		return borrowYes
	}
	if requested.Rank() == 0 || actual.Rank() == 0 {
		return borrowUnknown
	}
	if requested != actual {
		return borrowYes
	}
	return borrowNo
}
