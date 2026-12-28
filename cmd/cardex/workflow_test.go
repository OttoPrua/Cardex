package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/store"
)

const workflowFixture = `{"schema_version":1,"name":"local-test",
"profile":{"kinds":{"dev":{"channel":"alpha","model":"one"}}},
"objective_defaults":{"mode":"manual","review":"batch","freeze_mode":"fast","hard_rules":[" first ","second"]}}`

func workflowCLIHome(t *testing.T) (string, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	path := filepath.Join(t.TempDir(), "local-test.json")
	if err := os.WriteFile(path, []byte(workflowFixture), 0600); err != nil {
		t.Fatal(err)
	}
	return home, path
}

func workflowMustFail(t *testing.T, home string, args ...string) {
	t.Helper()
	code, out, stderr := callCLI(t, append([]string{"--home", home}, args...))
	if code == 0 || stderr == "" {
		t.Fatalf("%v exit=%d stdout=%s stderr=%s", args, code, out, stderr)
	}
}

func TestWorkflowReadOnly(t *testing.T) {
	home, _ := workflowCLIHome(t)
	for _, dir := range []string{home, t.TempDir()} {
		out := mustHome(t, dir, "workflow", "list", "--json")
		if !json.Valid([]byte(out)) {
			t.Fatal(out)
		}
		workflowMustFail(t, dir, "workflow", "show", "missing")
		workflowMustFail(t, dir, "workflow", "export", "missing")
		if dir == home {
			if _, err := os.Stat(home); !os.IsNotExist(err) {
				t.Fatalf("home created: %v", err)
			}
		} else if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatalf("unexpected files %v: %v", entries, err)
		}
	}
}

