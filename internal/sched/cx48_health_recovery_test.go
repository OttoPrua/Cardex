package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/prompt"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func cx48Check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func cx48Due(t *testing.T, db *store.Store, now time.Time) model.Channel {
	t.Helper()
	addPinChannel(t, db, pinChannel{id: "target", modelName: "m", pref: 1})
	ctx := t.Context()
	ch, err := db.GetChannel(ctx, "target")
	cx48Check(t, err)
	ch.Health = model.HealthDegraded
	ch.LastError = model.MarkModelQuarantine("", ch.Models, "unavailable: model m")
	cx48Check(t, db.UpdateChannel(ctx, &ch))
	cx48Check(t, loop.AppendHealthRecoveryTx(ctx, db, ch.ID, now.Add(-2*time.Hour), model.ModelHealthRecoveryEvent{Action: "degraded", Model: "m", NextProbeAt: now.Add(-time.Hour)}))
	return ch
}

func cx48State(t *testing.T, db *store.Store, ch model.Channel, now time.Time) model.ModelHealthRecoveryState {
	t.Helper()
	view, err := loop.LoadHealthRecovery(t.Context(), db, []model.Channel{ch}, now)
	cx48Check(t, err)
	return view.ForModel("m")
}

func TestCX48Stampede(t *testing.T) {
	r, db, oid, now := subscriptionDispatch(t)
	ctx := t.Context()
	ch := cx48Due(t, db, *now)
	other, err := store.Open(filepath.Join(r.Home, "cardex.db"))
	cx48Check(t, err)
	t.Cleanup(func() { _ = other.Close() })
	obj, err := db.GetObjective(ctx, oid)
	cx48Check(t, err)
	rows, err := db.ListPositioning(ctx)
	cx48Check(t, err)
	// Give all contenders the same pre-claim snapshot.
	ctx, err = withHealthEligibility(ctx, db, []model.Channel{ch}, *now)
	cx48Check(t, err)
	const n = 16
	start := make(chan struct{})
	done := make(chan error, n)
	var launches atomic.Int32
	for i := range n {
		card := model.Card{ID: fmt.Sprintf("card-%02d", i), Objective: oid, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		cx48Check(t, db.CreateCard(ctx, &card))
		handle := []*store.Store{db, other}[i%2]
		worker := New(r.Home)
		worker.Now, worker.Prompt = r.Now, r.Prompt
		worker.Launch = func(ctx context.Context, home, id string) (int, error) {
			launches.Add(1)
			return r.Launch(ctx, home, id)
		}
		go func() {
			<-start
			got, err := worker.launchCard(ctx, handle, card, obj, []model.Channel{ch}, rows, map[string]int{}, nil)
			if got == ch.ID && err == nil {
				done <- nil
				return
			}
			var refusal routeRefusal
			if errors.Is(err, route.ErrNoCandidate) && errors.As(err, &refusal) {
				for _, f := range refusal.reason.Filtered {
					if f.Channel == ch.ID && f.Reason == route.ReasonHealth {
						done <- nil
						return
					}
				}
			}
			done <- fmt.Errorf("%s got %q err=%v reason=%+v", card.ID, got, err, refusal.reason.Filtered)
		}()
	}
	close(start)
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	open, err := db.ListOpenAttempts(ctx)
	cx48Check(t, err)
	s := cx48State(t, db, ch, *now)
	if len(open) != 1 || launches.Load() != 1 || open[0].ID != s.ProbeAttempt || s.Status != model.HealthProbing {
		t.Fatalf("open=%d launched=%d %+v", len(open), launches.Load(), s)
	}
}

func TestCX48LeaseAndDualClaims(t *testing.T) {
	for _, mode := range []string{"lease", "pool-denied", "insert-failed", "pre-start"} {
		t.Run(mode, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			ch := cx48Due(t, db, *now)
			pool := quota.PoolForChannel(r.Home, ch)
			card := model.Card{ID: "one", Objective: oid, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			cx48Check(t, db.CreateCard(ctx, &card))
			a := model.Attempt{ID: "holder", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "m"}, StartedAt: *now}
			if mode != "lease" {
				cx48Check(t, quota.ObserveRuntimeExhaustion(r.Home, pool, "", now.Add(-quota.ExhaustionRecheckCooldown), time.Time{}))
			}
			if mode == "pool-denied" {
				claimed, _, err := quota.ClaimPoolProbe(r.Home, pool, "m", "rival", *now)
				cx48Check(t, err)
				if !claimed {
					t.Fatal("missing rival")
				}
			}
			if mode == "insert-failed" {
				raw := openRawDB(t, r.Home)
				_, err := raw.Exec(`CREATE TRIGGER fail_probe BEFORE INSERT ON events WHEN NEW.event_type='model_health_recovery' BEGIN SELECT RAISE(ABORT, 'claim rejected'); END;`)
				cx48Check(t, err)
			}
			ok, release, err := r.reservePoolRecheck(ctx, db, a)
			if mode == "insert-failed" || mode == "pool-denied" {
				if ok || release != nil || (err != nil) != (mode == "insert-failed") || quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
					t.Fatalf("ok=%t err=%v", ok, err)
				}
				ev, err := db.ListEventsByTypes(ctx, model.EventModelHealthRecovery)
				cx48Check(t, err)
				if len(ev) != 1 {
					t.Fatalf("leaked health claim: %+v", ev)
				}
				return
			}
			cx48Check(t, err)
			if !ok || release == nil {
				t.Fatal("not admitted")
			}
			if mode == "pre-start" {
				if !quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) {
					t.Fatal("missing pool claim")
				}
				release()
				s := cx48State(t, db, ch, *now)
				if quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) || s.Status != model.HealthProbeEligible || !s.NextProbeAt.Equal(now.Add(-time.Hour)) || s.ProbeAttempt != "" {
					t.Fatal(s)
				}
				return
			}
			rival := a
			rival.ID = "rival"
			challenge := func(want bool) {
				t.Helper()
				got, err := r.claimPoolRecheck(ctx, db, rival)
				if err != nil || got != want {
					t.Fatalf("challenge got %t %v, want %t", got, err, want)
				}
			}
			challenge(false) // No attempt row yet.
			a.PID = 1234
			cx48Check(t, db.CreateAttempt(ctx, &a))
			*now = a.StartedAt.Add(25 * time.Minute)
			challenge(false)
			*now = a.StartedAt.Add(66 * time.Minute)
			challenge(true)
			if s := cx48State(t, db, ch, *now); s.ProbeAttempt != rival.ID {
				t.Fatal(s)
			}
		})
	}
}

