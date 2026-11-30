package host_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/host"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCursorPrintBudgetEvidenceOnlyReadsStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("offline fixture is a Unix shell script")
	}
	for _, tc := range []struct {
		name       string
		stdout     string
		wantInput  int64
		wantResult bool
	}{
		{"diagnostic alone is not evidence", `{"type":"assistant","message":{"content":"no result"}}`, 0, false},
		{"stdout has a raw terminal receipt", `{"type":"result","usage":{"inputTokens":10,"outputTokens":2,"cacheReadTokens":5}}`, 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			// Both streams are deliberately contradictory to check that
			// stderr remains in output.log, never the meter snapshot.
			body := "#!/bin/sh\nprintf '%s\\n' '" + tc.stdout + "'\nprintf '%s\\n' '{\"type\":\"result\",\"usage\":{\"inputTokens\":999}}' >&2\n"
			if err := os.WriteFile(filepath.Join(bin, "cursor-agent"), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("CURSOR_DATA_DIR", t.TempDir())
			home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerCursor, "", 1, func(c *model.Card) {
				c.Requires = []string{"sandbox=off"}
			}, nil)
			if err := host.Run(context.Background(), home, id); err != nil {
				t.Fatal(err)
			}
			got, _ := loadAttempt(t, home, id)
			b := got.Usage.BudgetUsage
			if b == nil || b.Source != "cursor_print_stream_json_result" || b.Terminal != tc.wantResult ||
				b.Status != model.BudgetUsageUnknown || b.NonCache != nil {
				t.Fatalf("incorrect budget evidence: %+v", b)
			}
			if tc.wantResult && (b.Input == nil || *b.Input != tc.wantInput) {
				t.Fatalf("wrong terminal receipt: %+v", b)
			}
			if !tc.wantResult && b.Input != nil {
				t.Fatalf("stderr diagnostic recorded as evidence: %+v", b)
			}
			log, err := os.ReadFile(filepath.Join(home, "attempts", id, "output.log"))
			if err != nil || !strings.Contains(string(log), "999") || !strings.Contains(string(log), tc.stdout) {
				t.Fatalf("ordinary diagnostic log lost a stream: %q, %v", log, err)
			}
		})
	}
}

func TestCursorPrintBudgetEvidencePreservesLegacyTotalAcrossChunks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("offline fixture is a Unix shell script")
	}
	bin := t.TempDir()
	// One stdout JSON frame surrounds an unrelated stderr diagnostic.
	// Neither structured accounting projection should lose the receipt.
	body := "#!/bin/sh\nprintf '%s' '{\"type\":\"result\",\"result\":\"part one '" +
		"\n/bin/sleep 0.05\nprintf '%s\\n' 'local diagnostic' >&2\n/bin/sleep 0.05" +
		"\nprintf '%s\\n' 'part two\",\"usage\":{\"inputTokens\":10,\"outputTokens\":2,\"cacheReadTokens\":5}}'\n"
	if err := os.WriteFile(filepath.Join(bin, "cursor-agent"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CURSOR_DATA_DIR", t.TempDir())
	home, id, _ := seedPreparedCard(t, t.TempDir(), model.RunnerCursor, "", 1, func(c *model.Card) {
		c.Requires = []string{"sandbox=off"}
	}, nil)
	if err := host.Run(context.Background(), home, id); err != nil {
		t.Fatal(err)
	}
	got, _ := loadAttempt(t, home, id)
	if got.Usage.Tokens != 17 || got.Usage.Source == "" {
		t.Fatalf("legacy terminal receipt lost: %+v", got.Usage)
	}
	if b := got.Usage.BudgetUsage; b == nil || b.NonCache != nil || b.CacheRead == nil || *b.CacheRead != 5 {
		t.Fatalf("unexpected Cursor budget evidence: %+v", b)
	}
}
