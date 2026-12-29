package merge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	blockedReviewScopeRejected = "blocked_review_scope_rejected"
	blockedReviewHeldEvent     = "blocked_review_held"
)

// BlockedRecoveryRequest asks for a new review after frozen-diff evidence is
// restored. Approved, TemporaryRebaseClean, and PartialTestsPassed are
// recorded signals only: none of them turns a blocked verdict into pass.
type BlockedRecoveryRequest struct {
	Base                 string
	Head                 string
	Approved             bool
	TemporaryRebaseClean bool
	PartialTestsPassed   bool
}

// BlockedRecoveryResult is the recovery outcome. ReviewID is set only when a
// new review was opened. The blocked verdict itself is left in place.
type BlockedRecoveryResult struct {
	ReviewID      string
	Missing       string
	ScopeRejected bool
}

// RecoverBlockedReview answers a typed blocked decision only after restored
// evidence matches. The switch defaults off. Legacy unbound questions cannot
// authorize a new review, and approval alone never changes a verdict.
func (q *Service) RecoverBlockedReview(ctx context.Context, cardID string, req BlockedRecoveryRequest) (BlockedRecoveryResult, error) {
	if q == nil || q.DB == nil || !loop.LoadConfig(q.DB.Home()).BlockedReviewRecovery {
		return BlockedRecoveryResult{}, nil
	}
	// Approve, a clean temporary rebase, and a partial test pass never
	// promote blocked to pass. Restored evidence below is the only way
	// to open a new review.
	_ = req.Approved || req.TemporaryRebaseClean || req.PartialTestsPassed
	card, err := q.DB.GetCard(ctx, cardID)
	if err != nil {
		return BlockedRecoveryResult{}, err
	}
	events, err := q.DB.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return BlockedRecoveryResult{}, err
	}
	verdict, ok := latestReviewVerdict(events)
	if !ok || strings.TrimSpace(verdict.Verdict) != "blocked" {
		return BlockedRecoveryResult{}, nil
	}
	repo, err := q.cardRepo(ctx, &card)
	if err != nil {
		return BlockedRecoveryResult{}, err
	}
	_, candidateHead, err := q.candidateCoordinate(ctx, card.ID)
	if err != nil {
		return BlockedRecoveryResult{}, err
	}
	missing := restoredFrozenGap(ctx, repo, req.Base, req.Head, candidateHead)
	if missing != "" {
		result := BlockedRecoveryResult{Missing: missing}
		if strings.TrimSpace(req.Base) == "" && strings.TrimSpace(req.Head) == "" {
			return result, nil
		}
		result.ScopeRejected = true
		err := q.appendCardEvent(ctx, card.ID, blockedReviewScopeRejected, map[string]any{
			"card":           card.ID,
			"missing":        missing,
			"recorded_base":  strings.TrimSpace(req.Base),
			"recorded_head":  strings.TrimSpace(req.Head),
			"candidate_head": candidateHead,
			"prior_verdict":  "blocked",
		})
		return result, err
	}
	reviewID, err := q.openRereview(ctx, &card, verdict, strings.TrimSpace(req.Base), candidateHead)
	if err != nil {
		return BlockedRecoveryResult{}, err
	}
	return BlockedRecoveryResult{ReviewID: reviewID}, nil
}