func TestCX48LaunchAndResume(t *testing.T) {
	for _, mode := range []string{"prompt", "host", "strict-host", "strict-abort", "slow-prep", "resume", "strict-resume", "manual", "auth", "takeover", "cancel", "terminal", "review"} {
		t.Run(mode, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			ch := cx48Due(t, db, *now)
			pool := quota.PoolForChannel(r.Home, ch)
			failure := mode == "prompt" || mode == "host" || mode == "strict-host"
			if failure || mode == "strict-abort" {
				cx48Check(t, quota.ObserveRuntimeExhaustion(r.Home, pool, "", now.Add(-quota.ExhaustionRecheckCooldown), time.Time{}))
			}
			card := model.Card{ID: "job", Objective: oid, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, StrictDeps: mode == "strict-abort" || mode == "strict-resume" || mode == "strict-host"}
			if mode == "review" {
				card.Kind, card.Channel, card.Model = model.KindReview, ch.ID, "m"
			}
			if mode == "slow-prep" || mode == "takeover" {
				card.Claims = []model.Claim{{Path: "shared.go"}}
			}
			cx48Check(t, db.CreateCard(ctx, &card))
			card = mustCard(t, db, card.ID)
			obj, err := db.GetObjective(ctx, oid)
			cx48Check(t, err)
			rows, err := db.ListPositioning(ctx)
			cx48Check(t, err)
			if mode == "slow-prep" {
				r.Prompt = func(context.Context, prompt.Input) (string, error) {
					*now = now.Add(16 * time.Minute)
					rival := model.Attempt{ID: "rival", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "m"}}
					if ok, err := r.claimPoolRecheck(ctx, db, rival); err != nil || !ok {
						t.Fatalf("takeover: %v %v", ok, err)
					}
					return "prepared", nil
				}
			}
			if mode == "prompt" || mode == "strict-abort" {
				r.Prompt = func(context.Context, prompt.Input) (string, error) {
					if mode == "strict-abort" {
						editStrictFixture(t, db, card.ID, "cancel")
						return "prepared", nil
					}
					return "", errors.New("prompt failed")
				}
			} else if failure {
				r.Launch = func(context.Context, string, string) (int, error) { return 0, errors.New("host failed") }
			}
			got, err := r.launchCard(ctx, db, card, obj, []model.Channel{ch}, rows, map[string]int{}, nil)
			cx48Check(t, err)
			attempts, err := db.ListAttempts(ctx, card.ID)
			cx48Check(t, err)
			if len(attempts) != 1 {
				t.Fatalf("launched %s, attempts %d", got, len(attempts))
			}
			a := attempts[0]
			card = mustCard(t, db, card.ID)
			if mode == "review" {
				if d := a.RouteReason.Dispatch; got != ch.ID || d == nil || d.ActualTier != card.Tier {
					t.Fatalf("review dispatch: %+v", d)
				}
				return
			}
			if mode == "slow-prep" {
				if s := cx48State(t, db, ch, *now); got != "" || a.PID != 0 || s.ProbeAttempt != "rival" {
					t.Fatalf("stale launch %q PID %d, state %+v", got, a.PID, s)
				}
				cx48CheckFailover(t, r, db, ch, card, a.ID)
				return
			}
			if mode == "terminal" || mode == "cancel" {
				card.Status = model.CardCanceled
				cx48Check(t, db.UpdateCard(ctx, &card))
				a.EndedAt = *now
				cx48Check(t, db.UpdateAttempt(ctx, &a))
				if mode == "terminal" {
					_, err = r.settleTerminalUnavailableAttempt(ctx, db, card, a, "missing")
				} else {
					_, err = r.closeCanceledAttempt(ctx, db, &card, &a)
				}
				cx48Check(t, err)
				failure = true
			}
			if failure || mode == "strict-abort" {
				s := cx48State(t, db, ch, *now)
				want := now.Add(5 * time.Minute)
				if mode == "strict-abort" {
					want = now.Add(-time.Hour)
				}
				if quota.OwnsPoolProbe(r.Home, pool, a.ID, *now) || s.ProbeAttempt != "" || !s.NextProbeAt.Equal(want) {
					t.Fatalf("release: %+v, want %v", s, want)
				}
				return
			}
			if got != ch.ID || a.PID <= 0 {
				t.Fatalf("start %s %+v", got, a)
			}
			a.PID = 0
			cx48Check(t, db.UpdateAttempt(ctx, &a))
			want := ch.ID
			switch mode {
			case "manual", "auth":
				ch.LastError = model.MarkManualDegraded(ch.LastError)
				if mode == "auth" {
					ch.Health = model.HealthAuthFailed
				}
				cx48Check(t, db.UpdateChannel(ctx, &ch))
				want = ""
			case "takeover":
				*now = now.Add(16 * time.Minute)
				rival := a
				rival.ID = "rival"
				if ok, err := r.claimPoolRecheck(ctx, db, rival); err != nil || !ok {
					t.Fatalf("takeover: %v %v", ok, err)
				}
				// A simultaneous pool wait must not hide loss of ownership.
				cx48Check(t, quota.ObserveRuntimeExhaustion(r.Home, pool, "m", *now, now.Add(time.Hour)))
				want = ""
			}
			got, err = r.resumeAttempt(ctx, db, card, obj, &a)
			if err != nil || got != want {
				t.Fatalf("resume got %q %v want %q", got, err, want)
			}
			events, err := db.ListEventsByTypes(ctx, model.EventModelHealthRecovery)
			cx48Check(t, err)
			if mode != "takeover" && len(events) != 2 {
				t.Fatalf("duplicate claim %+v", events)
			}
			if want == "" {
				cx48CheckFailover(t, r, db, ch, card, a.ID)
			}
		})
	}
}

