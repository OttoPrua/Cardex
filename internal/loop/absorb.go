package loop

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// AbsorbResult reports what AbsorbPassed did to a stuck card.
type AbsorbResult struct {
	Card         string           `json:"card"`
	Attempt      string           `json:"attempt"`
	Status       model.CardStatus `json:"status"`
	Review       string           `json:"review,omitempty"`
	ReviewStatus model.CardStatus `json:"review_status,omitempty"`
}

// AbsorbPassed repairs a card left in running after its latest attempt passed
// and was already disposed (no later tick revisits a disposed attempt). It runs
// the normal review step: the card goes to reviewing and gets a review card, or
// reuses the open one. It never starts an executor or touches a live attempt.
func AbsorbPassed(ctx context.Context, db *store.Store, home, cardID string) (AbsorbResult, error) {
	card, err := db.GetCard(ctx, cardID)
	if err != nil {
		return AbsorbResult{}, err
	}
	cfg := LoadConfig(home)
	load := func(ctx context.Context) (*step, model.Card, model.Attempt, error) {
		s, err := loadSnap(ctx, db, card.Objective)
		if err != nil {
			return nil, model.Card{}, model.Attempt{}, err
		}
		st := &step{ctx: ctx, db: db, home: home, cfg: cfg, snap: s, now: clockFrom(ctx)}
		current, latest, err := st.absorbSubject(cardID)
		return st, current, latest, err
	}
	planned, current, latest, err := load(ctx)
	if err != nil {
		return AbsorbResult{}, err
	}
	var diffs map[string]preparedAttemptDiff
	covered := slices.ContainsFunc(planned.snap.cards, func(review model.Card) bool {
		return reviewCovers(planned.snap, review, cardID)
	})
	if !covered && effectiveReviewMode(planned.snap, current) == model.ReviewFull {
		// This attempt is already disposed, so the normal disposition scan
		// deliberately excludes it.
		diffs = probeAttemptDiffs(ctx, planned.snap, home, []model.Attempt{latest})
	}
	var res AbsorbResult
	err = db.WithWriteTx(ctx, func(ctx context.Context) error {
		st, freshCard, freshAttempt, err := load(ctx)
		if err != nil {
			return err
		}
		if freshAttempt.ID != latest.ID {
			return fmt.Errorf("card %s latest attempt changed from %s to %s", cardID, latest.ID, freshAttempt.ID)
		}
		st.diffs = diffs
		if err := st.ensureReview(freshCard, freshAttempt); err != nil {
			return err
		}
		if err := st.event("card:"+cardID, "card_absorbed", map[string]string{"card": cardID, "attempt": freshAttempt.ID}); err != nil {
			return err
		}
		saved, _ := st.snap.card(cardID)
		res = AbsorbResult{Card: cardID, Attempt: freshAttempt.ID, Status: saved.Status}
		for _, other := range st.snap.cards {
			if reviewCovers(st.snap, other, cardID) {
				res.Review, res.ReviewStatus = other.ID, other.Status
			}
		}
		return nil
	})
	if err != nil {
		return AbsorbResult{}, err
	}
	return res, nil
}

func (st *step) absorbSubject(cardID string) (model.Card, model.Attempt, error) {
	card, ok := st.snap.card(cardID)
	if !ok {
		return model.Card{}, model.Attempt{}, sql.ErrNoRows
	}
	if card.Status != model.CardRunning {
		return card, model.Attempt{}, fmt.Errorf("card %s is %s, not running", card.ID, card.Status)
	}
	attempts := st.snap.attempts[card.ID]
	var latest model.Attempt
	for _, a := range attempts {
		if latest.ID == "" || a.Index > latest.Index {
			latest = a
		}
	}
	if latest.ID == "" {
		return card, latest, fmt.Errorf("card %s has no attempts", card.ID)
	}
	if latest.Outcome != model.OutcomePassed {
		return card, latest, fmt.Errorf("latest attempt %s outcome is %q, not passed", latest.ID, latest.Outcome)
	}
	if !st.snap.disposed(latest.ID) {
		return card, latest, fmt.Errorf("latest attempt %s is not disposed yet; the next tick will handle it", latest.ID)
	}
	dec := Decide(card, latest.Outcome, latest.ErrorExcerpt, st.cfg.ReworkLimit, st.cfg.TransportRetries, st.budgetLeft(), historyBefore(attempts, latest))
	if dec.Action != ActionReview {
		return card, latest, fmt.Errorf("card %s kind %s does not go to review after a pass", card.ID, card.Kind)
	}
	return card, latest, nil
}
