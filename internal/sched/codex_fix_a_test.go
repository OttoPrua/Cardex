package sched

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestP0_1_SavedLaunchRouteEnforcesQuotaAdmission(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"exclude"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "ch-saved", Health: model.HealthOK, Models: []string{"m1"}, Runner: model.RunnerCodex}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	pos := []model.Positioning{{Model: "m1", Tiers: []model.Tier{model.TierT2}}}
	for i := range pos {
		if err := db.CreatePositioning(ctx, &pos[i]); err != nil {
			t.Fatal(err)
		}
	}
	obj := model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Tier: model.TierT2, Title: "T1", Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"channel": "ch-saved", "model": "m1"})
	if err := db.AppendEvent(ctx, &model.Event{TS: now.Add(-time.Minute), Entity: "card:c1", Type: model.EventLaunchFailed, Data: data}); err != nil {
		t.Fatal(err)
	}

	r := New(home)
	r.Now = func() time.Time { return now }
	led := quota.New()
	led.SetClock(r.now)
	led.Configure(ch)

	rt, reason, _, settled, err := r.resolveLaunchRoute(ctx, db, card, obj, []model.Channel{ch}, pos, map[string]int{}, led, model.TierT2)
	if err == nil && !settled {
		t.Fatalf("saved launch route bypassed unknown_quota=exclude: rt=%+v reason=%+v", rt, reason)
	}
}

func TestP1_7_ReserveMaxAgeUsesConfiguredMaxAge(t *testing.T) {
	if got := reserveMaxAgeOf(2*time.Minute, 0); got != 10*time.Minute {
		t.Fatalf("default got %v, want 10m", got)
	}
	if got := reserveMaxAgeOf(2*time.Minute, 12*time.Minute); got != 12*time.Minute {
		t.Fatalf("configured 12m got %v, want 12m", got)
	}
	if got := reserveMaxAgeOf(14*time.Minute, 12*time.Minute); got != 14*time.Minute {
		t.Fatalf("grace 14m > configured 12m got %v, want 14m", got)
	}
	if got := reserveMaxAgeOf(2*time.Minute, 30*time.Minute); got != 15*time.Minute {
		t.Fatalf("capped 30m got %v, want 15m", got)
	}
	if got := reserveMaxAgeOf(20*time.Minute, 5*time.Minute); got != 15*time.Minute {
		t.Fatalf("capped grace 20m got %v, want 15m", got)
	}
}

func TestP1_8_AttemptExplicitlyUnsent(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	now := time.Now().UTC()
	appendFinish := func(id, payload string) {
		t.Helper()
		if err := db.AppendEvent(ctx, &model.Event{
			TS: now, Entity: "attempt:" + id, Type: "host_finish", Data: []byte(payload),
		}); err != nil {
			t.Fatal(err)
		}
	}
	appendFinish("a-unsent", `{"started":false,"error_class":"launch_failed"}`)
	appendFinish("a-started", `{"started":true,"error_class":"launch_failed"}`)

	if !attemptExplicitlyUnsent(ctx, db, model.Attempt{ID: "a-unsent", Outcome: model.OutcomeLaunchFailed}) {
		t.Fatal("started:false should be explicitly unsent")
	}
	if attemptExplicitlyUnsent(ctx, db, model.Attempt{ID: "a-started", Outcome: model.OutcomeLaunchFailed}) {
		t.Fatal("started:true must NOT be treated as unsent")
	}
	if attemptExplicitlyUnsent(ctx, db, model.Attempt{ID: "a-missing", Outcome: model.OutcomeLaunchFailed}) {
		t.Fatal("missing host_finish must fail closed (not unsent)")
	}
	if !attemptExplicitlyUnsent(ctx, db, model.Attempt{ID: "a-nosend", Usage: model.Usage{Source: "strict_budget_no_send"}}) {
		t.Fatal("strict_budget_no_send should be explicitly unsent")
	}
}

func TestP1_7_EnsureBalanceOccupancyIncludesEndedAttemptReserve(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	now := time.Date(2026, 12, 24, 2, 0, 0, 0, time.UTC)
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ch := model.Channel{ID: "pool-ch", Health: model.HealthOK, Models: []string{"m1"}}
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Tier: model.TierT2, Title: "T1", Status: model.CardDone}); err != nil {
		t.Fatal(err)
	}
	exit := 0
	attempt := model.Attempt{
		ID:        "a-ended",
		Card:      "c1",
		Route:     model.Route{Channel: "pool-ch", Model: "m1"},
		Outcome:   model.OutcomePassed,
		Exit:      &exit,
		StartedAt: now.Add(-3 * time.Minute),
		EndedAt:   now.Add(-30 * time.Second),
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}

	policy := &route.SubscriptionPolicy{
		Balance: &route.BalancePolicy{
			Mode:        "balanced",
			SettleGrace: 2 * time.Minute,
			Pools: []route.BalancePool{{
				ID:    "pool-a",
				Match: route.BalancePoolMatch{Channels: []string{"pool-ch"}},
				Windows: []route.BalanceWindow{{
					ID: "5h", Period: "5h", EstimatedCost: 0.05,
				}},
			}},
		},
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	occ, err := r.projectBalanceOccupancyLive(ctx, db, []model.Channel{ch}, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	if occ.PoolInFlight["pool-a"] != 0 {
		t.Fatalf("ended attempt must not count as in-flight, got %d", occ.PoolInFlight["pool-a"])
	}
	if occ.PoolReserved["pool-a"]["5h"] <= 0 {
		t.Fatalf("ended attempt within settle grace must reserve pool quota, got %+v", occ.PoolReserved)
	}
}
