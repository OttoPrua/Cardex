package sched

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestProfileSavedRouteAndLivePoolAdmission(t *testing.T) {
	r, db, obj, now := occupancyFixture(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(r.Home, "config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["dispatch_profiles"] = json.RawMessage(`{"burst":{"kinds":{"dev":{"channel":"beta","model":"sidekick"}}}}`)
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetObjectiveProfile(ctx, obj, "burst"); err != nil {
		t.Fatal(err)
	}
	pos, err := db.GetPositioning(ctx, "pos-beta")
	if err != nil {
		t.Fatal(err)
	}
	pos.Tiers, pos.Kinds = []model.Tier{model.TierT1}, []model.CardKind{model.KindDesign}
	if err := db.UpdatePositioning(ctx, &pos); err != nil {
		t.Fatal(err)
	}
	subscriptionCard(t, db, obj, "retry", model.TierT2, model.KindDev, "")
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:retry", Type: model.EventLaunchFailed, Data: []byte(`{"channel":"alpha","model":"workhorse"}`)}); err != nil {
		t.Fatal(err)
	}
	sim, err := r.SimulateRoute(ctx, db, "retry", "current")
	if err != nil || sim.Current == nil || sim.Current.Route.Channel != "beta" || sim.Current.Reason.Profile == nil || !sim.Current.Reason.Profile.Applied {
		t.Fatalf("saved route displaced profile: %+v %v", sim.Current, err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	a := subscriptionAttempt(t, db, "retry")
	why := a.RouteReason
	if a.Route != sim.Current.Route || why.ActualTier != model.TierT1 || why.Profile == nil || !why.Profile.Applied || why.Balance == nil || why.Balance.ChosenPool != "beta" ||
		(why.PinSelected != nil && *why.PinSelected) || why.Dispatch == nil || why.Dispatch.Channel != "" || why.Dispatch.Model != "" {
		t.Fatalf("launch route=%+v reason=%+v dispatch=%+v", a.Route, why, why.Dispatch)
	}
	// A second decision made before the first reservation must fail the
	// transaction-time check, even with the same automatic profile preference.
	other := model.Card{ID: "next", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	channels, err := db.ListChannels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	policy, maxAge := r.liveBalanceAdmissionConfig(channels)
	policy.Balance.EligibleTiers = []string{string(other.Tier)}
	verify := func() error {
		return db.WithWriteTx(ctx, func(tx context.Context) error {
			return r.verifyPoolAdmissionTx(tx, db, channels, policy, maxAge, other, a.Route, why, now)
		})
	}
	if err := verify(); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("occupied profile pool admission: %v", err)
	}
	for i := range policy.Balance.Pools {
		policy.Balance.Pools[i].MaxInflight = 0
	}
	if err := verify(); err != nil {
		t.Fatalf("free profile pool admission: %v", err)
	}
	remaining := .20
	policy.Signals["beta"].Windows[0].Remaining = &remaining
	if err := verify(); !errors.Is(err, errPoolReservationChanged) {
		t.Fatalf("profile reserve admission: %v", err)
	}
	sim, err = r.SimulateRoute(ctx, db, other.ID, "current")
	if err != nil || sim.Current == nil || sim.Current.Route.Channel != "alpha" || sim.Current.Reason.Profile == nil ||
		sim.Current.Reason.Profile.FallbackReason != route.ReasonPoolConcurrency {
		t.Fatalf("occupied profile fallback %+v %v", sim.Current, err)
	}
}

const reviewRetryConfig = `{"schedules":[],"loop":{"retry_backoff_seconds":0},"active_profile":"burst","review_model_selection":{"default":"require_different"},
	"dispatch_profiles":{"burst":{"kinds":{"review":{"channel":"chb","model":"model-b"}}}}}`

func profileReviewFixture(t *testing.T, kinds []model.CardKind) (*Runner, *store.Store, string) {
	t.Helper()
	r, db, obj, _ := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	seedRoutes(t, db)
	row, err := db.GetPositioning(t.Context(), "pos-chb")
	if err != nil {
		t.Fatal(err)
	}
	row.Tiers, row.Kinds = []model.Tier{model.TierT2}, kinds
	if err := db.UpdatePositioning(t.Context(), &row); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(reviewRetryConfig), 0600); err != nil {
		t.Fatal(err)
	}
	return r, db, obj
}

// Drive the normal retry writer so the card pin and the failure chain agree.
func profileDispatchCard(t *testing.T, r *Runner, db *store.Store, card model.Card, retry string) model.Card {
	t.Helper()
	ctx := t.Context()
	if retry != "" {
		card.Status = model.CardHarvesting
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if retry == "" {
		return card
	}
	previous := model.Attempt{ID: "failed", Card: card.ID, EndedAt: r.now().Add(-time.Minute), Exit: new(int),
		Outcome: model.OutcomeTransport, Route: model.Route{Channel: "chb", Model: "model-b"}}
	if retry == "auto_route" {
		previous.Outcome, previous.Route = model.OutcomeNoOutput, model.Route{Channel: "cha", Model: "model-a"}
	} else if retry == "tests_failed" {
		previous.Outcome = model.OutcomeTestsFailed
		previous.RouteReason.Dispatch = &model.RouteDispatch{Runner: model.RunnerFake}
	}
	if err := db.CreateAttempt(ctx, &previous); err != nil {
		t.Fatal(err)
	}
	if err := loop.DevStep(loop.WithStore(loop.WithHome(ctx, r.Home), db), card.Objective); err != nil {
		t.Fatal(err)
	}
	card = mustCard(t, db, card.ID)
	if card.Status != model.CardReady || card.Channel != "chb" || (card.Model == "model-b") != (retry == "auto_route") {
		t.Fatalf("%s status=%s route=%s/%s wait=%s", retry, card.Status, card.Channel, card.Model, card.WaitReason)
	}
	return card
}

func simulateAndDispatchProfileCard(t *testing.T, r *Runner, db *store.Store, card model.Card, retry string) model.Attempt {
	t.Helper()
	ctx := t.Context()
	sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
	if err != nil || sim.Path != "automatic" || sim.Current == nil || sim.Current.Error != "" {
		t.Fatalf("simulation path=%s current=%+v err=%v", sim.Path, sim.Current, err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if stored := mustCard(t, db, card.ID); stored.Status != model.CardRunning {
		t.Fatalf("status=%s wait=%s", stored.Status, stored.WaitReason)
	}
	attempts, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(attempts) == 0 {
		t.Fatalf("attempts: %v %v", attempts, err)
	}
	a := newestAttempt(attempts)
	why, simulated := a.RouteReason, sim.Current.Reason
	if a.Route != sim.Current.Route || (why.Profile == nil) != (simulated.Profile == nil) ||
		why.Profile != nil && *why.Profile != *simulated.Profile || why.PinSelected != nil && *why.PinSelected ||
		why.Dispatch == nil || why.Dispatch.Channel != "" || why.Dispatch.Model != "" {
		t.Fatalf("simulation=%+v route=%+v profile=%+v dispatch=%+v", sim.Current, a.Route, why.Profile, why.Dispatch)
	}
	if retry == "auto_route" && (!slices.Contains(why.Filtered, model.FilteredCandidate{Channel: "cha", Model: "model-a", Reason: route.ReasonPriorFailure}) ||
		!slices.Equal(why.Filtered, simulated.Filtered)) {
		t.Fatalf("lost failed channel in simulation or dispatch: %+v / %+v", simulated.Filtered, why.Filtered)
	}
	if why.Profile != nil && why.Profile.Applied {
		policy := &route.SubscriptionPolicy{Balance: &route.BalancePolicy{Mode: "balanced", EligibleTiers: []string{string(sim.Tier)}}}
		if skipBalanceAdmission(ctx, db, policy, card, a.Route, why) {
			t.Fatalf("skipped admission for request tier %s", sim.Tier)
		}
	}
	return a
}

func TestProfileCrossTierReviewDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tier, floor model.Tier
		kinds       []model.CardKind
		retry       string
	}{
		{"unheld", model.TierT1, model.TierNone, nil, ""},
		{"tier-only", model.TierT1, model.TierT1, nil, ""},
		{"raised-floor", model.TierT3, model.TierT1, nil, ""},
		{"other-kind", model.TierT2, model.TierT2, []model.CardKind{model.KindDesign}, ""},
		{"same-channel", model.TierT1, model.TierT1, nil, "retry_backoff"},
		{"switched", model.TierT1, model.TierT1, []model.CardKind{model.KindDesign}, "auto_route"},
		{"first-backoff", model.TierT1, model.TierNone, nil, "retry_backoff"},
		{"first-switch", model.TierT1, model.TierNone, []model.CardKind{model.KindDesign}, "auto_route"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, db, obj := profileReviewFixture(t, tc.kinds)
			card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Tier: tc.tier,
				AuthorFamily: "alpha", Status: model.CardReady}
			floor := tc.tier
			if tc.floor != model.TierNone {
				floor = tc.floor
				card.Body = loop.AppendReviewHold("review", tc.floor, "", "")
			}
			card = profileDispatchCard(t, r, db, card, tc.retry)
			a := simulateAndDispatchProfileCard(t, r, db, card, tc.retry)
			why := a.RouteReason
			if a.Route != (model.Route{Channel: "chb", Model: "model-b"}) || why.Profile == nil || !why.Profile.Applied || why.Dispatch.Tier != floor ||
				why.Dispatch.ActualTier != model.TierT2 || why.SelectedTier(a.Route) != model.TierT2 {
				t.Fatalf("review route=%+v profile=%+v dispatch=%+v", a.Route, why.Profile, why.Dispatch)
			}
		})
	}
}

func TestProfileReviewRetryAfterChange(t *testing.T) {
	for _, change := range []struct{ name, config, fallback string }{
		{"expired", strings.Replace(reviewRetryConfig, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1), "expired"},
		{"cleared", strings.Replace(reviewRetryConfig, `"active_profile":"burst",`, "", 1), ""},
		{"changed", strings.Replace(reviewRetryConfig, `"model-b"`, `"missing"`, 1), "not_eligible"},
	} {
		for _, retry := range []string{"retry_backoff", "auto_route"} {
			for _, mode := range []string{"first", "held"} {
				t.Run(change.name+"/"+retry+"/"+mode, func(t *testing.T) {
					r, db, obj := profileReviewFixture(t, nil)
					card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Tier: model.TierT1, AuthorFamily: "alpha"}
					if mode == "held" {
						card.Tier = model.TierT3
						card.Body = loop.AppendReviewHold("review", model.TierT1, "", "")
					}
					card = profileDispatchCard(t, r, db, card, retry)
					// Only model-c can satisfy the original floor and family. A
					// channel-only retry may also have a stronger sibling on offer.
					addPinChannel(t, db, pinChannel{id: "chc", modelName: "model-c"})
					if change.name == "cleared" {
						if err := db.UpdateChannelModels(t.Context(), card.Channel, []string{"model-b", "model-c"}); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(change.config), 0600); err != nil {
						t.Fatal(err)
					}
					a := simulateAndDispatchProfileCard(t, r, db, card, retry)
					p, d := a.RouteReason.Profile, a.RouteReason.Dispatch
					if a.Route.Model != "model-c" || d.Tier != model.TierT1 || d.ActualTier != model.TierT1 ||
						(p == nil) != (change.fallback == "") || p != nil && (p.Applied || p.FallbackReason != change.fallback) {
						t.Fatalf("route=%+v profile=%+v dispatch=%+v", a.Route, p, d)
					}
				})
			}
		}
	}
}