func TestWorkflowCLI(t *testing.T) {
	home, src := workflowCLIHome(t)
	mustHome(t, home, "workflow", "import", src)
	dst := filepath.Join(home, "workflows", "local-test.json")
	info, err := os.Lstat(dst)
	if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("import permissions %v: %v", info, err)
	}
	workflowMustFail(t, home, "workflow", "import", src)
	workflowMustFail(t, home, "workflow", "apply", "../local-test")
	show := func(status string) {
		t.Helper()
		raw := mustHome(t, home, "workflow", "show", "local-test", "--json")
		var view workflowView
		if err := json.Unmarshal([]byte(raw), &view); err != nil || view.Status != status || view.Name != "local-test" ||
			view.ObjectiveDefaults == nil || view.ObjectiveDefaults.Review != "batch" {
			t.Fatalf("want %s: %s (%v)", status, raw, err)
		}
	}
	show("inactive")
	applied := mustHome(t, home, "workflow", "apply", "local-test", "--json")
	var view workflowView
	if err := json.Unmarshal([]byte(applied), &view); err != nil || view.Status != "active" || view.Name != "local-test" ||
		view.Profile == nil || view.Profile.Kinds["dev"].Model != "one" {
		t.Fatalf("applied workflow: %s (%v)", applied, err)
	}
	show("active")
	var route struct {
		Active string `json:"active_profile"`
		Status string `json:"status"`
	}
	raw := mustHome(t, home, "route", "profile", "show", "--json")
	if err := json.Unmarshal([]byte(raw), &route); err != nil || route.Active != "local-test" || route.Status != "active" {
		t.Fatal(raw, err)
	}
	bad := filepath.Join(home, "workflows", "invalid.json")
	if err := os.WriteFile(bad, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	raw = mustHome(t, home, "workflow", "list", "--json")
	var list struct {
		Workflows []workflowView `json:"workflows"`
		Warnings  []string       `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list.Workflows) != 1 || list.Workflows[0].Status != "active" ||
		!strings.Contains(strings.Join(list.Warnings, " "), "invalid.json") {
		t.Fatal(raw, err)
	}
	mustHome(t, home, "route", "profile", "clear")
	show("inactive")

	for _, expiry := range []string{"2999-01-01T00:00:00Z", "2000-01-01T00:00:00Z"} {
		body := strings.Replace(workflowFixture, `"kinds"`, `"expires_at":"`+expiry+`","kinds"`, 1)
		if err := os.WriteFile(src, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		mustHome(t, home, "workflow", "import", src, "--force")
		export := mustHome(t, home, "workflow", "export", "local-test")
		var w loop.WorkflowConfig
		if err := json.Unmarshal([]byte(export), &w); err != nil || w.Profile == nil || w.Name != "local-test" ||
			strings.Contains(export, "expires_at") != strings.HasPrefix(expiry, "2999") {
			t.Fatal(export, err)
		}
	}
	show("expired")
	path := filepath.Join(t.TempDir(), "local-test.json")
	mustHome(t, home, "workflow", "export", "local-test", "--out", path)
	workflowMustFail(t, home, "workflow", "export", "local-test", "--out", path)
	mustHome(t, home, "workflow", "import", path, "--force")
	show("inactive")
	if _, err := os.Stat(filepath.Join(home, "cardex.db")); !os.IsNotExist(err) {
		t.Fatalf("opened SQLite: %v", err)
	}
}

func TestWorkflowApplyExpired(t *testing.T) {
	home, src := workflowCLIHome(t)
	expired := strings.Replace(workflowFixture, `"kinds"`, `"expires_at":"2000-01-01T00:00:00Z","kinds"`, 1)
	if err := os.WriteFile(src, []byte(expired), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "workflow", "import", src)
	config := filepath.Join(home, "config.json")
	const previous = `{"active_profile":"prior","dispatch_profiles":{"prior":{"review_focus":"keep"}}}`
	if err := os.WriteFile(config, []byte(previous), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := callCLI(t, []string{"--home", home, "workflow", "apply", "local-test"})
	if code == 0 || !strings.Contains(stderr, "expired") {
		t.Errorf("apply expired workflow: exit=%d stderr=%q", code, stderr)
	}
	if data, err := os.ReadFile(config); err != nil || string(data) != previous {
		t.Fatalf("changed previous selection: %s %v", data, err)
	}
}

func TestWorkflowApplyExpiresDuringLoad(t *testing.T) {
	home, src := workflowCLIHome(t)
	mustHome(t, home, "workflow", "import", src)
	config := filepath.Join(home, "config.json")
	const prior = `{"active_profile":"prior","dispatch_profiles":{"prior":{}}}`
	if err := os.WriteFile(config, []byte(prior), 0600); err != nil {
		t.Fatal(err)
	}
	// Start apply before expiry, but keep the snapshot unavailable until expiry.
	expires := time.Now().Add(150 * time.Millisecond)
	body := strings.Replace(workflowFixture, `"kinds"`, `"expires_at":"`+expires.Format(time.RFC3339Nano)+`","kinds"`, 1)
	if err := os.WriteFile(filepath.Join(home, "workflows", "local-test.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	unlock, err := store.LockConfig(home)
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	time.AfterFunc(time.Until(expires), func() {
		unlock()
		close(released)
	})
	code, out, stderr := callCLI(t, []string{"--home", home, "workflow", "apply", "local-test", "--json"})
	<-released
	if code == 0 || out != "" || !strings.Contains(stderr, "expired") {
		t.Fatalf("apply exit=%d stdout=%q stderr=%q", code, out, stderr)
	}
	if raw, err := os.ReadFile(config); err != nil || string(raw) != prior {
		t.Fatalf("changed previous selection: %s %v", raw, err)
	}
}

func TestWorkflowExportSizeLimit(t *testing.T) {
	home, src := workflowCLIHome(t)
	const template = `{"schema_version":1,"name":"local-test","profile":{"kinds":{"dev":{"channel":"alpha","model":""}}}}`
	model := strings.Repeat("x", loop.MaxWorkflowBytes-len(template))
	body := strings.Replace(template, `"model":""`, `"model":"`+model+`"`, 1)
	if err := os.WriteFile(src, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "workflow", "import", src)
	for _, dest := range []string{"stdout", "file"} {
		t.Run(dest, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "local-test.json")
			if dest == "stdout" {
				out := mustHome(t, home, "workflow", "export", "local-test")
				if err := os.WriteFile(path, []byte(out), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				mustHome(t, home, "workflow", "export", "local-test", "--out", path)
			}
			fresh := t.TempDir()
			mustHome(t, fresh, "workflow", "import", path)
			if loop.LoadConfig(fresh).DispatchProfiles["local-test"].Kinds["dev"].Model != model {
				t.Fatal("model changed during round trip")
			}
		})
	}

	// Escaping a comment opener during normalization can exceed the limit
	// even with no formatting. Neither destination should receive partial JSON.
	const focus = `"review_focus":"<!--",`
	body = strings.Replace(body, model, model[len(focus):], 1)
	body = strings.Replace(body, `"kinds"`, focus+`"kinds"`, 1)
	if err := os.WriteFile(src, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "workflow", "import", src, "--force")
	code, out, stderr := callCLI(t, []string{"--home", home, "workflow", "export", "local-test"})
	if code == 0 || out != "" || !strings.Contains(stderr, "64 KiB") {
		t.Fatalf("oversized export: exit=%d bytes=%d stderr=%q", code, len(out), stderr)
	}
	path := filepath.Join(t.TempDir(), "local-test.json")
	workflowMustFail(t, home, "workflow", "export", "local-test", "--out", path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("oversized export created a file: %v", err)
	}
}

func TestWorkflowObjectiveAdd(t *testing.T) {
	home, path := workflowCLIHome(t)
	mustHome(t, home, "workflow", "import", path)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(profileConfig), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir())
	add := []string{"objective", "add", "--project", "p", "--title", "work", "--workflow", "local-test"}
	mustHome(t, home, append(add, "--id", "defaults")...)
	mustHome(t, home, append(add, "--id", "override", "--mode", "auto", "--freeze-mode", "safe", "--review", "off",
		"--profile", "local", "--hard-rule", "second", "--hard-rule", " third ")...)
	mustHome(t, home, append(add, "--id", "inherit", "--review=", "--profile=")...)
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	for _, tc := range []struct {
		id, mode, freeze, review, profile string
		rules                             []string
	}{
		{"defaults", "manual", "fast", "batch", "local-test", []string{"first", "second"}},
		{"override", "auto", "safe", "off", "local", []string{"first", "second", "third"}},
		{"inherit", "manual", "fast", "", "", []string{"first", "second"}},
	} {
		o, err := db.GetObjective(t.Context(), tc.id)
		if err != nil || string(o.Mode) != tc.mode || string(o.FreezeMode) != tc.freeze ||
			o.Review != tc.review || !slices.Equal(o.HardRules, tc.rules) {
			t.Fatalf("%s: %+v %v", tc.id, o, err)
		}
		if profile, err := db.ObjectiveProfile(t.Context(), tc.id); err != nil || profile != tc.profile {
			t.Fatalf("%s profile %q: %v", tc.id, profile, err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "workflows", "local-test.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing", "local-test", "local", ""} {
		workflowMustFail(t, home, "objective", "add", "--project", "p", "--title", "work", "--id", "bad", "--workflow", name, "--profile", "local")
	}
	if _, err := db.GetObjective(t.Context(), "bad"); err == nil {
		t.Fatal("invalid workflow created objective")
	}
}

func TestWorkflowInvalidConfig(t *testing.T) {
	for name, body := range map[string]string{
		"unreadable": "",
		"empty":      "",
		"whitespace": " \n\t\r ",
		"broken":     `{"dispatch_profiles":{"local-test":`,
		"wrong type": `{"dispatch_profiles":false}`,
		"null":       `{"dispatch_profiles":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			home, src := workflowCLIHome(t)
			mustHome(t, home, "workflow", "import", src)
			mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir())
			config := filepath.Join(home, "config.json")
			if name == "unreadable" {
				if err := os.Mkdir(config, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(config, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			workflowMustFail(t, home, "workflow", "apply", "local-test")
			workflowMustFail(t, home, "objective", "add", "--project", "p", "--title", "work", "--id", "bad", "--workflow", "local-test")
			db := openBriefDB(t, home)
			t.Cleanup(func() { _ = db.Close() })
			if _, err := db.GetObjective(t.Context(), "bad"); err == nil {
				t.Fatal("invalid config allowed workflow binding")
			}
			if name != "unreadable" {
				if raw, err := os.ReadFile(config); err != nil || string(raw) != body {
					t.Fatalf("unexpected config change: %s %v", raw, err)
				}
			}
		})
	}
}

func TestWorkflowConflictAndInvalidImport(t *testing.T) {
	home, path := workflowCLIHome(t)
	mustHome(t, home, "workflow", "import", path)
	if err := os.WriteFile(path, []byte(strings.Replace(workflowFixture, `"mode"`, `"command":"forbidden","mode"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	workflowMustFail(t, home, "workflow", "import", path, "--force")
	mustHome(t, home, "workflow", "show", "local-test")
	const config = `{"active_profile":"other","dispatch_profiles":{"local-test":{"review_focus":"explicit"},"other":{}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	workflowMustFail(t, home, "workflow", "apply", "local-test")
	workflowMustFail(t, home, "workflow", "import", filepath.Join(home, "workflows", "local-test.json"), "--force")
	mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir())
	add := []string{"objective", "add", "--project", "p", "--title", "work", "--workflow", "local-test", "--id", "shadowed"}
	workflowMustFail(t, home, add...)
	mustHome(t, home, append(add, "--profile", "other")...)
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	o, err := db.GetObjective(t.Context(), "shadowed")
	if err != nil || o.Mode != "manual" || o.FreezeMode != "fast" || o.Review != "batch" || !slices.Equal(o.HardRules, []string{"first", "second"}) {
		t.Fatalf("missing workflow defaults: %+v %v", o, err)
	}
	if profile, err := db.ObjectiveProfile(t.Context(), "shadowed"); err != nil || profile != "other" {
		t.Fatalf("explicit profile %q: %v", profile, err)
	}
	if raw, err := os.ReadFile(filepath.Join(home, "config.json")); err != nil || string(raw) != config {
		t.Fatalf("unexpected config change: %s %v", raw, err)
	}
}
