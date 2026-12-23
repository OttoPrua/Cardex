package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const unchangedMergeRepairStopEvent = "unchanged_merge_repair_stop"

// UnchangedMergeRepairReason is the fixed prompt for a stopped repair tail.
func UnchangedMergeRepairReason(limit int) string {
	return fmt.Sprintf("rework_count would exceed %d (unchanged merge repair)", limit)
}

// IsUnchangedMergeRepairQuestion identifies only this rule's card decision.
func IsUnchangedMergeRepairQuestion(q model.Question) bool {
	if q.Kind != model.QuestionCustom || q.ScopeKind != "card" || q.Scope == "" ||
		len(q.Options) != 2 || q.Options[0] != "approve" || q.Options[1] != "reject" {
		return false
	}
	const prefix = "rework_count would exceed "
	const suffix = " (unchanged merge repair)"
	if !strings.HasPrefix(q.Text, prefix) || !strings.HasSuffix(q.Text, suffix) {
		return false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(q.Text, prefix), suffix))
	return err == nil && n > 0
}

func unchangedMergeRepairQuestionID(cardID string) string {
	return "q-unchanged-merge-repair-" + cardID
}

func canStopMergeRepairParent(status model.CardStatus) bool {
	switch status {
	case model.CardMergeQueued, model.CardReady, model.CardWaiting, model.CardNeedsInput:
		return true
	default:
		return false
	}
}

// EnsureMergeRepairFollow creates the fixed descendant only when absent and
// moves its parent out of the merge queue in the same transaction.
func (s *Store) EnsureMergeRepairFollow(ctx context.Context, follow model.Card) error {
	return s.ensureMergeRepairFollow(ctx, follow, false)
}

func (s *Store) ensureMergeRepairFollow(ctx context.Context, follow model.Card, allowNeedsInput bool) error {
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		if follow.ID == "" || len(follow.Deps) != 1 || follow.Deps[0] == "" {
			return errors.New("merge repair follow requires one parent")
		}
		parent, err := s.GetCard(ctx, follow.Deps[0])
		if err != nil {
			return err
		}
		eligible := parent.Status == model.CardMergeQueued || parent.Status == model.CardWaiting ||
			(allowNeedsInput && parent.Status == model.CardNeedsInput)
		_, err = s.GetCard(ctx, follow.ID)
		switch {
		case err == nil:
			// An existing descendant is historical state; never rewrite it.
		case errors.Is(err, sql.ErrNoRows):
			if !eligible {
				return nil
			}
			if err := s.CreateCard(ctx, &follow); err != nil && !isCardIDConflict(err) {
				return err
			}
		default:
			return err
		}
		if eligible {
			parent.Status = model.CardWaiting
			parent.WaitReason = string(follow.Kind) + " " + follow.ID
			if err := s.UpdateCard(ctx, &parent); err != nil {
				return err
			}
		}
		return nil
	})
}

func isCardIDConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: cards.id")
}

// StopUnchangedMergeRepair binds one card-scoped decision instead of creating
// the proposed descendant. The follow template is durable evidence for approve.
func (s *Store) StopUnchangedMergeRepair(ctx context.Context, follow model.Card, limit int) error {
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		if follow.ID == "" || len(follow.Deps) != 1 || follow.Deps[0] == "" {
			return errors.New("merge repair follow requires one parent")
		}
		parentID := follow.Deps[0]
		_, err := s.GetCard(ctx, follow.ID)
		if err == nil {
			return s.EnsureMergeRepairFollow(ctx, follow)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		parent, err := s.GetCard(ctx, parentID)
		if err != nil {
			return err
		}
		if !canStopMergeRepairParent(parent.Status) {
			return nil
		}
		reason := UnchangedMergeRepairReason(limit)
		questions, err := s.ListQuestions(ctx, parent.Objective)
		if err != nil {
			return err
		}
		var pending *model.Question
		var rejected *model.Question
		for i := range questions {
			q := questions[i]
			if q.Objective != parent.Objective || q.Scope != parentID || !IsUnchangedMergeRepairQuestion(q) || q.Text != reason {
				continue
			}
			switch q.Answer {
			case "":
				copy := q
				pending = &copy
			case "reject":
				copy := q
				rejected = &copy
			}
		}
		if pending == nil && rejected != nil {
			pending = rejected
		}
		if pending != nil {
			return s.keepMergeRepairStopped(ctx, parent, *pending)
		}
		q := model.Question{
			ID:        unchangedMergeRepairQuestionID(parentID),
			Objective: parent.Objective,
			Scope:     parentID,
			ScopeKind: "card",
			Kind:      model.QuestionCustom,
			Text:      reason,
			Options:   []string{"approve", "reject"},
		}
		if err := s.CreateQuestion(ctx, &q); err != nil {
			return err
		}
		data, err := json.Marshal(struct {
			Question string     `json:"question"`
			Follow   model.Card `json:"follow"`
		}{Question: q.ID, Follow: follow})
		if err != nil {
			return err
		}
		if err := s.AppendEvent(ctx, &model.Event{Entity: "card:" + parentID, Type: unchangedMergeRepairStopEvent, Data: data}); err != nil {
			return err
		}
		if err := s.keepMergeRepairStopped(ctx, parent, q); err != nil {
			return err
		}
		return s.NoteReworkLimit(ctx, parent, reason, q.ID)
	})
}

func (s *Store) keepMergeRepairStopped(ctx context.Context, card model.Card, q model.Question) error {
	if !canStopMergeRepairParent(card.Status) {
		return nil
	}
	card.Status = model.CardNeedsInput
	card.WaitReason = ""
	card.WaitQuestionID = q.ID
	return s.UpdateCard(ctx, &card)
}

// ResumeUnchangedMergeRepair applies an answered native question. The caller
// invokes it in the answer's writer transaction, so answer and resume commit
// together. Reject never creates or deletes a descendant.
func (s *Store) ResumeUnchangedMergeRepair(ctx context.Context, q model.Question) error {
	if !IsUnchangedMergeRepairQuestion(q) || (q.Answer != "approve" && q.Answer != "reject") {
		return nil
	}
	card, err := s.GetCard(ctx, q.Scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if card.Objective != q.Objective || (card.Kind != model.KindRepair && card.Kind != model.KindRebase) {
		return nil
	}
	if q.Answer == "reject" {
		if card.Status == model.CardNeedsInput && card.WaitQuestionID == q.ID {
			return nil
		}
		return s.keepMergeRepairStopped(ctx, card, q)
	}
	if card.Status != model.CardNeedsInput && card.Status != model.CardWaiting {
		return nil
	}
	if card.Status == model.CardNeedsInput && card.WaitQuestionID != q.ID {
		return nil
	}
	events, err := s.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		return err
	}
	var follow *model.Card
	for _, event := range events {
		if event.Type != unchangedMergeRepairStopEvent {
			continue
		}
		var data struct {
			Question string     `json:"question"`
			Follow   model.Card `json:"follow"`
		}
		if json.Unmarshal(event.Data, &data) == nil && data.Question == q.ID {
			copy := data.Follow
			follow = &copy
		}
	}
	prefix := "rp-"
	if card.Kind == model.KindRebase {
		prefix = "rb-"
	}
	if follow == nil || follow.ID != prefix+card.ID || len(follow.Deps) != 1 || follow.Deps[0] != card.ID {
		return errors.New("unchanged merge repair approval has no matching descendant template")
	}
	return s.ensureMergeRepairFollow(ctx, *follow, true)
}