func cx48CheckFailover(t *testing.T, r *Runner, db *store.Store, ch model.Channel, card model.Card, id string) {
	t.Helper()
	ctx := t.Context()
	a, err := db.GetAttempt(ctx, id)
	cx48Check(t, err)
	card = mustCard(t, db, card.ID)
	if a.PID != 0 || a.Outcome != model.OutcomeLaunchFailed || a.EndedAt.IsZero() || card.Status != model.CardWaiting {
		t.Fatalf("unclosed preparation: pid=%d outcome=%s ended=%v card=%s", a.PID, a.Outcome, a.EndedAt, card.Status)
	}
	want := model.Route{Channel: ch.ID, Model: "sibling"}
	if ch.HealthBlocksModel(want.Model) {
		want.Channel = "healthy"
		addPinChannel(t, db, pinChannel{id: want.Channel, modelName: want.Model})
		// As with any failed launch, retry the same card only once its
		// retained checkout is available and the backoff has expired.
		operatorReleaseFailedFixture(t, a)
		until, ok := backoffUntil(card.WaitReason)
		if !ok {
			t.Fatal(card.WaitReason)
		}
		r.Now = func() time.Time { return until }
	} else {
		ch.Models, ch.Concurrency = append(ch.Models, want.Model), 1
		cx48Check(t, db.UpdateChannel(ctx, &ch))
		cx48Check(t, db.CreatePositioning(ctx, &model.Positioning{ID: "sibling", Model: want.Model, Family: ch.Family, Tiers: []model.Tier{card.Tier}}))
		// Another card can use both the only slot and the same file
		// immediately, even while the first checkout is retained.
		next := model.Card{ID: "next", Objective: card.Objective, Kind: card.Kind, Tier: card.Tier, Status: model.CardReady,
			Claims: []model.Claim{{Path: "shared.go"}}}
		cx48Check(t, db.CreateCard(ctx, &next))
	}
	r.Prompt = func(context.Context, prompt.Input) (string, error) { return "retry", nil }
	_, err = r.dispatch(ctx, db)
	cx48Check(t, err)
	open, err := db.ListOpenAttempts(ctx)
	cx48Check(t, err)
	if len(open) != 1 || open[0].Route != want || open[0].PID <= 0 {
		t.Fatalf("want failover to %+v, open=%+v wait=%q", want, open, mustCard(t, db, card.ID).WaitReason)
	}
}

