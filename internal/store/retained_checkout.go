package store

import (
	"context"
	"database/sql"
	"errors"
	"reflect"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

// AttemptCheckoutReceipt distinguishes an explicitly guarded retained retry
// from an ordinary attempt. Duplicate or ambiguous preparation cannot prove
// a checkout; having any retained-retry marker still requires the gate.
func (s *Store) AttemptCheckoutReceipt(ctx context.Context, a model.Attempt) (*model.RetainedCheckoutReceipt, bool, error) {
	events, err := s.ListEvents(ctx, "attempt:"+a.ID)
	if err != nil {
		return nil, false, err
	}
	var checkout *model.RetainedCheckoutReceipt
	count, guarded := 0, false
	for _, ev := range events {
		if ev.Type != model.EventAttemptPrepared {
			continue
		}
		count++
		p, err := model.DecodeAttemptPreparation(ev.Data)
		if err != nil || p.Checkout == nil {
			continue
		}
		guarded = guarded || p.Checkout.Retry
		if p.Revision != "" && ev.TS.Equal(a.StartedAt) {
			checkout = p.Checkout
		}
	}
	if count != 1 {
		checkout = nil
	}
	return checkout, guarded, nil
}

// GuardPreparedRetainedRetry verifies the local checkout close to the
// executor ownership boundary. A refusal parks only the pristine observed
// preparation, never manufacturing a new attempt, launch failure, or PID.
// A native claim calls it inside its existing writer. Only the scheduler may
// release a parked attempt, which must pass ordinary dispatch again.
func (s *Store) GuardPreparedRetainedRetry(ctx context.Context, observed model.Attempt, wake bool) (bool, error) {
	_, guarded, err := s.AttemptCheckoutReceipt(ctx, observed)
	if err != nil || !guarded {
		return !wake && err == nil, err
	}
	proceed := false
	err = s.WithWriteTx(ctx, func(tx context.Context) error {
		a, err := s.GetAttempt(tx, observed.ID)
		if err != nil || !reflect.DeepEqual(a, observed) || !pristineLocalPreparation(a) || a.StrictComparison() {
			return err
		}
		c, err := s.GetCard(tx, a.Card)
		if err != nil || c.StrictDeps || c.StrictComparison() || c.WaitQuestionID != "" {
			return err
		}
		waiting := c.Status == model.CardWaiting && c.WaitReason == model.PreparedRetainedCheckoutWait
		if wake != waiting || (!wake && (c.WaitReason != "" || (c.Status != model.CardRunning && c.Status != model.CardReady))) {
			return nil
		}
		other, err := s.hasOtherLocalAttemptOwner(tx, a)
		if err != nil || other {
			return err
		}
		owned, err := s.compatibleTypedAttemptOwner(tx, a.ID)
		if err != nil || owned {
			return err
		}
		receipt, guarded, err := s.AttemptCheckoutReceipt(tx, a)
		if err != nil || !guarded {
			return err
		}
		obj, err := s.GetObjective(tx, c.Objective)
		if err != nil || (obj.Status != model.ObjectiveActive && obj.Status != model.ObjectiveDoneCandidate) {
			return err // Respect an operator-paused/deleted objective.
		}
		project, err := s.GetProject(tx, obj.Project)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		verified := err == nil && receipt != nil && receipt.Branch == a.Branch && receipt.Tip == a.BaseCommit &&
			receipt.Detached == (c.Kind == model.KindReview) &&
			(workspace.Git{}).VerifyPreparedRetainedRetry(tx, project.RepoPath, a.Worktree, *receipt)
		if err := tx.Err(); err != nil {
			return err
		}
		if verified {
			if wake {
				c.Status, c.WaitReason = model.CardReady, ""
				if err := s.UpdateCard(tx, &c); err != nil {
					return err
				}
			}
			proceed = true
		} else if !waiting {
			c.Status, c.WaitReason = model.CardWaiting, model.PreparedRetainedCheckoutWait
			return s.UpdateCard(tx, &c)
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return err == nil && proceed, err
}

// IsProvisionalRetainedPreparation identifies the exact unstarted attempt
// awaiting checkout repair, a live file owner, or ordinary admission.
// This changes only capacity accounting; it does not authorize recovery or
// release any file claim or execution ownership.
func (s *Store) IsProvisionalRetainedPreparation(ctx context.Context, observedCard model.Card, observed model.Attempt) (bool, error) {
	parked := false
	err := s.WithTx(ctx, func(tx context.Context) error {
		a, err := s.GetAttempt(tx, observed.ID)
		if err != nil || !reflect.DeepEqual(a, observed) || !pristineLocalPreparation(a) || a.StrictComparison() {
			return err
		}
		c, err := s.GetCard(tx, a.Card)
		if err != nil || !reflect.DeepEqual(c, observedCard) || c.WaitQuestionID != "" || c.StrictDeps || c.StrictComparison() {
			return err
		}
		if (c.Status != model.CardWaiting || c.WaitReason != model.PreparedRetainedCheckoutWait) &&
			(c.Status != model.CardReady || c.WaitReason != "") && !c.GeneratedFileClaimWait() {
			return nil
		}
		other, err := s.hasOtherLocalAttemptOwner(tx, a)
		if err != nil || other {
			return err
		}
		owned, err := s.compatibleTypedAttemptOwner(tx, a.ID)
		if err != nil || owned {
			return err
		}
		receipt, guarded, err := s.AttemptCheckoutReceipt(tx, a)
		parked = err == nil && guarded && receipt != nil && receipt.Branch == a.Branch && receipt.Tip == a.BaseCommit &&
			receipt.Detached == (c.Kind == model.KindReview)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return parked && err == nil, err
}
