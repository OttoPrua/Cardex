package sched

import (
	"context"
	"errors"
	"reflect"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func holdStrictBudgetCard(ctx context.Context, db *store.Store, observed model.Card, rt model.Route) error {
	return db.WithWriteTx(ctx, func(tx context.Context) error {
		c, err := db.GetCard(tx, observed.ID)
		if err != nil || !reflect.DeepEqual(c, observed) || !canDispatch(c) {
			return err
		}
		if _, err := db.StrictBudgetAdmission(tx, c, rt); err != nil {
			if errors.Is(err, store.ErrStrictBudgetReserved) {
				return nil
			}
			if !errors.Is(err, store.ErrStrictBudgetBlocked) {
				return err
			}
			c.Status, c.WaitReason = model.CardNeedsInput, err.Error()
			return db.UpdateCard(tx, &c)
		}
		return nil
	})
}

// Refuse explicit unsupported routes before classification or workspace work.
// An unpinned card still uses existing route selection if a synthetic option
// exists; this guard does not change subscriptions or provider preference.
func earlyStrictBudgetRoute(ctx context.Context, db *store.Store, c model.Card, obj model.Objective) (model.Route, bool, error) {
	policy, err := db.StrictAttemptPolicy(ctx, c.Objective)
	if err != nil || policy == nil {
		return model.Route{}, false, err
	}
	selected := c.Channel
	if selected == "" {
		selected = obj.Channel
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return model.Route{}, false, err
	}
	for _, ch := range channels {
		if (selected == "" || selected == ch.ID) && model.StrictBudgetSyntheticRoute(c, ch) {
			return model.Route{}, false, nil
		}
	}
	return model.Route{Channel: selected}, true, nil
}