// holdBlockedReview stops a merge that would treat a blocked verdict as pass,
// and stops a rebase or repair merge whose recorded review base or head does
// not match the current candidate. Other cards keep the existing merge path.
func (q *Service) holdBlockedReview(ctx context.Context, card *model.Card) (bool, error) {
	if card == nil {
		return false, nil
	}
	events, err := q.DB.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return false, err
	}
	verdict, ok := latestReviewVerdict(events)
	if !ok {
		return false, nil
	}
	if strings.TrimSpace(verdict.Verdict) == "blocked" {
		return true, q.keepBlocked(ctx, card)
	}
	if card.Kind != model.KindRepair && card.Kind != model.KindRebase {
		return false, nil
	}
	if strings.TrimSpace(verdict.Verdict) != "pass" {
		return false, nil
	}
	candidateBase, candidateHead, err := q.candidateCoordinate(ctx, card.ID)
	if err != nil {
		return false, err
	}
	recordedBase, recordedHead, bound := recordedReviewCoordinate(verdict.mergeVerdictReceipt)
	// An unknown or absent coordinate is not a recorded scope. A pass that
	// never bound a base and head keeps the existing merge path.
	if !bound {
		return false, nil
	}
	missing := scopeMismatch(recordedBase, recordedHead, candidateBase, candidateHead)
	if missing == "" {
		return false, nil
	}
	return true, q.rejectReusedScope(ctx, card, missing, recordedBase, recordedHead, candidateBase, candidateHead)
}

func (q *Service) keepBlocked(ctx context.Context, card *model.Card) error {
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status != model.CardMergeQueued {
			return nil
		}
		questionID, err := unansweredCardQuestion(ctx, q.DB, fresh)
		if err != nil {
			return err
		}
		fresh.Status = model.CardNeedsInput
		fresh.WaitReason = "review blocked"
		fresh.WaitQuestionID = questionID
		if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
		return appendEvent(ctx, q.DB, fresh.ID, blockedReviewHeldEvent, map[string]any{
			"card":          fresh.ID,
			"verdict":       "blocked",
			"prior_verdict": "blocked",
		})
	})
}

func (q *Service) rejectReusedScope(ctx context.Context, card *model.Card, missing, recordedBase, recordedHead, candidateBase, candidateHead string) error {
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		if fresh.Status != model.CardMergeQueued {
			return nil
		}
		questionID, err := unansweredCardQuestion(ctx, q.DB, fresh)
		if err != nil {
			return err
		}
		fresh.Status = model.CardNeedsInput
		fresh.WaitReason = "review scope does not match the current candidate"
		fresh.WaitQuestionID = questionID
		if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
		return appendEvent(ctx, q.DB, fresh.ID, blockedReviewScopeRejected, map[string]any{
			"card":           fresh.ID,
			"missing":        missing,
			"recorded_base":  recordedBase,
			"recorded_head":  recordedHead,
			"candidate_base": candidateBase,
			"candidate_head": candidateHead,
			"reused_scope":   false,
			"prior_verdict":  "pass",
		})
	})
}

// Use the same transaction and receipt for CLI and evidence recovery. The
// verdict's question ID also identifies an already-open round after the
// parent has cleared its wait, including repeated blocks of the same SHA.
func (q *Service) openRereview(ctx context.Context, card *model.Card, verdict reviewVerdictWithQuestion, base, head string) (string, error) {
	var id string
	err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		events, err := q.DB.ListEntityEvents(ctx, "question:"+verdict.QuestionID, model.EventReviewBlockedDecision)
		if err != nil {
			return err
		}
		var binding model.ReviewBlockedDecision
		if verdict.QuestionID == "" || len(events) != 1 || json.Unmarshal(events[0].Data, &binding) != nil ||
			binding.ParentCardID != card.ID || binding.ReviewCardID != verdict.ReviewCardID || binding.ReviewAttemptID != verdict.ReviewAttemptID ||
			binding.CandidateBase != base || binding.CandidateHead != head {
			return errors.New("merge: restored evidence does not match a bound review decision")
		}
		_, id, err = question.AnswerReviewBlocked(ctx, question.New(q.DB, nil), verdict.QuestionID, "rereview", question.ManualRoute{}, "", nil)
		return err
	})
	return id, err
}

func (q *Service) cardRepo(ctx context.Context, card *model.Card) (string, error) {
	obj, err := q.DB.GetObjective(ctx, card.Objective)
	if err != nil {
		return "", err
	}
	project, err := q.DB.GetProject(ctx, obj.Project)
	if err != nil {
		return "", err
	}
	return project.RepoPath, nil
}

