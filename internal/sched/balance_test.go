package sched

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

func TestProjectBalanceOccupancyCoversReserveWindows(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	if policy == nil || policy.Balance == nil {
		t.Fatal("missing balanced policy")
	}

	running := model.Card{ID: "run", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &running); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "run-a", Card: running.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{ChosenPool: "alpha"}},
		StartedAt:   now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	ended := model.Card{ID: "ended", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &ended); err != nil {
		t.Fatal(err)
	}
	endedAt := now.Add(-30 * time.Second)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "ended-a", Card: ended.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{ActualTier: model.TierT2},
		StartedAt:   endedAt.Add(-time.Minute), EndedAt: endedAt, Outcome: model.OutcomeTestsFailed,
	}); err != nil {
		t.Fatal(err)
	}

	covered := model.Card{ID: "covered", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &covered); err != nil {
		t.Fatal(err)
	}
	coveredEnd := now.Add(-10 * time.Minute)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "covered-a", Card: covered.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: coveredEnd.Add(-time.Minute), EndedAt: coveredEnd, Outcome: model.OutcomePassed,
	}); err != nil {
		t.Fatal(err)
	}

	failed := model.Card{ID: "failed", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &failed); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "failed-a", Card: failed.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: now.Add(-time.Minute), EndedAt: now, Outcome: model.OutcomeLaunchFailed,
	}); err != nil {
		t.Fatal(err)
	}

	nosend := model.Card{ID: "nosend", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &nosend); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "nosend-a", Card: nosend.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		Usage: model.Usage{Source: "strict_budget_no_send"}, StartedAt: now.Add(-time.Minute), EndedAt: now, Outcome: model.OutcomeLaunchFailed,
	}); err != nil {
		t.Fatal(err)
	}

	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	occ, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 1 {
		t.Fatalf("only running attempt should occupy alpha inflight, got %+v", occ)
	}
	// CX-14 fails closed for launch_failed without durable started:false proof:
	// the running and uncertain launch attempts each retain their reserve.
	if got := occ.PoolReserved["alpha"]["alpha-week"]; math.Abs(got-0.15) > 1e-12 {
		t.Fatalf("reserved cost %+v", occ.PoolReserved)
	}

	later := now.Add(3 * time.Minute)
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", later, 0.70)
	policy = r.liveBalancePolicy(channels)
	occ, err = r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, later)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 1 {
		t.Fatalf("snapshot after settle grace should keep only running attempt inflight, got %+v", occ)
	}
	if occ.PoolReserved["alpha"]["alpha-week"] != 0.05 {
		t.Fatalf("snapshot after settle grace should drop ended attempt reserve, got %+v", occ.PoolReserved)
	}
}

func TestProjectBalanceOccupancySingleShotStoppedVsClaimed(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Family: "cursor", SourceGroup: "cursor", Health: model.HealthOK, Models: []string{"workhorse"}, Tier: model.TierT2, Concurrency: 2}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePositioning(ctx, &model.Positioning{ID: "pos-cursor", Model: "workhorse", Family: "cursor", Tiers: []model.Tier{model.TierT2}}); err != nil {
		t.Fatal(err)
	}
	writeBalanceWindow(t, r.Home, db, "cursor", "alpha-week", now, 0.80)
	writeOccupancyConfig(t, r.Home, true)

	stopped := model.Card{ID: "stopped", Objective: obj, Title: "stopped", Kind: model.KindSpike, Status: model.CardReady, Channel: ch.ID, Model: "workhorse", Acceptance: []string{"true"}}
	if err := db.CreateSingleShotCard(ctx, &stopped, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ReserveSingleShot(ctx, stopped, "stopped-a", now); err != nil || !ok {
		t.Fatalf("reserve stopped: %v %v", ok, err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "stopped-a", Card: stopped.ID, Route: model.Route{Channel: ch.ID, Model: "workhorse"}, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := db.StopSingleShot(ctx, stopped.ID, "stopped-a", "stopped before send", now); err != nil {
		t.Fatal(err)
	}

	claimed := model.Card{ID: "claimed", Objective: obj, Title: "claimed", Kind: model.KindSpike, Status: model.CardReady, Channel: ch.ID, Model: "workhorse", Acceptance: []string{"true"}}
	if err := db.CreateSingleShotCard(ctx, &claimed, 15*time.Minute); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.ReserveSingleShot(ctx, claimed, "claimed-a", now); err != nil || !ok {
		t.Fatalf("reserve claimed: %v %v", ok, err)
	}
	claimed.Status = model.CardRunning
	if err := db.UpdateCard(ctx, &claimed); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "claimed-a", Card: claimed.ID, Route: model.Route{Channel: ch.ID, Model: "workhorse"}, StartedAt: now}); err != nil {
		t.Fatal(err)
	}
	attempt, err := db.GetAttempt(ctx, "claimed-a")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := db.IssueSingleShotLaunch(ctx, attempt, now); err != nil || !ok {
		t.Fatalf("issue claimed: %v %v", ok, err)
	}
	if ok, err := db.ClaimSingleShotHost(ctx, &attempt, 42, now); err != nil || !ok {
		t.Fatalf("claim host: %v %v", ok, err)
	}

	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	occ, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 1 {
		t.Fatalf("stopped unclaimed shot must release, claimed shot must occupy: %+v", occ)
	}
	if occ.PoolReserved["alpha"]["alpha-week"] <= 0 {
		t.Fatalf("claimed spike cost must not be zero: %+v", occ.PoolReserved)
	}
}

func TestBalanceCrossBandDispatch(t *testing.T) {
	for _, tc := range []struct {
		mode, live, trial string
		remaining         float64
	}{
		{"balanced", "beta", "beta", 0.8},
		{"shadow", "alpha", "beta", 0.8},
		{"balanced", "alpha", "alpha", 0.2},
		{"shadow", "alpha", "alpha", 0.2},
	} {
		t.Run(tc.mode+"/"+tc.trial, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			t.Setenv("CARDEX_HOME", r.Home)
			t.Setenv("GOCACHE", t.TempDir())
			ctx := t.Context()
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "first", pref: 1})
			addPinChannel(t, db, pinChannel{id: "beta", modelName: "second", pref: 2})
			addPinChannel(t, db, pinChannel{id: "gamma", modelName: "last", pref: 3})
			if err := db.UpdatePositioning(ctx, &model.Positioning{ID: "pos-beta", Model: "second", Family: "beta", Tiers: []model.Tier{model.TierT2}, Preference: 2}); err != nil {
				t.Fatal(err)
			}
			writeBalanceWindow(t, r.Home, db, "beta", "week", *now, tc.remaining)
			subscriptionConfig(t, r.Home, `{"balance":{"mode":"`+tc.mode+`","pools":[
				{"id":"beta","match":{"channels":["beta"]},"windows":[{"id":"week","reserve":0.20,"estimated_cost":0.05}]}
			]}}`)
			subscriptionCard(t, db, obj, "work", model.TierT2, model.KindDev, "")
			sim, err := r.SimulateRoute(ctx, db, "work", "balanced")
			if err != nil || sim.Current == nil || sim.Balanced == nil || sim.Current.Route.Channel != tc.live || sim.Balanced.Route.Channel != tc.trial {
				t.Fatalf("current=%+v balanced=%+v err=%v", sim.Current, sim.Balanced, err)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			a := subscriptionAttempt(t, db, "work")
			rec := a.RouteReason.Balance
			if a.Route != sim.Current.Route || rec == nil || rec.Mode != tc.mode || rec.Chosen != sim.Balanced.Route.Channel+"/"+sim.Balanced.Route.Model ||
				rec.Applied != (tc.mode == "balanced" && tc.trial == "beta") {
				t.Fatalf("stored dispatch=%+v record=%+v", a.Route, rec)
			}
			if u := poolByIDForTest(rec.Pools, "unmanaged"); u == nil || u.TopCandidate != "alpha/first" || u.Weight != 0 || u.Share != 0 || u.HashKey != nil {
				t.Fatalf("unexpected unmanaged record: %+v", u)
			}
			for _, tier := range []model.Tier{model.TierT1, model.TierT3} {
				id := "work-" + string(tier)
				subscriptionCard(t, db, obj, id, tier, model.KindDev, "")
				other, err := r.SimulateRoute(ctx, db, id, "balanced")
				if err != nil || other.Current == nil || other.Balanced == nil {
					t.Fatalf("%s simulation: %+v err=%v", tier, other, err)
				}
				for _, result := range []*SimulatedRoute{other.Current, other.Balanced} {
					bal := result.Reason.Balance
					if result.Route.Channel != "alpha" || result.Reason.SelectedTier(result.Route) != tier || bal == nil ||
						bal.Chosen != "alpha/first" || poolByIDForTest(bal.Pools, "beta") != nil {
						t.Fatalf("%s crossed tier: %+v", tier, result)
					}
				}
			}
		})
	}
}

func TestBalanceUnknownQuotaAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, policy, reason, reserve string
		exclude                       bool
	}{
		{"missing", "", quota.ReasonMissing, "0.20", true},
		{"stale", "", quota.ReasonStale, "0.20", true},
		{"override", "fallback_only", quota.ReasonStale, "0.20", false},
		{"zero", "", quota.ReasonMissing, "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			t.Setenv("CARDEX_HOME", r.Home)
			t.Setenv("GOCACHE", t.TempDir())
			ctx := t.Context()
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "first", pref: 1})
			if tc.reason == quota.ReasonStale {
				writeBalanceWindow(t, r.Home, db, "alpha", "week", now.Add(-time.Hour), 0.8)
			}
			optional := ""
			if tc.policy != "" {
				optional = `"unknown_policy":"` + tc.policy + `",`
			}
			subscriptionConfig(t, r.Home, `{"balance":{"mode":"balanced","pools":[
				{"id":"alpha",`+optional+`"match":{"channels":["alpha"]},"windows":[{"id":"week","reserve":`+tc.reserve+`,"estimated_cost":0.05}]}
			]}}`)
			card := model.Card{ID: "work", Objective: obj, Tier: model.TierT2, Kind: model.KindDev, Status: model.CardReady}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			sim, err := r.SimulateRoute(ctx, db, card.ID, "balanced")
			if err != nil || sim.Current == nil || sim.Balanced == nil {
				t.Fatalf("simulation: %+v err=%v", sim, err)
			}
			rt := model.Route{Channel: "alpha", Model: "first"}
			wantRoute, wantState := rt, "unknown"
			if tc.exclude {
				wantRoute, wantState = model.Route{}, "excluded"
			}
			for _, result := range []*SimulatedRoute{sim.Current, sim.Balanced} {
				rec := result.Reason.Balance
				if rec == nil || rec.FallbackReason != tc.reason {
					t.Fatalf("unexpected balance record: %+v", rec)
				}
				pool := poolByIDForTest(rec.Pools, "alpha")
				filter := model.FilteredCandidate{Channel: rt.Channel, Model: rt.Model, Reason: tc.reason}
				if pool == nil || pool.ExcludeReason != tc.reason || pool.State != wantState || result.Route != wantRoute ||
					slices.Contains(result.Reason.Filtered, filter) != tc.exclude || (result.Error != "") != tc.exclude {
					t.Errorf("route=%+v pool=%+v filtered=%+v error=%q", result.Route, pool, result.Reason.Filtered, result.Error)
				}
			}
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			policy, age := r.liveBalanceAdmissionConfig(channels)
			// Admission also accepts policies constructed without the config parser.
			policy.Balance.Pools[0].UnknownPolicy = tc.policy
			if tc.reason == quota.ReasonMissing {
				// A valid mapping still identifies a provider-specific pool without a snapshot.
				ch := channels[0]
				key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
				provider := "fixture"
				policy.Balance.Pools[0].Match.Provider = provider
				policy.Confirmations = map[string]*quota.MappingConfirmation{
					key: {Key: key, Provider: provider, Fingerprint: quota.MappingFingerprint(ch, provider)},
				}
				ch.EngineProfile += "-changed"
				if id := policy.BalancePoolID(ch, rt.Model); id != "" {
					t.Fatalf("changed mapping incorrectly matched pool %q", id)
				}
			}
			want := ""
			if tc.exclude {
				want = tc.reason
			}
			if got := balanceCandidateRefusal(policy, channels[0], rt.Model, card.Tier, *now); got != want {
				t.Errorf("candidate refusal %q, want %q", got, want)
			}
			err = db.WithWriteTx(ctx, func(tx context.Context) error {
				return r.verifyPoolAdmissionTx(tx, db, channels, policy, age, card, rt, model.RouteReason{}, *now)
			})
			if (tc.exclude && !errors.Is(err, errPoolReservationChanged)) || (!tc.exclude && err != nil) {
				t.Errorf("transaction refusal=%v, want exclude=%t", err, tc.exclude)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.exclude {
				if attempts, err := db.ListAttempts(ctx, card.ID); err != nil || len(attempts) != 0 {
					t.Fatalf("expected no launch: attempts=%d err=%v", len(attempts), err)
				}
				events, err := db.ListEvents(ctx, "card:"+card.ID)
				if err != nil || !slices.ContainsFunc(events, func(e model.Event) bool {
					return e.Type == EventRouteNoCandidate && strings.Contains(string(e.Data), "alpha/first: "+tc.reason)
				}) {
					t.Fatalf("missing route explain note for %q: %v", tc.reason, err)
				}
			} else if a := subscriptionAttempt(t, db, card.ID); a.Route != rt || a.Outcome == model.OutcomeLaunchFailed {
				t.Fatalf("fallback dispatch: %+v", a.Route)
			}
		})
	}
}

