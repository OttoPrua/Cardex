package loop

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const validWorkflow = `{"schema_version":1,"name":"test","description":"  sample  ",
"profile":{"kinds":{"dev":{"channel":" a ","model":" m "}},"review_focus":"focus"},
"objective_defaults":{"mode":"manual","freeze_mode":"fast","review":"batch","hard_rules":[" one ","one"]}}`

func workflowHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	return home
}

func putWorkflow(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowContract(t *testing.T) {
	home := workflowHome(t)
	path := filepath.Join(home, "test.json")
	putWorkflow(t, path, validWorkflow)
	w, _, err := readWorkflow(path)
	if err != nil || w.Description != "sample" || w.Profile.Kinds["dev"].Channel != "a" ||
		w.Profile.Kinds["dev"].Model != "m" || !slices.Equal(w.ObjectiveDefaults.HardRules, []string{"one"}) {
		t.Fatalf("workflow %+v, error %v", w, err)
	}
	putWorkflow(t, path, strings.Replace(validWorkflow, `"focus"`, `"<!--`+strings.Repeat("界", 1000)+`"`, 1))
	w, _, err = readWorkflow(path)
	if err != nil || !strings.HasPrefix(w.Profile.ReviewFocus, "&lt;!--") || len(w.Profile.ReviewFocus) > 2048 {
		t.Fatalf("review focus normalization failed: %v", err)
	}
	replace := func(old, new string) string { return strings.Replace(validWorkflow, old, new, 1) }
	for name, body := range map[string]string{
		"unknown":          replace(`"name"`, `"command":"forbidden","name"`),
		"acceptance":       replace(`"mode"`, `"acceptance":["forbidden"],"mode"`),
		"route command":    replace(`"channel"`, `"shell":"forbidden","channel"`),
		"ttl":              replace(`"kinds"`, `"ttl":"1m","kinds"`),
		"trailing object":  validWorkflow + " {}",
		"trailing garbage": validWorkflow + " !",
		"traversal":        replace(`"test"`, `"../test"`),
		"filename":         replace(`"test"`, `"another"`),
		"version":          replace(`"schema_version":1`, `"schema_version":2`),
		"missing profile":  `{"schema_version":1,"name":"test"}`,
		"description":      replace("sample", strings.Repeat("界", 171)),
		"kind":             replace(`"dev"`, `"bogus"`),
		"channel":          replace(`" a "`, `""`),
		"model":            replace(`" m "`, `"  "`),
		"expiry":           replace(`"kinds"`, `"expires_at":"soon","kinds"`),
		"mode":             replace("manual", "none"),
		"freeze":           replace("fast", "none"),
		"review":           replace("batch", "none"),
		"rules":            replace(" one ", `line\nbreak`),
		"size":             validWorkflow + strings.Repeat(" ", MaxWorkflowBytes+1-len(validWorkflow)),
	} {
		t.Run(name, func(t *testing.T) {
			putWorkflow(t, path, body)
			if _, _, err := readWorkflow(path); err == nil {
				t.Fatalf("accepted %s", name)
			}
		})
	}
	for _, slug := range []string{"Upper", "-bad", "bad name", strings.Repeat("a", 65)} {
		p := filepath.Join(home, slug+".json")
		putWorkflow(t, p, replace(`"test"`, `"`+slug+`"`))
		if _, _, err := readWorkflow(p); err == nil {
			t.Errorf("accepted slug %q", slug)
		}
	}
	putWorkflow(t, path, validWorkflow+strings.Repeat(" ", MaxWorkflowBytes-len(validWorkflow)))
	if _, _, err := readWorkflow(path); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowSingleSource(t *testing.T) {
	home := workflowHome(t)
	src := filepath.Join(home, "test.json")
	putWorkflow(t, src, validWorkflow)
	if _, err := ImportWorkflow(home, src, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "workflows", "test.json")
	config := filepath.Join(home, "config.json")
	for _, model := range []string{"first", "second"} {
		putWorkflow(t, path, strings.Replace(validWorkflow, " m ", model, 1))
		if err := SetActiveProfile(home, "test"); err != nil {
			t.Fatal(err)
		}
		cfg := LoadConfig(home)
		if cfg.ActiveProfile != "test" || len(cfg.Warnings) != 0 || cfg.DispatchProfiles["test"].Kinds["dev"].Model != model {
			t.Fatalf("routing after edit: %+v %v", cfg.DispatchProfiles, cfg.Warnings)
		}
		raw, err := os.ReadFile(config)
		if err != nil || strings.Contains(string(raw), "dispatch_profiles") {
			t.Fatalf("duplicated config %s: %v", raw, err)
		}
	}
	putWorkflow(t, path, "{")
	if err := SetActiveProfile(home, "test"); err == nil {
		t.Fatal("activated invalid edit")
	}
	if cfg := LoadConfig(home); cfg.DispatchProfile("test") != nil || !strings.Contains(strings.Join(cfg.Warnings, " "), "test.json") {
		t.Fatalf("invalid edit: %+v %v", cfg.DispatchProfiles, cfg.Warnings)
	}
	putWorkflow(t, path, validWorkflow)
	putWorkflow(t, config, `{"dispatch_profiles":{"test":{"review_focus":"explicit"}}}`)
	cfg := LoadConfig(home)
	if cfg.DispatchProfiles["test"].ReviewFocus != "explicit" || len(cfg.Workflows) != 1 || !cfg.Workflows[0].Shadowed ||
		!strings.Contains(strings.Join(cfg.Warnings, " "), "dispatch_profiles.test") {
		t.Fatalf("conflicting profile: %+v %v", cfg.DispatchProfiles, cfg.Warnings)
	}
	if _, err := ImportWorkflow(home, src, true); err == nil || !strings.Contains(err.Error(), "dispatch_profiles.test") {
		t.Fatalf("force bypassed explicit profile: %v", err)
	}
}

func TestWorkflowInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ name, body, warning string }{
		{"unreadable", "", "config.json unreadable"},
		{"broken", `{"dispatch_profiles":{"test":`, "config.json unparsable"},
		{"array", `{"dispatch_profiles":[]}`, "invalid dispatch_profiles"},
		{"null", `{"dispatch_profiles":null}`, "invalid dispatch_profiles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := workflowHome(t)
			src := filepath.Join(home, "test.json")
			putWorkflow(t, src, validWorkflow)
			if _, err := ImportWorkflow(home, src, false); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(home, "config.json")
			if tc.name == "unreadable" {
				if err := os.Mkdir(config, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				putWorkflow(t, config, tc.body)
			}
			cfg := LoadConfig(home)
			if len(cfg.Workflows) != 0 || cfg.DispatchProfile("test") != nil || !strings.Contains(strings.Join(cfg.Warnings, " "), tc.warning) {
				t.Errorf("unexpected profiles %v, warnings %v", cfg.DispatchProfiles, cfg.Warnings)
			}
			if err := SetActiveProfile(home, "test"); err == nil {
				t.Error("activated workflow despite invalid config")
			}
			if tc.name != "unreadable" {
				if raw, err := os.ReadFile(config); err != nil || string(raw) != tc.body {
					t.Fatalf("changed invalid config: %q %v", raw, err)
				}
			}
			if _, err := ImportWorkflow(home, src, true); err == nil {
				t.Error("imported workflow despite invalid config")
			}
		})
	}
}