func TestCX48ResumePoolRefusal(t *testing.T) {
	for _, mode := range []string{"before-prep", "during-prep"} {
		t.Run(mode, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			ch := cx48Due(t, db, *now)
			obj, err := db.GetObjective(ctx, oid)
			cx48Check(t, err)
			card := model.Card{ID: "prepared", Objective: oid, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
			cx48Check(t, db.CreateCard(ctx, &card))
			card = mustCard(t, db, card.ID)
			a := model.Attempt{ID: "holder", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "m"}}
			ok, err := r.claimPoolRecheck(ctx, db, a)
			if err != nil || !ok {
				t.Fatalf("initial claim: %v %v", ok, err)
			}
			cx48Check(t, db.CreateAttempt(ctx, &a))
			block := func() {
				cx48Check(t, quota.ObserveRuntimeExhaustion(r.Home, quota.PoolForChannel(r.Home, ch), "", *now, now.Add(time.Hour)))
			}
			if mode == "before-prep" {
				block()
			}
			r.Prompt = func(context.Context, prompt.Input) (string, error) {
				if mode == "before-prep" {
					t.Error("prepared prompt while pool was already blocked")
				}
				block()
				return "prepared", nil
			}
			got, err := r.resumeAttempt(ctx, db, card, obj, &a)
			var refusal routeRefusal
			if got != "" || !errors.Is(err, route.ErrNoCandidate) || !errors.As(err, &refusal) ||
				len(refusal.reason.Filtered) != 1 || refusal.reason.Filtered[0].Reason != route.ReasonExhaustionPool {
				t.Fatalf("resume=%q err=%v filtered=%+v", got, err, refusal.reason.Filtered)
			}
			r.noteNoCandidate(ctx, db, card, obj, []model.Channel{ch}, nil, nil, nil, err)
			if !eventHas(t, db, card.ID, ch.ID+"/m: "+route.ReasonExhaustionPool) {
				t.Fatal("missing route_no_candidate pool diagnostic")
			}
			if mode == "before-prep" && mustCard(t, db, card.ID).Status != card.Status {
				t.Fatal("pool refusal moved card to running")
			}
			if s := cx48State(t, db, ch, *now); s.ProbeAttempt != a.ID || s.Status != model.HealthProbing {
				t.Fatalf("lost health claim while waiting for pool: %+v", s)
			}
		})
	}
}

func TestCX48RenewBeforeHostClaim(t *testing.T) {
	for _, mode := range []string{"slow-prep", "resume", "strict-resume"} {
		t.Run(mode, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			ch := cx48Due(t, db, *now)
			card := model.Card{ID: "renew", Objective: oid, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady, StrictDeps: mode == "strict-resume"}
			cx48Check(t, db.CreateCard(ctx, &card))
			obj, err := db.GetObjective(ctx, oid)
			cx48Check(t, err)
			rows, err := db.ListPositioning(ctx)
			cx48Check(t, err)
			launch := r.Launch
			if mode != "slow-prep" {
				_, err := r.launchCard(ctx, db, mustCard(t, db, card.ID), obj, []model.Channel{ch}, rows, nil, nil)
				cx48Check(t, err)
				open, err := db.ListOpenAttempts(ctx)
				cx48Check(t, err)
				if len(open) != 1 || open[0].PID == 0 {
					t.Fatal("missing initial launch")
				}
				open[0].PID = 0
				cx48Check(t, db.UpdateAttempt(ctx, &open[0]))
				*now = now.Add(16 * time.Minute)
			} else {
				r.Prompt = func(context.Context, prompt.Input) (string, error) {
					*now = now.Add(16 * time.Minute)
					return "prepared", nil
				}
			}
			r.Launch = func(ctx context.Context, home, id string) (int, error) {
				s := cx48State(t, db, ch, *now)
				if s.Status != model.HealthProbing || s.ProbeAttempt != id || !s.ExpiresAt.Equal(now.Add(model.ModelDegradedProbeLeaseTTL)) {
					t.Fatalf("unprotected before PID: %+v", s)
				}
				rival := model.Attempt{ID: "rival", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: "m"}}
				if ok, err := r.claimPoolRecheck(ctx, db, rival); err != nil || ok {
					t.Fatalf("rival before PID: %v %v", ok, err)
				}
				return launch(ctx, home, id)
			}
			got, err := r.launchCard(ctx, db, mustCard(t, db, card.ID), obj, []model.Channel{ch}, rows, nil, nil)
			if err != nil || got != ch.ID {
				t.Fatalf("renewed launch got %q %v", got, err)
			}
		})
	}
}