func TestBalanceUnknownQuotaWaitsForRefresh(t *testing.T) {
	for _, why := range []string{quota.ReasonMissing, quota.ReasonStale, "partial", quota.ReasonResetElapsedAwaitingSnapshot} {
		t.Run(why, func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			t.Setenv("CARDEX_HOME", r.Home)
			t.Setenv("GOCACHE", t.TempDir())
			ctx := t.Context()
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "first", pref: 1})
			subscriptionConfig(t, r.Home, `{"balance":{"mode":"balanced","pools":[
				{"id":"alpha","match":{"channels":["alpha"]},"windows":[{"id":"week","reserve":0.20,"estimated_cost":0.05}]}
			]}}`)
			switch why {
			case quota.ReasonStale:
				writeBalanceWindow(t, r.Home, db, "alpha", "week", now.Add(-time.Hour), 0.8)
			case "partial":
				writeBalanceWindow(t, r.Home, db, "alpha", "other", *now, 0.8)
			case quota.ReasonResetElapsedAwaitingSnapshot:
				remaining := 0.8
				writeBalanceWindows(t, r.Home, db, "alpha", *now, []quota.SubscriptionWindow{
					{ID: "week", Remaining: &remaining, ResetAt: *now},
					{ID: "other", Remaining: &remaining, ResetAt: now.Add(time.Hour)},
				})
			}
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pos, err := db.ListPositioning(ctx)
			if err != nil {
				t.Fatal(err)
			}
			cards := []model.Card{
				{ID: "held", Kind: model.KindReview, Channel: "alpha", Model: "first", Body: loop.AppendReviewHold("review", model.TierT2, "alpha", "first")},
				{ID: "released", Kind: model.KindDev, Channel: "removed"},
			}
			for i := range cards {
				card := &cards[i]
				card.Objective, card.Tier, card.Status = objID, model.TierT2, model.CardReady
				if err := db.CreateCard(ctx, card); err != nil {
					t.Fatal(err)
				}
				_, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, *card, obj, channels, pos, nil, nil, card.Tier)
				want := why
				if card.Kind == model.KindReview && why == "partial" {
					want = quota.ReasonWindowMissing // Pin checks report the individual window failure.
				}
				var refusal routeRefusal
				if settled || !errors.Is(err, route.ErrNoCandidate) || !errors.As(err, &refusal) ||
					!slices.Contains(reason.Filtered, model.FilteredCandidate{Channel: "alpha", Model: "first", Reason: want}) {
					t.Errorf("%s: settled=%v err=%v filtered=%+v", card.ID, settled, err, reason.Filtered)
				}
				if stored, err := db.GetCard(ctx, card.ID); err != nil || stored.Status != model.CardReady {
					t.Errorf("%s: status=%s err=%v, want ready", card.ID, stored.Status, err)
				}
			}
			writeBalanceWindow(t, r.Home, db, "alpha", "week", *now, 0.8)
			for _, card := range cards {
				rt, _, rel, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, card.Tier)
				if err != nil || settled || rt.Channel != "alpha" || rel.released != (card.ID == "released") {
					t.Errorf("%s after refresh: route=%+v release=%+v settled=%v err=%v", card.ID, rt, rel, settled, err)
				}
			}
		})
	}
}

func TestBalanceSavedRouteConfirmedPoolWithoutSnapshot(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
	addPinChannel(t, db, pinChannel{id: "alpha", modelName: "first", pref: 1})
	addPinChannel(t, db, pinChannel{id: "beta", modelName: "second", pref: 2})
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	subscriptionConfig(t, r.Home, `{"balance":{"mode":"balanced","eligible_tiers":["T1"],"pools":[
		{"id":"shared","match":{"provider":"fixture"},"windows":[{"id":"week","reserve":0.2,"estimated_cost":0.05}]}
	]}}`)
	p := loop.LoadSubscriptionPolicy(ctx, channels, *now)
	ch, _ := channelByID(channels, "alpha")
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	p.Confirmations[key] = &quota.MappingConfirmation{Key: key, Provider: "fixture", Fingerprint: quota.MappingFingerprint(ch, "fixture")}
	card := model.Card{ID: "retry", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	// The saved model lost its positioning. Its original tier cannot be inferred from the T2 request.
	pos := []model.Positioning{{Model: "second", Family: "beta", Tiers: []model.Tier{model.TierT2}}}
	saved := model.Route{Channel: "alpha", Model: "first"}
	got, _, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, saved, channels, pos, nil, nil, card.Tier)
	if err != nil || settled || got.Channel != "beta" {
		t.Fatalf("saved retry: route=%+v settled=%v err=%v", got, settled, err)
	}
}

func TestBalanceSameTickDispatchHonorsReserveAndInflight(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	writeOccupancyConfig(t, r.Home, true)
	subscriptionCard(t, db, obj, "one", model.TierT2, model.KindDev, "")
	subscriptionCard(t, db, obj, "two", model.TierT2, model.KindDev, "")
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	first := subscriptionAttempt(t, db, "one")
	second := subscriptionAttempt(t, db, "two")
	if first.Route.Channel == second.Route.Channel {
		t.Fatalf("second card reused the occupied pool: %+v %+v", first.Route, second.Route)
	}
	if first.Outcome == model.OutcomeLaunchFailed || second.Outcome == model.OutcomeLaunchFailed {
		t.Fatalf("reserve refusal became launch_failed: %+v %+v", first, second)
	}
	_ = now
}

func TestBalanceShadowSameTickTracksOccupancyWithoutChangingDispatch(t *testing.T) {
	r, db, obj, _ := occupancyFixture(t)
	writeOccupancyConfigForMode(t, r.Home, true, "shadow")
	subscriptionCard(t, db, obj, "one", model.TierT2, model.KindDev, "")
	subscriptionCard(t, db, obj, "two", model.TierT2, model.KindDev, "")
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := subscriptionAttempt(t, db, "one")
	second := subscriptionAttempt(t, db, "two")
	if first.Route.Channel != "alpha" || second.Route.Channel != "alpha" {
		t.Fatalf("shadow changed baseline dispatch: %+v %+v", first.Route, second.Route)
	}
	if first.Outcome == model.OutcomeLaunchFailed || second.Outcome == model.OutcomeLaunchFailed {
		t.Fatalf("shadow occupancy became a launch refusal: %+v %+v", first, second)
	}
	balance := second.RouteReason.Balance
	if balance == nil || balance.Applied || balance.ChosenPool != "beta" || balance.Chosen != "beta/sidekick" {
		t.Fatalf("second shadow trial ignored same-tick occupancy: %+v", balance)
	}
	alpha := poolByIDForTest(balance.Pools, "alpha")
	if alpha == nil || alpha.InFlightCount != 1 || alpha.ExcludeReason != route.ReasonPoolConcurrency {
		t.Fatalf("second shadow pool occupancy %+v", alpha)
	}
}