func finishProfileAttempt(t *testing.T, r *Runner, db *store.Store, a model.Attempt, result string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(a.Worktree, ".cardex-result.md"), []byte(result), 0600); err != nil {
		t.Fatal(err)
	}
	a.PID, a.EndedAt, a.Exit = 0, time.Now(), new(int)
	if err := db.UpdateAttempt(t.Context(), &a); err != nil {
		t.Fatal(err)
	}
	harvestNow(t, r.Home, db)
}

func profileOverrideFixture(t *testing.T, card model.Card) (*Runner, *store.Store, model.Card) {
	t.Helper()
	r, db, obj, _ := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	// Normal routing prefers A, then D. Only a profile or a saved route
	// should choose B or C, even while the original failure excludes A.
	for i, id := range []string{"a", "d", "c", "b"} {
		addPinChannel(t, db, pinChannel{id: "ch" + id, modelName: "model-" + id, pref: i + 1})
	}
	cfg := `{"schedules":[],"loop":{"retry_backoff_seconds":0},"dispatch_profiles":{
		"first":{"kinds":{"dev":{"channel":"chb","model":"model-b"}}},
		"expired":{"expires_at":"2000-01-01T00:00:00Z","kinds":{"dev":{"channel":"chb","model":"model-b"}}},
		"next":{"kinds":{"dev":{"channel":"chc","model":"model-c"}}}}}`
	if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetObjectiveProfile(t.Context(), obj, "first"); err != nil {
		t.Fatal(err)
	}
	card.Objective = obj
	card = profileDispatchCard(t, r, db, card, "auto_route")
	if err := db.SetObjectiveProfile(t.Context(), obj, "next"); err != nil {
		t.Fatal(err)
	}
	return r, db, card
}

func TestProfileAutoRouteSameChannelRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome model.Outcome
		strict  bool
		expired bool
	}{
		{"tests_failed", model.OutcomeTestsFailed, false, false},
		{"transport", model.OutcomeTransport, true, false},
		{"expired", model.OutcomeTransport, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dev := devCard("", "work")
			dev.StrictDeps = tc.strict
			if tc.outcome == model.OutcomeTestsFailed {
				dev.Acceptance = []string{"exit 1"}
			}
			r, db, card := profileOverrideFixture(t, dev)
			want := model.Route{Channel: "chc", Model: "model-c"}
			if tc.expired {
				// B can no longer run without its profile preference.
				if err := db.DeletePositioning(ctx, "pos-chb"); err != nil {
					t.Fatal(err)
				}
				if err := db.SetObjectiveProfile(ctx, card.Objective, "expired"); err != nil {
					t.Fatal(err)
				}
				want = model.Route{Channel: "chd", Model: "model-d"}
			}
			a := simulateAndDispatchProfileCard(t, r, db, card, "auto_route")
			if p := a.RouteReason.Profile; a.Route != want || p == nil || p.Applied == tc.expired || tc.expired && p.FallbackReason != "expired" {
				t.Fatalf("override route=%+v profile=%+v", a.Route, a.RouteReason.Profile)
			}
			if running := mustCard(t, db, card.ID); running.Channel != "" || running.Model != "" {
				t.Errorf("running card kept %s/%s", running.Channel, running.Model)
			}
			if tc.outcome == model.OutcomeTransport {
				a.ErrorClass = model.ErrorTransport
			}
			finishProfileAttempt(t, r, db, a, "## 结论\nretry\n")
			if card.StrictDeps {
				// The synthetic host finished without a workspace change.
				if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: "workspace_commit", Data: []byte(`{"head":""}`)}); err != nil {
					t.Fatal(err)
				}
			}
			card = mustCard(t, db, card.ID)
			if got := mustAttempt(t, db, a.ID).Outcome; got != tc.outcome || card.Status != model.CardReady || card.Channel != a.Route.Channel || card.Model != "" {
				t.Errorf("outcome=%s status=%s retry=%s/%s", got, card.Status, card.Channel, card.Model)
			}
			retry := simulateAndDispatchProfileCard(t, r, db, card, "auto_route")
			if retry.Route != want || retry.RouteReason.Profile == nil || *retry.RouteReason.Profile != *a.RouteReason.Profile {
				t.Fatalf("retry route=%+v profile=%+v", retry.Route, retry.RouteReason.Profile)
			}
			assertNoPinEvent(t, ctx, db, card.ID)
		})
	}
}

