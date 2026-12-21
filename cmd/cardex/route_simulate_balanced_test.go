package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestRouteSimulateBalancedCLI(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home, WorktreeRoot: filepath.Join(home, "wt")}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "o", Mode: model.ModeManual, Status: model.ObjectiveActive, FreezeMode: model.FreezeFast, IntegrationBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, ch := range []model.Channel{
		{ID: "alpha", Runner: model.RunnerFake, Family: "fam-a", SourceGroup: "alpha", Models: []string{"workhorse"}, Health: model.HealthOK, Tier: model.TierT2, Concurrency: 2},
		{ID: "beta", Runner: model.RunnerFake, Family: "fam-b", SourceGroup: "beta", Models: []string{"sidekick"}, Health: model.HealthOK, Tier: model.TierT2, Concurrency: 2},
	} {
		if err := db.CreateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{ID: "pos-" + ch.ID, Model: ch.Models[0], Family: ch.Family, Tiers: []model.Tier{model.TierT2}, Preference: 1}); err != nil {
			t.Fatal(err)
		}
		remain := 0.80
		window := ch.ID + "-week"
		snap := quota.Subscription{Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now,
			Windows: []quota.SubscriptionWindow{{ID: window, Period: "weekly", Remaining: &remain, ResetAt: now.Add(48 * time.Hour), WindowMinutes: 10080}}}
		if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, snap); err != nil {
			t.Fatal(err)
		}
		if _, err := quota.SaveMappingConfirmation(home, ch, snap.Provider, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "work", Objective: "o", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}); err != nil {
		t.Fatal(err)
	}
	cfg := `{"schedules":[],"subscription_routing":{"balance":{"mode":"off","pools":[{"id":"alpha","weight":4,"match":{"channels":["alpha"],"models":["workhorse"]},"windows":[{"id":"alpha-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]},{"id":"beta","weight":1,"match":{"channels":["beta"],"models":["sidekick"]},"windows":[{"id":"beta-week","period":"weekly","reserve":0.2,"estimated_cost":0.05}]}]}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, out, errText := runMain(t, "--home", home, "--json", "route", "simulate", "work", "--policy", "balanced")
	if code != 0 {
		t.Fatalf("simulate exit %d: %s %s", code, out, errText)
	}
	var got sched.RouteSimulation
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Current == nil || got.Balanced == nil || got.Balanced.Reason.Balance == nil {
		t.Fatalf("cli balanced output %s", out)
	}
	if got.Current.Reason.Balance != nil {
		t.Fatalf("baseline wrote balance: %s", out)
	}
	if err := store.InspectClean(filepath.Join(home, "cardex.db"), func(clean *store.Store) {
		if _, err := (&sched.Runner{Home: home}).SimulateRoute(ctx, clean, "work", "balanced"); err != nil {
			t.Errorf("inspect simulate: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}