func TestBalanceShadowOccupancyQueryErrorContinuesBaselineDispatch(t *testing.T) {
	r, db, obj, _ := occupancyFixture(t)
	ctx := t.Context()
	writeOccupancyConfigForMode(t, r.Home, true, "shadow")
	subscriptionCard(t, db, obj, "one", model.TierT2, model.KindDev, "")
	subscriptionCard(t, db, obj, "two", model.TierT2, model.KindDev, "")

	injected := errors.New("injected shadow balance occupancy failure")
	orig := listBalanceAttempts
	fail := true
	listBalanceAttempts = func(ctx context.Context, db *store.Store, since time.Time) ([]store.BalanceAttemptRow, error) {
		if fail {
			return nil, injected
		}
		return orig(ctx, db, since)
	}
	t.Cleanup(func() { listBalanceAttempts = orig })

	if err := r.Tick(ctx); err != nil {
		t.Fatalf("shadow tick aborted on occupancy query error: %v", err)
	}
	for _, id := range []string{"one", "two"} {
		att := subscriptionAttempt(t, db, id)
		if att.Route.Channel != "alpha" || att.Route.Model != "workhorse" {
			t.Fatalf("card %s did not follow baseline route: %+v", id, att.Route)
		}
		if att.Outcome == model.OutcomeLaunchFailed {
			t.Fatalf("card %s failed launch: %+v", id, att)
		}
		bal := att.RouteReason.Balance
		if bal == nil || bal.Mode != "shadow" || bal.Applied || bal.Baseline != "alpha/workhorse" ||
			bal.Chosen != "" || bal.FallbackReason != "occupancy_unavailable" || bal.Confidence != "unknown" || len(bal.Pools) != 0 {
			t.Fatalf("card %s balance record %+v", id, bal)
		}
	}

	events, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	sawTickErr := false
	for _, ev := range events {
		if ev.Type == "route_balance_shadow_diverged" {
			t.Fatalf("unexpected shadow divergence event when occupancy unavailable: %+v", ev)
		}
		if ev.Type == model.EventTickError && strings.Contains(string(ev.Data), "shadow balance occupancy unavailable") &&
			strings.Contains(string(ev.Data), injected.Error()) {
			sawTickErr = true
		}
	}
	if !sawTickErr {
		t.Fatalf("missing tick_error recording shadow occupancy unavailability; events=%+v", events)
	}

	// Active balanced mode must still fail closed on the same occupancy query error.
	writeOccupancyConfigForMode(t, r.Home, true, "balanced")
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); !errors.Is(err, injected) {
		t.Fatalf("balanced ensureBalanceOccupancy err=%v want %v", err, injected)
	}

	// Once the query recovers, shadow mode resumes projecting live occupancy.
	fail = false
	writeOccupancyConfigForMode(t, r.Home, true, "shadow")
	if err := r.ensureBalanceOccupancy(ctx, db, channels, nil); err != nil {
		t.Fatalf("recovered shadow ensureBalanceOccupancy: %v", err)
	}
	if !r.balanceOccReady || r.balanceOcc.Unavailable || r.balanceOcc.PoolInFlight["alpha"] != 2 {
		t.Fatalf("recovered shadow occupancy state ready=%v occ=%+v", r.balanceOccReady, r.balanceOcc)
	}
}

func poolByIDForTest(pools []model.BalancePoolCandidate, id string) *model.BalancePoolCandidate {
	for i := range pools {
		if pools[i].PoolID == id {
			return &pools[i]
		}
	}
	return nil
}

func TestVerifyPoolAdmissionTxSerializesConcurrentWriters(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cardA := model.Card{ID: "a", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	cardB := model.Card{ID: "b", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &cardA); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &cardB); err != nil {
		t.Fatal(err)
	}
	rt := model.Route{Channel: "alpha", Model: "workhorse"}
	reason := model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	started := make([]bool, 2)
	wg.Add(2)
	for i, card := range []model.Card{cardA, cardB} {
		go func(i int, card model.Card) {
			defer wg.Done()
			errs[i] = db.WithWriteTx(ctx, func(tx context.Context) error {
				if err := r.verifyPoolAdmissionTx(tx, db, channels, policy, reserveMaxAge, card, rt, reason, now); err != nil {
					return err
				}
				attempt := model.Attempt{ID: "att-" + card.ID, Card: card.ID, Route: rt, RouteReason: reason, StartedAt: now}
				if err := db.CreateAttempt(tx, &attempt); err != nil {
					return err
				}
				started[i] = true
				return nil
			})
		}(i, card)
	}
	wg.Wait()
	ok, refused := 0, 0
	for i := range errs {
		if errs[i] == nil && started[i] {
			ok++
			continue
		}
		if errors.Is(errs[i], errPoolReservationChanged) {
			refused++
			continue
		}
		t.Fatalf("writer %d: started=%v err=%v", i, started[i], errs[i])
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("want one admit and one refuse, got ok=%d refused=%d errs=%v", ok, refused, errs)
	}
	for _, id := range []string{"a", "b"} {
		attempts, err := db.ListAttempts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, attempt := range attempts {
			if attempt.Outcome == model.OutcomeLaunchFailed {
				t.Fatalf("admission refusal wrote launch_failed: %+v", attempt)
			}
		}
		card, err := db.GetCard(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if card.Status == model.CardWaiting {
			t.Fatalf("admission refusal backed off card %s: %+v", id, card)
		}
	}
}

func TestFillHonorsFamilyReserveAndMaxInflight(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	writeOccupancyConfig(t, r.Home, true)
	soon := now.Add(30 * time.Minute)
	for _, id := range []string{"alpha", "beta"} {
		ch, err := db.GetChannel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ch.QuotaWindows = []model.QuotaWindow{{
			Name: "5h", ResetRule: "rolling", LimitTokens: 100, UsedTokens: 10, Remaining: 0.9, Confidence: 1, ResetAt: soon,
		}}
		ch.Redline = 0.1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning, Channel: "alpha"}
	if err := db.CreateCard(ctx, &holder); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{ChosenPool: "alpha"}}, StartedAt: now, PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}
	backlog := model.Card{ID: "backlog", Objective: obj, Kind: model.KindBacklog, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &backlog); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, backlog.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range attempts {
		if attempt.Route.Channel == "alpha" {
			t.Fatalf("fill launched onto the reserved/full pool: %+v", attempt)
		}
	}
}

func occupancyFixture(t *testing.T) (*Runner, *store.Store, string, time.Time) {
	t.Helper()
	r, db, obj, nowPtr := subscriptionDispatch(t)
	now := *nowPtr
	addPinChannel(t, db, pinChannel{id: "alpha", modelName: "workhorse", pref: 1})
	addPinChannel(t, db, pinChannel{id: "beta", modelName: "sidekick", pref: 1})
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
	writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.80)
	writeOccupancyConfig(t, r.Home, true)
	return r, db, obj, now
}

func writeOccupancyConfig(t *testing.T, home string, inflightLimit bool) {
	t.Helper()
	writeOccupancyConfigForMode(t, home, inflightLimit, "balanced")
}

