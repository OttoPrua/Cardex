package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestSpeedCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo)
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "objective")
	code, _, errb := callCLI(t, []string{"--home", home, "card", "add", "--strict-comparison", "--speed", "fast", "--objective", "o1", "--title", "nope", "--channel", "api", "--model", "m", "--body", "question"})
	if code != 2 || !strings.Contains(errb, "--strict-comparison cannot be combined with --speed") {
		t.Fatalf("strict add code %d stderr %s", code, errb)
	}
	mustHome(t, home, "card", "add", "--id", "fast", "--objective", "o1", "--title", "fast", "--speed", "fast")
	show := mustHome(t, home, "card", "show", "fast")
	if !strings.Contains(show, "speed=fast") {
		t.Fatalf("show %s", show)
	}
	raw := mustHome(t, home, "card", "show", "fast", "--json")
	if !strings.Contains(raw, `"speed":"fast"`) && !strings.Contains(raw, `"speed": "fast"`) {
		t.Fatalf("json %s", raw)
	}
	mustHome(t, home, "card", "update", "fast", "--speed", "clear")
	show = mustHome(t, home, "card", "show", "fast")
	if strings.Contains(show, "speed=") {
		t.Fatalf("cleared show %s", show)
	}
	mustHome(t, home, "card", "update", "fast", "--speed", "fast")
	withDB(t, home, func(db *store.Store) {
		events, err := db.ListEvents(t.Context(), "card:fast")
		if err != nil {
			t.Fatal(err)
		}
		var saw bool
		for _, event := range events {
			if event.Type == "card_updated" && strings.Contains(string(event.Data), `"speed"`) {
				saw = true
			}
		}
		if !saw {
			t.Fatalf("speed update events %+v", events)
		}
	})
	code, _, errb = callCLI(t, []string{"--home", home, "card", "add", "--id", "shot", "--objective", "o1", "--title", "shot", "--kind", "spike", "--channel", "cursor", "--model", "m", "--acceptance", "true", "--single-shot-duration", "15m", "--speed", "fast"})
	if code != 2 || !strings.Contains(errb, "--single-shot-duration cannot be combined with --speed") {
		t.Fatalf("single-shot speed code %d stderr %s", code, errb)
	}

	configureSpeedChannels(t, home)
	var sim sched.RouteSimulation
	raw = mustHome(t, home, "route", "simulate", "fast", "--json")
	if err := json.Unmarshal([]byte(raw), &sim); err != nil || sim.Current == nil || sim.Current.Route.Speed != model.SpeedFast || sim.Current.Route.Channel != "codex" {
		t.Fatalf("simulate %s %v", raw, err)
	}
	var explain routeExplanation
	raw = mustHome(t, home, "route", "explain", "fast", "--json")
	if err := json.Unmarshal([]byte(raw), &explain); err != nil || explain.Dispatch == nil || explain.Dispatch.Speed != model.SpeedFast {
		t.Fatalf("explain %s %v", raw, err)
	}
	if !speedFiltered(explain.Filtered, "fake") {
		t.Fatalf("explain filtered %+v", explain.Filtered)
	}

	mustHome(t, home, "card", "add", "--id", "pinned", "--objective", "o1", "--title", "pinned", "--channel", "fake", "--model", "m", "--speed", "fast")
	raw = mustHome(t, home, "route", "simulate", "pinned", "--json")
	if err := json.Unmarshal([]byte(raw), &sim); err != nil || sim.Path != "pinned" || sim.Current == nil || sim.Current.Error == "" || !speedFiltered(sim.Current.Reason.Filtered, "fake") {
		t.Fatalf("pinned simulate %s %v", raw, err)
	}
}

func TestSpeedVerify(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	ended := time.Now().UTC()
	attempt := model.Attempt{
		ID: "a-speed", EndedAt: ended, Outcome: model.OutcomePassed,
		Route:      model.Route{Channel: "codex", Model: "m", Speed: model.SpeedFast},
		BaseCommit: "abc", HeadCommit: "def",
	}
	card := model.Card{ID: "c", Kind: model.KindDev, Status: model.CardDone}
	writeSpeedSummary(t, home, attempt, "")
	got := verifyAttempt(home, card, attempt)
	if got.Result != "failed" || !strings.Contains(got.Reason, "summary does not match") {
		t.Fatalf("verify %+v", got)
	}
	writeSpeedSummary(t, home, attempt, model.SpeedFast)
	got = verifyAttempt(home, card, attempt)
	if got.Result == "failed" && strings.Contains(got.Reason, "summary does not match") {
		t.Fatalf("matching speed still failed %+v", got)
	}
}

func configureSpeedChannels(t *testing.T, home string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_quota":"allow"}`), 0600); err != nil {
		t.Fatal(err)
	}
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		for _, ch := range []model.Channel{
			{ID: "codex", Runner: model.RunnerCodex, Health: model.HealthOK, Models: []string{"m"}},
			{ID: "fake", Runner: model.RunnerFake, Health: model.HealthOK, Models: []string{"m"}},
		} {
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
		}
		row := model.Positioning{ID: "pos-m", Model: "m", Tiers: []model.Tier{model.TierT1, model.TierT2, model.TierT3}, Kinds: []model.CardKind{model.KindDev}}
		if err := db.CreatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	})
}

func writeSpeedSummary(t *testing.T, home string, attempt model.Attempt, speed string) {
	t.Helper()
	sum := harvest.Summary{
		AttemptID: attempt.ID, Channel: attempt.Route.Channel, Model: attempt.Route.Model, Speed: speed,
		BaseCommit: attempt.BaseCommit, HeadCommit: attempt.HeadCommit, Match: true,
		Files: []harvest.FileChange{}, Acceptance: []harvest.AcceptanceResult{},
	}
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	path := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func speedFiltered(filtered []model.FilteredCandidate, channel string) bool {
	for _, item := range filtered {
		if item.Channel == channel && item.Reason == "speed_unsupported" {
			return true
		}
	}
	return false
}
