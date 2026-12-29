package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func subscriptionDispatch(t *testing.T) (*Runner, *store.Store, string, *time.Time) {
	t.Helper()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	now := time.Now().UTC().Truncate(time.Second)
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
	return r, db, obj, &now
}

func subscriptionConfig(t *testing.T, home, config string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"schedules":[],"subscription_routing":`+config+`}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSpikeRetrySkipsPoolRecheckExclusion(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ch := model.Channel{ID: "shared", Runner: model.RunnerFake, Models: []string{"chat", "first-exec", "next-exec"}, Health: model.HealthOK}
	card := model.Card{ID: "spike", Objective: objID, Kind: model.KindSpike, Channel: ch.ID, Tier: model.TierT2, Status: model.CardReady}
	ctx := t.Context()
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	rows := []model.Positioning{
		{Model: "first-exec", Capabilities: []string{"exec"}},
		{Model: "next-exec", Capabilities: []string{"exec"}},
	}
	excluded := map[model.Route]bool{{Channel: ch.ID, Model: "first-exec"}: true}
	ctx = context.WithValue(ctx, recheckExclusionsKey{}, excluded)
	selectRetry := func(obj model.Objective, card model.Card) {
		t.Helper()
		rt, why, _, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, rows, nil, nil, model.TierT2)
		if err != nil || settled || rt != (model.Route{Channel: ch.ID, Model: "next-exec"}) ||
			len(why.Filtered) != 2 || why.Filtered[1].Reason != route.ReasonExhaustionPool {
			t.Fatalf("retry chose %+v, reason %+v, settled %t: %v", rt, why, settled, err)
		}
	}
	selectRetry(obj, card)
	if err := db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + card.ID, Type: "retry_backoff",
		Data: json.RawMessage(`{"channel":"shared","pin":""}`)}); err != nil {
		t.Fatal(err)
	}
	pinnedObjective := obj
	pinnedObjective.Channel = ch.ID
	selectRetry(pinnedObjective, card)
	rt, why, _, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, rows, nil, nil, model.TierT2)
	if err != nil || settled || rt != (model.Route{Channel: ch.ID, Model: "next-exec"}) ||
		len(why.Filtered) != 2 || why.Filtered[1].Reason != route.ReasonExhaustionPool {
		t.Fatalf("retry chose %+v, reason %+v, settled %t: %v", rt, why, settled, err)
	}
	excluded[rt] = true
	other := model.Channel{ID: "other", Runner: model.RunnerFake, Models: []string{"fallback"}, Health: model.HealthOK}
	rows = append(rows, model.Positioning{Model: "fallback", Tiers: []model.Tier{model.TierT2}, Capabilities: []string{"exec"}})
	rt, why, _, settled, err = r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch, other}, rows, nil, nil, model.TierT2)
	if err != nil || settled || rt != (model.Route{Channel: other.ID, Model: "fallback"}) {
		t.Fatalf("automatic retry with no eligible model on original channel chose %+v, reason %+v, settled %t: %v", rt, why, settled, err)
	}

	failed := model.Channel{ID: "failed", Models: []string{"failed-exec"}, Health: model.HealthOK}
	prior := model.Attempt{ID: "prior", Card: card.ID, Route: model.Route{Channel: failed.ID, Model: failed.Models[0]},
		Outcome: model.OutcomeQuotaHit, EndedAt: now.Add(-time.Second)}
	if err := db.CreateAttempt(ctx, &prior); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + card.ID, Type: "auto_route",
		Data: json.RawMessage(`{"channel":"shared","exclude":"failed","attempt":"prior"}`)}); err != nil {
		t.Fatal(err)
	}
	obj.Channel = failed.ID
	rows = append(rows, model.Positioning{Model: failed.Models[0], Tiers: []model.Tier{model.TierT2}, Capabilities: []string{"exec"}})
	rt, why, _, settled, err = r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch, failed, other}, rows, nil, nil, model.TierT2)
	if err != nil || settled || rt != (model.Route{Channel: other.ID, Model: "fallback"}) ||
		!slices.Contains(why.Filtered, model.FilteredCandidate{Channel: failed.ID, Model: failed.Models[0], Reason: route.ReasonPriorFailure}) {
		t.Fatalf("automatic fallback restored excluded objective route: %+v, reason %+v, settled %t: %v", rt, why, settled, err)
	}
}

func writeSubscription(t *testing.T, home string, db *store.Store, id string, captured, reset time.Time, remaining float64) {
	t.Helper()
	ch, err := db.GetChannel(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	s := quota.Subscription{Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: captured,
		Windows: []quota.SubscriptionWindow{{Name: "weekly", Remaining: &remaining, ResetAt: reset, WindowMinutes: 10080}}}
	if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, captured); err != nil {
		t.Fatal(err)
	}
}

func subscriptionCard(t *testing.T, db *store.Store, obj, id string, tier model.Tier, kind model.CardKind, author string) {
	t.Helper()
	if err := db.CreateCard(t.Context(), &model.Card{ID: id, Objective: obj, Kind: kind, Tier: tier, AuthorFamily: author, Status: model.CardReady}); err != nil {
		t.Fatal(err)
	}
}

func subscriptionAttempt(t *testing.T, db *store.Store, id string) model.Attempt {
	t.Helper()
	a, err := db.ListAttempts(t.Context(), id)
	if err != nil || len(a) != 1 {
		t.Fatalf("%s: expected one attempt, got %+v / %v", id, a, err)
	}
	return a[0]
}