func writeOccupancyConfigForMode(t *testing.T, home string, inflightLimit bool, mode string) {
	t.Helper()
	max := 0
	if inflightLimit {
		max = 1
	}
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode": mode,
				"pools": []any{
					map[string]any{"id": "alpha", "weight": 4, "max_inflight": max, "match": map[string]any{"channels": []string{"alpha", "cursor"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
					map[string]any{"id": "beta", "weight": 1, "max_inflight": max, "match": map[string]any{"channels": []string{"beta"}, "models": []string{"sidekick"}},
						"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
					map[string]any{"id": "cursor", "weight": 1, "match": map[string]any{"channels": []string{"cursor"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.07}}},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestBalanceShadowProjectsAndAttachesLiveOccupancy(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	holder := model.Card{ID: "shadow-holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &holder); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "shadow-holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{ActualTier: model.TierT2}, StartedAt: now, PID: os.Getpid(),
	}); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	activePolicy := r.liveBalancePolicy(channels)
	want, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, activePolicy, now)
	if err != nil {
		t.Fatal(err)
	}
	writeOccupancyConfigForMode(t, r.Home, true, "shadow")
	shadowPolicy := r.liveBalancePolicy(channels)
	if err := r.ensureBalanceOccupancy(ctx, db, channels, attempts); err != nil {
		t.Fatal(err)
	}
	attached := r.attachBalanceOccupancy(shadowPolicy)
	if !r.balanceOccReady || attached == shadowPolicy || attached.PoolInFlight["alpha"] != want.PoolInFlight["alpha"] ||
		attached.PoolReserved["alpha"]["alpha-week"] != want.PoolReserved["alpha"]["alpha-week"] {
		t.Fatalf("shadow occupancy active=%+v shadow=%+v attached=%+v", want, r.balanceOcc, attached)
	}
	if attached.PoolInFlight["alpha"] != 1 || attached.PoolReserved["alpha"]["alpha-week"] != 0.05 {
		t.Fatalf("shadow live occupancy %+v", attached)
	}
}

func TestBalanceOffSkipsOccupancyProjection(t *testing.T) {
	r, db, _, now := occupancyFixture(t)
	writeOccupancyConfigMode(t, r.Home, "off")
	channels, err := db.ListChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	occ, err := r.projectBalanceOccupancy(t.Context(), db, channels, nil, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(occ.PoolInFlight) != 0 || len(occ.PoolReserved) != 0 {
		t.Fatalf("off mode projected occupancy: %+v", occ)
	}
	if err := r.verifyPoolAdmissionTx(t.Context(), db, channels, policy, 0, model.Card{ID: "x"}, model.Route{Channel: "alpha", Model: "workhorse"}, model.RouteReason{}, now); err != nil {
		t.Fatal(err)
	}
}

func writeOccupancyConfigMode(t *testing.T, home, mode string) {
	t.Helper()
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{"mode": mode},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFailoverLaunchKeepsSelectedModel(t *testing.T) {
	home, db, repo := newHome(t)
	ctx := context.Background()
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	first := model.Channel{ID: "first", Runner: model.RunnerFake, Family: "first", SourceGroup: "first", Models: []string{"scarce-high", "workhorse"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT2}
	second := model.Channel{ID: "second", Runner: model.RunnerFake, Family: "second", SourceGroup: "second", Models: []string{"scarce-high", "workhorse"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT2}
	for _, ch := range []model.Channel{first, second} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []model.Positioning{
		{ID: "p1", Model: "scarce-high", Family: "first", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{ID: "p2", Model: "workhorse", Family: "first", Tiers: []model.Tier{model.TierT2}, Preference: 2},
		{ID: "p3", Model: "scarce-high", Family: "second", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{ID: "p4", Model: "workhorse", Family: "second", Tiers: []model.Tier{model.TierT2}, Preference: 2},
	} {
		if err := db.CreatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"schedules":[],"subscription_routing":{"manual_only_models":["scarce-high"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c", Objective: obj.ID, Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT2, Channel: "second", Model: "workhorse"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "failed", Card: card.ID, Route: model.Route{Channel: "first", Model: "workhorse"}, Outcome: model.OutcomeTransport, EndedAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: "auto_route", TS: now, Data: []byte(`{"channel":"second","model":"workhorse","exclude":"first","attempt":"failed","pin":"","model_pin":""}`)}); err != nil {
		t.Fatal(err)
	}
	if got := route.CardUserChannel(card, []model.Event{{Entity: "card:c", Type: "auto_route", Data: []byte(`{"channel":"second","model":"workhorse","pin":""}`)}}); got != "" {
		t.Fatalf("auto-written model became a user pin: %q", got)
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "synthetic", nil }
	r.Launch = func(ctx context.Context, _, id string) (int, error) {
		a, err := db.GetAttempt(ctx, id)
		if err != nil {
			return 0, err
		}
		a.PID = os.Getpid()
		return a.PID, db.UpdateAttempt(ctx, &a)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	started, err := r.launchCard(ctx, db, card, obj, channels, rows, map[string]int{}, nil)
	if err != nil || started != "second" {
		t.Fatalf("launch %q %v", started, err)
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("attempts %+v %v", attempts, err)
	}
	if attempts[1].Route.Model != "workhorse" {
		t.Fatalf("failover launch used %q, want workhorse", attempts[1].Route.Model)
	}
	if attempts[1].Route.Model == "scarce-high" {
		t.Fatal("failover hit a manual_only model")
	}
}

func TestBalanceIneligibleOccupancyUsesActualRoute(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode": "balanced", "eligible_kinds": []string{"dev"},
				"pools": []any{
					map[string]any{"id": "alpha", "weight": 1, "max_inflight": 1, "match": map[string]any{"channels": []string{"alpha"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "alpha-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
					map[string]any{"id": "beta", "weight": 8, "max_inflight": 1, "match": map[string]any{"channels": []string{"beta"}, "models": []string{"sidekick"}},
						"windows": []any{map[string]any{"id": "beta-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "research", Objective: obj, Kind: model.KindResearch, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "research-a", Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{
			Mode: "balanced", Applied: false, FallbackReason: "ineligible",
			Baseline: "alpha/workhorse", Chosen: "alpha/workhorse", ChosenPool: "beta",
		}},
		StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	occ, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 1 || occ.PoolInFlight["beta"] != 0 {
		t.Fatalf("ineligible occupancy attributed to trial pool: %+v", occ)
	}
	reason := model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{
		Mode: "balanced", Applied: false, FallbackReason: "ineligible", ChosenPool: "beta",
	}}
	if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, r.reserveMaxAge(settleGraceOf(policy)), card, model.Route{Channel: "beta", Model: "sidekick"}, reason, now); err != nil {
		t.Fatalf("ineligible admission used trial pool: %v", err)
	}
}

func TestBalanceShadowOccupancyIgnoresUnappliedChosenPool(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	writeOccupancyConfigMode(t, r.Home, "balanced")
	writeOccupancyConfig(t, r.Home, true)
	card := model.Card{ID: "shadowed", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "shadow-a", Card: card.ID, Route: model.Route{Channel: "beta", Model: "sidekick"},
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{
			Mode: "shadow", Applied: false, Baseline: "beta/sidekick", Chosen: "alpha/workhorse", ChosenPool: "alpha",
		}},
		StartedAt: now, PID: 7,
	}); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	occ, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["beta"] != 1 || occ.PoolInFlight["alpha"] != 0 {
		t.Fatalf("shadow occupancy trusted unapplied chosen_pool: %+v", occ)
	}
}

func TestManualPinBypassesBalanceAdmission(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	remain := 0.12
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, remain)
	holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning, Channel: "alpha"}
	if err := db.CreateCard(ctx, &holder); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "holder-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
		StartedAt:   now, PID: 9,
	}); err != nil {
		t.Fatal(err)
	}
	pinned := model.Card{ID: "pinned", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Channel: "alpha", Model: "workhorse"}
	if err := db.CreateCard(ctx, &pinned); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, pinned.ID)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("pinned card did not launch: %+v %v", attempts, err)
	}
	if attempts[0].Route.Channel != "alpha" || attempts[0].Outcome == model.OutcomeLaunchFailed {
		t.Fatalf("pinned launch %+v", attempts[0])
	}
}

func TestBalanceAdmissionConflictDoesNotThrashWorktree(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.12)
	writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.12)
	card := model.Card{ID: "blocked", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	orig := addWorktree
	created := 0
	addWorktree = func(ctx context.Context, req workspace.CreateRequest) (workspace.Worktree, error) {
		created++
		return orig(ctx, req)
	}
	t.Cleanup(func() { addWorktree = orig })

	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	objRow, err := db.GetObjective(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.launchCard(ctx, db, card, objRow, channels, rows, map[string]int{}, nil); err != nil && !errors.Is(err, route.ErrNoCandidate) {
		t.Fatal(err)
	}
	if created != 0 {
		t.Fatalf("reserve block created a worktree: %d", created)
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = events

	holder := model.Card{ID: "full", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &holder); err != nil {
		t.Fatal(err)
	}
	writeBalanceWindow(t, r.Home, db, "alpha", "alpha-week", now, 0.80)
	writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, 0.12)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "full-a", Card: holder.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
		StartedAt:   now, PID: 3,
	}); err != nil {
		t.Fatal(err)
	}
	r.balanceOccReady = false
	created = 0
	reason := model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "alpha"}}
	if err := r.precheckPoolAdmission(ctx, db, channels, card, model.Route{Channel: "alpha", Model: "workhorse"}, reason); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("full pool precheck %v", err)
	}
	r.noteBalanceAdmissionConflict(ctx, db, card, model.Route{Channel: "alpha", Model: "workhorse"}, reason, channels)
	r.noteBalanceAdmissionConflict(ctx, db, card, model.Route{Channel: "alpha", Model: "workhorse"}, reason, channels)
	listed, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	conflicts := 0
	for _, event := range listed {
		if event.Type == "route_balance_admission_conflict" {
			conflicts++
		}
	}
	if conflicts != 1 {
		t.Fatalf("conflict events %d", conflicts)
	}
	if _, err := r.launchCard(ctx, db, card, objRow, channels, rows, map[string]int{}, nil); err != nil && !errors.Is(err, route.ErrNoCandidate) {
		t.Fatal(err)
	}
	if created != 0 {
		t.Fatalf("full pool launch created worktrees: %d", created)
	}
}

func TestFinishedAttemptWithoutSnapshotReleasesAfterSettleGrace(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	ch := model.Channel{ID: "nosnap", Runner: model.RunnerFake, Family: "nosnap", SourceGroup: "nosnap", Models: []string{"workhorse"}, Health: model.HealthOK, Concurrency: 2, Tier: model.TierT2}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePositioning(ctx, &model.Positioning{ID: "pos-nosnap", Model: "workhorse", Family: "nosnap", Tiers: []model.Tier{model.TierT2}, Preference: 1}); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"schedules": []any{},
		"subscription_routing": map[string]any{
			"balance": map[string]any{
				"mode": "balanced", "settle_grace": "2m",
				"pools": []any{
					map[string]any{"id": "nosnap", "weight": 1, "max_inflight": 1, "unknown_policy": "fallback_only",
						"match":   map[string]any{"channels": []string{"nosnap"}, "models": []string{"workhorse"}},
						"windows": []any{map[string]any{"id": "nosnap-week", "period": "weekly", "reserve": 0.2, "estimated_cost": 0.05}}},
				},
			},
		},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	ended := model.Card{ID: "ended", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardFailed}
	if err := db.CreateCard(ctx, &ended); err != nil {
		t.Fatal(err)
	}
	endedAt := now.Add(-3 * time.Minute)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "ended-a", Card: ended.ID, Route: model.Route{Channel: "nosnap", Model: "workhorse"},
		StartedAt: endedAt.Add(-time.Minute), EndedAt: endedAt, Outcome: model.OutcomeTestsFailed,
	}); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	occ, err := r.projectBalanceOccupancy(ctx, db, channels, attempts, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["nosnap"] != 0 {
		t.Fatalf("finished attempt without snapshot still occupied pool: %+v", occ)
	}
	for _, id := range []string{"alpha", "beta"} {
		ch, err := db.GetChannel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ch.Health = model.HealthDegraded
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	next := model.Card{ID: "next", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &next); err != nil {
		t.Fatal(err)
	}
	reason := model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Mode: "balanced", Applied: true, ChosenPool: "nosnap"}}
	channels, err = db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.verifyPoolAdmissionTx(ctx, db, channels, policy, r.reserveMaxAge(settleGraceOf(policy)), next, model.Route{Channel: "nosnap", Model: "workhorse"}, reason, now); err != nil {
		t.Fatalf("new card blocked by pool_concurrency after settle_grace: %v", err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListAttempts(ctx, next.ID)
	if err != nil || len(got) != 1 || got[0].Route.Channel != "nosnap" {
		t.Fatalf("new card blocked by stale occupancy: %+v %v", got, err)
	}
}

func TestStrictBudgetBypassKeepsBalanceMode(t *testing.T) {
	reason := model.RouteReason{}
	bypassStrictBudgetBalance(&reason, "balanced")
	if reason.Balance == nil || reason.Balance.Mode != "balanced" || reason.Balance.FallbackReason != "strict_attempt_budget" {
		t.Fatalf("bypass record %+v", reason.Balance)
	}
}

func TestPR5FinishedAttemptsReleaseInflight(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	for _, id := range []string{"f1", "f2"} {
		card := model.Card{ID: id, Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		endedAt := now.Add(-30 * time.Second)
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "att-" + id, Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   endedAt.Add(-time.Minute), EndedAt: endedAt, Outcome: model.OutcomePassed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	occ, err := r.projectBalanceOccupancyLive(ctx, db, channels, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 0 {
		t.Fatalf("finished attempts must not occupy inflight: %+v", occ)
	}
	if occ.PoolReserved["alpha"]["alpha-week"] != 0.10 {
		t.Fatalf("finished attempts must keep settling reserve: %+v", occ.PoolReserved)
	}
}

func TestPR5ClosedWithoutEndDoesNotOccupy(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	for _, spec := range []struct {
		id      string
		outcome model.Outcome
		exited  bool
	}{
		{id: "closed-outcome", outcome: model.OutcomeTestsFailed},
		{id: "closed-exit", exited: true},
	} {
		card := model.Card{ID: spec.id, Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		att := model.Attempt{
			ID: "att-" + spec.id, Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
			RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
			StartedAt:   now.Add(-time.Minute), Outcome: spec.outcome,
		}
		if spec.exited {
			v := 1
			att.Exit = &v
		}
		if err := db.CreateAttempt(ctx, &att); err != nil {
			t.Fatal(err)
		}
	}
	occ, err := r.projectBalanceOccupancyLive(ctx, db, channels, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 0 || occ.PoolReserved["alpha"]["alpha-week"] != 0 {
		t.Fatalf("closed attempt without ended_at must not occupy slot or reserve: %+v", occ)
	}
}

func TestPR5ReserveExpiresAtHardLimit(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	ctx := t.Context()
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy := r.liveBalancePolicy(channels)
	card := model.Card{ID: "stale", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	endedAt := now.Add(-11 * time.Minute)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "att-stale", Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		RouteReason: model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}},
		StartedAt:   endedAt.Add(-time.Minute), EndedAt: endedAt, Outcome: model.OutcomePassed,
	}); err != nil {
		t.Fatal(err)
	}
	occ, err := r.projectBalanceOccupancyLive(ctx, db, channels, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["alpha"] != 0 || occ.PoolReserved["alpha"]["alpha-week"] != 0 {
		t.Fatalf("reserve past hard limit must expire: %+v", occ)
	}
}

func TestPR5ConcurrentAdmissionTwoStores(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	checkConcurrentPoolAdmission(t, r, db, obj, now)
}

const unmeasuredBalanceConfig = `{"balance":{"mode":"balanced","pools":[
	{"id":"alpha","match":{"channels":["alpha"]},"max_inflight":1,"windows":[],"unknown_policy":"participate"}
]}}`

func writeParticipateBilling(t *testing.T, home string, billing route.BillingMode) {
	t.Helper()
	settings := `"unknown_quota":"allow"`
	if billing != route.BillingUnknown {
		settings = `"channel_billing":{"alpha":"` + string(billing) + `"}`
	}
	config := `{"schedules":[],` + settings + `,"subscription_routing":` + unmeasuredBalanceConfig + `}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestParticipateBillingAdmission(t *testing.T) {
	for _, billing := range []route.BillingMode{route.BillingMeteredAPI, route.BillingUnknown, route.BillingSubscription} {
		t.Run(string(billing), func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			isolateCX07Env(t, r.Home)
			ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
			check := func(t *testing.T, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "workhorse", pref: 1})
			addPinChannel(t, db, pinChannel{id: "beta", modelName: "sidekick", pref: 2})
			ch, err := db.GetChannel(ctx, "alpha")
			check(t, err)
			ch.Runner = model.RunnerCodex
			check(t, db.UpdateChannel(ctx, &ch))
			writeParticipateBilling(t, r.Home, billing)
			quotas := stubHeldQuotas{}
			if billing == route.BillingMeteredAPI {
				// A local estimate passes ordinary quota admission. Even a valid
				// confirmation must not override explicit metered billing.
				quotas[ch.ID] = quota.Estimate{LimitTokens: 1000, UsedTokens: 100, Ratio: .9}
				_, err := quota.SaveMappingConfirmation(r.Home, ch, "codex", *now)
				check(t, err)
			}
			channels, err := db.ListChannels(ctx)
			check(t, err)
			pos, err := db.ListPositioning(ctx)
			check(t, err)
			obj, err := db.GetObjective(ctx, objID)
			check(t, err)
			policy := loop.LoadSubscriptionPolicy(ctx, channels, *now)
			target := model.Route{Channel: ch.ID, Model: "workhorse"}
			cfg := loop.LoadConfig(r.Home)
			req := route.Request{Now: *now, Quota: quotas, UnknownQuota: cfg.UnknownQuota, ChannelBilling: cfg.ChannelBilling, SubscriptionPolicy: policy}
			if why := route.CandidateQuotaRefusal(ctx, req, ch, target.Model); why != "" {
				t.Fatalf("ordinary quota check refused before balance: %s", why)
			}
			reject := billing != route.BillingSubscription
			want := ""
			if reject {
				want = route.ReasonUnknownQuota
			}
			if got := balanceCandidateRefusal(r.poolPolicy(ctx, channels), ch, target.Model, model.TierT2, *now); got != want {
				t.Errorf("candidate refusal = %q, want %q", got, want)
			}
			for _, path := range []string{"saved", "system-pin", "held-review"} {
				t.Run(path, func(t *testing.T) {
					card := model.Card{ID: path, Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
					pinned := path != "saved"
					switch path {
					case "system-pin":
						card.Channel = ch.ID
					case "held-review":
						card.Kind, card.Channel, card.Model = model.KindReview, ch.ID, target.Model
						card.Body = loop.AppendReviewHold("review", card.Tier, ch.ID, target.Model)
					}
					check(t, db.CreateCard(ctx, &card))
					if path == "saved" {
						check(t, db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + card.ID,
							Type: model.EventLaunchFailed, Data: balanceEventJSON(target)}))
					} else if path == "system-pin" {
						check(t, db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + card.ID,
							Type: "retry_backoff", Data: []byte(`{"channel":"alpha","pin":""}`)}))
					}
					live, age := r.liveBalanceAdmissionConfig(channels)
					err := db.WithWriteTx(ctx, func(tx context.Context) error {
						return r.verifyPoolAdmissionTx(tx, db, channels, live, age, card, target, model.RouteReason{PinSelected: &pinned}, *now)
					})
					if (reject && !errors.Is(err, errPoolReservationChanged)) || (!reject && err != nil) {
						t.Errorf("transaction admission = %v, want rejection %t", err, reject)
					}
					refusal := model.FilteredCandidate{Channel: ch.ID, Model: target.Model, Reason: route.ReasonUnknownQuota}
					sim, err := r.SimulateRoute(ctx, db, card.ID, "balanced")
					if err != nil || slices.Contains(sim.PoolRefusals, refusal) != reject {
						t.Errorf("simulation path %s refusals %+v, err %v", sim.Path, sim.PoolRefusals, err)
					}
					rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, quotas, card.Tier)
					if settled || slices.Contains(reason.Filtered, refusal) != reject {
						t.Fatalf("route %+v settled %t filtered %+v, err %v", rt, settled, reason.Filtered, err)
					}
					if !reject {
						if err != nil || rt != target {
							t.Fatalf("subscription route %+v, err %v", rt, err)
						}
					} else if path == "held-review" {
						if !errors.Is(err, route.ErrNoCandidate) || rt != (model.Route{}) {
							t.Fatalf("held review route %+v, err %v", rt, err)
						}
					} else if err != nil || rt.Channel != "beta" {
						t.Fatalf("fallback route %+v, err %v", rt, err)
					}
				})
			}
		})
	}
}

func TestParticipateLiveBillingChange(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	isolateCX07Env(t, r.Home)
	ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
	card := model.Card{ID: "live", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	ch := model.Channel{ID: "alpha", Runner: model.RunnerCodex, Models: []string{"workhorse"}, Health: model.HealthOK}
	channels := []model.Channel{ch}
	writeParticipateBilling(t, r.Home, route.BillingSubscription)
	policy := loop.LoadSubscriptionPolicy(ctx, channels, *now)
	rt, why, err := route.Select(ctx, route.Request{
		Card: card, Now: *now, Channels: channels, SubscriptionPolicy: policy, ChannelBilling: policy.ChannelBilling,
		Positioning: []model.Positioning{{Model: "workhorse", Tiers: []model.Tier{card.Tier}}},
	})
	if err != nil || rt.Channel != ch.ID || why.Balance == nil || !why.Balance.Applied {
		t.Fatalf("subscription selection %+v balance %+v err %v", rt, why.Balance, err)
	}
	verify := func(channels []model.Channel, policy *route.SubscriptionPolicy, age time.Duration) error {
		return db.WithWriteTx(ctx, func(tx context.Context) error {
			return r.verifyPoolAdmissionTx(tx, db, channels, policy, age, card, rt, why, *now)
		})
	}
	writeParticipateBilling(t, r.Home, route.BillingMeteredAPI)
	live, age := r.liveBalanceAdmissionConfig(channels)
	if err := r.precheckPoolAdmission(ctx, db, channels, card, rt, why); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("metered precheck after subscription selection = %v", err)
	}
	// Changing config again must not change the preloaded write-tx decision.
	writeParticipateBilling(t, r.Home, route.BillingSubscription)
	if err := verify(channels, live, age); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("preloaded metered admission = %v", err)
	}
	live, age = r.liveBalanceAdmissionConfig(channels)
	if err := verify(nil, live, age); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("missing channel with explicit subscription = %v", err)
	}
	if err := verify(channels, live, age); err != nil {
		t.Fatalf("restored subscription admission = %v", err)
	}
}

func TestParticipateConcurrentAdmissionTwoStores(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	subscriptionConfig(t, r.Home, unmeasuredBalanceConfig)
	channels, err := db.ListChannels(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ch, _ := channelByID(channels, "alpha")
	policy := r.liveBalancePolicy(channels)
	if policy == nil || policy.Balance == nil || policy.Signals[ch.ID].State != quota.SignalUsable {
		t.Fatal("need a usable snapshot with no declared pool windows")
	}
	if why := balanceCandidateRefusal(policy, ch, "workhorse", model.TierT2, now); why != "" {
		t.Fatalf("empty slot refused: %s", why)
	}
	checkConcurrentPoolAdmission(t, r, db, obj, now)
	if err := r.ensureBalanceOccupancy(t.Context(), db, channels, nil); err != nil {
		t.Fatal(err)
	}
	if why := balanceCandidateRefusal(r.attachBalanceOccupancy(policy), ch, "workhorse", model.TierT2, now); why != route.ReasonPoolConcurrency {
		t.Fatalf("full pool refusal %q, occupancy %+v", why, r.balanceOcc)
	}
}

func TestUnmeasuredExhaustionRecovery(t *testing.T) {
	for _, tc := range []struct {
		class   model.ErrorClass
		outcome model.Outcome
	}{
		{model.ErrorQuotaHit, model.OutcomeQuotaHit},
		{model.ErrorSubscriptionExhausted, model.OutcomeSubscriptionExhausted},
	} {
		t.Run(string(tc.class), func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			subscriptionConfig(t, r.Home, unmeasuredBalanceConfig)
			addPinChannel(t, db, pinChannel{id: "alpha", modelName: "workhorse", pref: 1})
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			channels, err := db.ListChannels(ctx)
			check(err)
			pos, err := db.ListPositioning(ctx)
			check(err)
			obj, err := db.GetObjective(ctx, objID)
			check(err)
			ch, _ := channelByID(channels, "alpha")
			pool := quota.PoolForChannel(r.Home, ch)
			r.Dispose = func(context.Context, *model.Card, harvest.Result) error { return nil }
			occupancy := func(want int) {
				t.Helper()
				if !r.balanceOccReady || r.balanceOcc.PoolInFlight["alpha"] != want || len(r.balanceOcc.PoolReserved) != 0 {
					t.Fatalf("want %d open without reserves, got %+v", want, r.balanceOcc)
				}
			}
			launch := func(id string) model.Attempt {
				t.Helper()
				subscriptionCard(t, db, objID, id, model.TierT2, model.KindDev, "")
				got, err := r.launchCard(loop.WithSubscriptionTick(ctx, r.Home), db, mustCard(t, db, id), obj, channels, pos, map[string]int{}, nil)
				if err != nil || got != ch.ID {
					t.Fatalf("launch %s got %q, %v", id, got, err)
				}
				a := subscriptionAttempt(t, db, id)
				if rec := a.RouteReason.Balance; rec == nil || !rec.Applied || rec.ChosenPool != "alpha" ||
					len(rec.Pools) != 1 || rec.Pools[0].State != "unmeasured" {
					t.Fatalf("dispatch balance %+v", rec)
				}
				occupancy(1) // same tick
				check(r.ensureBalanceOccupancy(ctx, db, channels, nil))
				occupancy(1) // reloaded from SQLite
				return a
			}
			finish := func(a model.Attempt, outcome model.Outcome) {
				t.Helper()
				card := mustCard(t, db, a.Card)
				a.EndedAt = *now
				if outcome != model.OutcomePassed {
					a.ErrorClass, a.ErrorExcerpt = tc.class, "HTTP 429: usage limit reached"
					check(r.observePoolFailure(ctx, db, a))
				}
				check(r.deliver(ctx, db, &card, &a, harvest.Result{Outcome: outcome}))
				check(r.ensureBalanceOccupancy(ctx, db, channels, nil))
				occupancy(0)
			}

			first := launch("first")
			finish(first, tc.outcome)
			subscriptionCard(t, db, objID, "other", model.TierT2, model.KindDev, "")
			competitor := model.Attempt{ID: "competitor", Card: "other", Route: first.Route}
			*now = now.Add(quota.ExhaustionRecheckCooldown - time.Second)
			if !quota.ActiveExhaustion(r.Home, pool, *now).Blocks(pool, first.Route.Model) {
				t.Fatal("exhaustion did not block during cooldown")
			}
			if ok, err := r.claimPoolRecheck(ctx, db, competitor); err != nil || ok {
				t.Fatalf("admitted during cooldown: %v, %v", ok, err)
			}
			*now = now.Add(time.Second)
			probe := launch("probe")
			if !quota.OwnsPoolProbe(r.Home, pool, probe.ID, *now) {
				t.Fatal("first attempt after cooldown must own the probe")
			}
			if ok, err := r.claimPoolRecheck(ctx, db, competitor); err != nil || ok {
				t.Fatalf("competing probe admitted: %v, %v", ok, err)
			}
			finish(probe, model.OutcomePassed)
			recovered := launch("recovered")
			if quota.OwnsPoolProbe(r.Home, pool, recovered.ID, *now) {
				t.Fatal("successful probe did not restore ordinary dispatch")
			}
		})
	}
}

func checkConcurrentPoolAdmission(t *testing.T, r *Runner, db *store.Store, obj string, now time.Time) {
	t.Helper()
	ctx := t.Context()
	db2, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db2.Close() })

	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, reserveMaxAge := r.liveBalanceAdmissionConfig(channels)
	cardA := model.Card{ID: "c2-a", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	cardB := model.Card{ID: "c2-b", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &cardA); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &cardB); err != nil {
		t.Fatal(err)
	}
	rt := model.Route{Channel: "alpha", Model: "workhorse"}
	reason := model.RouteReason{ActualTier: model.TierT2, Balance: &model.BalanceRecord{Applied: true, ChosenPool: "alpha"}}

	stores := []*store.Store{db, db2}
	cards := []model.Card{cardA, cardB}
	errs := make([]error, 2)
	started := make([]bool, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for i := range 2 {
		go func(i int) {
			defer wg.Done()
			errs[i] = stores[i].WithWriteTx(ctx, func(tx context.Context) error {
				if err := r.verifyPoolAdmissionTx(tx, stores[i], channels, policy, reserveMaxAge, cards[i], rt, reason, now); err != nil {
					return err
				}
				attempt := model.Attempt{ID: "att2-" + cards[i].ID, Card: cards[i].ID, Route: rt, RouteReason: reason, StartedAt: now}
				if err := stores[i].CreateAttempt(tx, &attempt); err != nil {
					return err
				}
				started[i] = true
				return nil
			})
		}(i)
	}
	wg.Wait()
	ok, refused := 0, 0
	for i := range 2 {
		if errs[i] == nil && started[i] {
			ok++
		} else if errors.Is(errs[i], errPoolReservationChanged) {
			refused++
		} else {
			t.Fatalf("store %d: started=%v err=%v", i, started[i], errs[i])
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("want 1 admit and 1 refuse across two stores, got ok=%d refused=%d errs=%v", ok, refused, errs)
	}
}