func TestWorkflowApplyChangedSnapshot(t *testing.T) {
	const prior = `{"active_profile":"prior","dispatch_profiles":{"prior":{}}}`
	for _, change := range []string{"expired", "shadowed"} {
		t.Run(change, func(t *testing.T) {
			home := workflowHome(t)
			src := filepath.Join(home, "test.json")
			body := validWorkflow
			if change == "expired" {
				body = strings.Replace(validWorkflow, `"kinds"`, `"expires_at":"2999-01-01T00:00:00Z","kinds"`, 1)
			}
			putWorkflow(t, src, body)
			if _, err := ImportWorkflow(home, src, false); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(home, "config.json")
			putWorkflow(t, config, prior)
			check, err := workflowFileCheck(home, "test")
			if err != nil {
				t.Fatal(err)
			}
			top, err := readConfigTop(home)
			if err != nil {
				t.Fatal(err)
			}
			if cfg := configFromTop(home, top); len(cfg.Workflows) != 1 || cfg.Workflows[0].Shadowed ||
				change != "expired" && cfg.Workflows[0].Profile.ExpiresAt != nil {
				t.Fatal("expected an applicable workflow before replacement")
			}
			want := prior
			if change == "expired" {
				expired := strings.Replace(body, "2999-", "2000-", 1)
				if len(expired) != len(body) {
					t.Fatal("expired replacement must preserve file size")
				}
				putWorkflow(t, src, expired)
				if _, err := ImportWorkflow(home, src, true); err != nil {
					t.Fatal(err)
				}
			} else {
				want = `{"active_profile":"prior","dispatch_profiles":{"prior":{},"test":{}}}`
				putWorkflow(t, config, want)
			}
			if err := patchActiveProfile(home, "test", top, check); err == nil || !strings.Contains(err.Error(), "changed") {
				t.Fatalf("stale write: %v", err)
			}
			if _, _, err := ApplyWorkflow(home, "test", time.Now()); err == nil || !strings.Contains(err.Error(), change) {
				t.Fatalf("fresh apply: %v", err)
			}
			if raw, err := os.ReadFile(config); err != nil || string(raw) != want {
				t.Fatalf("changed previous selection: %q %v", raw, err)
			}
		})
	}
}

