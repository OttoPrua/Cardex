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

// PreviewDispatch estimates the first wave for a validated batch against
// stored state. It neither classifies cards remotely nor reserves capacity.
func (r *Runner) PreviewDispatch(ctx context.Context, db *store.Store, objective string, batch []model.Card) (map[string]DispatchPreview, error) {
	objectives, err := db.ListObjectives(ctx, "")
	if err != nil {
		return nil, err
	}
	objByID := make(map[string]model.Objective, len(objectives))
	for _, obj := range objectives {
		objByID[obj.ID] = obj
	}
	if _, ok := objByID[objective]; !ok {
		return nil, fmt.Errorf("objective %s not found", objective)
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
	byID := make(map[string]model.Card, len(cards)+len(batch))
	var occupants []model.Card
	ordered := append([]model.Card(nil), batch...)
	for _, c := range cards {
		byID[c.ID] = c
		if c.Status == model.CardRunning || c.Status == model.CardHarvesting {
			occupants = append(occupants, c)
		}
		if (c.Status == model.CardReady || claimWait(c)) && c.Kind != model.KindBacklog {
			ordered = append(ordered, c)
		}
	}
	inUse := make(map[string]int)
	for _, a := range attempts {
		if attemptOccupies(a) && !(byID[a.Card].StrictDeps && a.PID == 0) {
			inUse[a.Route.Channel]++
		}
	}
	sortCards(ordered, objByID)
	imported := make(map[string]bool, len(batch))
	for _, c := range batch {
		byID[c.ID] = c
		imported[c.ID] = true
	}
	result := make(map[string]DispatchPreview, len(batch))
	for _, c := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		obj, ok := objByID[c.Objective]
		if !ok {
			continue
		}
		sameRepo, err := occupySameRepo(ctx, db, obj, occupants)
		if err != nil {
			return nil, err
		}
		forecast := previewCardGate(c, obj, byID, sameRepo)
		if forecast.Status == "" && len(route.ExplicitCompatibleHold(routingRequest(c, obj, channels, nil))) != 0 {
			forecast = queuedPreview("channel", model.CompatibleRuntimeHold)
		}
		if forecast.Status == "" {
			probe, goal, available, _, err := releaseUnusablePin(ctx, r.now(), c, obj, channels, quotas)
			if err != nil {
				return nil, err
			}
			req := launchRequest(probe, goal, available, pos, inUse, quotas, "", r.now())
			chosen, _, err := route.Select(ctx, req)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				forecast = queuedPreview("channel", "no eligible channel with free capacity")
			} else {
				forecast = DispatchPreview{Status: "parallel", Channel: chosen.Channel}
				inUse[chosen.Channel]++
				if c.Kind != model.KindReview && len(c.Claims) != 0 {
					occupants = append(occupants, c)
				}
			}
		}
		if imported[c.ID] {
			result[c.ID] = forecast
		}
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
	if c.Kind != model.KindReview && len(c.Claims) != 0 {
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
