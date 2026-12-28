package merge

import (
	"context"
	"os"
	"testing"
)

func TestRunChecksDropsServeEnv(t *testing.T) {
	keys := []string{
		"CARDEX_SCHED_HOST", "CARDEX_SCHED_ATTEMPT", "CURSOR_CONFIG_DIR", "KIMI_CODE_HOME",
		"CLAUDE_CONFIG_DIR", "OPENCODE_DB", "GROK_HOME", "GEMINI_CLI_HOME", "CODEX_HOME",
		"GIT_EXEC_PATH", "GIT_TEMPLATE_DIR", "Cardex_Sched_Probe",
	}
	if os.Getenv("MERGE_ENV_PROBE") == "1" {
		for _, key := range keys {
			if _, ok := os.LookupEnv(key); ok {
				t.Errorf("leaked %s", key)
			}
		}
		for _, key := range []string{"PATH", "HOME"} {
			if os.Getenv(key) == "" {
				t.Errorf("missing %s", key)
			}
		}
		// Git sh can change the spelling of a Windows path.
		want, err := os.Stat(".")
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.Stat(os.Getenv("TMPDIR"))
		if err != nil || !os.SameFile(got, want) {
			t.Fatalf("TMPDIR %q does not identify the supplied directory: %v", os.Getenv("TMPDIR"), err)
		}
		return
	}

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MERGE_ENV_PROBE", "1")
	for _, key := range keys {
		t.Setenv(key, "1")
	}
	probe := shellQuote(os.Args[0]) + " -test.run='^TestRunChecksDropsServeEnv$'"
	out, failed := runChecks(context.Background(), tmp, nil, probe, "")
	if failed {
		t.Fatalf("environment probe failed:\n%s", out)
	}
}
