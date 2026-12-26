package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/workspace"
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
	// On Windows os.Stat can defer looking up the file ID until SameFile.
	// Capture it from a handle and close the handle before the next rename.
	statConfig := func() os.FileInfo {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return info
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
		perm         os.FileMode
	}{
		{"local", "active", 0o600}, {"", "unset", 0o600},
		{"burst", "active", 0o640}, {"past", "expired", 0o640}, {"", "unset", 0o640},
	} {
		if runtime.GOOS != "windows" {
			if err := os.Chmod(path, tc.perm); err != nil {
				t.Fatal(err)
			}
		}
		before := statConfig()
		if tc.name == "" {
			mustHome(t, home, "route", "profile", "clear")
		} else {
			mustHome(t, home, "route", "profile", "set", tc.name)
		}
		after := statConfig()
		if os.SameFile(before, after) {
			t.Fatal("config was not replaced")
		}
		if runtime.GOOS != "windows" && after.Mode().Perm() != tc.perm {
			t.Fatalf("config permissions = %o, want %o", after.Mode().Perm(), tc.perm)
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
		if !os.SameFile(after, statConfig()) {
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

const retryReviewProfile = `{"schedules":[],"loop":{"retry_backoff_seconds":0},"active_profile":"burst","dispatch_profiles":{"burst":{"kinds":{"review":{"channel":"beta","model":"sidekick"}}}}}`

func profileDispatchHome(t *testing.T, kind model.CardKind) (string, *store.Store) {
	t.Helper()
	home, repo := balancedCLIHome(t), t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	initGit(t, repo, "main")
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	project, err := db.GetProject(t.Context(), "p")
	if err != nil {
		t.Fatal(err)
	}
	project.RepoPath = repo
	if err := db.UpdateProject(t.Context(), &project); err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(retryReviewProfile, "review", string(kind), 1)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	return home, db
}

func TestProfileCrossTierReviewVerify(t *testing.T) {
	for _, name := range []string{"unheld", "tier-only", "retry_backoff", "auto_route"} {
		t.Run(name, func(t *testing.T) {
			home, db := profileDispatchHome(t, model.KindReview)
			ctx := t.Context()
			card := mustGetCard(t, db, "work")
			card.Kind, card.Tier, card.AuthorFamily = model.KindReview, model.TierT1, "fam-a"
			if name == "tier-only" {
				card.Body = loop.AppendReviewHold("review", model.TierT1, "", "")
			}
			retry := name == "retry_backoff" || name == "auto_route"
			if retry {
				card.Status = model.CardHarvesting
			}
			if err := db.UpdateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			if retry {
				failed := model.Attempt{ID: "failed", Card: card.ID, EndedAt: time.Now().Add(-time.Minute), Exit: new(int),
					Outcome: model.OutcomeTransport, Route: model.Route{Channel: "beta", Model: "sidekick"}}
				if name == "auto_route" {
					failed.Outcome, failed.Route = model.OutcomeNoOutput, model.Route{Channel: "alpha", Model: "workhorse"}
				}
				if err := db.CreateAttempt(ctx, &failed); err != nil {
					t.Fatal(err)
				}
				if err := loop.DevStep(loop.WithStore(loop.WithHome(ctx, home), db), card.Objective); err != nil {
					t.Fatal(err)
				}
				card = mustGetCard(t, db, card.ID)
				if card.Channel != "beta" || (card.Model == "sidekick") != (name == "auto_route") {
					t.Fatalf("retry target %s/%s status=%s", card.Channel, card.Model, card.Status)
				}
				raw := mustHome(t, home, "route", "explain", card.ID, "--json")
				var out routeExplanation
				if err := json.Unmarshal([]byte(raw), &out); err != nil || out.CurrentProfile == nil || !out.CurrentProfile.Applied {
					t.Fatalf("explain: %s (%v)", raw, err)
				}
			}
			verifyProfileDispatch(t, home, db, card, true)
		})
	}
}

func verifyProfileDispatch(t *testing.T, home string, db *store.Store, card model.Card, applied bool) {
	t.Helper()
	want, tier := model.Route{Channel: "beta", Model: "sidekick"}, model.TierT2
	if !applied {
		want, tier = model.Route{Channel: "alpha", Model: "workhorse"}, model.TierT1
	}
	verifyProfileTarget(t, home, db, card, want, tier, applied)
}

func verifyProfileTarget(t *testing.T, home string, db *store.Store, card model.Card, want model.Route, tier model.Tier, applied bool) {
	t.Helper()
	ctx := t.Context()
	sim, err := sched.New(home).SimulateRoute(ctx, db, card.ID, "current")
	if err != nil || sim.Path != "automatic" || sim.Current == nil || sim.Current.Route != want ||
		(sim.Current.Reason.Profile != nil && sim.Current.Reason.Profile.Applied) != applied {
		t.Errorf("simulation path=%s current=%+v want=%+v err=%v", sim.Path, sim.Current, want, err)
	}
	tickHome(t, home)
	a, err := latestStoredAttempt(ctx, db, card.ID)
	p, d := a.RouteReason.Profile, a.RouteReason.Dispatch
	if err != nil || a.Worktree == "" || !a.EndedAt.IsZero() || a.Route != want || (p != nil && p.Applied) != applied ||
		d == nil || d.Channel != "" || d.Model != "" || a.RouteReason.PinSelected != nil && *a.RouteReason.PinSelected {
		t.Fatalf("dispatch status=%s route=%+v profile=%+v dispatch=%+v err=%v", mustGetCard(t, db, card.ID).Status, a.Route, p, d, err)
	}
	events, err := db.ListEvents(ctx, "card:"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == "pin_released" {
			t.Fatalf("released a user pin on an automatic retry: %s", ev.Data)
		}
	}
	result := "## 复核结论\npass\n"
	if card.Kind != model.KindReview {
		result = "## 结论\n返工后探针输出正确。\n## 执行依据\n命令：cat probe.txt\n输出：ready\n"
		if err := os.WriteFile(filepath.Join(a.Worktree, "probe.txt"), []byte("ready\n"), 0600); err != nil {
			t.Fatal(err)
		}
		project, err := db.GetProject(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		a.HeadCommit, err = (workspace.Git{}).CommitCandidate(ctx, project.RepoPath, a.Worktree, a.Branch, a.BaseCommit, "retry", false)
		if err != nil || a.HeadCommit == "" {
			t.Fatalf("capture retry candidate: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(a.Worktree, ".cardex-result.md"), []byte(result), 0600); err != nil {
		t.Fatal(err)
	}
	a.PID, a.EndedAt, a.Exit = 0, time.Now(), new(int)
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	tickHome(t, home)
	sum, err := harvest.LoadSummary(harvest.SummaryPath(home, a))
	if err != nil || !sum.Match || sum.Channel != want.Channel || sum.Model != want.Model ||
		card.Kind == model.KindReview && (sum.Expected.Tier != "T1" || sum.Tier != tier) {
		t.Errorf("summary: %+v err=%v", sum, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw := mustHome(t, home, "verify", card.ID, "--json")
	var v verifyView
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v.Result != "verified" || v.Attempt != a.ID {
		t.Fatalf("verify: %s %v", raw, err)
	}
	assertEvidenceReceipt(t, home, card.ID, inspectEvidence(t, home, card.ID))
}

func profileRetryFixture(t *testing.T, kind model.CardKind, held bool) (string, *store.Store, model.Card) {
	t.Helper()
	home, db := profileDispatchHome(t, kind)
	ctx := t.Context()
	card := mustGetCard(t, db, "work")
	card.Kind = kind
	if kind == model.KindReview {
		card.Tier, card.AuthorFamily = model.TierT1, "author"
		if held {
			card.Body = loop.AppendReviewHold("review", model.TierT1, "", "")
		}
	} else {
		card.Requires, card.Acceptance = []string{"exec"}, []string{"cat probe.txt"}
	}
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pos-alpha", "pos-beta"} {
		row, err := db.GetPositioning(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		row.Capabilities = []string{"exec"}
		if id == "pos-alpha" {
			row.Tiers = append(row.Tiers, model.TierT1)
		} else if kind != model.KindReview {
			row.Kinds = []model.CardKind{model.KindDesign}
		}
		if err := db.UpdatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateChannelModels(ctx, "beta", []string{"other", "sidekick"}); err != nil {
		t.Fatal(err)
	}
	return home, db, card
}

func TestProfileSavedReviewAfterLaunchFailure(t *testing.T) {
	checkSavedProfileFailure(t, model.KindReview)
}

func TestProfileSavedExecAfterLaunchFailure(t *testing.T) {
	for _, kind := range []model.CardKind{model.KindDev, model.KindSpike} {
		t.Run(string(kind), func(t *testing.T) { checkSavedProfileFailure(t, kind) })
	}
}

func failProfileLaunch(t *testing.T, home string, db *store.Store, card model.Card, want model.Route) {
	t.Helper()
	ctx := t.Context()
	r := sched.New(home)
	r.Launch = func(context.Context, string, string) (int, error) { return 0, errors.New("test launch failure") }
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := latestStoredAttempt(ctx, db, card.ID)
	if err != nil || a.Outcome != model.OutcomeLaunchFailed || a.RouteReason.Profile == nil || !a.RouteReason.Profile.Applied ||
		a.Route != want {
		t.Fatalf("failed launch route=%+v outcome=%s profile=%+v err=%v", a.Route, a.Outcome, a.RouteReason.Profile, err)
	}
	// Release only the test checkout retained after the failed host start.
	if a.Branch != "" {
		if a.Worktree == "" || gitCmd(t, a.Worktree, "symbolic-ref", "HEAD") != "refs/heads/"+a.Branch {
			t.Fatal("failed launch did not retain its original branch")
		}
		gitCmd(t, a.Worktree, "checkout", "--detach", a.BaseCommit)
	}
}

func checkRetryExplanation(t *testing.T, home, id, fallback string) {
	t.Helper()
	raw := mustHome(t, home, "route", "explain", id, "--json")
	var out routeExplanation
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out.Profile == nil || !out.Profile.Applied ||
		(out.CurrentProfile == nil) != (fallback == "") ||
		out.CurrentProfile != nil && (out.CurrentProfile.Applied || out.CurrentProfile.FallbackReason != fallback) {
		t.Errorf("explain previous=%+v current=%+v want fallback=%q err=%v", out.Profile, out.CurrentProfile, fallback, err)
	}
}

func checkSavedProfileFailure(t *testing.T, kind model.CardKind) {
	t.Helper()
	for _, change := range []struct{ name, config, fallback string }{
		{"expired", strings.Replace(retryReviewProfile, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1), "expired"},
		{"cleared", `{"schedules":[]}`, ""},
		{"removed", strings.Replace(retryReviewProfile, "review", "design", 1), "kind_not_configured"},
	} {
		t.Run(change.name, func(t *testing.T) {
			home, db, card := profileRetryFixture(t, kind, false)
			ctx := t.Context()
			if kind == model.KindReview && change.name == "removed" {
				// Even a T1 model can require a profile to cross the kind boundary.
				row, err := db.GetPositioning(ctx, "pos-beta")
				if err != nil {
					t.Fatal(err)
				}
				row.Tiers, row.Kinds = []model.Tier{model.TierT1}, []model.CardKind{model.KindDesign}
				if err := db.UpdatePositioning(ctx, &row); err != nil {
					t.Fatal(err)
				}
			}
			failProfileLaunch(t, home, db, card, model.Route{Channel: "beta", Model: "sidekick"})
			cfg := strings.Replace(change.config, "review", string(kind), 1)
			if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			checkRetryExplanation(t, home, card.ID, change.fallback)
			verifyProfileDispatch(t, home, db, card, false)
		})
	}
}

func retryProfileAttempt(t *testing.T, home string, db *store.Store, card model.Card, outcome model.Outcome) model.Card {
	t.Helper()
	ctx := t.Context()
	a, err := latestStoredAttempt(ctx, db, card.ID)
	fromProfile := outcome != model.OutcomeNoOutput
	if err != nil || (a.RouteReason.Profile != nil && a.RouteReason.Profile.Applied) != fromProfile ||
		!fromProfile && a.Route.Channel != "alpha" {
		t.Fatalf("first dispatch route=%+v profile=%+v err=%v", a.Route, a.RouteReason.Profile, err)
	}
	a.PID, a.EndedAt, a.Exit, a.Outcome = 0, time.Now(), new(int), outcome
	if err := db.UpdateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	card = mustGetCard(t, db, card.ID)
	card.Status = model.CardHarvesting
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := loop.DevStep(loop.WithStore(loop.WithHome(ctx, home), db), card.Objective); err != nil {
		t.Fatal(err)
	}
	card = mustGetCard(t, db, card.ID)
	// Only a new auto_route writes a model. Same-channel retries must
	// not inherit the profile suggestion consumed by the previous launch.
	name := ""
	if outcome == model.OutcomeNoOutput {
		name = "sidekick"
	}
	if card.Status != model.CardReady || card.Channel != "beta" || card.Model != name {
		t.Fatalf("DevStep status=%s route=%s/%s wait=%s", card.Status, card.Channel, card.Model, card.WaitReason)
	}
	return card
}

func TestProfileInactiveRetryEligibility(t *testing.T) {
	for _, tc := range []struct {
		kind                 model.CardKind
		target, mode, change string
	}{
		{model.KindDev, "other-kind", "off", "expired"},
		{model.KindDev, "unlisted", "shadow", "cleared"},
		{model.KindDev, "lost-capability", "off", "removed"},
		{model.KindSpike, "lower-tier", "off", "removed"},
		{model.KindDev, "higher-tier", "balanced", "expired"},
	} {
		for _, path := range []string{"saved", "auto_route", "auto_route-then-retry"} {
			if tc.mode == "balanced" && path != "saved" {
				continue
			}
			t.Run(tc.target+"/"+tc.mode+"/"+tc.change+"/"+path, func(t *testing.T) {
				home, db, card := profileRetryFixture(t, tc.kind, false)
				ctx := t.Context()
				card.Requires = nil
				row, err := db.GetPositioning(ctx, "pos-beta")
				if err != nil {
					t.Fatal(err)
				}
				switch tc.target {
				case "unlisted":
					if err := db.DeletePositioning(ctx, row.ID); err != nil {
						t.Fatal(err)
					}
				case "lost-capability":
					row.Kinds, row.Preference = []model.CardKind{tc.kind}, 2
					if err := db.UpdatePositioning(ctx, &row); err != nil {
						t.Fatal(err)
					}
				case "lower-tier", "higher-tier":
					row.Kinds = []model.CardKind{tc.kind}
					row.Tiers = []model.Tier{model.TierT1}
					if tc.target == "lower-tier" {
						card.Tier, row.Tiers = model.TierT1, []model.Tier{model.TierT3}
					}
					if err := db.UpdatePositioning(ctx, &row); err != nil {
						t.Fatal(err)
					}
				}
				if err := db.UpdateCard(ctx, &card); err != nil {
					t.Fatal(err)
				}
				write := func(cfg string) {
					t.Helper()
					cfg = strings.Replace(cfg, `"schedules":[]`, `"schedules":[],"subscription_routing":{"balance":{"mode":"`+tc.mode+`","pools":[
						{"id":"alpha","match":{"channels":["alpha"]},"windows":[{"id":"alpha-week","reserve":0.2,"estimated_cost":0.05}]},
						{"id":"beta","match":{"channels":["beta"]},"windows":[{"id":"beta-week","reserve":0.2,"estimated_cost":0.05}]}
					]}}`, 1)
					if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
						t.Fatal(err)
					}
				}
				config := strings.Replace(retryReviewProfile, "review", string(tc.kind), 1)
				want := model.Route{Channel: "alpha", Model: "workhorse"}
				if path == "saved" {
					write(config)
					failProfileLaunch(t, home, db, card, model.Route{Channel: "beta", Model: "sidekick"})
				} else {
					write(`{"schedules":[]}`)
					tickHome(t, home)
					write(config)
					card = retryProfileAttempt(t, home, db, card, model.OutcomeNoOutput)
					if path == "auto_route-then-retry" {
						tickHome(t, home)
						card = retryProfileAttempt(t, home, db, card, model.OutcomeTestsFailed)
					}
					addProfileBackup(t, db)
					want = model.Route{Channel: "gamma", Model: "backup"}
				}
				if tc.target == "lost-capability" {
					card = mustGetCard(t, db, card.ID)
					card.Requires = []string{"vision"}
					if err := db.UpdateCard(ctx, &card); err != nil {
						t.Fatal(err)
					}
					eligible, err := db.GetPositioning(ctx, "pos-"+want.Channel)
					if err != nil {
						t.Fatal(err)
					}
					eligible.Capabilities = append(eligible.Capabilities, "vision")
					if err := db.UpdatePositioning(ctx, &eligible); err != nil {
						t.Fatal(err)
					}
				}
				fallback := ""
				switch tc.change {
				case "expired":
					write(strings.Replace(config, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1))
					fallback = "expired"
				case "cleared":
					write(`{"schedules":[]}`)
				case "removed":
					write(strings.Replace(config, string(tc.kind), "design", 1))
					fallback = "kind_not_configured"
				}
				if path != "auto_route" {
					checkRetryExplanation(t, home, card.ID, fallback)
				}
				verifyProfileTarget(t, home, db, card, want, card.Tier, false)
			})
		}
	}
}

func TestProfileDevStepReselectedLaunchFailure(t *testing.T) {
	home, db, card := profileRetryFixture(t, model.KindDev, false)
	tickHome(t, home)
	card = retryProfileAttempt(t, home, db, card, model.OutcomeTestsFailed)
	addProfileBackup(t, db)
	path := filepath.Join(home, "config.json")
	next := strings.NewReplacer("review", "dev", "beta", "gamma", "sidekick", "backup").Replace(retryReviewProfile)
	if err := os.WriteFile(path, []byte(next), 0600); err != nil {
		t.Fatal(err)
	}
	want := model.Route{Channel: "gamma", Model: "backup"}
	failProfileLaunch(t, home, db, card, want)
	ctx := t.Context()
	stored := mustGetCard(t, db, card.ID)
	if stored.Channel != "" || stored.Model != "" {
		t.Fatalf("stored stale retry target %s/%s", stored.Channel, stored.Model)
	}
	// Older schedulers retained the DevStep channel after the new launch.
	stored.Channel = card.Channel
	if err := db.UpdateCard(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"schedules":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	// The new target meets the ordinary tier and kind. The stored failure
	// should win over both the old retry channel and the higher-ranked alpha.
	sim, err := sched.New(home).SimulateRoute(ctx, db, card.ID, "current")
	if err != nil || sim.Path != "saved_route" {
		t.Errorf("path=%s err=%v", sim.Path, err)
	}
	tickHome(t, home)
	a, err := latestStoredAttempt(ctx, db, card.ID)
	d := a.RouteReason.Dispatch
	if err != nil || !a.EndedAt.IsZero() || a.Route != want || d == nil || d.Channel != "" || d.Model != "" {
		t.Fatalf("retry route=%+v dispatch=%+v outcome=%s err=%v", a.Route, d, a.Outcome, err)
	}
}

func TestProfileChangedRetry(t *testing.T) {
	for _, kind := range []model.CardKind{model.KindDev, model.KindSpike, model.KindReview} {
		for _, outcome := range []model.Outcome{model.OutcomeTransport, model.OutcomeTimeout, model.OutcomeNoOutput} {
			for _, change := range []string{"expired", "cleared", "changed"} {
				if kind == model.KindReview && change != "changed" {
					continue
				}
				t.Run(string(kind)+"/"+string(outcome)+"/"+change, func(t *testing.T) {
					checkChangedRetry(t, kind, outcome, change, false)
				})
			}
		}
	}
	for _, change := range []string{"active", "expired"} {
		t.Run("failed-objective/"+change, func(t *testing.T) {
			checkChangedRetry(t, model.KindDev, model.OutcomeNoOutput, change, true)
		})
	}
}

func checkChangedRetry(t *testing.T, kind model.CardKind, outcome model.Outcome, change string, objectivePin bool) {
	t.Helper()
	home, db, card := profileRetryFixture(t, kind, false)
	ctx := t.Context()
	config := strings.Replace(retryReviewProfile, "review", string(kind), 1)
	write := func(cfg string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if objectivePin {
		obj, err := db.GetObjective(ctx, card.Objective)
		if err != nil {
			t.Fatal(err)
		}
		obj.Channel = "alpha"
		if change == "expired" {
			obj.Model = "workhorse"
		}
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	} else if outcome == model.OutcomeNoOutput {
		// Fail the ordinary route before enabling the preference for DevStep.
		write(`{"schedules":[]}`)
	}
	if kind == model.KindReview {
		// A valid T1 target must still yield to a new preference.
		row, err := db.GetPositioning(ctx, "pos-beta")
		if err != nil {
			t.Fatal(err)
		}
		row.Tiers, row.Preference = []model.Tier{model.TierT1}, 2
		if err := db.UpdatePositioning(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	tickHome(t, home)
	write(config)
	card = retryProfileAttempt(t, home, db, card, outcome)
	addProfileBackup(t, db)
	switch change {
	case "expired":
		write(strings.Replace(config, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1))
	case "cleared":
		write(`{"schedules":[]}`)
	case "changed":
		write(strings.NewReplacer("beta", "gamma", "sidekick", "backup").Replace(config))
	}
	// After auto_route the failed alpha channel stays excluded, even without a profile.
	if change == "changed" || outcome == model.OutcomeNoOutput && change != "active" {
		verifyProfileTarget(t, home, db, card, model.Route{Channel: "gamma", Model: "backup"}, model.TierT1, change == "changed")
	} else {
		verifyProfileDispatch(t, home, db, card, change == "active")
	}
}

func addProfileBackup(t *testing.T, db *store.Store) {
	t.Helper()
	ctx := t.Context()
	if err := db.CreateChannel(ctx, &model.Channel{ID: "gamma", Runner: model.RunnerFake, Family: "fam-c", Models: []string{"backup"},
		Health: model.HealthOK, Tier: model.TierT2, Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreatePositioning(ctx, &model.Positioning{ID: "pos-gamma", Model: "backup", Family: "fam-c",
		Tiers: []model.Tier{model.TierT1, model.TierT2}, Capabilities: []string{"exec"}, Preference: 3}); err != nil {
		t.Fatal(err)
	}
}

func TestProfileDevStepChannelRetry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind          model.CardKind
		held, expired bool
	}{
		{"review", model.KindReview, false, false},
		{"tier-only", model.KindReview, true, false},
		{"expired", model.KindReview, false, true},
		{"expired-tier-only", model.KindReview, true, true},
		{"exec", model.KindDev, false, false},
		{"spike", model.KindSpike, false, false},
		{"expired-spike", model.KindSpike, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, db, card := profileRetryFixture(t, tc.kind, tc.held)
			ctx := t.Context()
			tickHome(t, home)
			outcome := model.OutcomeTestsFailed
			if tc.kind == model.KindReview {
				outcome = model.OutcomeBudgetLimited
			}
			card = retryProfileAttempt(t, home, db, card, outcome)
			events, err := db.ListEvents(ctx, "card:"+card.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, ev := range events {
				if ev.Type == "retry_backoff" || ev.Type == "auto_route" {
					t.Fatalf("unexpected retry evidence: %s", ev.Type)
				}
			}
			if tc.expired {
				cfg := strings.Replace(retryReviewProfile, "review", string(tc.kind), 1)
				cfg = strings.Replace(cfg, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1)
				if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
					t.Fatal(err)
				}
			}
			verifyProfileDispatch(t, home, db, card, !tc.expired)
		})
	}
}

func TestRouteProfileTierOnlyHeldReview(t *testing.T) {
	home := balancedCLIHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	cfg := `{"active_profile":"burst","dispatch_profiles":{"burst":{"kinds":{"review":{"channel":"beta","model":"sidekick"}}}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	card := model.Card{ID: "review", Objective: "o", Kind: model.KindReview, AuthorFamily: "fam-a",
		Tier: model.TierT3, Status: model.CardReady, Body: loop.AppendReviewHold("review", model.TierT1, "", "")}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	raw := mustHome(t, home, "route", "simulate", card.ID, "--policy", "current", "--json")
	var sim sched.RouteSimulation
	if err := json.Unmarshal([]byte(raw), &sim); err != nil || sim.Path != "automatic" || sim.Tier != model.TierT1 ||
		sim.Current == nil || sim.Current.Route != (model.Route{Channel: "beta", Model: "sidekick"}) ||
		sim.Current.Reason.RequestedTier != model.TierT1 || sim.Current.Reason.ActualTier != model.TierT2 ||
		sim.Current.Reason.Profile == nil || !sim.Current.Reason.Profile.Applied {
		t.Fatalf("held review simulation: %s (%v)", raw, err)
	}
	explain := func() routeExplanation {
		t.Helper()
		raw := mustHome(t, home, "route", "explain", card.ID, "--json")
		var out routeExplanation
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := *sim.Current.Reason.Profile
	if out := explain(); out.Profile == nil || *out.Profile != want {
		t.Fatalf("before dispatch: %+v", out.Profile)
	}
	if err := db.CreateAttempt(t.Context(), &model.Attempt{ID: "prior", Card: card.ID, Outcome: model.OutcomePassed,
		Route: model.Route{Channel: "alpha", Model: "workhorse"}}); err != nil {
		t.Fatal(err)
	}
	if out := explain(); out.CurrentProfile == nil || *out.CurrentProfile != want || out.Profile != nil {
		t.Fatalf("prior vs current profile: %+v / %+v", out.Profile, out.CurrentProfile)
	}
}
