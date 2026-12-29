package sched

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

// A restart may observe an interrupted preparation, but never re-issues it.
// The short grace keeps another scheduler from parking an in-flight launcher
// before its host gets the durable claim. Parking and claiming race in SQLite.
const singleShotLaunchGrace = 2 * time.Minute

func (r *Runner) stopAbandonedSingleShots(ctx context.Context, db *store.Store, cards []model.Card) error {
	for _, card := range cards {
		if card.Kind != model.KindSpike {
			continue
		}
		ss, err := db.SingleShot(ctx, card.ID)
		if err != nil {
			return err
		}
		now := r.now().UTC()
		if !ss.Enabled() || ss.Stopped || ss.HostClaimed || ss.AttemptID == "" || now.Before(ss.ReservedAt.Add(singleShotLaunchGrace)) {
			continue
		}
		if err := db.StopSingleShot(ctx, card.ID, ss.AttemptID, "single-shot preparation or start was not confirmed; never retried", now); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) singleShotRoute(ctx context.Context, db *store.Store, ss model.SingleShot, card model.Card, obj model.Objective, channels []model.Channel, pos []model.Positioning, inUse map[string]int, quotas route.Quotas) (model.Route, model.RouteReason, bool, error) {
	stop := func(reason string) (model.Route, model.RouteReason, bool, error) {
		return model.Route{}, model.RouteReason{}, true, db.StopSingleShot(ctx, card.ID, "", reason, r.now())
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return model.Route{}, model.RouteReason{}, true, db.StopSingleShot(ctx, card.ID, "", "protected spike process groups are not supported on this platform", r.now())
	}
	ch, found := channelByID(channels, ss.Route.Channel)
	if !found || obj.Mode != model.ModeManual || obj.Status != model.ObjectiveActive || card.Kind != model.KindSpike ||
		card.Channel != ss.Route.Channel || card.Model != ss.Route.Model || ch.Runner != model.RunnerCursor ||
		ch.EngineProfile != "" || !slices.Contains(ch.Models, ss.Route.Model) {
		return stop("single-shot approved route or policy is unavailable; create a new explicit authorization after investigating")
	}
	// ReserveSingleShot requires the entire approved channel to be healthy.
	// A one-shot authorization cannot be spent on a recovery probe.
	if ch.Health != model.HealthOK {
		return stop("single-shot approved channel requires health ok; check channel health before authorizing a new spike")
	}
	bad, _, err := channelUnusable(ctx, ch.ID, ss.Route.Model, channels, quotas, r.now())
	if err != nil {
		return model.Route{}, model.RouteReason{}, true, err
	}
	if bad {
		return stop("single-shot approved route or policy is unavailable; create a new explicit authorization after investigating")
	}
	if ch.Concurrency > 0 && inUse[ch.ID] >= ch.Concurrency {
		return model.Route{}, model.RouteReason{}, true, nil
	}
	// The existing pin route is used without the generic fallback dispatcher.
	// Never call a classifier or release the approved channel/model.
	req := attachAttemptIndex(ctx, db, card.ID, launchRequest(card, obj, []model.Channel{ch}, pos, inUse, quotas, model.DefaultTier(card.Kind), r.now()))
	req, err = r.bindLaunchSpeed(ctx, db, req)
	if err != nil {
		return model.Route{}, model.RouteReason{}, true, err
	}
	// The spike row stores only channel and model. A fast attempt can never
	// match that frozen route, so speed is rejected before launch or claim.
	if strings.TrimSpace(req.RequestedSpeed) != "" {
		return stop("single-shot spikes cannot use speed; the approved route is channel and model only")
	}
	rt, reason, err := route.Select(ctx, req)
	if errors.Is(err, route.ErrNoCandidate) || errors.Is(err, route.ErrPinnedUnavailable) || (err == nil && (rt.Channel != ss.Route.Channel || rt.Model != ss.Route.Model || rt.Speed != "")) {
		return stop("single-shot approved route or policy is unavailable; create a new explicit authorization after investigating")
	}
	return rt, reason, false, err
}