func TestCX48SingleShotHealthChangedDuringPrep(t *testing.T) {
	for _, health := range []model.Health{model.HealthAuthFailed, model.HealthDegraded} {
		t.Run(string(health), func(t *testing.T) {
			r, db, oid, _ := subscriptionDispatch(t)
			ctx := t.Context()
			ch := model.Channel{ID: "shot", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"m", "sibling"}, Tier: model.TierT2}
			cx48Check(t, db.CreateChannel(ctx, &ch))
			card := newSpeedSpike(t, db, oid, ch, "shot")
			obj, err := db.GetObjective(ctx, oid)
			cx48Check(t, err)
			pos := []model.Positioning{{Model: "m", Tiers: []model.Tier{card.Tier}, Capabilities: []string{"exec"}}}
			r.Prompt = func(context.Context, prompt.Input) (string, error) {
				ch.Health = health
				if health == model.HealthDegraded {
					ch.LastError = model.MarkModelQuarantine("", []string{"sibling"}, "unavailable: model sibling")
				}
				cx48Check(t, db.UpdateChannel(ctx, &ch))
				return "prepared", nil
			}
			r.Launch = func(context.Context, string, string) (int, error) {
				t.Fatal("started after channel health changed")
				return 0, nil
			}
			quotas := stubHeldQuotas{ch.ID: {Ratio: 1, LimitTokens: 100}}
			_, err = r.launchCard(ctx, db, card, obj, []model.Channel{ch}, pos, nil, quotas)
			cx48Check(t, err)
			shot, err := db.SingleShot(ctx, card.ID)
			cx48Check(t, err)
			if !shot.Stopped || shot.LaunchIssued || shot.AttemptID == "" || ch.Health != health {
				t.Fatalf("shot=%+v health=%s", shot, ch.Health)
			}
			a, err := db.GetAttempt(ctx, shot.AttemptID)
			cx48Check(t, err)
			got := mustCard(t, db, card.ID)
			if a.PID != 0 || a.EndedAt.IsZero() || got.Status != model.CardNeedsInput || !strings.Contains(got.WaitReason, errLaunchHealthBlocked.Error()) {
				t.Fatalf("pid=%d ended=%v status=%s reason=%s", a.PID, a.EndedAt, got.Status, got.WaitReason)
			}
		})
	}
}

func TestCX48SavedAndPinnedRoutes(t *testing.T) {
	r, db, oid, now := subscriptionDispatch(t)
	ch := cx48Due(t, db, *now)
	channels := []model.Channel{ch}
	ctx, err := r.prepareRouteInputs(t.Context(), db, channels)
	cx48Check(t, err)
	obj, err := db.GetObjective(ctx, oid)
	cx48Check(t, err)
	pos, err := db.ListPositioning(ctx)
	cx48Check(t, err)
	want := model.Route{Channel: ch.ID, Model: "m"}
	card := model.Card{ID: "saved", Objective: oid, Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT2}
	cx48Check(t, db.CreateCard(ctx, &card))
	got, _, _, settled, err := r.reuseSavedRoute(ctx, db, card, obj, want, channels, pos, nil, nil, card.Tier)
	if err != nil || settled || got != want {
		t.Fatalf("saved %+v settled=%v %v", got, settled, err)
	}
	for _, pin := range []model.Route{{Channel: ch.ID}, {Model: "m"}, want} {
		card.Channel, card.Model = pin.Channel, pin.Model
		got, _, rel, settled, err := r.chooseLaunchRoute(ctx, db, card, obj, channels, pos, nil, nil, card.Tier)
		if err != nil || settled || rel.released || got != want {
			t.Fatalf("pin %+v got %+v released=%v settled=%v %v", pin, got, rel.released, settled, err)
		}
	}
}

