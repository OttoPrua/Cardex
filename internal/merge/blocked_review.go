package merge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	blockedReviewRereviewEvent = "blocked_review_rereview"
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

// RecoverBlockedReview opens a new review when restored base and head match
// the current candidate. It never rewrites a blocked verdict to pass, never
// answers the blocked question, and never reuses a recorded base or head that
// does not match the current candidate. The switch defaults off; an empty
// config writes nothing.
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
	recordedBase, recordedHead, bound := recordedReviewCoordinate(verdict)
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

func (q *Service) openRereview(ctx context.Context, card *model.Card, verdict mergeVerdictReceipt, base, head string) (string, error) {
	var opened string
	err := q.DB.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := q.DB.GetCard(ctx, card.ID)
		if err != nil {
			return err
		}
		events, err := q.DB.ListEvents(ctx, "card:"+fresh.ID)
		if err != nil {
			return err
		}
		reviewID, create, ok, err := q.liveRereview(ctx, fresh.ID, head, events)
		if err != nil || !ok {
			return err
		}
		existing, err := q.DB.GetCard(ctx, reviewID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			create = true
		case err != nil:
			return err
		case reviewTerminal(existing.Status):
			// A finished review with this id cannot advance the parent.
			// Leave the parent where it is instead of parking it on reviewing.
			return nil
		default:
			create = false
		}
		if create {
			tier := fresh.Tier
			if prior, perr := q.DB.GetCard(ctx, strings.TrimSpace(verdict.ReviewCardID)); perr == nil && prior.Tier != "" {
				tier = prior.Tier
			}
			review := model.Card{
				ID:        reviewID,
				Objective: fresh.Objective,
				Node:      fresh.Node,
				Kind:      model.KindReview,
				Title:     "重新复核 " + fresh.Title,
				Body:      "这是补齐冻结差异后的新复核。先前 blocked 结论保持不变，不能写成 pass。只核对当前候选，不沿用与当前候选不一致的旧复核范围。\n",
				Tier:      tier,
				Status:    model.CardReady,
				Deps:      []string{fresh.ID},
				Review:    fresh.Review,
			}
			if err := q.DB.CreateCard(ctx, &review); err != nil {
				return err
			}
		}
		if fresh.Status == model.CardNeedsInput || fresh.Status == model.CardMergeQueued || fresh.Status == model.CardReady {
			fresh.Status = model.CardReviewing
			fresh.WaitReason = ""
			if err := q.DB.UpdateCard(ctx, &fresh); err != nil {
				return err
			}
		}
		opened = reviewID
		if rereviewRecorded(events, reviewID, head) {
			return nil
		}
		return appendEvent(ctx, q.DB, fresh.ID, blockedReviewRereviewEvent, map[string]any{
			"card":          fresh.ID,
			"review":        reviewID,
			"base":          base,
			"head":          head,
			"prior_verdict": "blocked",
		})
	})
	return opened, err
}

// liveRereview reuses the open review for this candidate, or allocates the
// next round. A finished review is never reused: the same id must not be
// what moves the parent back to reviewing.
func (q *Service) liveRereview(ctx context.Context, cardID, head string, events []model.Event) (id string, create, ok bool, err error) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != blockedReviewRereviewEvent {
			continue
		}
		var body struct {
			Review string `json:"review"`
			Head   string `json:"head"`
		}
		if json.Unmarshal(events[i].Data, &body) != nil || strings.TrimSpace(body.Review) == "" || body.Head != head {
			continue
		}
		existing, getErr := q.DB.GetCard(ctx, body.Review)
		if errors.Is(getErr, sql.ErrNoRows) {
			break
		}
		if getErr != nil {
			return "", false, false, getErr
		}
		if !reviewTerminal(existing.Status) {
			return existing.ID, false, true, nil
		}
		break
	}
	for seq := 1; seq < 10000; seq++ {
		id = blockedRereviewID(cardID, seq)
		_, getErr := q.DB.GetCard(ctx, id)
		if errors.Is(getErr, sql.ErrNoRows) {
			return id, true, true, nil
		}
		if getErr != nil {
			return "", false, false, getErr
		}
	}
	return "", false, false, fmt.Errorf("merge: no free rereview id for %s", cardID)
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

func latestReviewVerdict(events []model.Event) (mergeVerdictReceipt, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == model.EventBatchReviewDeferred {
			return mergeVerdictReceipt{}, false
		}
		if events[i].Type != "review_verdict" {
			continue
		}
		var receipt mergeVerdictReceipt
		if json.Unmarshal(events[i].Data, &receipt) != nil || strings.TrimSpace(receipt.Verdict) == "" {
			continue
		}
		return receipt, true
	}
	return mergeVerdictReceipt{}, false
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

func rereviewRecorded(events []model.Event, reviewID, head string) bool {
	for _, event := range events {
		if event.Type != blockedReviewRereviewEvent {
			continue
		}
		var body struct {
			Review string `json:"review"`
			Head   string `json:"head"`
		}
		if json.Unmarshal(event.Data, &body) == nil && body.Review == reviewID && body.Head == head {
			return true
		}
	}
	return false
}

func blockedRereviewID(cardID string, seq int) string {
	return fmt.Sprintf("rv-rereview-%s-%d", cardID, seq)
}

func reviewTerminal(status model.CardStatus) bool {
	switch status {
	case model.CardDone, model.CardMerged, model.CardFailed, model.CardCanceled:
		return true
	default:
		return false
	}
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
