package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/sched"
)

const profileConfig = `{
	"extra":{"opaque":9007199254740993,"nested":[true,null]},
	"loop":{"rework_limit":3},
	"dispatch_profiles":{
		"burst":{"kinds":{"dev":{"channel":"beta","model":"sidekick"}},"review_focus":"check ranges"},
		"local":{"kinds":{"dev":{"channel":"alpha","model":"workhorse"}}},
		"gone":{"kinds":{"dev":{"channel":"missing","model":"other"}}},
		"past":{"kinds":{"dev":{"channel":"beta","model":"sidekick"}},"expires_at":"2000-01-01T00:00:00Z"}
	}
}`

func TestRouteProfileConfigOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	path := filepath.Join(home, "config.json")
	if err := os.WriteFile(path, []byte(profileConfig), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	// Compare every other value without rounding unknown large integers.
	otherKeys := func(raw []byte) string {
		t.Helper()
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		delete(doc, "active_profile")
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tc := range []struct {
		name, status string
	}{
		{"burst", "active"}, {"past", "expired"}, {"", "unset"},
	} {
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if tc.name == "" {
			mustHome(t, home, "route", "profile", "clear")
		} else {
			mustHome(t, home, "route", "profile", "set", tc.name)
		}
		after, err := os.Stat(path)
		if err != nil || os.SameFile(before, after) || after.Mode().Perm() != 0640 {
			t.Fatalf("config was not atomically replaced with original permissions: %v %v", after, err)
		}
		raw := mustHome(t, home, "route", "profile", "show", "--json")
		var show struct {
			Active   string                                `json:"active_profile"`
			Status   string                                `json:"status"`
			Profiles map[string]loop.DispatchProfileConfig `json:"dispatch_profiles"`
		}
		if err := json.Unmarshal([]byte(raw), &show); err != nil || show.Active != tc.name || show.Status != tc.status ||
			len(show.Profiles) != 4 || show.Profiles["burst"].ReviewFocus != "check ranges" {
			t.Fatalf("profile show: %s (%v)", raw, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || otherKeys(data) != otherKeys([]byte(profileConfig)) {
			t.Fatalf("config changed: %s (%v)", data, err)
		}
		if code, _, _ := callCLI(t, []string{"--home", home, "route", "profile", "set", "undefined"}); code == 0 {
			t.Fatal("undefined profile accepted")
		}
		untouched, err := os.Stat(path)
		if err != nil || !os.SameFile(after, untouched) {
			t.Fatal("show or invalid set rewrote config")
		}
	}
	files, err := os.ReadDir(home)
	if err != nil || len(files) != 1 || files[0].Name() != "config.json" {
		t.Fatalf("unexpected DB or staging files: %v %v", files, err)
	}
}

func TestObjectiveProfileEventsAndRouteExplanation(t *testing.T) {
	home := balancedCLIHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(profileConfig), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "route", "profile", "set", "burst")
	mustHome(t, home, "objective", "add", "--project", "p", "--id", "added", "--title", "added", "--profile", "local")
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if got, err := db.ObjectiveProfile(ctx, "added"); err != nil || got != "local" {
		t.Fatalf("add profile=%q err=%v", got, err)
	}
	simulate := func(name, channel, fallback string) *sched.SimulatedRoute {
		t.Helper()
		raw := mustHome(t, home, "route", "simulate", "work", "--policy", "current", "--json")
		var sim sched.RouteSimulation
		if err := json.Unmarshal([]byte(raw), &sim); err != nil || sim.Current == nil {
			t.Fatalf("simulate: %s (%v)", raw, err)
		}
		p := sim.Current.Reason.Profile
		if p == nil || p.Name != name || p.Applied != (fallback == "") || p.FallbackReason != fallback ||
			sim.Current.Route.Channel != channel || (fallback == "expired" && p.Status != "expired") {
			t.Fatalf("unexpected simulation: %s", raw)
		}
		return sim.Current
	}
	original := simulate("burst", "beta", "")
	for _, name := range []string{"local", "clear", "gone", "", "past"} {
		mustHome(t, home, "objective", "set", "o", "--profile", name)
		switch name {
		case "local":
			simulate(name, "alpha", "")
		case "gone":
			simulate(name, "alpha", "not_eligible")
		case "past":
			simulate(name, "alpha", "expired")
		default:
			simulate("burst", "beta", "")
		}
	}
	events, err := db.ListEvents(ctx, "objective:o")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range events {
		if e.Type == "objective_profile_set" {
			var name string
			if err := json.Unmarshal(e.Data, &name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
	}
	if len(names) != 5 || names[1] != "" || names[3] != "" {
		t.Fatalf("objective events %v", names)
	}
	explain := func() routeExplanation {
		t.Helper()
		raw := mustHome(t, home, "route", "explain", "work", "--json")
		var out routeExplanation
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := explain(); out.Profile == nil || out.Profile.Status != "expired" || out.Profile.Applied {
		t.Fatalf("missing current profile before first attempt: %+v", out.Profile)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a", Card: "work", Route: original.Route, RouteReason: original.Reason, Outcome: model.OutcomePassed}); err != nil {
		t.Fatal(err)
	}
	if out := explain(); out.Profile == nil || *out.Profile != *original.Reason.Profile || out.CurrentProfile == nil || out.CurrentProfile.Status != "expired" {
		t.Fatalf("stored vs current: %+v / %+v", out.Profile, out.CurrentProfile)
	}
}
