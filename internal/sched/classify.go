package sched

import (
	"context"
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
		card.Tier = model.DefaultTier(card.Kind)
		return card, card.Tier, db.UpdateCard(ctx, &card)
	}
	var call classify.Call
	var deferred error
	if r != nil && r.Classify != nil {
		call = func(ctx context.Context, channel, prompt string) (string, error) {
			out, err := r.Classify(ctx, channel, prompt)
			if isCursorRouteWait(err) {
				deferred = err
			}
			return out, err
		}
	}
	channelID := classifierChannel(ctx, db)
	if r != nil && r.Classify != nil && strings.TrimSpace(channelID) == "" {
		if err := r.noteClassify(ctx, db, card.ID, "classifier channel unavailable"); err != nil {
			return card, "", err
		}
	}
	res, err := classify.Classify(withClassifyCard(ctx, card.ID), card, classify.Options{
		Channel: channelID,
		Call:    call,
	})
	if err != nil {
		return card, "", err
	}
	if deferred != nil {
		// Generic classifier failures still fall back to the kind default.
		// A known quota wait must not persist a new tier or launch the card.
		return card, "", deferred
	}
	tier := res.Tier
	if !tier.Valid() || tier == model.TierNone {
		tier = model.DefaultTier(card.Kind)
	}
	card.Tier = tier
	if err := db.UpdateCard(ctx, &card); err != nil {
		return card, "", err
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