// Leave a real, runnable Fake preparation between scheduler confirmation
// and the native host's independent PID transaction.
func cx48PreparedProbe(t *testing.T, r *Runner, db *store.Store, oid, id string, strict bool, sleep string) model.Attempt {
	t.Helper()
	ctx := t.Context()
	card := model.Card{ID: id, Objective: oid, Kind: model.KindDev, Status: model.CardRunning, StrictDeps: strict, Sandbox: "off"}
	cx48Check(t, db.CreateCard(ctx, &card))
	dir := filepath.Join(r.Home, "attempts", id)
	cx48Check(t, os.MkdirAll(dir, 0700))
	a := model.Attempt{ID: id, Card: id, Route: model.Route{Channel: "target", Model: "m"},
		StartedAt: r.now(), Worktree: t.TempDir(), PromptPath: filepath.Join(dir, "prompt.txt")}
	ok, err := r.claimPoolRecheck(ctx, db, a)
	if err != nil || !ok {
		t.Fatalf("claim %s: %t %v", id, ok, err)
	}
	cx48Check(t, db.CreateAttempt(ctx, &a))
	cx48Check(t, os.WriteFile(a.PromptPath, []byte("fixture"), 0600))
	cx48Check(t, os.WriteFile(filepath.Join(dir, "hard-duration"), []byte("1h"), 0600))
	script := fmt.Sprintf(`{"attempts":{"0":{"sleep":%q,"output":"done","exit_code":0}}}`, sleep)
	cx48Check(t, os.WriteFile(filepath.Join(dir, "script.json"), []byte(script), 0600))
	if ok, err := r.confirmHealthProbe(ctx, db, a, false); err != nil || !ok {
		t.Fatalf("pre-launch confirmation %s: %t %v", id, ok, err)
	}
	return a
}

func TestCX48HostRejectsReplacedProbe(t *testing.T) {
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strict=%t", strict), func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			*now = now.Add(-16 * time.Minute)
			ch := cx48Due(t, db, *now)
			old := cx48PreparedProbe(t, r, db, oid, "old", strict, "0s")
			*now = now.Add(16 * time.Minute)
			next := cx48PreparedProbe(t, r, db, oid, "next", strict, "0s")
			for _, a := range []model.Attempt{old, next} {
				cx48Check(t, host.Run(ctx, r.Home, a.ID))
				got, err := db.GetAttempt(ctx, a.ID)
				cx48Check(t, err)
				executors, err := db.ListEntityEvents(ctx, "attempt:"+a.ID, "executor_pgid")
				cx48Check(t, err)
				if a.ID == old.ID {
					if got.PID != 0 || len(executors) != 0 {
						t.Errorf("replaced host took PID %d and started %d executors", got.PID, len(executors))
					}
				} else if got.PID == 0 || got.Exit == nil || *got.Exit != 0 || len(executors) != 1 {
					t.Errorf("new host failed: %+v executors=%d", got, len(executors))
				}
			}
			if s := cx48State(t, db, ch, *now); s.ProbeAttempt != next.ID {
				t.Fatalf("new claim lost: %+v", s)
			}
		})
	}
}

func TestCX48LiveExecutorAfterSlowPreparation(t *testing.T) {
	r, db, oid, now := subscriptionDispatch(t)
	ctx := t.Context()
	*now = now.Add(-10 * time.Minute)
	ch := cx48Due(t, db, *now)
	a := cx48PreparedProbe(t, r, db, oid, "slow", false, "2s")
	hostCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- host.Run(hostCtx, r.Home, a.ID) }()
	defer func() { cx48Check(t, <-done) }()
	var started time.Time
	deadline := time.Now().Add(10 * time.Second)
	for {
		events, err := db.ListEntityEvents(ctx, "attempt:"+a.ID, "executor_pgid")
		cx48Check(t, err)
		if len(events) == 1 {
			started = events[0].TS
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing executor receipt")
		}
		time.Sleep(10 * time.Millisecond)
	}
	*now = a.StartedAt.Add(65 * time.Minute)
	if s := cx48State(t, db, ch, *now); s.Status != model.HealthProbing || s.ProbeAttempt != a.ID {
		t.Errorf("live executor shown as reclaimable: %+v", s)
	}
	card := model.Card{ID: "challenger", Objective: oid, Kind: model.KindDev, Status: model.CardReady}
	cx48Check(t, db.CreateCard(ctx, &card))
	rival := model.Attempt{ID: "rival", Card: card.ID, Route: a.Route}
	if ok, err := r.claimPoolRecheck(ctx, db, rival); err != nil || ok {
		t.Errorf("claimed while executor running: %t %v", ok, err)
	}
	got, err := db.GetAttempt(ctx, a.ID)
	cx48Check(t, err)
	if !host.LiveHost(got) {
		t.Fatal("executor was no longer running during challenge")
	}
	if !got.StartedAt.Equal(a.StartedAt) {
		t.Fatal("the checkout preparation timestamp changed")
	}
	if s := cx48State(t, db, ch, started.Add(model.ModelDegradedProbeHardGrace)); s.Status != model.HealthProbeEligible {
		t.Fatalf("executor receipt removed the zombie ceiling: %+v", s)
	}
}