func failProfileLaunch(t *testing.T, r *Runner, db *store.Store, card model.Card) model.Attempt {
	t.Helper()
	launch := r.Launch
	r.Launch = func(context.Context, string, string) (int, error) { return 0, errors.New("host down") }
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.Launch = launch
	failed := failedAttempt(t, db, card.ID)
	if failed.RouteReason.Profile == nil || !failed.RouteReason.Profile.Applied {
		t.Fatalf("failed route=%+v profile=%+v", failed.Route, failed.RouteReason.Profile)
	}
	return failed
}

func TestProfileCarriedAutoRouteAfterOverride(t *testing.T) {
	for _, outcome := range []model.Outcome{model.OutcomeLaunchFailed, model.OutcomePassed} {
		t.Run(string(outcome), func(t *testing.T) {
			ctx := t.Context()
			r, db, card := profileOverrideFixture(t, devCard("", "work"))
			target := model.Route{Channel: "chc", Model: "model-c"}
			if outcome == model.OutcomeLaunchFailed {
				failed := failProfileLaunch(t, r, db, card)
				if failed.Route != target {
					t.Fatalf("override route=%+v", failed.Route)
				}
				operatorReleaseFailedFixture(t, failed)
			} else {
				a := simulateAndDispatchProfileCard(t, r, db, card, "auto_route")
				if a.Route != target {
					t.Fatalf("override route=%+v", a.Route)
				}
				if err := os.WriteFile(filepath.Join(a.Worktree, "work.txt"), []byte("candidate\n"), 0600); err != nil {
					t.Fatal(err)
				}
				finishProfileAttempt(t, r, db, a, "## 结论\nready\n")
				reviews := reviewsOf(t, db, card.ID)
				if len(reviews) != 1 || mustAttempt(t, db, a.ID).Outcome != model.OutcomePassed {
					t.Fatalf("expected review after pass, got %+v", reviews)
				}
				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				finishProfileAttempt(t, r, db, subscriptionAttempt(t, db, reviews[0].ID), "## 复核结论\nrework\nfix the boundary\n")
			}
			// Reproduce the pair persisted by a scheduler predating consumption
			// on launch, without changing the real attempt or auto_route history.
			ready := mustCard(t, db, card.ID)
			if ready.Status != model.CardReady || outcome == model.OutcomePassed && ready.ReworkCount != 1 {
				t.Fatalf("status=%s rework=%d wait=%s", ready.Status, ready.ReworkCount, ready.WaitReason)
			}
			ready.Channel, ready.Model = card.Channel, card.Model
			if err := db.UpdateCard(ctx, &ready); err != nil {
				t.Fatal(err)
			}
			if err := db.SetObjectiveProfile(ctx, card.Objective, ""); err != nil {
				t.Fatal(err)
			}
			if outcome == model.OutcomeLaunchFailed {
				sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
				if err != nil || sim.Path != "saved_route" {
					t.Fatalf("launch retry path=%s err=%v", sim.Path, err)
				}
				if err := r.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				if got := startedAttempt(t, db, card.ID); got.Route != target {
					t.Fatalf("lost saved target: %+v", got.Route)
				}
			} else if got := simulateAndDispatchProfileCard(t, r, db, ready, ""); got.Route != (model.Route{Channel: "cha", Model: "model-a"}) {
				t.Fatalf("rework did not return to first preference: %+v", got.Route)
			}
			assertNoPinEvent(t, ctx, db, card.ID)
		})
	}
}

