package sched

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/OttoPrua/Cardex/internal/classify"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// classifierChannelID is the design §7.4 channel name.
// Channel has no classifier slot, so only an id of this exact value is passed through.
const classifierChannelID = "classifier"

// classifyBeforeRoute persists a tier before the first route when the card has none.
// A card that already has a tier is returned unchanged and Call is not used.
// The returned tier is the value route.Request.Classified should carry.
// An empty returned tier means the card tier was already set.
func (r *Runner) classifyBeforeRoute(ctx context.Context, db *store.Store, card model.Card) (model.Card, model.Tier, error) {
	if card.Tier.Valid() && card.Tier != model.TierNone {
		return card, "", nil
	}
	if card.StrictDeps {
		// The classifier's side attempt is not the strict card's admitted
		// host. Never make a paid call before that launch boundary.
		err := db.WithWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := observedStrictCard(ctx, db, card)
			if err != nil {
				return err
			}
			if !canDispatch(fresh) {
				return errStrictAdmissionChanged
			}
			tier := model.DefaultTier(fresh.Kind)
			if changed, err := db.SetUnassignedStrictTier(ctx, fresh.ID, tier); err != nil {
				return err
			} else if !changed {
				return errStrictAdmissionChanged
			}
			fresh.Tier = tier
			card = fresh
			return nil
		})
		if err != nil {
			return card, "", err
		}
		return card, card.Tier, nil
	}
	if card.StrictComparison() {
		// Do not send an explicit comparison's input to a side classifier.
		err := db.WithWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := observedCard(ctx, db, card)
			if err != nil {
				return err
			}
			if !canDispatch(fresh) {
				return errStrictAdmissionChanged
			}
			tier := model.DefaultTier(fresh.Kind)
			if changed, err := db.SetUnassignedTier(ctx, fresh.ID, fresh.Status, tier); err != nil {
				return err
			} else if !changed {
				return errStrictAdmissionChanged
			}
			fresh.Tier = tier
			card = fresh
			return nil
		})
		if err != nil {
			return card, "", err
		}
		return card, card.Tier, nil
	}
	policy, err := db.StrictAttemptPolicy(ctx, card.Objective)
	if err != nil {
		return card, "", err
	}
	if policy != nil {
		err := db.WithWriteTx(ctx, func(ctx context.Context) error {
			fresh, err := observedCard(ctx, db, card)
			if err != nil {
				return err
			}
			if !canDispatch(fresh) {
				return errStrictAdmissionChanged
			}
			currentPolicy, err := db.StrictAttemptPolicy(ctx, fresh.Objective)
			if err != nil {
				return err
			}
			if currentPolicy == nil {
				return errStrictAdmissionChanged
			}
			tier := model.DefaultTier(fresh.Kind)
			if changed, err := db.SetUnassignedTier(ctx, fresh.ID, fresh.Status, tier); err != nil {
				return err
			} else if !changed {
				return errStrictAdmissionChanged
			}
			fresh.Tier = tier
			card = fresh
			return nil
		})
		if err != nil {
			return card, "", err
		}
		return card, card.Tier, nil
	}
	before := card
	var call classify.Call
	if r != nil {
		call = r.Classify
	}
	channelID := classifierChannel(ctx, db)
	if r != nil && r.Classify != nil && strings.TrimSpace(channelID) == "" {
		if err := r.noteClassify(ctx, db, card.ID, "classifier channel unavailable"); err != nil {
			return card, "", err
		}
	}
	res, err := classify.Classify(withClassifyCard(ctx, card.ID), before, classify.Options{
		Channel: channelID,
		Call:    call,
	})
	if err != nil {
		return before, "", err
	}
	tier := res.Tier
	if !tier.Valid() || tier == model.TierNone {
		tier = model.DefaultTier(before.Kind)
	}
	err = db.WithWriteTx(ctx, func(ctx context.Context) error {
		fresh, err := observedCard(ctx, db, before)
		if err != nil {
			return err
		}
		if !canDispatch(fresh) {
			return errStrictAdmissionChanged
		}
		obj, err := db.GetObjective(ctx, fresh.Objective)
		if errors.Is(err, sql.ErrNoRows) {
			return errStrictAdmissionChanged
		}
		if err != nil {
			return err
		}
		if obj.Status != model.ObjectiveActive {
			return errStrictAdmissionChanged
		}
		currentPolicy, err := db.StrictAttemptPolicy(ctx, fresh.Objective)
		if err != nil {
			return err
		}
		if currentPolicy != nil {
			return errStrictAdmissionChanged
		}
		if changed, err := db.SetUnassignedTier(ctx, fresh.ID, fresh.Status, tier); err != nil {
			return err
		} else if !changed {
			return errStrictAdmissionChanged
		}
		fresh.Tier = tier
		card = fresh
		return nil
	})
	if err != nil {
		return before, "", err
	}
	return card, tier, nil
}

// classifierChannel reads the §7.4 channel by id.
// Fill passes only the backlog channel into routing, so the route list is not the config.
// A missing row leaves the channel empty and Classify uses the kind default.
func classifierChannel(ctx context.Context, db *store.Store) string {
	ch, err := db.GetChannel(ctx, classifierChannelID)
	if err != nil || ch.ID != classifierChannelID || ch.CompatibleRuntimeHeld() {
		return ""
	}
	return ch.ID
}