func TestCX48ReworkReviewHealth(t *testing.T) {
	for _, status := range []string{model.HealthCooldown, model.HealthProbing, model.HealthManualRecovery, string(model.HealthAuthFailed)} {
		t.Run(status, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := loop.WithStore(loop.WithHome(t.Context(), r.Home), db)
			addPinChannel(t, db, pinChannel{id: "author", modelName: "draft"})
			due := now.Add(time.Hour)
			if status == model.HealthProbing {
				due = *now
			}
			ch := cx48Due(t, db, due.Add(time.Hour))
			switch status {
			case model.HealthProbing:
				other := model.Attempt{ID: "other", Route: model.Route{Channel: ch.ID, Model: "m"}}
				if ok, err := r.claimPoolRecheck(ctx, db, other); err != nil || !ok {
					t.Fatalf("initial claim: %t %v", ok, err)
				}
				due = due.Add(model.ModelDegradedProbeLeaseTTL)
			case model.HealthManualRecovery:
				ch.LastError = model.MarkManualDegraded(ch.LastError)
				cx48Check(t, db.UpdateChannel(ctx, &ch))
			case string(model.HealthAuthFailed):
				ch.Health = model.HealthAuthFailed
				cx48Check(t, db.UpdateChannel(ctx, &ch))
			}
			dev := devCard(oid, "dev")
			dev.Status, dev.ReworkCount = model.CardHarvesting, 1
			cx48Check(t, db.CreateCard(ctx, &dev))
			prior := model.Card{ID: "prior", Objective: oid, Kind: model.KindReview, Status: model.CardDone,
				Deps: []string{dev.ID}, Tier: model.TierT1, Channel: ch.ID, Model: "m"}
			cx48Check(t, db.CreateCard(ctx, &prior))
			fix := model.Attempt{ID: "fix", Card: dev.ID, Index: 1, EndedAt: *now, Route: model.Route{Channel: "author", Model: "draft"}}
			cx48Check(t, db.CreateAttempt(ctx, &fix))
			cx48Check(t, loop.Dispose(loop.WithAtomicAttempt(loop.WithAttempt(ctx, fix.ID), &fix), &dev, harvest.Result{Outcome: model.OutcomePassed}))

			dev = mustCard(t, db, dev.ID)
			reviews := reviewsOf(t, db, dev.ID)
			unmet, err := db.ListEntityEvents(ctx, "card:"+dev.ID, "review_hold_unmet")
			cx48Check(t, err)
			questions, err := db.ListQuestions(ctx, oid)
			cx48Check(t, err)
			if status == model.HealthManualRecovery || ch.Health == model.HealthAuthFailed {
				if dev.Status != model.CardNeedsInput || len(reviews) != 1 || len(unmet) != 1 || len(questions) != 1 {
					t.Fatalf("manual hold: dev=%s reviews=%d unmet=%d questions=%d", dev.Status, len(reviews), len(unmet), len(questions))
				}
				return
			}
			if dev.Status != model.CardReviewing || len(reviews) != 2 || len(unmet) != 0 || len(questions) != 0 {
				t.Fatalf("automatic hold: dev=%s reviews=%d unmet=%d questions=%d", dev.Status, len(reviews), len(unmet), len(questions))
			}
			review := reviews[0]
			if review.ID == prior.ID {
				review = reviews[1]
			}
			tier, channel, name, held := loop.ReviewHold(review)
			if review.Status != model.CardReady || !held || tier != prior.Tier || channel != prior.Channel || name != prior.Model {
				t.Fatalf("review lost its hold: %+v", review)
			}
			_, err = r.dispatch(ctx, db)
			cx48Check(t, err)
			if got := mustCard(t, db, review.ID); got.Status != model.CardReady || !eventHas(t, db, review.ID, "target/m: health degraded") {
				t.Fatalf("review did not wait for health: %s %s", got.Status, got.WaitReason)
			}
			*now = due
			_, err = r.dispatch(ctx, db)
			cx48Check(t, err)
			a := subscriptionAttempt(t, db, review.ID)
			if a.PID == 0 || a.Route.Channel != prior.Channel || a.Route.Model != prior.Model || cx48State(t, db, ch, *now).ProbeAttempt != a.ID {
				t.Fatalf("retained review did not launch as probe: %+v", a)
			}
		})
	}
}

