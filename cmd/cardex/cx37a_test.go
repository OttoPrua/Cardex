package main

import (
	"os"
	"strings"
	"testing"
)

func TestCX37EventsCLI(t *testing.T) {
	home, path := workflowCLIHome(t)
	mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir(), "--events", "blockers")
	db := openBriefDB(t, home)
	t.Cleanup(func() { _ = db.Close() })
	checkProject := func(want string) {
		t.Helper()
		p, err := db.GetProject(t.Context(), "p")
		if err != nil || p.Events != want {
			t.Fatalf("project events=%q want %q err=%v", p.Events, want, err)
		}
	}
	checkProject("blockers")
	for _, mode := range []string{"off", "blockers"} {
		mustHome(t, home, "project", "set", "--id", "p", "--events", mode)
		checkProject(mode)
	}
	mustHome(t, home, "workflow", "import", path)
	add := []string{"objective", "add", "--project", "p", "--title", "work", "--origin", "codex:thread-1", "--workflow", "local-test"}
	mustHome(t, home, append(add, "--id", "legacy")...)
	for _, mode := range []string{"true", "blockers"} {
		fixture := strings.Replace(workflowFixture, `"objective_defaults":{`, `"objective_defaults":{"events":"`+mode+`",`, 1)
		if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
			t.Fatal(err)
		}
		if mode == "true" {
			workflowMustFail(t, home, "workflow", "import", path, "--force")
		} else {
			mustHome(t, home, "workflow", "import", path, "--force")
		}
	}
	mustHome(t, home, append(add, "--id", "defaults")...)
	mustHome(t, home, append(add, "--id", "override", "--events", "off")...)
	mustHome(t, home, append(add, "--id", "explicit", "--events", "blockers")...)
	mustHome(t, home, append(add, "--id", "updated", "--events", "inherit")...)
	mustHome(t, home, "objective", "set", "--id", "updated", "--events", "blockers")
	for id, want := range map[string]string{"legacy": "on", "defaults": "blockers", "override": "off", "explicit": "blockers", "updated": "blockers"} {
		o, err := db.GetObjective(t.Context(), id)
		if err != nil || o.Events != want {
			t.Fatalf("%s events=%q want %q err=%v", id, o.Events, want, err)
		}
	}
}
