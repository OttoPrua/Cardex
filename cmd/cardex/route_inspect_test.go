package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/sched"
)

func TestRouteExplainAndSimulateSubscriptionRules(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	ch := model.Channel{ID: "agy", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"gemini-4-neon-xhigh"}}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	row := model.Positioning{ID: "pos-agy", Model: ch.Models[0], Tiers: []model.Tier{model.TierT1, model.TierT2, model.TierT3}}
	if err := db.CreatePositioning(t.Context(), &row); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	remaining := .04
	s := quota.Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now, Windows: []quota.SubscriptionWindow{
		{ID: "gemini-week", Period: "weekly", Remaining: &remaining, ResetAt: now.Add(time.Hour)},
	}}
	if err := quota.SaveSubscription(home, "", ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
	config := `{"schedules":[],"subscription_routing":{"rules":[{"id":"agy-week","mode":"shadow","match":{"channel":"agy","models":["gemini-*"],"provider":"antigravity","window":{"id":"gemini-week"}},"exclude_below":0.05}]}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	var explain routeExplanation
	raw := mustHome(t, home, "route", "explain", "work", "--json")
	if err := json.Unmarshal([]byte(raw), &explain); err != nil || len(explain.CurrentRuleHits) != 1 ||
		explain.CurrentRuleHits[0].Action != "exclude" || explain.CurrentRuleHits[0].Mode != "shadow" {
		t.Fatalf("wrong explain: %s (%v)", raw, err)
	}
	var sim sched.RouteSimulation
	raw = mustHome(t, home, "route", "simulate", "work", "--policy", "full", "--json")
	if err := json.Unmarshal([]byte(raw), &sim); err != nil || sim.Current == nil || sim.Full == nil || !sim.Diverged ||
		sim.Current.Route.Channel != ch.ID || sim.Full.Route.Channel != "" || len(sim.Full.Reason.SubscriptionRules) != 1 {
		t.Fatalf("wrong simulation: %s (%v)", raw, err)
	}
}

func TestRouteExplainAndClearSuspectedExhaustion(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	ctx := t.Context()
	ch := model.Channel{ID: "cursor", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"limited"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	pool := quota.PoolForChannel(home, ch)
	if err := db.WithWriteTx(ctx, func(ctx context.Context) error {
		return quota.ObserveSuspectedExhaustion(home, pool, "limited", "failed", now, true, false, 1, time.Hour)
	}); err != nil {
		t.Fatal(err)
	}
	explain := func() routeExplanation {
		t.Helper()
		var result routeExplanation
		raw := mustHome(t, home, "route", "explain", "work", "--json")
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if states := explain().SuspectedPools[ch.ID]; len(states) != 1 || states[0].Count != 1 ||
		states[0].Model != "limited" || states[0].RecheckAt == nil || !states[0].RecheckAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("suspect missing in explain: %+v", states)
	}
	mustHome(t, home, "channel", "clear-exhaustion-pool", "--id", ch.ID)
	if states := explain().SuspectedPools; len(states) != 0 {
		t.Fatalf("clear left suspected state: %+v", states)
	}
}

func TestRouteCommandsDoNotAlterDatabaseOrWAL(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o1", "--title", "work")
	db := openBriefDB(t, home)
	ch := model.Channel{ID: "sample", Runner: model.RunnerFake, Tier: model.TierT2, Redline: .1, Health: model.HealthOK}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, err := quota.SaveMappingConfirmation(home, ch, "codex", now)
	if err != nil {
		t.Fatal(err)
	}
	hold := quota.RedlineHold{Key: c.Key, Fingerprint: c.Fingerprint, Provider: c.Provider, Redline: .1, Floor: .05, ResetAt: now.Add(time.Hour)}
	if err := quota.SaveRedlineHold(home, hold); err != nil {
		t.Fatal(err)
	}
	type fileState struct {
		bytes []byte
		mtime time.Time
	}
	read := func(name string) fileState {
		t.Helper()
		path := filepath.Join(home, name)
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return fileState{}
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return fileState{b, info.ModTime()}
	}
	check := func(live bool) {
		database, wal := read("cardex.db"), read("cardex.db-wal")
		if (len(wal.bytes) != 0) != live {
			t.Fatalf("unexpected WAL: live=%v length=%d", live, len(wal.bytes))
		}
		explanation := mustHome(t, home, "route", "explain", "work", "--json")
		var result routeExplanation
		if err := json.Unmarshal([]byte(explanation), &result); err != nil || len(result.Current) != 1 ||
			result.Current[0].Mapping != "confirmed" || result.Current[0].HoldUntil == nil {
			t.Fatalf("unexpected explain output: %s (%v)", explanation, err)
		}
		mustHome(t, home, "route", "simulate", "work", "--policy", "soft", "--json")
		mustHome(t, home, "route", "shadow-report", "--json")
		for name, before := range map[string]fileState{"cardex.db": database, "cardex.db-wal": wal} {
			after := read(name)
			if !before.mtime.Equal(after.mtime) || !bytes.Equal(before.bytes, after.bytes) {
				t.Fatalf("%s changed (live=%v)", name, live)
			}
		}
	}
	check(true)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	check(false)
}