func TestCX48PinnedWaitsForProbe(t *testing.T) {
	for _, mode := range []string{"cooldown", "busy", "model-only", "held-review", "held-contention", "manual"} {
		t.Run(mode, func(t *testing.T) {
			r, db, oid, now := subscriptionDispatch(t)
			ctx := t.Context()
			ch := cx48Due(t, db, now.Add(2*time.Hour))
			card := model.Card{ID: "pin", Objective: oid, Kind: model.KindDev, Tier: model.TierT2,
				Status: model.CardReady, Channel: ch.ID, Model: "m"}
			switch mode {
			case "manual":
				ch.LastError = model.MarkManualDegraded(ch.LastError)
				cx48Check(t, db.UpdateChannel(ctx, &ch))
			case "model-only":
				card.Channel = ""
			case "held-review", "held-contention":
				card.Kind = model.KindReview
				card.Body = loop.AppendReviewHold("review", card.Tier, card.Channel, card.Model)
			}
			cx48Check(t, db.CreateCard(ctx, &card))
			due := now.Add(time.Hour)
			dispatchCtx := ctx
			if mode == "busy" || mode == "held-contention" {
				*now = due
				if mode == "held-contention" {
					// Another scheduler wins after the review saw a due probe.
					var err error
					dispatchCtx, err = withHealthEligibility(ctx, db, []model.Channel{ch}, *now)
					cx48Check(t, err)
				}
				other := model.Attempt{ID: "other", Route: model.Route{Channel: ch.ID, Model: "m"}}
				if ok, err := r.claimPoolRecheck(ctx, db, other); err != nil || !ok {
					t.Fatalf("initial claim: %t %v", ok, err)
				}
				due = due.Add(model.ModelDegradedProbeLeaseTTL)
			}
			_, err := r.dispatch(dispatchCtx, db)
			cx48Check(t, err)
			got := mustCard(t, db, card.ID)
			questions, err := db.ListQuestions(ctx, oid)
			cx48Check(t, err)
			if mode == "manual" {
				if got.Status != model.CardNeedsInput || len(questions) != 1 {
					t.Fatalf("manual hold: status=%s questions=%d", got.Status, len(questions))
				}
				return
			}
			if got.Status != model.CardReady || got.Channel != card.Channel || got.Model != card.Model || len(questions) != 0 ||
				!eventHas(t, db, card.ID, "target/m: health degraded") {
				t.Fatalf("waiting pin: status=%s route=%s/%s questions=%d", got.Status, got.Channel, got.Model, len(questions))
			}
			*now = due
			_, err = r.dispatch(ctx, db)
			cx48Check(t, err)
			open, err := db.ListOpenAttempts(ctx)
			cx48Check(t, err)
			s := cx48State(t, db, ch, *now)
			if len(open) != 1 || open[0].Card != card.ID || open[0].PID == 0 || s.ProbeAttempt != open[0].ID {
				t.Fatalf("pin did not resume: open=%+v state=%+v", open, s)
			}
		})
	}
}

func TestCX48SingleShotCannotProbe(t *testing.T) {
	r, db, oid, now := subscriptionDispatch(t)
	ctx := t.Context()
	ch := model.Channel{ID: "shot", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"m"}, Tier: model.TierT2}
	ch.QuotaWindows = []model.QuotaWindow{windowWithRemaining("5h", now.Add(time.Hour), 1)}
	cx48Check(t, db.CreateChannel(ctx, &ch))
	card := newSpeedSpike(t, db, oid, ch, "approved")
	ch.Health = model.HealthDegraded
	ch.LastError = model.MarkModelQuarantine("", ch.Models, "unavailable: model m")
	cx48Check(t, db.UpdateChannel(ctx, &ch))
	cx48Check(t, loop.AppendHealthRecoveryTx(ctx, db, ch.ID, now.Add(-time.Hour), model.ModelHealthRecoveryEvent{
		Action: "degraded", Model: "m", NextProbeAt: *now}))
	cx48Check(t, db.CreatePositioning(ctx, &model.Positioning{ID: "shot", Model: "m", Tiers: []model.Tier{card.Tier}, Capabilities: []string{"exec"}}))
	_, err := r.dispatch(ctx, db)
	cx48Check(t, err)
	shot, err := db.SingleShot(ctx, card.ID)
	cx48Check(t, err)
	got := mustCard(t, db, card.ID)
	events, err := db.ListEntityEvents(ctx, "channel:"+ch.ID, model.EventModelHealthRecovery)
	cx48Check(t, err)
	if !shot.Stopped || shot.AttemptID != "" || got.Status != model.CardNeedsInput ||
		!strings.Contains(got.WaitReason, "health") || len(events) != 1 {
		t.Fatalf("stopped=%t attempt=%q status=%s reason=%q recovery events=%d", shot.Stopped, shot.AttemptID, got.Status, got.WaitReason, len(events))
	}
}