func TestCursorExhaustionPoolOnlyBlocksFailedAutomaticModel(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "cursor", modelName: "grok-4.7-high", pref: 1})
	ch, err := db.GetChannel(ctx, "cursor")
	if err != nil {
		t.Fatal(err)
	}
	ch.Runner, ch.Models = model.RunnerCursor, append(ch.Models, "auto")
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(`{"schedules":[],"channel_billing":{"cursor":"subscription"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePositioning(ctx, &model.Positioning{ID: "cursor-auto", Model: "auto",
		Family: ch.Family, Tiers: []model.Tier{model.TierT1}, Preference: 2}); err != nil {
		t.Fatal(err)
	}
	const diagnostic = "ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto for more requests."
	dir := t.TempDir()
	promptPath, outputPath := filepath.Join(dir, "prompt.txt"), filepath.Join(dir, "output.log")
	if err := os.WriteFile(promptPath, []byte("Task:\n"+diagnostic), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outputPath, []byte("/goal Task:\n"+diagnostic+"\nHTTP 429: Too Many Requests"), 0600); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: filepath.Base(dir), Route: model.Route{Channel: ch.ID, Model: ch.Models[0]}, EndedAt: *now,
		PromptPath: promptPath, ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: diagnostic}
	if err := r.observePoolFailure(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	if quota.ActiveExhaustion(r.Home, pool, *now).Blocks(pool, a.Route.Model) {
		t.Fatal("prompt echo and HTTP 429 exhausted the model")
	}
	if err := os.WriteFile(outputPath, []byte(diagnostic), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.observePoolFailure(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "cursor-work", Objective: objID, Tier: model.TierT1, Kind: model.KindDev, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	got, reason, _, _, err := r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, rows, nil, nil, "")
	if err != nil || got.Model != "auto" || !slices.ContainsFunc(reason.Filtered, func(f model.FilteredCandidate) bool {
		return f.Model == a.Route.Model && f.Reason == route.ReasonExhaustionPool
	}) {
		t.Fatalf("automatic route = %+v, reason = %+v, err = %v", got, reason, err)
	}
	card.Channel, card.Model = ch.ID, a.Route.Model
	got, _, _, _, err = r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, rows, nil, nil, "")
	if err != nil || got.Model != a.Route.Model {
		t.Fatalf("explicit route = %+v, err = %v", got, err)
	}
}

func TestSuspectedPoolPreservesCapableObjectivePin(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "cursor", modelName: "limited", pref: 1})
	ch, err := db.GetChannel(ctx, "cursor")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Channel, obj.Model = ch.ID, "limited"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pos[0].Capabilities = []string{"web"}
	if err := db.UpdatePositioning(ctx, &pos[0]); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	if err := quota.ObserveSuspectedExhaustion(r.Home, pool, "limited", "failed", *now, true, false, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "objective-pin", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, Requires: []string{"web"}}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	target := model.Route{Channel: ch.ID, Model: "limited"}
	picked, reason, err := route.Select(ctx, launchRequest(card, obj, []model.Channel{ch}, pos, nil, nil, "", *now))
	if err != nil || picked != target {
		t.Fatalf("selector rejected the objective pin: %+v, %v", picked, err)
	}
	a := model.Attempt{ID: "objective-pin-attempt", Card: card.ID, Route: target, RouteReason: reason}
	if ok, err := r.claimPoolRecheck(ctx, db, a); err != nil || !ok {
		t.Fatalf("claim rejected the objective pin: %v, %v", ok, err)
	}
	if err := r.preparedPoolRefusal(ctx, db, card, ch, a); err != nil {
		t.Fatalf("resume rejected the objective pin: %v", err)
	}
	t.Run("legacy preparation", func(t *testing.T) {
		d := dispatchExpectation(card, obj, "", []model.Channel{ch}, pos)
		a.RouteReason.PinSelected, a.RouteReason.Dispatch = nil, &d
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		prepared, err := db.GetAttempt(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.preparedPoolRefusal(ctx, db, card, ch, prepared); err != nil {
			t.Fatalf("resume refused a prepared legacy objective pin: %v", err)
		}
		if allowed, err := r.claimPoolRecheck(ctx, db, prepared); err != nil || !allowed {
			t.Fatalf("claim refused a prepared legacy objective pin: %v, %v", allowed, err)
		}
		notPinned := false
		prepared.RouteReason.PinSelected = &notPinned
		if err := r.preparedPoolRefusal(ctx, db, card, ch, prepared); !errors.Is(err, route.ErrNoCandidate) {
			t.Fatalf("legacy expectation overrode a recorded automatic selection: %v", err)
		}
	})
}

func TestSuspectedPoolDoesNotReviveDiscardedObjectiveModelPin(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	for _, id := range []string{"author", "reviewer"} {
		ch := model.Channel{ID: id, Family: id, Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"shared"}}
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	pos := model.Positioning{ID: "shared", Model: "shared", Tiers: []model.Tier{model.TierT2}}
	if err := db.CreatePositioning(ctx, &pos); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Model = "shared"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "review-pin", Objective: objID, Kind: model.KindReview, Tier: model.TierT2, Status: model.CardReady, AuthorFamily: "author"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := model.Route{Channel: "reviewer", Model: "shared"}
	got, reason, _, _, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, []model.Positioning{pos}, nil, nil, "")
	if err != nil || got != target {
		t.Fatalf("expected automatic independent reviewer: %+v, %v", got, err)
	}
	ch, _ := channelByID(channels, target.Channel)
	if err := quota.ObserveSuspectedExhaustion(r.Home, quota.PoolForChannel(r.Home, ch), target.Model, "failed", *now, true, false, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "automatic-review", Card: card.ID, Route: target, RouteReason: reason}
	if allowed, err := r.claimPoolRecheck(ctx, db, a); err != nil || allowed {
		t.Fatalf("discarded objective model exempted the automatic reviewer: %v, %v", allowed, err)
	}
}

func TestSuspectedPoolPreservesPinOnAlternateModelCarrier(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "first", modelName: "shared", pref: 1})
	addPinChannel(t, db, pinChannel{id: "second", modelName: "shared", pref: 2})
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pos, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Model = "shared"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "alternate-carrier", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	ledger := quota.New()
	ledger.SetClock(func() time.Time { return *now })
	if err := ledger.ObserveLimit(ctx, "first", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	ch, _ := channelByID(channels, "second")
	pool := quota.PoolForChannel(r.Home, ch)
	if err := quota.ObserveSuspectedExhaustion(r.Home, pool, "shared", "failed", *now, true, false, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	started, err := r.launchCard(ctx, db, card, obj, channels, pos, map[string]int{}, ledger)
	if err != nil || started != ch.ID {
		t.Fatalf("adopted model pin failed to start on its available carrier: %q %v", started, err)
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) != 1 || attempts[0].RouteReason.PinSelected == nil || !*attempts[0].RouteReason.PinSelected {
		t.Fatalf("prepared attempt did not retain the adopted pin: %+v, %v", attempts, err)
	}
	if err := r.preparedPoolRefusal(ctx, db, card, ch, attempts[0]); err != nil {
		t.Fatalf("resume refused the adopted pin: %v", err)
	}
}

func TestSuspectedPoolModelPinPrefersHealthyAlternateCarrier(t *testing.T) {
	for _, tc := range []struct {
		name         string
		allSuspected bool
		want         string
	}{
		{name: "healthy alternate", want: "second"},
		{name: "all carriers suspected", allSuspected: true, want: "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			ctx := t.Context()
			addPinChannel(t, db, pinChannel{id: "first", modelName: "shared", pref: 1})
			addPinChannel(t, db, pinChannel{id: "second", modelName: "shared", pref: 2})
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pos, err := db.ListPositioning(ctx)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			obj.Model = "shared"
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "suspected-carrier", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			blocked := []string{"first"}
			if tc.allSuspected {
				blocked = append(blocked, "second")
			}
			for _, id := range blocked {
				ch, _ := channelByID(channels, id)
				if err := quota.ObserveSuspectedExhaustion(r.Home, quota.PoolForChannel(r.Home, ch), "shared", "failed-"+id, *now, true, false, 1, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			started, err := r.launchCard(ctx, db, card, obj, channels, pos, map[string]int{}, nil)
			if err != nil || started != tc.want {
				t.Fatalf("model pin started %q, err %v; want %q", started, err, tc.want)
			}
		})
	}
}

func TestExhaustionPoolConfirmedModelPinStaysBlocked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		alternate bool
	}{
		{name: "healthy alternate", alternate: true},
		{name: "no available carrier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, objID, now := subscriptionDispatch(t)
			ctx := t.Context()
			addPinChannel(t, db, pinChannel{id: "first", modelName: "shared", pref: 1})
			if tc.alternate {
				addPinChannel(t, db, pinChannel{id: "second", modelName: "shared", pref: 2})
			}
			channels, err := db.ListChannels(ctx)
			if err != nil {
				t.Fatal(err)
			}
			pos, err := db.ListPositioning(ctx)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := db.GetObjective(ctx, objID)
			if err != nil {
				t.Fatal(err)
			}
			obj.Model = "shared"
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "confirmed-carrier", Objective: objID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			first, _ := channelByID(channels, "first")
			if err := quota.ObserveModelExhaustionForRecheck(r.Home, quota.PoolForChannel(r.Home, first), "shared", "confirmed", *now, time.Hour); err != nil {
				t.Fatal(err)
			}
			rt, reason, _, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, model.TierT2)
			if tc.alternate {
				if err != nil || settled || rt != (model.Route{Channel: "second", Model: "shared"}) {
					t.Fatalf("confirmed exhaustion chose %+v, settled %t, err %v", rt, settled, err)
				}
				return
			}
			blocked := model.FilteredCandidate{Channel: "first", Model: "shared", Reason: route.ReasonExhaustionPool}
			if !errors.Is(err, route.ErrNoCandidate) || settled || !slices.Contains(reason.Filtered, blocked) {
				t.Fatalf("confirmed exhaustion was bypassed: route %+v, reason %+v, settled %t, err %v", rt, reason, settled, err)
			}
		})
	}
}

func TestExhaustionPoolAdoptedModelPinClonesExcludedScopes(t *testing.T) {
	r := New(t.TempDir())
	shared := quota.ExhaustionScopes{"model:shared": true}
	policy := &route.SubscriptionPolicy{PoolBlocks: map[string]route.PoolBlock{
		"first": {Scopes: shared},
	}}
	excluded := map[model.Route]bool{{Channel: "first", Model: "next"}: true}
	ctx := context.WithValue(t.Context(), recheckExclusionsKey{}, excluded)
	got := r.adoptedModelPinPoolPolicy(ctx, policy)
	if policy.PoolBlocked("first", "next") {
		t.Fatal("recheck exclusion mutated the input policy")
	}
	if !got.PoolBlocked("first", "next") || !got.PoolBlocked("first", "shared") {
		t.Fatalf("cloned policy lost a required block: %+v", got.PoolBlocks)
	}
}

func TestExhaustionPoolDispatchPaths(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "spent", modelName: "shared", pref: 1})
	addPinChannel(t, db, pinChannel{id: "alternate", modelName: "shared", pref: 2})
	addPinChannel(t, db, pinChannel{id: "classifier", modelName: "classification", pref: 1})
	ch, err := db.GetChannel(ctx, "spent")
	if err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{Route: model.Route{Channel: ch.ID, Model: "shared"}, EndedAt: *now,
		ErrorClass: model.ErrorQuotaHit, ErrorExcerpt: "HTTP 429: Too Many Requests"}
	if err := r.observePoolFailure(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	pool := quota.PoolForChannel(r.Home, ch)
	if quota.ActiveExhaustion(r.Home, pool, *now).Blocks(pool, "shared") {
		t.Fatal("bare 429 exhausted the pool")
	}
	a.ErrorExcerpt = "HTTP 429: usage limit reached"
	if err := r.observePoolFailure(ctx, db, a); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The synthetic classifier is tested separately from the route candidates.
	channels = slices.DeleteFunc(channels, func(ch model.Channel) bool { return ch.ID == "classifier" })
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, event, payload, want string
		held                     bool
	}{
		{id: "manual", want: "spent"},
		{id: "retry", event: "retry_backoff", payload: `{"channel":"spent","pin":""}`, want: "alternate"},
		{id: "auto", event: "auto_route", payload: `{"channel":"spent","pin":""}`, want: "alternate"},
		{id: "saved", event: model.EventLaunchFailed, payload: `{"channel":"spent","model":"shared"}`, want: "alternate"},
		{id: "held", held: true, want: ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			card := model.Card{ID: tc.id, Objective: objID, Tier: model.TierT1, Kind: model.KindDev, Status: model.CardReady, Channel: "spent"}
			if tc.id == "saved" {
				card.Channel = ""
			}
			if tc.held {
				card.Kind = model.KindReview
				card.Body = loop.AppendReviewHold("", model.TierT1, "spent", "shared")
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if tc.event != "" {
				if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: tc.event, Data: json.RawMessage(tc.payload)}); err != nil {
					t.Fatal(err)
				}
			}
			got, reason, _, _, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, rows, nil, nil, "")
			if got.Channel != tc.want || (tc.want == "" && !errors.Is(err, route.ErrNoCandidate)) || (tc.want != "" && err != nil) {
				t.Fatalf("route=%+v, err=%v reason=%+v", got, err, reason)
			}
			if tc.id != "manual" && !slices.ContainsFunc(reason.Filtered, func(f model.FilteredCandidate) bool { return f.Reason == route.ReasonExhaustionPool }) {
				t.Fatalf("missing pool refusal: %+v", reason.Filtered)
			}
		})
	}
	classifier, err := db.GetChannel(ctx, "classifier")
	if err != nil {
		t.Fatal(err)
	}
	if err := quota.ObserveRuntimeExhaustion(r.Home, quota.PoolForChannel(r.Home, classifier), "classification", *now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	_, err = r.productionClassify(withClassifyCard(ctx, "manual"), classifier.ID, "must not launch")
	if err == nil || err.Error() != route.ReasonExhaustionPool {
		t.Fatalf("classifier was not intercepted: %v", err)
	}
	if a, err := db.ListAttempts(ctx, "cls-manual"); err != nil || len(a) != 0 {
		t.Fatalf("classifier side attempt exists: %+v %v", a, err)
	}
}

func TestExhaustionPoolBlocksPreparedAutomaticResume(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "spent", modelName: "shared", pref: 1})
	ch, err := db.GetChannel(ctx, "spent")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	p := quota.PoolForChannel(r.Home, ch)
	if err := quota.ObserveRuntimeExhaustion(r.Home, p, "shared", *now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "prepared", Objective: objID, Kind: model.KindDev, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "shared"}}
	_, err = r.resumeAttempt(ctx, db, card, obj, &attempt)
	var refusal subscriptionNoCandidate
	if !errors.As(err, &refusal) || len(refusal.reason.Filtered) != 1 || refusal.reason.Filtered[0].Reason != route.ReasonExhaustionPool {
		t.Fatalf("prepared automatic attempt was not stopped: %v", err)
	}
	card.Channel = ch.ID
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := r.preparedPoolRefusal(ctx, db, card, ch, attempt); err != nil {
		t.Fatalf("explicit pin refused: %v", err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: "retry_backoff", Data: json.RawMessage(`{"channel":"spent","pin":""}`)}); err != nil {
		t.Fatal(err)
	}
	if err := r.preparedPoolRefusal(ctx, db, card, ch, attempt); !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("internal retry escaped: %v", err)
	}
}

func TestExhaustionPoolBlocksReleasedPinReplacement(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "spent", modelName: "shared", pref: 1})
	ch, err := db.GetChannel(ctx, "spent")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "replacement", Objective: objID, Kind: model.KindDev, Status: model.CardReady, Channel: ch.ID, Model: "shared"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := appendPinRelease(ctx, db, *now, card.ID, pinRelease{released: true, channel: "unavailable"}, model.Route{Channel: card.Channel, Model: card.Model}); err != nil {
		t.Fatal(err)
	}
	if err := quota.ObserveRuntimeExhaustion(r.Home, quota.PoolForChannel(r.Home, ch), card.Model, *now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, nil, nil, nil, ""); !errors.Is(err, route.ErrNoCandidate) {
		t.Fatalf("scheduler-written replacement bypassed its pool: %v", err)
	}
}

func TestExhaustionPoolDoesNotReviveReleasedObjectivePin(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := t.Context()
	addPinChannel(t, db, pinChannel{id: "original", modelName: "shared", pref: 1})
	addPinChannel(t, db, pinChannel{id: "spent", modelName: "shared", pref: 2})
	addPinChannel(t, db, pinChannel{id: "alternate", modelName: "shared", pref: 3})
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	obj.Channel = "original"
	card := model.Card{ID: "replacement", Objective: objID, Kind: model.KindDev, Tier: model.TierT1,
		Status: model.CardReady, Channel: "spent", Model: "shared"}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := appendPinRelease(ctx, db, *now, card.ID, pinRelease{released: true, channel: obj.Channel, reason: route.ReasonBlocked},
		model.Route{Channel: card.Channel, Model: card.Model}); err != nil {
		t.Fatal(err)
	}
	ledger := quota.New()
	ledger.SetClock(func() time.Time { return *now })
	for _, ch := range channels {
		ledger.Configure(ch)
		if ch.ID == card.Channel {
			if err := quota.ObserveRuntimeExhaustion(r.Home, quota.PoolForChannel(r.Home, ch), card.Model, *now, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := ledger.ObserveLimit(ctx, obj.Channel, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _, _, _, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, rows, nil, ledger, "")
	if err != nil || got.Channel != "alternate" {
		t.Fatalf("want alternate instead of blocked original, got %+v, %v", got, err)
	}
	obj.Channel = "spent"
	got, _, _, _, err = r.chooseLaunchRoute(ctx, db, card, obj, channels, rows, nil, ledger, "")
	if err != nil || got.Channel != "spent" {
		t.Fatalf("new objective pin should still override the pool, got %+v, %v", got, err)
	}
}

func TestSubscriptionDispatchHoldLifecycle(t *testing.T) {
	for _, release := range []string{"expiry", "off", "clear", "recovery"} {
		t.Run(release, func(t *testing.T) {
			ctx := t.Context()
			r, db, obj, now := subscriptionDispatch(t)
			subscriptionConfig(t, r.Home, `{"redline_mode":"enforce"}`)
			addPinChannel(t, db, pinChannel{id: "primary", modelName: "m", pref: 1, redline: .10})
			addClassifierChannel(t, db)
			r.Classify = func(context.Context, string, string) (string, error) {
				return "TIER: T1\nREASON: synthetic classification\n", nil
			}
			reset := now.Add(time.Hour)
			writeSubscription(t, r.Home, db, "primary", *now, reset, .05)
			subscriptionCard(t, db, obj, "work", model.TierNone, model.KindDev, "")
			key := quota.SubscriptionKey("primary", "primary")
			blocked := func() {
				t.Helper()
				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				card, err := db.GetCard(ctx, "work")
				a, aerr := db.ListAttempts(ctx, "work")
				if err != nil || aerr != nil || card.Status != model.CardReady || len(a) != 0 {
					t.Fatalf("not ready without attempts: %+v %+v %v %v", card, a, err, aerr)
				}
			}
			blocked()
			*now = now.Add(20 * time.Minute)
			blocked()
			hold, err := quota.ReadRedlineHold(r.Home, key)
			if err != nil || hold == nil || !hold.ResetAt.Equal(reset) {
				t.Fatalf("hold=%+v err=%v", hold, err)
			}
			events, err := db.ListEvents(ctx, "card:work")
			if err != nil || len(events) != 1 || events[0].Type != EventRouteNoCandidate ||
				!strings.Contains(string(events[0].Data), "subscription_redline") ||
				!strings.Contains(string(events[0].Data), `"tier":"T1"`) ||
				!strings.Contains(string(events[0].Data), reset.Format(time.RFC3339)) {
				t.Fatalf("deduplicated no-candidate with reset_at missing: %+v %v", events, err)
			}
			switch release {
			case "expiry":
				*now = reset
			case "off":
				subscriptionConfig(t, r.Home, `{"mode":"off","redline_mode":"off","reset_boost_mode":"off"}`)
			case "clear":
				if err := quota.DeleteRedlineHold(r.Home, key); err != nil {
					t.Fatal(err)
				}
			case "recovery":
				writeSubscription(t, r.Home, db, "primary", *now, reset, .8)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			a := subscriptionAttempt(t, db, "work")
			if a.Route.Channel != "primary" || ((release == "off") != (len(a.RouteReason.Subscription) == 0)) {
				t.Fatalf("release did not dispatch with expected evidence: %+v", a.RouteReason)
			}
			hold, err = quota.ReadRedlineHold(r.Home, key)
			if err != nil || (hold != nil) != (release == "off") {
				t.Fatalf("hold=%+v err=%v after %s", hold, err, release)
			}
			events, err = db.ListEvents(ctx, key)
			wantEvents := 1
			if release == "expiry" || release == "recovery" {
				wantEvents = 2
			}
			if err != nil || len(events) != wantEvents || events[0].Type != "subscription_redline_hold" ||
				(wantEvents == 2 && events[1].Type != "subscription_redline_released") {
				t.Fatalf("hold episode events: %+v %v", events, err)
			}
			ch, err := db.GetChannel(ctx, "primary")
			if err != nil || ch.Health != model.HealthOK || len(ch.QuotaWindows) != 0 {
				t.Fatalf("subscription modified channel health/quota: %+v %v", ch, err)
			}
			all, err := db.ListEvents(ctx, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range all {
				if e.Type == "quota_block" || e.Type == "unavailable_strike" {
					t.Fatalf("subscription was treated as a failure: %+v", e)
				}
			}
		})
	}
}

func TestSubscriptionRuleDispatchHoldLifecycle(t *testing.T) {
	for _, release := range []string{"expiry", "off", "mapping_changed", "fresh_recovery"} {
		t.Run(release, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			ctx := t.Context()
			const active = `{"rules":[{"id":"agy-week","mode":"on","match":{"channel":"agy","models":["gemini-*"],"provider":"antigravity","source":"cli","window":{"id":"gemini-weekly","period":"weekly"}},"exclude_below":0.05}]}`
			subscriptionConfig(t, r.Home, active)
			addPinChannel(t, db, pinChannel{id: "agy", modelName: "gemini-4-neon-xhigh", pref: 1})
			ch, err := db.GetChannel(ctx, "agy")
			if err != nil {
				t.Fatal(err)
			}
			const provider = "antigravity"
			if _, err := quota.SaveMappingConfirmation(r.Home, ch, provider, *now); err != nil {
				t.Fatal(err)
			}
			reset := now.Add(time.Hour)
			write := func(remaining float64) {
				t.Helper()
				s := quota.Subscription{Provider: provider, Source: "cli", CapturedAt: *now, Windows: []quota.SubscriptionWindow{
					{ID: "gemini-weekly", Period: "weekly", Remaining: &remaining, ResetAt: reset},
				}}
				if err := quota.SaveSubscription(r.Home, ch.SourceGroup, ch.ID, s); err != nil {
					t.Fatal(err)
				}
			}
			write(.04)
			subscriptionCard(t, db, obj, "work", model.TierT1, model.KindDev, "")
			sim, err := r.SimulateRoute(ctx, db, "work", "current")
			if err != nil || sim.Current == nil || sim.Current.Route.Channel != "" ||
				len(sim.Current.Reason.SubscriptionRules) != 1 || sim.Current.Reason.SubscriptionRules[0].Latched {
				t.Fatalf("wrong initial preview: %+v %v", sim.Current, err)
			}
			holds := func() []string {
				t.Helper()
				files, err := filepath.Glob(filepath.Join(r.Home, "subscription-usage", "rule-hold-*.json"))
				if err != nil {
					t.Fatal(err)
				}
				return files
			}
			if len(holds()) != 0 {
				t.Fatal("simulation wrote a hold")
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			files := holds()
			if len(files) != 1 {
				t.Fatalf("expected one model-window hold: %v", files)
			}
			info, err := os.Stat(files[0])
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatalf("hold permissions: %v", info.Mode().Perm())
			}
			*now = now.Add(20 * time.Minute)
			sim, err = r.SimulateRoute(ctx, db, "work", "current")
			if err != nil || sim.Current == nil || sim.Current.Route.Channel != "" ||
				len(sim.Current.Reason.SubscriptionRules) != 1 || !sim.Current.Reason.SubscriptionRules[0].Latched {
				t.Fatalf("stale snapshot lost hold: %+v %v", sim.Current, err)
			}
			switch release {
			case "expiry":
				*now = reset
			case "off":
				subscriptionConfig(t, r.Home, strings.Replace(active, `"mode":"on"`, `"mode":"off"`, 1))
			case "mapping_changed":
				if err := quota.RevokeMappingConfirmation(r.Home, ch); err != nil {
					t.Fatal(err)
				}
			case "fresh_recovery":
				write(.30)
			}
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			a := subscriptionAttempt(t, db, "work")
			if a.Route.Channel != ch.ID || len(a.RouteReason.SubscriptionRules) != 0 {
				t.Fatalf("rule remained active after release: %+v", a)
			}
		})
	}
}

func TestSubscriptionGrokExhaustionWaitsForFreshBalance(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	ctx := t.Context()
	subscriptionConfig(t, r.Home, `{"redline_mode":"enforce"}`)
	addPinChannel(t, db, pinChannel{id: "grok", modelName: "grok-4.7", pref: 1})
	ch, err := db.GetChannel(ctx, "grok")
	if err != nil {
		t.Fatal(err)
	}
	ch.Runner = model.RunnerGrok
	if err := db.UpdateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(`{"schedules":[],"channel_billing":{"grok":"subscription"},"subscription_routing":{"redline_mode":"enforce"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	subscriptionCard(t, db, obj, "work", model.TierT1, model.KindDev, "")
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	a := subscriptionAttempt(t, db, "work")
	code := 1
	a.PID, a.Exit, a.EndedAt = 0, &code, *now
	a.ErrorClass = model.ErrorSubscriptionExhausted
	a.ErrorExcerpt = "API error (status 402 Payment Required): Grok Build usage balance exhausted"
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	card, err := db.GetCard(ctx, "work")
	if err != nil || card.Status != model.CardWaiting {
		t.Fatalf("work should wait for subscription recovery: %+v %v", card, err)
	}
	stored, err := db.GetChannel(ctx, ch.ID)
	if err != nil || stored.Health != ch.Health || stored.LastError != ch.LastError {
		t.Fatalf("channel changed health: %+v %v", stored, err)
	}
	events, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == "quota_block" || e.Type == "unavailable_strike" {
			t.Fatalf("unexpected %s", e.Type)
		}
	}
	subscriptionCard(t, db, obj, "next", model.TierT1, model.KindDev, "")
	sim, err := r.SimulateRoute(ctx, db, "next", "current")
	if err != nil || sim.Current == nil || sim.Current.Route.Channel != "" || len(sim.Current.Reason.Subscription) != 1 ||
		sim.Current.Reason.Subscription[0].RedlineSource != quota.GrokBalanceExhausted {
		t.Fatalf("wrong exhaustion preview %+v (%v)", sim.Current, err)
	}
	*now = now.Add(time.Hour)
	remaining := .4
	s := quota.Subscription{Provider: "grok", Source: "grok-cli", CapturedAt: *now, Windows: []quota.SubscriptionWindow{
		{ID: "primary", Remaining: &remaining},
	}}
	if _, err := quota.SaveMappingConfirmation(r.Home, ch, s.Provider, *now); err != nil {
		t.Fatal(err)
	}
	if err := quota.SaveSubscription(r.Home, ch.SourceGroup, ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "work")
	if err != nil || len(attempts) != 2 {
		t.Fatalf("expected a retry after replenishment: %+v %v", attempts, err)
	}
	files, err := filepath.Glob(filepath.Join(r.Home, "subscription-usage", "exhaustion-*.json"))
	if err != nil || len(files) != 0 {
		t.Fatalf("recovery did not remove the hold: %v %v", files, err)
	}
}

func TestSubscriptionGrokHoldsRefreshWithinTick(t *testing.T) {
	r, db, _, now := subscriptionDispatch(t)
	subscriptionConfig(t, r.Home, `{"redline_mode":"enforce"}`)
	ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
	channels := []model.Channel{
		{ID: "first", Runner: model.RunnerGrok, Models: []string{"grok-4.7"}, Health: model.HealthOK},
		{ID: "second", Runner: model.RunnerGrok, Models: []string{"grok-4.7"}, Health: model.HealthOK},
	}
	for i := range channels {
		ch := &channels[i]
		if err := db.CreateChannel(ctx, ch); err != nil {
			t.Fatal(err)
		}
		if err := quota.SaveGrokExhaustion(r.Home, *ch, *now); err != nil {
			t.Fatal(err)
		}
		loop.InvalidateSubscriptionTick(ctx)
		p := loop.LoadSubscriptionPolicy(ctx, channels, *now)
		for _, held := range channels[:i+1] {
			if !p.Exhausted[held.ID] {
				t.Fatalf("hold missing in same tick: %s", held.ID)
			}
		}
	}
}

func TestSubscriptionGrokEarlierCarrierRecoversAfterSecondExhaustion(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	ctx := t.Context()
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(`{"schedules":[],"channel_billing":{"first":"subscription","second":"subscription"},"subscription_routing":{"redline_mode":"enforce"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"first", "second"} {
		addPinChannel(t, db, pinChannel{id: id, modelName: "grok-" + id, pref: i + 1})
		ch, err := db.GetChannel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		ch.Runner = model.RunnerGrok
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	}
	subscriptionCard(t, db, obj, "work", model.TierT1, model.KindDev, "")
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"first", "second"} {
		attempts, err := db.ListAttempts(ctx, "work")
		slices.SortFunc(attempts, func(a, b model.Attempt) int { return a.Index - b.Index })
		if err != nil || len(attempts) != i+1 || attempts[i].Route.Channel != id {
			t.Fatalf("attempts %+v: %v", attempts, err)
		}
		a := attempts[i]
		code := 1
		*now = now.Add(time.Second)
		a.PID, a.Exit, a.EndedAt = 0, &code, *now
		a.ErrorClass = model.ErrorSubscriptionExhausted
		if err := db.UpdateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	*now = now.Add(time.Second)
	ch, err := db.GetChannel(ctx, "first")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(r.Home, ch, "grok", *now); err != nil {
		t.Fatal(err)
	}
	remaining := .4
	if err := quota.SaveSubscription(r.Home, ch.SourceGroup, ch.ID, quota.Subscription{
		Provider: "grok", Source: "grok-cli", CapturedAt: *now, Windows: []quota.SubscriptionWindow{{ID: "primary", Remaining: &remaining}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	attempts, err := db.ListAttempts(ctx, "work")
	slices.SortFunc(attempts, func(a, b model.Attempt) int { return a.Index - b.Index })
	if err != nil || len(attempts) != 3 || attempts[2].Route.Channel != "first" {
		t.Fatalf("the cleared first carrier must be retried, got %+v: %v", attempts, err)
	}
}

func TestSubscriptionRuleAppliesToAutomaticFallbackDefault(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
	subscriptionConfig(t, r.Home, `{"rules":[{"id":"agy-week","mode":"on","match":{"channel":"agy","models":["gemini-*"],"provider":"antigravity","window":{"id":"primary"}},"exclude_below":0.05}]}`)
	ch := model.Channel{ID: "agy", Runner: model.RunnerAGY, Models: []string{"gemini-default", "claude-fallback"}, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(r.Home, ch, "antigravity", *now); err != nil {
		t.Fatal(err)
	}
	remaining := .04
	if err := quota.SaveSubscription(r.Home, "", ch.ID, quota.Subscription{Provider: "antigravity", Source: "cli",
		CapturedAt: *now, Windows: []quota.SubscriptionWindow{{ID: "primary", Remaining: &remaining, ResetAt: now.Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	loop.LoadSubscriptionPolicy(ctx, []model.Channel{ch}, *now)
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "work", Objective: objID, Tier: model.TierT1, Kind: model.KindDev, Channel: "agy", Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	rows := []model.Positioning{{Model: ch.Models[0], Tiers: []model.Tier{model.TierT1}}, {Model: ch.Models[1], Tiers: []model.Tier{model.TierT1}}}
	selectRoute := func() (model.Route, model.RouteReason) {
		t.Helper()
		rt, why, _, _, err := r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, rows, nil, nil, model.TierT1)
		if err != nil {
			t.Fatal(err)
		}
		return rt, why
	}
	if rt, _ := selectRoute(); rt.Model != ch.Models[0] {
		t.Fatalf("changed explicit pin: %+v", rt)
	}
	prior := model.Attempt{ID: "prior", Card: card.ID, Route: model.Route{Channel: "failed"}, Outcome: model.OutcomeQuotaHit, EndedAt: now.Add(-time.Second)}
	if err := db.CreateAttempt(ctx, &prior); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{TS: *now, Entity: "card:" + card.ID, Type: "auto_route",
		Data: json.RawMessage(`{"channel":"agy","model":"claude-fallback","exclude":"failed","attempt":"prior"}`)}); err != nil {
		t.Fatal(err)
	}
	rt, why := selectRoute()
	if rt.Model != ch.Models[1] || len(why.SubscriptionRules) != 1 || why.SubscriptionRules[0].Action != route.RuleExclude {
		t.Fatalf("fallback launched excluded default: %+v %+v", rt, why)
	}
	other := model.Channel{ID: "other", Runner: model.RunnerFake, Models: []string{"eligible"}, Health: model.HealthOK}
	failed := model.Channel{ID: "failed", Runner: model.RunnerFake, Models: []string{"already-failed"}, Health: model.HealthOK}
	rows = []model.Positioning{
		{Model: ch.Models[0], Tiers: []model.Tier{model.TierT1}},
		{Model: failed.Models[0], Tiers: []model.Tier{model.TierT1}, Preference: 1},
		{Model: other.Models[0], Tiers: []model.Tier{model.TierT1}, Preference: 2},
	}
	rt, _, _, _, err = r.chooseLaunchRoute(ctx, db, card, obj, []model.Channel{ch, failed, other}, rows, nil, nil, model.TierT1)
	if err != nil || rt.Channel != other.ID {
		t.Fatalf("fallback should move outside the failed chain: %+v %v", rt, err)
	}
}

func TestSubscriptionRuleAppliesToUnpinnedHeldReview(t *testing.T) {
	r, db, objID, now := subscriptionDispatch(t)
	ctx := loop.WithSubscriptionTick(t.Context(), r.Home)
	subscriptionConfig(t, r.Home, `{"rules":[{"id":"review-week","mode":"on","match":{"channel":"first","provider":"codex","window":{"id":"primary"}},"exclude_below":0.05}]}`)
	addPinChannel(t, db, pinChannel{id: "first", modelName: "one", pref: 1})
	addPinChannel(t, db, pinChannel{id: "second", modelName: "two", pref: 2})
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListPositioning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, objID)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := channelByID(channels, "first")
	if _, err := quota.SaveMappingConfirmation(r.Home, first, "codex", *now); err != nil {
		t.Fatal(err)
	}
	remaining := .04
	if err := quota.SaveSubscription(r.Home, first.SourceGroup, first.ID, quota.Subscription{
		Provider: "codex", Source: "codex-cli", CapturedAt: *now,
		Windows: []quota.SubscriptionWindow{{ID: "primary", Remaining: &remaining, ResetAt: now.Add(time.Hour)}},
	}); err != nil {
		t.Fatal(err)
	}
	loop.LoadSubscriptionPolicy(ctx, channels, *now)
	card := model.Card{ID: "rework-review", Objective: objID, Tier: model.TierT1, Kind: model.KindReview,
		Status: model.CardReady, Body: loop.AppendReviewHold("", model.TierT1, "", "")}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	rt, why, _, asked, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, rows, nil, nil, model.TierT1)
	if err != nil || asked || rt.Channel != "second" || len(why.SubscriptionRules) != 1 {
		t.Fatalf("unpinned held review used excluded channel: %+v %+v asked=%v err=%v", rt, why, asked, err)
	}
	card.Tier = model.TierT3
	card.Body = loop.AppendReviewHold("", model.TierT3, "", "")
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	rows = []model.Positioning{{Model: "one", Tiers: []model.Tier{model.TierT3}}}
	_, _, _, asked, err = r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{first}, rows, nil, nil, model.TierT3)
	var refusal subscriptionNoCandidate
	if asked || !errors.As(err, &refusal) {
		t.Fatalf("empty T1 fallback swallowed the T3 quota refusal: asked=%v err=%v", asked, err)
	}
	ctx = loop.WithSubscriptionTick(t.Context(), r.Home)
	loop.LoadSubscriptionPolicy(ctx, []model.Channel{first}, now.Add(time.Hour))
	rt, _, _, asked, err = r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{first}, rows, nil, nil, model.TierT3)
	if err != nil || asked || rt.Channel != first.ID {
		t.Fatalf("review did not recover on quota reset: %+v asked=%v err=%v", rt, asked, err)
	}
}

func TestSubscriptionFillDeduplicatesAcrossHeldChannels(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	subscriptionConfig(t, r.Home, `{"redline_mode":"enforce","default_redline":0.1}`)
	for _, id := range []string{"alpha", "beta"} {
		channelNear(t, db, id, now.Add(20*time.Minute), .9, 0)
		writeSubscription(t, r.Home, db, id, *now, now.Add(time.Hour), .05)
	}
	subscriptionCard(t, db, obj, "backlog", model.TierT3, model.KindBacklog, "")
	for range 3 {
		if err := r.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	events, err := db.ListEvents(t.Context(), "card:backlog")
	if err != nil || len(events) != 1 || events[0].Type != EventRouteNoCandidate ||
		!strings.Contains(string(events[0].Data), "alpha/model-a: subscription_redline") ||
		!strings.Contains(string(events[0].Data), "beta/model-a: subscription_redline") {
		t.Fatalf("expected one combined refusal over three ticks: %+v, %v", events, err)
	}
}

func TestSubscriptionDispatchSharesTickInputs(t *testing.T) {
	r, db, obj, now := subscriptionDispatch(t)
	subscriptionConfig(t, r.Home, `{"reset_boost_mode":"on"}`)
	addPinChannel(t, db, pinChannel{id: "preferred", modelName: "ma", pref: 1})
	addPinChannel(t, db, pinChannel{id: "resetting", modelName: "mb", pref: 2})
	writeSubscription(t, r.Home, db, "preferred", *now, now.Add(5*24*time.Hour), .4)
	writeSubscription(t, r.Home, db, "resetting", *now, now.Add(10*time.Hour), .4)
	subscriptionCard(t, db, obj, "first", model.TierT2, model.KindDev, "")
	subscriptionCard(t, db, obj, "second", model.TierT2, model.KindDev, "")
	subscriptionCard(t, db, obj, "review", model.TierT2, model.KindReview, "resetting")
	launch := r.Launch
	launches := 0
	r.Launch = func(ctx context.Context, home, id string) (int, error) {
		if launches == 0 {
			writeSubscription(t, home, db, "resetting", *now, now.Add(5*24*time.Hour), .4)
		}
		launches++
		return launch(ctx, home, id)
	}
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		a := subscriptionAttempt(t, db, id)
		if a.Route.Channel != "resetting" || a.RouteReason.SelectedTier(a.Route) != model.TierT2 ||
			a.RouteReason.ResetBoost == nil || a.RouteReason.ResetBoost.Baseline != "preferred/ma" {
			t.Fatalf("%s: expected same tick subscription snapshot and tier: %+v", id, a.RouteReason)
		}
	}
	review := subscriptionAttempt(t, db, "review")
	if review.Route.Channel != "preferred" || review.RouteReason.SelectedTier(review.Route) != model.TierT2 {
		t.Fatalf("boost crossed review family/tier: %+v", review.RouteReason)
	}
	subscriptionCard(t, db, obj, "next", model.TierT2, model.KindDev, "")
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a := subscriptionAttempt(t, db, "next"); a.Route.Channel != "preferred" {
		t.Fatalf("next tick did not refresh subscription inputs: %+v", a.RouteReason)
	}
}

func TestSubscriptionDispatchShadowAndSoftGroups(t *testing.T) {
	for _, tc := range []struct{ name, config, want string }{
		{"shadow", `{"mode":"shadow"}`, "preferred"},
		{"unlisted", `{"mode":"soft","groups":["group:alternate"]}`, "preferred"},
		{"listed", `{"mode":"soft","groups":["group:0-preferred"]}`, "alternate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj, now := subscriptionDispatch(t)
			subscriptionConfig(t, r.Home, tc.config)
			addPinChannel(t, db, pinChannel{id: "preferred", modelName: "ma", pref: 1})
			addPinChannel(t, db, pinChannel{id: "alternate", modelName: "mb", pref: 1})
			ch, err := db.GetChannel(t.Context(), "preferred")
			if err != nil {
				t.Fatal(err)
			}
			ch.SourceGroup = "0-preferred"
			if err := db.UpdateChannel(t.Context(), &ch); err != nil {
				t.Fatal(err)
			}
			writeSubscription(t, r.Home, db, "preferred", *now, now.Add(time.Hour), .1)
			subscriptionCard(t, db, obj, "work", model.TierT2, model.KindDev, "")
			if err := r.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			a := subscriptionAttempt(t, db, "work")
			if sh := a.RouteReason.Shadow; a.Route.Channel != tc.want || sh == nil || sh.Applied ||
				sh.Baseline != "preferred/ma" || sh.Chosen != "alternate/mb" || len(a.RouteReason.Subscription) != 2 {
				t.Fatalf("shadow/soft evidence: %+v", a.RouteReason)
			}
			if count := countEvents(t, db, "card:work", "route_shadow_diverged"); count != 1 {
				t.Fatalf("shadow divergence events=%d", count)
			}
		})
	}
}
