package model

const (
	EventBatchReviewDeferred = "batch_review_deferred"
	EventBatchReviewBind     = "batch_review_bind"
	EventBatchReviewVerdict  = "batch_review_verdict"
)

// BatchReviewBind fixes the range at dispatch, even if integration advances
// while a manually requested review is still running.
type BatchReviewBind struct {
	Objective      string   `json:"objective"`
	Ref            string   `json:"ref"`
	BatchBase      string   `json:"batch_base"`
	BatchHead      string   `json:"batch_head"`
	Members        []string `json:"members"`
	AuthorFamilies []string `json:"author_families"`
	ReviewCard     string   `json:"review_card"`
}

func (b BatchReviewBind) Matches(card Card) bool {
	return card.Kind == KindReview && len(card.Deps) == 0 && b.ReviewCard == card.ID &&
		b.Objective == card.Objective && b.BatchHead == card.Base && b.BatchBase != b.BatchHead &&
		ExactComparisonOID(b.BatchBase) && ExactComparisonOID(b.BatchHead)
}