func TestProfileSavedReviewRouteDropped(t *testing.T) {
	for _, reason := range []string{pinReasonMissing, route.ReasonHealth} {
		t.Run(reason, func(t *testing.T) {
			r, db, obj := profileReviewFixture(t, nil)
			card := profileDispatchCard(t, r, db, model.Card{ID: "review", Objective: obj, Status: model.CardReady,
				Kind: model.KindReview, Tier: model.TierT1, AuthorFamily: "alpha"}, "")
			failed := failProfileLaunch(t, r, db, card)
			if err := loop.SetActiveProfile(r.Home, ""); err != nil {
				t.Fatal(err)
			}
			if reason == pinReasonMissing {
				if err := db.DeleteChannel(t.Context(), failed.Route.Channel); err != nil {
					t.Fatal(err)
				}
			} else {
				setHealth(t, db, failed.Route.Channel, model.HealthDegraded)
			}
			addPinChannel(t, db, pinChannel{id: "chc", modelName: "model-c"})
			got := simulateAndDispatchProfileCard(t, r, db, card, "")
			var drop struct{ Channel, Model, Reason string }
			raw := routeDroppedText(t, db, card.ID)
			if got.Route.Channel != "chc" || json.Unmarshal([]byte(raw), &drop) != nil ||
				drop.Channel != failed.Route.Channel || drop.Model != failed.Route.Model || drop.Reason != reason {
				t.Fatalf("review fallback=%+v drop=%q", got.Route, raw)
			}
		})
	}
}