func TestWorkflowApplyMissing(t *testing.T) {
	root := workflowHome(t)
	homes := []string{filepath.Join(root, "missing"), root}
	withDir := filepath.Join(root, "with-workflows")
	if err := os.MkdirAll(filepath.Join(withDir, "workflows"), 0700); err != nil {
		t.Fatal(err)
	}
	homes = append(homes, withDir)
	for _, home := range homes {
		_, _, err := ApplyWorkflow(home, "test", time.Now())
		want := `unknown or invalid workflow "test" (see workflow list for warnings)`
		if err == nil || err.Error() != want {
			t.Errorf("home %q: got %v, want %q", home, err, want)
		}
	}
}

func TestDispatchProfileClearMissingHome(t *testing.T) {
	home := filepath.Join(workflowHome(t), "missing")
	if err := SetActiveProfile(home, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("clear created home: %v", err)
	}
	err := SetActiveProfile(home, "missing")
	if err == nil || !strings.Contains(err.Error(), `unknown dispatch profile "missing"`) {
		t.Fatalf("set missing home: %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("set created home: %v", err)
	}
}

func TestWorkflowApplyRejectsEmptyExistingConfig(t *testing.T) {
	for _, body := range []string{"", " \n\t\r "} {
		t.Run(strconv.Quote(body), func(t *testing.T) {
			home := workflowHome(t)
			src := filepath.Join(home, "test.json")
			putWorkflow(t, src, validWorkflow)
			if _, err := ImportWorkflow(home, src, false); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(home, "config.json")
			putWorkflow(t, config, body)
			cfg := LoadConfig(home)
			if len(cfg.Warnings) != 0 || cfg.DispatchProfile("test") == nil {
				t.Fatalf("empty config did not load: profiles=%v warnings=%v", cfg.DispatchProfiles, cfg.Warnings)
			}
			if _, _, err := ApplyWorkflow(home, "test", time.Now()); err == nil {
				t.Fatal("apply overwrote empty config")
			}
			if err := SetActiveProfile(home, "test"); err == nil {
				t.Fatal("set overwrote empty config")
			}
			raw, err := os.ReadFile(config)
			if err != nil || string(raw) != body {
				t.Fatalf("config bytes changed: %q %v", raw, err)
			}
		})
	}
	t.Run("empty object", func(t *testing.T) {
		home := workflowHome(t)
		src := filepath.Join(home, "test.json")
		putWorkflow(t, src, validWorkflow)
		if _, err := ImportWorkflow(home, src, false); err != nil {
			t.Fatal(err)
		}
		config := filepath.Join(home, "config.json")
		putWorkflow(t, config, "{}")
		if _, _, err := ApplyWorkflow(home, "test", time.Now()); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(config)
		if err != nil || !strings.Contains(string(raw), `"active_profile"`) {
			t.Fatalf("valid object was not updated: %s %v", raw, err)
		}
	})
}

func TestWorkflowApplySerializesPublication(t *testing.T) {
	home := workflowHome(t)
	src := filepath.Join(home, "test.json")
	dated := strings.Replace(validWorkflow, `"kinds"`, `"expires_at":"2999-01-01T00:00:00Z","kinds"`, 1)
	putWorkflow(t, src, dated)
	if _, err := ImportWorkflow(home, src, false); err != nil {
		t.Fatal(err)
	}
	putWorkflow(t, filepath.Join(home, "config.json"), `{"active_profile":"prior","dispatch_profiles":{"prior":{}}}`)
	putWorkflow(t, src, strings.Replace(dated, "2999-", "2000-", 1))

	// The clock is sampled after the final file check, before the rename.
	done := make(chan error, 2)
	w, _, err := applyWorkflow(home, "test", func() time.Time {
		go func() {
			_, err := ImportWorkflow(home, src, true)
			done <- err
		}()
		go func() { done <- SetActiveProfile(home, "") }()
		select {
		case err := <-done:
			t.Fatalf("writer finished inside publication: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		return time.Now()
	})
	if err != nil || w.Name != "test" || w.Profile.ExpiresAt.Year() != 2999 {
		t.Fatalf("applied workflow: %+v %v", w, err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	cfg := LoadConfig(home)
	if cfg.ActiveProfile != "" || len(cfg.Workflows) != 1 || cfg.Workflows[0].Profile.ExpiresAt.Year() != 2000 {
		t.Fatalf("lost concurrent write: active=%q workflows=%+v", cfg.ActiveProfile, cfg.Workflows)
	}
}

func TestWorkflowConcurrentConfigCreation(t *testing.T) {
	home := workflowHome(t)
	src := filepath.Join(home, "test.json")
	putWorkflow(t, src, validWorkflow)
	if _, err := ImportWorkflow(home, src, false); err != nil {
		t.Fatal(err)
	}
	top, err := readConfigTop(home)
	if err != nil {
		t.Fatal(err)
	}
	// A second writer creates config.json after the first activation's read.
	config := filepath.Join(home, "config.json")
	const other = `{"loop":{"rework_limit":3}}`
	putWorkflow(t, config, other)
	if err := patchActiveProfile(home, "test", top, nil); !os.IsExist(err) {
		t.Errorf("expected concurrent creation conflict, got %v", err)
	}
	if data, err := os.ReadFile(config); err != nil || string(data) != other {
		t.Fatalf("concurrent settings lost: %s %v", data, err)
	}
}

func TestWorkflowConcurrentImport(t *testing.T) {
	home := workflowHome(t)
	src := filepath.Join(home, "test.json")
	putWorkflow(t, src, validWorkflow)
	start := make(chan struct{})
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			<-start
			_, err := ImportWorkflow(home, src, false)
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range cap(results) {
		if err := <-results; err == nil {
			successes++
		} else if !strings.Contains(err.Error(), "--force") {
			t.Errorf("unexpected import error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("got %d successful imports, want 1", successes)
	}
}

func TestWorkflowSymlinks(t *testing.T) {
	home := workflowHome(t)
	src := filepath.Join(home, "test.json")
	putWorkflow(t, src, validWorkflow)
	dir := filepath.Join(home, "workflows")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "test.json")
	if err := os.Symlink(src, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if _, err := ImportWorkflow(t.TempDir(), link, false); err == nil {
		t.Fatal("accepted symlink source")
	}
	if _, err := ImportWorkflow(home, src, true); err == nil {
		t.Fatal("replaced symlink destination")
	}
	if cfg := LoadConfig(home); len(cfg.Workflows) != 0 || len(cfg.Warnings) != 1 {
		t.Fatalf("symlink loaded: %v", cfg.Warnings)
	}
}

func TestWorkflowRepoPresets(t *testing.T) {
	workflowHome(t)
	paths, err := filepath.Glob(filepath.Join("..", "..", "workflows", "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("repo workflows: %v %v", paths, err)
	}
	names := map[string]bool{}
	for _, path := range paths {
		w, _, err := readWorkflow(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		names[w.Name] = true
	}
	for _, name := range []string{"burst-dev-audit", "design-review-dual-model", "batch-sprint", "codex-fast-burst"} {
		if !names[name] {
			t.Errorf("missing %s", name)
		}
	}
}