func (q *Service) candidateCoordinate(ctx context.Context, cardID string) (string, string, error) {
	attempts, err := q.DB.ListAttempts(ctx, cardID)
	if err != nil {
		return "", "", err
	}
	var best *model.Attempt
	for i := range attempts {
		attempt := &attempts[i]
		if best == nil || attempt.Index > best.Index || (attempt.Index == best.Index && attempt.ID > best.ID) {
			best = attempt
		}
	}
	if best == nil {
		return "", "", nil
	}
	return strings.TrimSpace(best.BaseCommit), strings.TrimSpace(best.HeadCommit), nil
}

func (q *Service) appendCardEvent(ctx context.Context, cardID, eventType string, payload map[string]any) error {
	return q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		return appendEvent(ctx, q.DB, cardID, eventType, payload)
	})
}

type reviewVerdictWithQuestion struct {
	mergeVerdictReceipt
	QuestionID string `json:"question_id"`
}

func latestReviewVerdict(events []model.Event) (reviewVerdictWithQuestion, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == model.EventBatchReviewDeferred {
			return reviewVerdictWithQuestion{}, false
		}
		if events[i].Type != "review_verdict" {
			continue
		}
		var receipt reviewVerdictWithQuestion
		if json.Unmarshal(events[i].Data, &receipt) != nil || strings.TrimSpace(receipt.Verdict) == "" {
			continue
		}
		return receipt, true
	}
	return reviewVerdictWithQuestion{}, false
}

func recordedReviewCoordinate(receipt mergeVerdictReceipt) (string, string, bool) {
	if receipt.VerdictCoordinate == nil || receipt.VerdictCoordinate.Status != harvest.VerdictBound {
		return "", "", false
	}
	return strings.TrimSpace(receipt.VerdictCoordinate.Base), strings.TrimSpace(receipt.VerdictCoordinate.Head), true
}

func scopeMismatch(recordedBase, recordedHead, candidateBase, candidateHead string) string {
	if candidateHead == "" {
		return loop.FrozenDiffCandidateHeadEmpty
	}
	if recordedHead == "" || recordedHead != candidateHead {
		return loop.FrozenDiffCandidateHeadMismatch
	}
	if recordedBase == "" || recordedBase != candidateBase {
		return loop.FrozenDiffRecordedBaseMismatch
	}
	return ""
}

func restoredFrozenGap(ctx context.Context, repo, restoredBase, restoredHead, candidateHead string) string {
	if strings.TrimSpace(candidateHead) == "" {
		return loop.FrozenDiffCandidateHeadEmpty
	}
	if strings.TrimSpace(restoredHead) == "" || strings.TrimSpace(restoredHead) != candidateHead {
		return loop.FrozenDiffCandidateHeadMismatch
	}
	restoredBase = strings.TrimSpace(restoredBase)
	if restoredBase == "" || !harvest.IsCommitID(restoredBase) {
		return loop.FrozenDiffRecordedBaseEmpty
	}
	if !gitAncestor(ctx, repo, restoredBase, candidateHead) {
		return loop.FrozenDiffRecordedBaseNotAncestor
	}
	return ""
}

func gitAncestor(ctx context.Context, repo, old, next string) bool {
	if !harvest.IsCommitID(old) || !harvest.IsCommitID(next) {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	_, err := gitOut(ctx, repo, "merge-base", "--is-ancestor", old, next)
	return err == nil && ctx.Err() == nil
}

func unansweredCardQuestion(ctx context.Context, db *store.Store, card model.Card) (string, error) {
	questions, err := db.ListQuestions(ctx, card.Objective)
	if err != nil {
		return "", err
	}
	for _, question := range questions {
		if question.Scope == card.ID && question.ScopeKind == "card" && strings.TrimSpace(question.Answer) == "" {
			return question.ID, nil
		}
	}
	return "", nil
}

func appendEvent(ctx context.Context, db *store.Store, cardID, eventType string, payload map[string]any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "card:" + cardID,
		Type:   eventType,
		TS:     time.Now().UTC(),
		Data:   body,
	})
}
