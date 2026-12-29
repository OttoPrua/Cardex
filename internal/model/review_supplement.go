package model

import "time"

const EventReviewSupplement = "review_supplement"

// ReviewSupplement holds unverified pointers for one candidate on a parent card.
type ReviewSupplement struct {
	CandidateHead   string    `json:"candidate_head"`
	SourceAttemptID string    `json:"source_attempt_id,omitempty"`
	Note            string    `json:"note,omitempty"`
	EvidencePaths   []string  `json:"evidence_paths,omitempty"`
	AddedBy         string    `json:"added_by,omitempty"`
	At              time.Time `json:"at"`
}
