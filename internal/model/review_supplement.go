package model

import (
	"fmt"
	"strings"
	"time"
)

const (
	EventReviewSupplement      = "review_supplement"
	EventReviewBlockedDecision = "review_blocked_decision"
	EventBlockedReviewRereview = "blocked_review_rereview"
)

// ReviewBlockedDecision binds a question to the reviewed candidate and verdict.
type ReviewBlockedDecision struct {
	ParentCardID    string `json:"parent_card_id"`
	SourceAttemptID string `json:"source_attempt_id"`
	CandidateBase   string `json:"candidate_base"`
	CandidateHead   string `json:"candidate_head"`
	ReviewCardID    string `json:"review_card_id"`
	ReviewAttemptID string `json:"review_attempt_id"`
}

// RetainReviewFloor resolves the prior review's minimum tier and held route.
func (c *Card) RetainReviewFloor(attempt Attempt) {
	if d := attempt.RouteReason.Dispatch; d != nil && d.Tier.Rank() > c.Tier.Rank() {
		c.Tier = d.Tier
	}
	if floor, channel, name, held, err := ParseReviewHold(c.Body); held && err == nil {
		if floor.Rank() > c.Tier.Rank() {
			c.Tier = floor
		}
		if channel != "" || name != "" {
			c.Channel, c.Model = channel, name
		}
	}
	if actual := attempt.RouteReason.SelectedTier(attempt.Route); actual.Rank() > c.Tier.Rank() {
		c.Tier = actual
	}
	if c.Tier == TierNone {
		c.Tier = DefaultTier(KindReview)
	}
}

// NewReviewChild takes a resolved review mode. A retained reviewer carries
// the same tier floor and optional pin for both rework and blocked reviews.
func NewReviewChild(parent Card, mode string, tier Tier, body string, hold *Card) Card {
	title := "review " + parent.Title
	if mode == string(ReviewCheck) {
		title = "check " + parent.Title
	}
	child := Card{
		Objective: parent.Objective, Node: parent.Node, Kind: KindReview,
		Title: title, Body: body, Tier: tier, Status: CardReady,
		Deps: []string{parent.ID}, AuthorFamily: parent.AuthorFamily, Review: mode,
	}
	if hold != nil {
		child.Channel, child.Model = strings.TrimSpace(hold.Channel), strings.TrimSpace(hold.Model)
		wire, _ := TranslateLegacyTier(tier)
		child.Body = fmt.Sprintf("%s\n%s\ntier=%s\n", strings.TrimRight(body, "\n"), ReviewHoldMarker, wire)
		if child.Channel != "" {
			child.Body += "channel=" + child.Channel + "\n"
		}
		if child.Model != "" {
			child.Body += "model=" + child.Model + "\n"
		}
	}
	return child
}

// ReviewSupplement holds unverified pointers for one candidate on a parent card.
type ReviewSupplement struct {
	CandidateHead   string    `json:"candidate_head"`
	SourceAttemptID string    `json:"source_attempt_id,omitempty"`
	Note            string    `json:"note,omitempty"`
	EvidencePaths   []string  `json:"evidence_paths,omitempty"`
	AddedBy         string    `json:"added_by,omitempty"`
	At              time.Time `json:"at"`
}
