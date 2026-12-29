package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

func checkCX48Schema(t *testing.T, db *store.Store) {
	t.Helper()
	if version, err := db.SchemaVersion(t.Context()); err != nil || version != 20 {
		t.Fatalf("schema=%d err=%v", version, err)
	}
}

func TestCX48ChannelSetClears(t *testing.T) {
	home := t.TempDir()
	writeEngineConfig(t, home, `{"engines":{"fixture":{"protocol":"anthropic-compatible","base_url":"https://api.example.test","default_model":"fixture-m","credential":{"source":"env","name":"CARDEX_FIXTURE_PROBE"}}}}`)
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	checkCX48Schema(t, db)
	check := func(id string, n int, health model.Health) {
		t.Helper()
		ch, err := db.GetChannel(t.Context(), id)
		if err != nil || ch.Health != health {
			t.Fatalf("%s: %+v %v", id, ch, err)
		}
		events, err := db.ListEntityEvents(t.Context(), "channel:"+id, model.EventModelHealthRecovery)
		if err != nil || len(events) != n {
			t.Fatalf("%s: %d events, want %d: %v", id, len(events), n, err)
		}
		for _, ev := range events {
			var d model.ModelHealthRecoveryEvent
			if err := json.Unmarshal(ev.Data, &d); err != nil || d.Action != "cleared" || d.Model != "" {
				t.Fatalf("reset %+v %v", d, err)
			}
		}
	}
	mustHome(t, home, "channel", "set", "--id", "ordinary", "--runner", "codex")
	for i, health := range []model.Health{model.HealthDegraded, model.HealthAuthFailed, model.HealthOK} {
		mustHome(t, home, "channel", "set", "--id", "ordinary", "--health", string(health))
		check("ordinary", i+1, health)
	}
	mustHome(t, home, "channel", "set", "--id", "api", "--runner", "claude", "--engine-profile", "fixture", "--family", "fixture")
	check("api", 1, model.HealthDegraded)
	mustHome(t, home, "channel", "set", "--id", "api", "--health", "auth_failed")
	check("api", 2, model.HealthAuthFailed)
	mustHome(t, home, "channel", "set", "--id", "api", "--health", "degraded")
	check("api", 3, model.HealthDegraded)
	mustHome(t, home, "channel", "set", "--id", "api", "--redline", "0.4")
	check("api", 3, model.HealthDegraded)
	checkCX48Schema(t, db)
}

func TestCX48RouteInspectAndChannelCheck(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o", "--project", "p", "--title", "objective")
	mustHome(t, home, "card", "add", "--id", "work", "--objective", "o", "--title", "work")
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	checkCX48Schema(t, db)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ch := model.Channel{ID: "target", Runner: model.RunnerFake, Health: model.HealthDegraded, Models: []string{"m", "sibling"}, LastError: model.MarkModelQuarantine("", []string{"m"}, "private detail")}
	check(db.CreateChannel(ctx, &ch))
	check(db.CreateChannel(ctx, &model.Channel{ID: "manual", Runner: model.RunnerFake, Health: model.HealthDegraded, LastError: model.MarkManualDegraded("")}))
	check(db.CreatePositioning(ctx, &model.Positioning{ID: "target", Model: "m", Tiers: []model.Tier{model.TierT1, model.TierT2, model.TierT3}}))
	history := model.RouteReason{Filtered: []model.FilteredCandidate{{Channel: "historic", Model: "old", Reason: "original"}}}
	now := time.Now().UTC()
	check(db.CreateAttempt(ctx, &model.Attempt{ID: "old", Card: "work", RouteReason: history, Outcome: model.OutcomePassed, EndedAt: now.Add(-3 * time.Hour)}))
	type file struct {
		Content  string
		Modified time.Time
	}
	files := func() []file {
		var out []file
		for _, name := range []string{"cardex.db", "cardex.db-wal"} {
			path := filepath.Join(home, name)
			st, err := os.Stat(path)
			if os.IsNotExist(err) {
				out = append(out, file{})
				continue
			}
			check(err)
			b, err := os.ReadFile(path)
			check(err)
			out = append(out, file{string(b), st.ModTime()})
		}
		return out
	}
	inspect := func(want string) {
		t.Helper()
		before := files()
		var sim sched.RouteSimulation
		raw := mustHome(t, home, "--json", "route", "simulate", "work", "--policy", "current")
		check(json.Unmarshal([]byte(raw), &sim))
		s := sim.HealthRecovery.ForModel("m")
		if s.Status != want || sim.Current == nil || (sim.Current.Route.Channel == ch.ID) != (want == model.HealthProbeEligible) {
			t.Fatalf("%s: %s", want, raw)
		}
		var explain routeExplanation
		raw = mustHome(t, home, "--json", "route", "explain", "work")
		check(json.Unmarshal([]byte(raw), &explain))
		got := explain.HealthRecovery.ForModel("m")
		if !reflect.DeepEqual(history.Filtered, explain.Filtered) || got.Status != want || got.NextProbeAt.IsZero() || got.NextProbeAt.Location() != time.UTC || (want == model.HealthProbing && got.ProbeAttempt != "probe") || (want == model.HealthCooldown && got.Remaining <= 0) {
			t.Fatal(raw)
		}
		if !reflect.DeepEqual(files(), before) {
			t.Fatal("inspect changed database or WAL")
		}
	}
	check(loop.AppendHealthRecoveryTx(ctx, db, ch.ID, now.Add(-time.Hour), model.ModelHealthRecoveryEvent{Action: "degraded", Model: "m", NextProbeAt: now.Add(time.Hour)}))
	inspect(model.HealthCooldown)
	original := runCompatibleProbe
	t.Cleanup(func() { runCompatibleProbe = original })
	runCompatibleProbe = func(context.Context, string, model.Channel, string, []string) runner.CompatibleProbeReceipt {
		t.Fatal("unexpected inference probe")
		return runner.CompatibleProbeReceipt{}
	}
	text := mustHome(t, home, "channel", "check")
	for _, want := range []string{"model=m status=cooldown", "next_probe_at=", "model=sibling status=healthy", "manual_recovery_required"} {
		if !strings.Contains(text, want) || strings.Contains(text, "private detail") {
			t.Fatal(text)
		}
	}
	check(loop.AppendHealthRecoveryTx(ctx, db, ch.ID, now.Add(-time.Minute), model.ModelHealthRecoveryEvent{Action: "degraded", Model: "m", NextProbeAt: now.Add(-time.Second)}))
	inspect(model.HealthProbeEligible)
	check(loop.AppendHealthRecoveryTx(ctx, db, ch.ID, now, model.ModelHealthRecoveryEvent{Action: "probe_claimed", Model: "m", AttemptID: "probe", ExpiresAt: now.Add(time.Minute)}))
	inspect(model.HealthProbing)
	checkCX48Schema(t, db)
	check(db.Close())
	inspect(model.HealthProbing)
}
