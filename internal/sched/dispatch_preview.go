package sched

import (
	"context"
	"fmt"

	"github.com/OttoPrua/Cardex/internal/claims"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

type DispatchPreview struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Channel string `json:"channel,omitempty"`
}

// PreviewDispatch estimates the first wave of new, non-review cards.
// Existing running work counts as occupied; queued work is not simulated.
func (r *Runner) PreviewDispatch(ctx context.Context, db *store.Store, objective string, batch []model.Card) (map[string]DispatchPreview, error) {
	obj, err := db.GetObjective(ctx, objective)
	if err != nil {
		return nil, err
	}
	cards, err := db.ListCards(ctx, "")
	if err != nil {
		return nil, err
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		return nil, err
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		return nil, err
	}
	quotas, err := r.quotaView(ctx, db, channels)
	if err != nil {
		return nil, err
	}
	// Keep projected first-wave reservations local to this preview.
	preview := &Runner{Home: r.Home, Now: r.Now}
	if err := preview.ensureBalanceOccupancy(ctx, db, channels, attempts); err != nil {
		return nil, err
	}
	byID := make(map[string]model.Card, len(cards)+len(batch))
	var occupants []model.Card
	for _, c := range cards {
		byID[c.ID] = c
		if c.Status == model.CardRunning || c.Status == model.CardHarvesting {
			occupants = append(occupants, c)
		}
	}
	occupants, err = occupySameRepo(ctx, db, obj, occupants)
	if err != nil {
		return nil, err
	}
	inUse := make(map[string]int)
	for _, a := range attempts {
		if attemptOccupies(a) && !(byID[a.Card].StrictDeps && a.PID == 0) {
			inUse[a.Route.Channel]++
		}
	}
	ordered := append([]model.Card(nil), batch...)
	sortCards(ordered, nil)
	for _, c := range batch {
		byID[c.ID] = c
	}
	result := make(map[string]DispatchPreview, len(batch))
	for _, c := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c.Kind == model.KindReview {
			result[c.ID] = DispatchPreview{Status: "not_estimated", Reason: "review", Detail: "review cards are outside the dispatch estimate"}
			continue
		}
		forecast := previewCardGate(c, obj, byID, occupants)
		if forecast.Status == "" && len(route.ExplicitCompatibleHold(routingRequest(c, obj, channels, nil))) != 0 {
			forecast = queuedPreview("channel", model.CompatibleRuntimeHold)
		}
		if forecast.Status == "" {
			probe, goal, available, _, err := releaseUnusablePin(ctx, r.now(), c, obj, channels, quotas)
			if err != nil {
				return nil, err
			}
			req, err := r.launchPolicy(ctx, db, launchRequest(probe, goal, available, pos, inUse, quotas, "", r.now()))
			if err != nil {
				return nil, err
			}
			req.SubscriptionPolicy, _, err = r.strictBudgetBalanceBypass(ctx, db, c, preview.poolPolicy(ctx, channels))
			if err != nil {
				return nil, err
			}
			chosen, reason, err := route.Select(ctx, req)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				forecast = queuedPreview("channel", "no eligible channel with free capacity")
			} else {
				forecast = DispatchPreview{Status: "parallel", Channel: chosen.Channel}
				inUse[chosen.Channel]++
				preview.noteBalanceLaunch(req.SubscriptionPolicy, c, chosen, reason, channels)
				if len(c.Claims) != 0 {
					occupants = append(occupants, c)
				}
			}
		}
		result[c.ID] = forecast
	}
	return result, nil
}

func previewCardGate(c model.Card, obj model.Objective, byID map[string]model.Card, occupants []model.Card) DispatchPreview {
	for _, id := range c.ExecutionDependencyIDs() {
		if reason := c.DependencyBlocker(id, byID[id]); reason != "" {
			return queuedPreview("dep", reason)
		}
	}
	if obj.Status != model.ObjectiveActive && obj.Status != model.ObjectiveDoneCandidate {
		return queuedPreview("objective", fmt.Sprintf("objective is %s", obj.Status))
	}
	if c.Kind == model.KindBacklog {
		return queuedPreview("channel", "backlog waits for an eligible fill channel")
	}
	if len(c.Claims) != 0 {
		for _, other := range occupants {
			conflicts, _ := claims.Conflicts([]model.Card{other, c}, nil)
			if reason := conflictReason(conflicts, c.ID); reason != "" {
				return queuedPreview("claim_overlap", reason)
			}
		}
	}
	return DispatchPreview{}
}

func queuedPreview(reason, detail string) DispatchPreview {
	return DispatchPreview{Status: "queued", Reason: reason, Detail: detail}
}