func TestProfileDevStepReselectedReviewRework(t *testing.T) {
	r, db, obj, _ := subscriptionDispatch(t)
	t.Setenv("CARDEX_HOME", r.Home)
	t.Setenv("GOCACHE", t.TempDir())
	seedRoutes(t, db)
	card := profileDispatchCard(t, r, db, devCard(obj, "work"), "tests_failed")
	project, err := db.GetProject(t.Context(), "p")
	if err != nil {
		t.Fatal(err)
	}
	branch(t, project.RepoPath, obj, card.ID, "work.txt", "first attempt\n")
	path := filepath.Join(r.Home, "config.json")
	cfg := `{"schedules":[],"loop":{"rework_limit":3},"active_profile":"burst",
		"dispatch_profiles":{"burst":{"kinds":{"dev":{"channel":"cha","model":"model-a"}}}}}`
	if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	fix := simulateAndDispatchProfileCard(t, r, db, card, "")
	if fix.Route.Channel != "cha" || fix.RouteReason.Profile == nil || !fix.RouteReason.Profile.Applied {
		t.Fatalf("reselection route=%+v profile=%+v", fix.Route, fix.RouteReason.Profile)
	}
	if err := os.WriteFile(filepath.Join(fix.Worktree, "work.txt"), []byte("fixed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	finishProfileAttempt(t, r, db, fix, "## 结论\nfixed\n")
	reviews := reviewsOf(t, db, card.ID)
	if len(reviews) != 1 || mustAttempt(t, db, fix.ID).Outcome != model.OutcomePassed {
		t.Fatalf("expected review after pass, got %+v", reviews)
	}
	if err := r.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	finishProfileAttempt(t, r, db, subscriptionAttempt(t, db, reviews[0].ID), "## 复核结论\nrework\nfix the boundary\n")
	card = mustCard(t, db, card.ID)
	if card.Status != model.CardReady || card.ReworkCount != 2 || card.Channel != "" {
		t.Fatalf("status=%s rework=%d channel=%s wait=%s", card.Status, card.ReworkCount, card.Channel, card.WaitReason)
	}
	// A ready card left by an older scheduler still carries this channel.
	card.Channel = "chb"
	if err := db.UpdateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"schedules":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := simulateAndDispatchProfileCard(t, r, db, card, ""); got.Route.Channel != "cha" {
		t.Fatalf("rework inherited the retry channel: %+v", got.Route)
	}
}

func TestProfileReviewRetryReworkKeepsOnlyFloor(t *testing.T) {
	r, db, obj := profileReviewFixture(t, nil)
	ctx := t.Context()
	project, err := db.GetProject(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	dev := devCard(obj, "work")
	dev.Status = model.CardReviewing
	branch(t, project.RepoPath, obj, dev.ID, "work.txt", "candidate\n")
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	review := profileDispatchCard(t, r, db, model.Card{ID: "review", Objective: obj, Kind: model.KindReview,
		Tier: model.TierT1, AuthorFamily: "alpha", Deps: []string{dev.ID}}, "auto_route")
	finishProfileAttempt(t, r, db, simulateAndDispatchProfileCard(t, r, db, review, "auto_route"), "## 复核结论\nrework\nfix the boundary\n")
	if got := mustCard(t, db, dev.ID); got.Status != model.CardReady || got.ReworkCount != 1 {
		t.Fatalf("rework status=%s count=%d wait=%s", got.Status, got.ReworkCount, got.WaitReason)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	fix := subscriptionAttempt(t, db, dev.ID)
	if err := os.WriteFile(filepath.Join(fix.Worktree, "work.txt"), []byte("fixed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	finishProfileAttempt(t, r, db, fix, "## 结论\nfixed\n")
	cards, err := db.ListCards(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cards {
		if c.Kind == model.KindReview && c.ID != review.ID && c.Status == model.CardReady {
			floor, channel, name, held := loop.ReviewHold(c)
			if !held || floor != model.TierT1 || channel != "" || name != "" || c.Channel != "" || c.Model != "" {
				t.Fatalf("next review inherited retry target: %+v", c)
			}
			return
		}
	}
	t.Fatalf("no follow-up review: %+v", mustCard(t, db, dev.ID))
}

func TestProfileCrossKindExecRetry(t *testing.T) {
	for _, kind := range []model.CardKind{model.KindDev, model.KindSpike} {
		for _, retry := range []string{"retry_backoff", "auto_route"} {
			t.Run(string(kind)+"/"+retry, func(t *testing.T) {
				r, db, obj, _ := subscriptionDispatch(t)
				t.Setenv("CARDEX_HOME", r.Home)
				t.Setenv("GOCACHE", t.TempDir())
				ctx := t.Context()
				seedRoutes(t, db)
				for _, id := range []string{"pos-cha", "pos-chb"} {
					row, err := db.GetPositioning(ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					row.Capabilities = []string{"exec"}
					if id == "pos-chb" {
						row.Tiers, row.Kinds = []model.Tier{model.TierT1}, []model.CardKind{model.KindDesign}
					}
					if err := db.UpdatePositioning(ctx, &row); err != nil {
						t.Fatal(err)
					}
				}
				cfg := `{"schedules":[],"loop":{"retry_backoff_seconds":0},"active_profile":"burst",
					"dispatch_profiles":{"burst":{"kinds":{"` + string(kind) + `":{"channel":"chb","model":"model-b"}}}}}`
				if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(cfg), 0600); err != nil {
					t.Fatal(err)
				}
				card := profileDispatchCard(t, r, db, model.Card{ID: "work", Objective: obj, Kind: kind,
					Requires: []string{"exec"}, Tier: model.TierT3}, retry)
				a := simulateAndDispatchProfileCard(t, r, db, card, retry)
				why := a.RouteReason
				if a.Route.Channel != "chb" || why.Profile == nil || !why.Profile.Applied ||
					why.RequestedTier != card.Tier || why.ActualTier != model.TierT1 {
					t.Fatalf("retry route=%+v reason=%+v dispatch=%+v", a.Route, why, why.Dispatch)
				}
			})
		}
	}
}

func TestProfileHeldReviewT3BorrowAdmission(t *testing.T) {
	for _, tc := range []struct {
		tier, floor model.Tier
		refusal     string
	}{
		{model.TierT2, model.TierT3, route.ReasonBalanceReserve},
		{model.TierT1, model.TierT3, route.ReasonPoolConcurrency},
		{model.TierT2, model.TierT1, route.ReasonBalanceReserve},
		{model.TierT2, model.TierT1, route.ReasonPoolConcurrency},
	} {
		t.Run(string(tc.floor)+"/"+tc.refusal, func(t *testing.T) {
			r, db, obj, now := occupancyFixture(t)
			t.Setenv("CARDEX_HOME", r.Home)
			t.Setenv("GOCACHE", t.TempDir())
			ctx := t.Context()
			cfg := `{"schedules":[],"active_profile":"burst","dispatch_profiles":{"burst":{"kinds":{"review":{"channel":"beta","model":"sidekick"}}}},
				"subscription_routing":{"balance":{"mode":"balanced","eligible_tiers":["T3"],"pools":[
				{"id":"beta","weight":1,"max_inflight":1,"match":{"channels":["beta"],"models":["sidekick"]},
				"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`
			if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			for id, tier := range map[string]model.Tier{"alpha": model.TierT1, "beta": tc.tier} {
				row, err := db.GetPositioning(ctx, "pos-"+id)
				if err != nil {
					t.Fatal(err)
				}
				row.Tiers = []model.Tier{tier}
				if id == "alpha" {
					row.Preference = 2
				}
				if err := db.UpdatePositioning(ctx, &row); err != nil {
					t.Fatal(err)
				}
			}
			if tc.refusal == route.ReasonBalanceReserve {
				writeBalanceWindow(t, r.Home, db, "beta", "beta-week", now, .20)
			} else {
				holder := model.Card{ID: "holder", Objective: obj, Kind: model.KindDev, Tier: model.TierT1, Status: model.CardRunning}
				if err := db.CreateCard(ctx, &holder); err != nil {
					t.Fatal(err)
				}
				if err := db.CreateAttempt(ctx, &model.Attempt{ID: "busy", Card: holder.ID, StartedAt: now, PID: os.Getpid(),
					Route: model.Route{Channel: "beta", Model: "sidekick"}}); err != nil {
					t.Fatal(err)
				}
			}
			card := model.Card{ID: "review", Objective: obj, Kind: model.KindReview, Tier: model.TierT3, Status: model.CardReady,
				Body: loop.AppendReviewHold("review", tc.floor, "", "")}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			check := func(rt model.Route, why model.RouteReason) {
				t.Helper()
				if tc.floor == model.TierT1 {
					// Neither the raised request nor the selected tier is eligible for T3-only limits.
					if rt.Channel != "beta" || why.RequestedTier != tc.floor || why.ActualTier != tc.tier ||
						why.Profile == nil || !why.Profile.Applied || route.HasBalanceRefusal(why) {
						t.Errorf("route=%+v tier=%s->%s profile=%+v filtered=%+v", rt, why.RequestedTier, why.ActualTier, why.Profile, why.Filtered)
					}
					return
				}
				if rt.Channel != "alpha" || why.RequestedTier != model.TierT3 || why.ActualTier != model.TierT1 ||
					why.Profile == nil || why.Profile.Applied || why.Profile.FallbackReason != tc.refusal || !route.HasBalanceRefusal(why) {
					t.Errorf("route=%+v tier=%s->%s profile=%+v filtered=%+v", rt, why.RequestedTier, why.ActualTier, why.Profile, why.Filtered)
				}
			}
			sim, err := r.SimulateRoute(ctx, db, card.ID, "current")
			if err != nil || sim.Current == nil {
				t.Fatalf("simulation: %+v %v", sim, err)
			}
			check(sim.Current.Route, sim.Current.Reason)
			if err := r.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			a := subscriptionAttempt(t, db, card.ID)
			check(a.Route, a.RouteReason)
		})
	}
}

func TestRouteSimulateSavedTargetAdmission(t *testing.T) {
	for _, cause := range []string{"manual-only", "author-conflict", "unknown-pool-tier"} {
		t.Run(cause, func(t *testing.T) {
			r, db, obj, now := occupancyFixture(t)
			t.Setenv("CARDEX_HOME", r.Home)
			t.Setenv("GOCACHE", t.TempDir())
			ctx := t.Context()
			card := model.Card{ID: "retry", Objective: obj, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			switch cause {
			case "manual-only":
				subscriptionConfig(t, r.Home, `{"manual_only_models":["workhorse"]}`)
			case "author-conflict":
				card.Kind, card.AuthorFamily = model.KindReview, "alpha"
				if err := os.WriteFile(filepath.Join(r.Home, "config.json"), []byte(`{"schedules":[],"review_model_selection":{"default":"require_different"}}`), 0600); err != nil {
					t.Fatal(err)
				}
			case "unknown-pool-tier":
				if err := db.DeletePositioning(ctx, "pos-alpha"); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{TS: now, Entity: "card:" + card.ID, Type: model.EventLaunchFailed,
				Data: []byte(`{"channel":"alpha","model":"workhorse"}`)}); err != nil {
				t.Fatal(err)
			}
			a := simulateAndDispatchProfileCard(t, r, db, card, "")
			if a.Route.Channel != "beta" {
				t.Fatalf("retained inadmissible route: %+v", a.Route)
			}
		})
	}
}

func TestProfileSavedTierProbeAndPartialRetry(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	target := model.Route{Channel: "beta", Model: "sidekick"}
	ch := model.Channel{ID: target.Channel, Runner: model.RunnerFake, Models: []string{target.Model}, Tier: model.TierT2}
	req := route.Request{
		Card:        model.Card{Kind: model.KindReview, Tier: model.TierT1},
		Profile:     &route.DispatchProfile{Name: "burst", Kinds: map[model.CardKind]model.Route{model.KindReview: target}},
		Positioning: []model.Positioning{{Model: target.Model, Tiers: []model.Tier{model.TierT2}}},
	}
	if tier := automaticCandidateTier(t.Context(), req, ch, target); tier != model.TierNone {
		t.Fatalf("profile skewed saved tier to %s", tier)
	}
	for _, partial := range []model.Route{{Channel: target.Channel}, {Model: target.Model}} {
		req.Profile.Kinds[model.KindReview] = partial
		if profileSelectsRetry(req) {
			t.Fatalf("partial preference displaced saved route: %+v", partial)
		}
	}
}

func TestProfileHeldReviewAndRuntimeFocus(t *testing.T) {
	home, db, repo := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	ctx := t.Context()
	_, id := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	obj, err := db.GetObjective(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	config := `{"active_profile":"global","dispatch_profiles":{
		"global":{"review_focus":"global guidance"},
		"local":{"review_focus":"local guidance","expires_at":"2030-01-01T00:00:00Z",
			"kinds":{"review":{"channel":"chb","model":"model-b"}}}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.SetObjectiveProfile(ctx, id, "local"); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "review", Objective: id, Kind: model.KindReview, Tier: model.TierT2, Status: model.CardReady,
		Body: loop.AppendReviewHold("original", model.TierT2, "cha", "model-a")}
	if err := db.CreateCard(ctx, &card); err != nil {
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
	r := New(home)
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(-time.Second)
	r.Now = func() time.Time { return now }
	got, why, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, card.Tier)
	if err != nil || settled || got != (model.Route{Channel: "cha", Model: "model-a"}) || why.Profile == nil || why.Profile.Applied {
		t.Fatalf("held review %+v, profile %+v settled %v err %v", got, why.Profile, settled, err)
	}
	for _, phase := range []string{"active", "expired"} {
		if phase == "expired" {
			now = end
		}
		a := model.Attempt{ID: phase, Card: card.ID, Route: got, RouteReason: why, PromptPath: filepath.Join(home, "attempts", phase, "prompt.txt")}
		if err := r.writePrompt(ctx, db, card, obj, model.Project{RepoPath: repo}, &a); err != nil {
			t.Fatal(err)
		}
		text, err := os.ReadFile(a.PromptPath)
		if err != nil || strings.Contains(string(text), "local guidance") != (phase == "active") || strings.Contains(string(text), "global guidance") {
			t.Fatalf("%s prompt guidance mismatch: %v", phase, err)
		}
	}
	stored, err := db.GetCard(ctx, card.ID)
	if err != nil || stored.Body != card.Body {
		t.Fatalf("review body changed: %v", err)
	}
}
