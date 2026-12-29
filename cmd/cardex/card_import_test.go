package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCardImportHelpExample(t *testing.T) {
	home := filepath.Join(t.TempDir(), "missing")
	code, out, errb := callCLI(t, []string{"--home", home, "card", "import", "--help"})
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	for _, needle := range []string{
		"purpose", "parameters", "--apply", "--file", "--objective", "--origin",
		`"version": 1`, "body_file", "claims", "deps", "acceptance", "c-parse", "c-doc", `"node"`, "n-parse",
		"preview",
	} {
		if !strings.Contains(out, needle) {
			t.Fatalf("help missing %q\n%s", needle, out)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("help created a home: %v", err)
	}
	_, group, _ := callCLI(t, []string{"--home", home, "card", "--help"})
	for _, needle := range []string{"import", "--apply", "body_file", `"version": 1`, "c-parse"} {
		if !strings.Contains(group, needle) {
			t.Fatalf("card help missing %q\n%s", needle, group)
		}
	}
}

func TestCardImportMissingDB(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "missing")
	before := importFiles(t, parent)
	manifest := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-new", "kind": "dev", "title": "新", "body": "正文",
		}},
	})
	for _, apply := range []bool{false, true} {
		args := []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest}
		if apply {
			args = append(args, "--apply")
		}
		code, _, errb := callCLI(t, args)
		if code == 0 || !strings.Contains(errb, "cardex.db not found") {
			t.Fatalf("apply %v exit %d stderr %s", apply, code, errb)
		}
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatalf("apply %v created a home: %v", apply, err)
		}
		assertImportFilesUnchanged(t, parent, before)
	}
	code, _, errb := callCLI(t, []string{"--home", parent, "card", "import", "--objective", "o1", "--file", manifest})
	if code == 0 || !strings.Contains(errb, "cardex.db not found") {
		t.Fatalf("empty home: exit %d stderr %s", code, errb)
	}
	assertImportFilesUnchanged(t, parent, before)
}

func TestCardImportPreviewLiveWALWithoutMutation(t *testing.T) {
	home, dbPath := seedImportHome(t)
	db := openHome(t, home)
	t.Cleanup(func() { _ = db.Close() })
	main := readBytes(t, dbPath)
	ctx := t.Context()
	obj := model.Objective{ID: "o-wal", Project: "p1", Title: "WAL objective", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	add := func(ctx context.Context, id string, deps ...string) {
		t.Helper()
		c := model.Card{ID: id, Objective: obj.ID, Kind: model.KindDev, Title: id, Tier: model.TierT2, Status: model.CardReady, Deps: deps}
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	add(ctx, "c-dep")
	add(ctx, "c-parent", "c-missing")
	args := func(id string, deps ...string) []string {
		file := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards":   []any{map[string]any{"id": id, "kind": "dev", "title": "card", "body": "from manifest", "deps": deps}},
		})
		return []string{"--home", home, "--json", "card", "import", "--objective", obj.ID, "--file", file}
	}
	valid := args("c-wal", "c-dep")
	mtimes := func() [3]time.Time {
		t.Helper()
		var times [3]time.Time
		for i, name := range []string{"cardex.db", "cardex.db-wal", "config.json"} {
			info, err := os.Stat(filepath.Join(home, name))
			if err != nil {
				t.Fatal(err)
			}
			times[i] = info.ModTime()
		}
		return times
	}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		// The committed parent must still report its missing dependency while
		// the writer has inserted that dependency but has not committed it.
		add(ctx, "c-missing")
		before, times := importFiles(t, home), mtimes()
		if !bytes.Equal(main, before["cardex.db"].data) || before["cardex.db-wal"].size == 0 || before["cardex.db-shm"].size < 32768 {
			t.Fatal("expected the new objective and cards only in a live WAL")
		}
		for _, tc := range []struct {
			args     []string
			dispatch bool
			conflict string
		}{
			{valid, false, ""},
			{append(valid, "--dispatch-preview"), true, ""},
			{args("c-dep"), false, "card c-dep already exists"},
			{args("c-new", "c-parent"), false, "dependency c-missing of c-parent not found"},
		} {
			code, out, errb := callCLI(t, tc.args)
			var report cardImportReport
			if err := json.Unmarshal([]byte(out), &report); err != nil || report.Mode != "preview" || report.Objective != obj.ID || len(report.Cards) != 1 {
				t.Fatalf("preview: %d %s %s", code, out, errb)
			}
			if tc.conflict != "" {
				if code != 1 || len(report.Conflicts) != 1 || report.Conflicts[0] != tc.conflict {
					t.Fatalf("want %q: %d %s %s", tc.conflict, code, out, errb)
				}
			} else if code != 0 || errb != "" || len(report.Conflicts) != 0 || report.Cards[0].ID != "c-wal" {
				t.Fatalf("preview: %d %s %s", code, out, errb)
			}
			d := report.Cards[0].Dispatch
			if (d != nil) != tc.dispatch || (tc.dispatch && (d.Status != "queued" || d.Reason != "dep")) {
				t.Fatalf("unexpected dispatch estimate: %s", out)
			}
			assertImportFilesUnchanged(t, home, before)
			if got := mtimes(); got != times {
				t.Fatalf("preview changed DB/WAL/config mtimes: %v -> %v", times, got)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	code, out, errb := callCLI(t, append(valid, "--apply"))
	if code != 0 || !strings.Contains(out, "applied") {
		t.Fatalf("apply to live WAL: %d %s %s", code, out, errb)
	}
	got := mustGetCard(t, db, "c-wal")
	if got.Objective != obj.ID || got.Kind != model.KindDev || got.Title != "card" || got.Body != "from manifest" || len(got.Deps) != 1 || got.Deps[0] != "c-dep" {
		t.Fatalf("unexpected WAL apply row: %+v", got)
	}
}

func TestCardImportPreviewRejectsInvalidSidecars(t *testing.T) {
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards":   []any{map[string]any{"id": "c-new", "kind": "dev", "title": "card", "body": ""}},
	})
	wal, shm := []byte("stray WAL"), make([]byte, 32768)
	for _, tc := range []struct {
		name     string
		wal, shm []byte
		journal  bool
		rollback bool
	}{
		{"orphan WAL", wal, nil, false, false},
		{"orphan SHM", nil, shm, false, false},
		{"short SHM", wal, shm[:32767], false, false},
		{"journal", nil, nil, true, false},
		{"journal with WAL and SHM", wal, shm, true, false},
		{"delete mode with WAL and SHM", wal, shm, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, path := seedImportHome(t)
			if tc.rollback {
				db := openImportSQLite(t, path, "mode=rw")
				var mode string
				if err := db.QueryRow("PRAGMA journal_mode=DELETE").Scan(&mode); err != nil || mode != "delete" {
					t.Fatalf("rollback fixture: mode=%s err=%v", mode, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.journal {
				if err := os.WriteFile(path+"-journal", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for suffix, body := range map[string][]byte{"-wal": tc.wal, "-shm": tc.shm} {
				if body != nil {
					if err := os.WriteFile(path+suffix, body, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := importFiles(t, home)
			code, out, errb := callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file})
			if code != 1 || out != "" || !strings.Contains(errb, "card import preview unavailable") {
				t.Fatalf("expected unavailable: %d %s %s", code, out, errb)
			}
			assertImportFilesUnchanged(t, home, before)
		})
	}
}

func TestCardImportCleanPreviewLeavesHomeUnchanged(t *testing.T) {
	home, _ := seedImportHome(t)
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards":   []any{map[string]any{"id": "c-preview", "kind": "dev", "title": "card", "body": "", "deps": []string{"c-keep"}}},
	})
	before := importFiles(t, home)
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file}
	code, out, errb := callCLI(t, args)
	if code != 0 || !strings.Contains(out, "preview") || !strings.Contains(out, "c-keep") {
		t.Fatalf("preview: %d %s %s", code, out, errb)
	}
	assertImportFilesUnchanged(t, home, before)
}

func TestCardImportDispatchPreview(t *testing.T) {
	home, _ := seedImportHome(t)
	seedDispatchChannelQuota(t, home)
	mustHome(t, home, "objective", "add", "--id", "o2", "--project", "p1", "--title", "dispatch")
	withDB(t, home, func(db *store.Store) {
		ctx := context.Background()
		ch, err := db.GetChannel(ctx, "ch-deploy")
		if err != nil {
			t.Fatal(err)
		}
		ch.Concurrency = 1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{ID: "p-dev", Model: ch.Models[0], Tiers: []model.Tier{model.DefaultTier(model.KindDev)}}); err != nil {
			t.Fatal(err)
		}
	})
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "d-channel", "kind": "dev", "title": "channel", "body": ""},
			map[string]any{"id": "a-first", "kind": "dev", "title": "first", "body": "", "claims": []map[string]string{{"path": "code.go"}}},
			map[string]any{"id": "b-dep", "kind": "dev", "title": "dep", "body": "", "deps": []string{"a-first"}},
			map[string]any{"id": "c-claim", "kind": "dev", "title": "claim", "body": "", "claims": []map[string]string{{"path": "code.go"}}},
		},
	})
	before := importFiles(t, home)
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o2", "--file", file}
	code, out, errb := callCLI(t, args)
	if code != 0 || strings.Contains(out, "dispatch\":") {
		t.Fatalf("default: %d %s %s", code, out, errb)
	}
	code, out, errb = callCLI(t, append(args, "--dispatch-preview"))
	var report cardImportReport
	if code != 0 || json.Unmarshal([]byte(out), &report) != nil || len(report.Cards) != 4 {
		t.Fatalf("preview: %d %s %s", code, out, errb)
	}
	for i, want := range []struct{ id, status, reason string }{
		{"d-channel", "queued", "channel"},
		{"a-first", "parallel", ""},
		{"b-dep", "queued", "dep"},
		{"c-claim", "queued", "claim_overlap"},
	} {
		got := report.Cards[i]
		if got.ID != want.id || got.Dispatch == nil || got.Dispatch.Status != want.status || got.Dispatch.Reason != want.reason {
			t.Fatalf("card %d: %s", i, out)
		}
	}
	code, out, errb = callCLI(t, append(args, "--dispatch-preview", "--apply"))
	if code != 2 || !strings.Contains(errb, "cannot be used with --apply") {
		t.Fatalf("incompatible: %d %s %s", code, out, errb)
	}
	assertImportFilesUnchanged(t, home, before)
}

func TestCardImportDispatchPreviewPinnedChannelIgnoresCapacity(t *testing.T) {
	home, _ := seedImportHome(t)
	seedDispatchChannelQuota(t, home)
	mustHome(t, home, "objective", "add", "--id", "pinned", "--project", "p1", "--title", "dispatch", "--channel", "ch-deploy")
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		ch, err := db.GetChannel(ctx, "ch-deploy")
		if err != nil {
			t.Fatal(err)
		}
		ch.Concurrency = 1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	})
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "a", "kind": "dev", "title": "a", "body": ""},
			map[string]any{"id": "b", "kind": "dev", "title": "b", "body": ""},
		},
	})
	out := mustHome(t, home, "card", "import", "--objective", "pinned", "--file", file, "--dispatch-preview")
	if strings.Count(out, "将并行（预估，渠道 ch-deploy）") != 2 {
		t.Fatal(out)
	}
}

func TestCardImportDispatchPreviewEstimatesOnlyNewNonReviewCards(t *testing.T) {
	home, _ := seedImportHome(t)
	seedDispatchChannelQuota(t, home)
	mustHome(t, home, "objective", "add", "--id", "imported", "--project", "p1", "--title", "dispatch")
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		ch, err := db.GetChannel(ctx, "ch-deploy")
		if err != nil {
			t.Fatal(err)
		}
		ch.Concurrency = 1
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{ID: "p-dev", Model: ch.Models[0], Tiers: []model.Tier{model.DefaultTier(model.KindDev)}}); err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, "o1")
		if err != nil {
			t.Fatal(err)
		}
		obj.Priority++
		obj.Project = "missing-project"
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
		card, err := db.GetCard(ctx, "c-keep")
		if err != nil {
			t.Fatal(err)
		}
		card.Claims = []model.Claim{{Path: "shared.go"}}
		if err := db.UpdateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
	})
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "a-claim", "kind": "dev", "title": "claim", "body": "", "claims": []map[string]string{{"path": "shared.go"}}},
			map[string]any{"id": "b-channel", "kind": "dev", "title": "channel", "body": ""},
			map[string]any{"id": "rv-0", "kind": "review", "title": "fresh review", "body": ""},
		},
	})
	before := importFiles(t, home)
	out := mustHome(t, home, "card", "import", "--objective", "imported", "--file", file, "--dispatch-preview", "--json")
	var report cardImportReport
	if err := json.Unmarshal([]byte(out), &report); err != nil || len(report.Cards) != 3 ||
		!strings.Contains(report.DispatchScope, "不模拟已有队列、重试或复核调度") {
		t.Fatalf("preview: %s (%v)", out, err)
	}
	for i, want := range []struct{ status, reason string }{
		{"parallel", ""}, {"queued", "channel"}, {"not_estimated", "review"},
	} {
		if got := report.Cards[i].Dispatch; got == nil || got.Status != want.status || got.Reason != want.reason {
			t.Fatalf("card %d: %s", i, out)
		}
	}
	assertImportFilesUnchanged(t, home, before)
}

func TestCardImportDispatchPreviewQuotesClaimDetails(t *testing.T) {
	home, _ := seedImportHome(t)
	seedDispatchChannelQuota(t, home)
	mustHome(t, home, "objective", "add", "--id", "pinned", "--project", "p1", "--title", "dispatch", "--channel", "ch-deploy")
	path := "dir/line\n\x1b[2J.go"
	var cards []any
	for _, id := range []string{"a", "b"} {
		cards = append(cards, map[string]any{"id": id, "kind": "dev", "title": id, "body": "",
			"claims": []map[string]string{{"path": path}}})
	}
	file := writeManifest(t, t.TempDir(), map[string]any{"version": 1, "cards": cards})
	out := mustHome(t, home, "card", "import", "--objective", "pinned", "--file", file, "--dispatch-preview")
	if !strings.Contains(out, `claim_overlap: "被卡 a 占用 dir/line\n\x1b[2J.go"`) || strings.Contains(out, path) {
		t.Fatalf("claim details are not safely displayed: %q", out)
	}
}

func TestCardImportDispatchPreviewDoesNotReleaseHeldAPIPin(t *testing.T) {
	home, _ := seedImportHome(t)
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		legacy, err := db.GetChannel(ctx, "ch-deploy")
		if err != nil {
			t.Fatal(err)
		}
		if err := db.CreatePositioning(ctx, &model.Positioning{ID: "p-dev", Model: legacy.Models[0], Tiers: []model.Tier{model.DefaultTier(model.KindDev)}}); err != nil {
			t.Fatal(err)
		}
		api := model.Channel{ID: "held-api", Runner: model.RunnerClaude, Tier: legacy.Tier,
			Health: model.HealthDegraded, EngineProfile: model.CompatibleEnginePrefix + "fixture",
			Models: legacy.Models}
		if err := db.CreateChannel(ctx, &api); err != nil {
			t.Fatal(err)
		}
		obj, err := db.GetObjective(ctx, "o1")
		if err != nil {
			t.Fatal(err)
		}
		obj.Channel = api.ID
		if err := db.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	})
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards":   []any{map[string]any{"id": "a", "kind": "dev", "title": "a", "body": ""}},
	})
	out := mustHome(t, home, "card", "import", "--objective", "o1", "--file", file, "--dispatch-preview")
	if !strings.Contains(out, model.CompatibleRuntimeHold) || strings.Contains(out, "将并行") {
		t.Fatal(out)
	}
}

type importFileSnapshot struct {
	data []byte
	size int64
}

func importFiles(t *testing.T, home string) map[string]importFileSnapshot {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string]importFileSnapshot, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(home, name)
		if entry.IsDir() {
			out[name] = importFileSnapshot{}
			continue
		}
		// SQLite's mandatory byte-range locks on Windows prevent reading a live SHM.
		if runtime.GOOS == "windows" && name == "cardex.db-shm" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			out[name] = importFileSnapshot{size: info.Size()}
			continue
		}
		data := readBytes(t, path)
		out[name] = importFileSnapshot{data: data, size: int64(len(data))}
	}
	return out
}

func assertImportFilesUnchanged(t *testing.T, home string, before map[string]importFileSnapshot) {
	t.Helper()
	after := importFiles(t, home)
	if len(before) != len(after) {
		t.Fatalf("file count changed: %d to %d", len(before), len(after))
	}
	for name, want := range before {
		got, exists := after[name]
		if !exists || got.size != want.size || !bytes.Equal(want.data, got.data) {
			t.Fatalf("%s changed during preview", name)
		}
	}
}

func TestCardImportApplyBatchAndRetry(t *testing.T) {
	home, _ := seedImportHome(t)
	sentinel := filepath.Join(t.TempDir(), "should-not-run")
	body := "第一行：不要执行\n第二行：echo 你好\n$(touch " + sentinel + ")\n`touch " + sentinel + "`\n; echo literal-only\n"
	acceptance := "touch " + sentinel + " && echo 你好 && echo '单引号'"
	fileBody := "文件正文\n第二行仍然是数据\nsh -c 'touch " + sentinel + "'\n"
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bodies"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bodies", "note.md"), []byte(fileBody), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{
				"id": "c-a", "kind": "dev", "title": "解析清单", "body": body,
				"claims": []any{map[string]string{"path": "internal/parse.go", "symbol": "Parse"}},
				"deps":   []string{"c-doc"}, "acceptance": []string{acceptance},
			},
			map[string]any{
				"id": "c-doc", "kind": "dev", "title": "说明", "body_file": "bodies/note.md",
				"claims": []any{map[string]string{"path": "docs/note.md"}},
				"deps":   []string{"c-keep"}, "acceptance": []string{"go test ./docs"},
			},
		},
	})
	code, out, errb := callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest})
	if code != 0 {
		t.Fatalf("preview exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(errb, "touch") {
		t.Fatalf("stderr ran or echoed a command unexpectedly: %s", errb)
	}
	var preview importReportJSON
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Mode != "preview" || len(preview.Conflicts) != 0 || len(preview.Cards) != 2 {
		t.Fatalf("preview %+v", preview)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("preview executed a body or acceptance command")
	}
	assertCardMissing(t, home, "c-a")

	t.Setenv("CARDEX_ORIGIN", "should-not-win:env")
	code, out, errb = callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest, "--apply", "--origin", "hermes:profile/session"})
	if code != 0 {
		t.Fatalf("apply exit %d\n%s\n%s", code, out, errb)
	}
	var applied importReportJSON
	if err := json.Unmarshal([]byte(out), &applied); err != nil {
		t.Fatal(err)
	}
	if applied.Mode != "applied" || len(applied.Conflicts) != 0 {
		t.Fatalf("applied %+v", applied)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("apply executed a body or acceptance command")
	}
	gotA := importGetCard(t, home, "c-a")
	if gotA.Body != body || len(gotA.Acceptance) != 1 || gotA.Acceptance[0] != acceptance || gotA.Objective != "o1" || gotA.Kind != model.KindDev || gotA.Title != "解析清单" || gotA.Status != model.CardReady || gotA.Tier != "" {
		t.Fatalf("c-a %+v", gotA)
	}
	if strings.Join(gotA.Deps, ",") != "c-doc" {
		t.Fatalf("deps %+v", gotA.Deps)
	}
	if len(gotA.Claims) != 1 || gotA.Claims[0].Path != "internal/parse.go" || gotA.Claims[0].Symbol != "Parse" {
		t.Fatalf("claims %+v", gotA.Claims)
	}
	gotDoc := importGetCard(t, home, "c-doc")
	if gotDoc.Body != fileBody || strings.Join(gotDoc.Deps, ",") != "c-keep" || len(gotDoc.Claims) != 1 || gotDoc.Claims[0].Path != "docs/note.md" || gotDoc.Claims[0].Symbol != "" {
		t.Fatalf("c-doc %+v", gotDoc)
	}
	if origin := mustOrigin(t, home, "c-a"); origin != "hermes:profile/session" {
		t.Fatalf("origin %q", origin)
	}
	if origin := mustOrigin(t, home, "c-doc"); origin != "hermes:profile/session" {
		t.Fatalf("doc origin %q", origin)
	}
	if n := originCount(t, home, "c-a"); n != 1 {
		t.Fatalf("origin events %d", n)
	}
	keep := importGetCard(t, home, "c-keep")
	if keep.Body != "keep-body" || keep.Title != "保留" {
		t.Fatalf("keep changed %+v", keep)
	}

	// A changed manifest must not overwrite the stored batch.
	rewrite := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "c-a", "kind": "dev", "title": "改写", "body": "新正文"},
			map[string]any{"id": "c-doc", "kind": "dev", "title": "改写说明", "body": "新说明"},
		},
	})
	code, _, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", rewrite, "--apply", "--origin", "hermes:profile/session"})
	if code == 0 || !strings.Contains(errb, "already exists") {
		t.Fatalf("retry exit %d stderr %s", code, errb)
	}
	gotA = importGetCard(t, home, "c-a")
	if gotA.Title != "解析清单" || gotA.Body != body {
		t.Fatalf("retry overwrote c-a %+v", gotA)
	}
	if n := originCount(t, home, "c-a"); n != 1 {
		t.Fatalf("retry origin events %d", n)
	}
	if n := originCount(t, home, "c-doc"); n != 1 {
		t.Fatalf("retry doc origin events %d", n)
	}
	ids := listCardIDs(t, home)
	if strings.Join(ids, ",") != "c-a,c-doc,c-keep" {
		t.Fatalf("ids %v", ids)
	}
}

func TestCardImportRejectsLeaveZeroRows(t *testing.T) {
	cases := []struct {
		name string
		file func(t *testing.T, dir string) string
		want string
	}{
		{name: "batch cycle", want: "cycle", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-a", "kind": "dev", "title": "甲", "body": "a", "deps": []string{"c-b"}},
				map[string]any{"id": "c-b", "kind": "dev", "title": "乙", "body": "b", "deps": []string{"c-c"}},
				map[string]any{"id": "c-c", "kind": "dev", "title": "丙", "body": "c", "deps": []string{"c-a"}},
			}})
		}},
		{name: "existing cycle", want: "cycle", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-new", "kind": "dev", "title": "新", "body": "n", "deps": []string{"c-old"}},
			}})
		}},
		{name: "existing id", want: "already exists", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-fresh", "kind": "dev", "title": "新", "body": "ok"},
				map[string]any{"id": "c-keep", "kind": "dev", "title": "覆盖", "body": "nope"},
			}})
		}},
		{name: "invalid second", want: "invalid card kind", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "好", "body": "ok", "acceptance": []string{"touch " + filepath.Join(dir, "ran")}},
				map[string]any{"id": "c-bad", "kind": "nope", "title": "坏", "body": "bad"},
			}})
		}},
		{name: "unsupported field", want: "unsupported field", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "好", "body": "ok"},
				map[string]any{"id": "c-bad", "kind": "dev", "title": "坏", "body": "bad", "tier": "T2"},
			}})
		}},
		{name: "unsupported version", want: "unsupported version", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 2, "cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "好", "body": "ok"},
			}})
		}},
		{name: "duplicate id", want: "duplicate card id", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-dup", "kind": "dev", "title": "一", "body": "a"},
				map[string]any{"id": "c-dup", "kind": "dev", "title": "二", "body": "b"},
			}})
		}},
		{name: "missing dep", want: "not found", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "好", "body": "ok", "deps": []string{"c-missing"}},
			}})
		}},
		{name: "body and body_file", want: "body", file: func(t *testing.T, dir string) string {
			if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("file"), 0o644); err != nil {
				t.Fatal(err)
			}
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-both", "kind": "dev", "title": "两边", "body": "inline", "body_file": "a.md"},
			}})
		}},
		{name: "body_file escape", want: "body_file", file: func(t *testing.T, dir string) string {
			return writeManifest(t, dir, map[string]any{"version": 1, "cards": []any{
				map[string]any{"id": "c-esc", "kind": "dev", "title": "逃", "body_file": "../secret.md"},
			}})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := seedImportHome(t)
			if tc.name == "existing cycle" {
				mustHome(t, home, "card", "add", "--id", "c-old", "--objective", "o1", "--title", "旧", "--kind", "dev", "--dep", "c-new")
			}
			before := listCardIDs(t, home)
			configBefore := readBytes(t, filepath.Join(home, "config.json"))
			dir := t.TempDir()
			manifest := tc.file(t, dir)
			code, _, errb := callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest, "--apply"})
			if code == 0 || !strings.Contains(errb, tc.want) {
				t.Fatalf("exit %d stderr %s", code, errb)
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
				t.Fatal("acceptance command ran")
			}
			after := listCardIDs(t, home)
			if strings.Join(before, ",") != strings.Join(after, ",") {
				t.Fatalf("cards %v -> %v", before, after)
			}
			keep := importGetCard(t, home, "c-keep")
			if keep.Body != "keep-body" || keep.Title != "保留" {
				t.Fatalf("keep %+v", keep)
			}
			if !bytes.Equal(configBefore, readBytes(t, filepath.Join(home, "config.json"))) {
				t.Fatal("config changed")
			}
			ch := mustGetChannel(t, home, "ch-deploy")
			if strings.Join(ch.Models, ",") != "deploy-model" {
				t.Fatalf("channel %+v", ch)
			}
		})
	}
}

func TestCardImportRejectsUnusableBranchID(t *testing.T) {
	home, _ := seedImportHome(t)
	dir := t.TempDir()
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "c-ok.v2", "kind": "dev", "title": "合法", "body": "原值"},
			map[string]any{"id": "draft..one", "kind": "dev", "title": "两点", "body": "不行"},
		},
	})
	for _, apply := range []bool{false, true} {
		args := []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest}
		if apply {
			args = append(args, "--apply")
		}
		before := listCardIDs(t, home)
		code, _, errb := callCLI(t, args)
		if code == 0 || !strings.Contains(errb, "draft..one") || !strings.Contains(errb, "cannot name a branch") {
			t.Fatalf("apply %v exit %d stderr %s", apply, code, errb)
		}
		if strings.Join(before, ",") != strings.Join(listCardIDs(t, home), ",") {
			t.Fatalf("apply %v wrote cards", apply)
		}
	}

	legal := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "c-ok.v2", "kind": "dev", "title": "合法", "body": "原值"},
			map[string]any{"id": "foo.Lock", "kind": "dev", "title": "大小写", "body": "保留"},
		},
	})
	code, _, errb := callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", legal, "--apply"})
	if code != 0 {
		t.Fatalf("legal exit %d stderr %s", code, errb)
	}
	if got := importGetCard(t, home, "c-ok.v2"); got.ID != "c-ok.v2" || got.Body != "原值" {
		t.Fatalf("id rewritten %+v", got)
	}
	if got := importGetCard(t, home, "foo.Lock"); got.ID != "foo.Lock" {
		t.Fatalf("id rewritten %+v", got)
	}

	mustHome(t, home, "objective", "add", "--id", "bad..id", "--project", "p1", "--title", "坏目标")
	badObj := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards":   []any{map[string]any{"id": "c-under-bad", "kind": "dev", "title": "目标坏", "body": "不行"}},
	})
	before := listCardIDs(t, home)
	code, _, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "bad..id", "--file", badObj, "--apply"})
	if code == 0 || !strings.Contains(errb, "cannot name a branch") {
		t.Fatalf("bad objective exit %d stderr %s", code, errb)
	}
	if strings.Join(before, ",") != strings.Join(listCardIDs(t, home), ",") {
		t.Fatal("bad objective wrote a card")
	}
}

func TestCardIDMatchesGitCheckRefFormat(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip(err)
	}
	ids := []string{
		"c-parse", "c-cdx-b1-card-import", "draft..one", "draft.one", "draft.", ".draft",
		"foo.lock", "foo.Lock", "a.lock.b", "a/b", "feature/name", "a\\b", "a b",
		"a@{b", "a@b", "a~b", "a^b", "a:b", "a?b", "a*b", "a[b", "a]b", "卡片",
		"c-ok.v2", "v1.2.3", "@", "HEAD", "ends.lockx",
	}
	for _, id := range ids {
		cmd := exec.Command("git", "check-ref-format", "refs/heads/cardex/o1/c/"+id)
		gitOK := cmd.Run() == nil
		want := gitOK && !strings.ContainsAny(id, "/\\")
		if stableCardID(id) != want {
			t.Fatalf("id %q gitOK %v stable %v", id, gitOK, stableCardID(id))
		}
	}
}

func TestCardImportBodyFileSymlinkStaysInManifest(t *testing.T) {
	home, _ := seedImportHome(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	dir := filepath.Join(base, "manifest")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const secret = "SECRET-OUTSIDE\n"
	if err := os.WriteFile(filepath.Join(outside, "secret.md"), []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip(err.Error())
		}
		t.Fatal(err)
	}
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-link", "kind": "dev", "title": "链接", "body_file": "link/secret.md",
		}},
	})
	before := listCardIDs(t, home)
	code, out, errb := callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest, "--apply"})
	if code == 0 || !strings.Contains(errb, "body_file") {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(out, secret) || strings.Contains(errb, secret) {
		t.Fatal("escaped body was echoed")
	}
	if strings.Join(before, ",") != strings.Join(listCardIDs(t, home), ",") {
		t.Fatal("symlink escape wrote a card")
	}

	if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	const inside = "目录内正文\n"
	if err := os.WriteFile(filepath.Join(dir, "real", "note.md"), []byte(inside), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	kept := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-inside", "kind": "dev", "title": "内部链接", "body_file": "link/note.md",
		}},
	})
	code, _, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", kept, "--apply"})
	if code != 0 {
		t.Fatalf("inside exit %d stderr %s", code, errb)
	}
	if got := importGetCard(t, home, "c-inside"); got.Body != inside || got.ID != "c-inside" {
		t.Fatalf("inside body %+v", got)
	}
}

func TestCardImportBodyFileDotSegment(t *testing.T) {
	home, _ := seedImportHome(t)
	base := t.TempDir()
	dir := filepath.Join(base, "manifest")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	const dotBody = "点路径正文\n$(echo 不要执行)\n"
	const nested = "子目录点路径\n"
	if err := os.WriteFile(filepath.Join(dir, "note.md"), []byte(dotBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "note.md"), []byte(nested), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "secret.md"), []byte("SECRET-OUTSIDE\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "c-dot", "kind": "dev", "title": "点", "body_file": "./note.md"},
			map[string]any{"id": "c-dot-sub", "kind": "dev", "title": "点子", "body_file": "./sub/./note.md"},
		},
	})
	code, out, errb := callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest})
	if code != 0 {
		t.Fatalf("preview exit %d\n%s\n%s", code, out, errb)
	}
	code, _, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest, "--apply"})
	if code != 0 {
		t.Fatalf("apply exit %d stderr %s", code, errb)
	}
	if got := importGetCard(t, home, "c-dot"); got.Body != dotBody {
		t.Fatalf("dot body %q", got.Body)
	}
	if got := importGetCard(t, home, "c-dot-sub"); got.Body != nested {
		t.Fatalf("nested body %q", got.Body)
	}
	escaped := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-dot-out", "kind": "dev", "title": "外出", "body_file": "./../secret.md",
		}},
	})
	before := listCardIDs(t, home)
	code, out, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", escaped, "--apply"})
	if code == 0 || !strings.Contains(errb, "body_file") {
		t.Fatalf("escape exit %d\n%s\n%s", code, out, errb)
	}
	if strings.Contains(out, "SECRET-OUTSIDE") || strings.Contains(errb, "SECRET-OUTSIDE") {
		t.Fatal("escaped body was echoed")
	}
	if strings.Join(before, ",") != strings.Join(listCardIDs(t, home), ",") {
		t.Fatal("dot escape wrote a card")
	}
}

func TestCardImportApplyWritesLiteralHome(t *testing.T) {
	parent := t.TempDir()
	const literalName = "target%41notes"
	const aliasName = "targetAnotes"
	literalHome := filepath.Join(parent, literalName)
	aliasHome := filepath.Join(parent, aliasName)
	if err := os.Mkdir(literalHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(aliasHome, 0o755); err != nil {
		t.Fatal(err)
	}
	seedNamedHome(t, literalHome, "c-keep-literal")
	seedNamedHome(t, aliasHome, "c-keep-alias")
	if ids := literalCardIDs(t, literalHome); strings.Join(ids, ",") != "c-keep-literal" {
		t.Fatalf("literal seed ids %v", ids)
	}
	if ids := literalCardIDs(t, aliasHome); strings.Join(ids, ",") != "c-keep-alias" {
		t.Fatalf("alias seed ids %v", ids)
	}
	dir := t.TempDir()
	const body = "指定库正文\n$(echo 不要执行)\n"
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-new", "kind": "dev", "title": "新卡", "body": body,
		}},
	})
	code, out, errb := callCLI(t, []string{"--home", literalHome, "--json", "card", "import", "--objective", "o1", "--file", manifest})
	if code != 0 {
		t.Fatalf("preview exit %d\n%s\n%s", code, out, errb)
	}
	var preview importReportJSON
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Mode != "preview" || len(preview.Conflicts) != 0 {
		t.Fatalf("preview %+v", preview)
	}
	code, _, errb = callCLI(t, []string{"--home", literalHome, "card", "import", "--objective", "o1", "--file", manifest, "--apply"})
	if code != 0 {
		t.Fatalf("apply exit %d stderr %s", code, errb)
	}
	if ids := literalCardIDs(t, literalHome); strings.Join(ids, ",") != "c-keep-literal,c-new" {
		t.Fatalf("literal ids %v", ids)
	}
	if got := literalCardBody(t, literalHome, "c-new"); got != body {
		t.Fatalf("stored body %q", got)
	}
	if ids := literalCardIDs(t, aliasHome); strings.Join(ids, ",") != "c-keep-alias" {
		t.Fatalf("alias ids after apply %v", ids)
	}
	code, out, errb = callCLI(t, []string{"--home", literalHome, "--json", "card", "show", "c-new"})
	if code != 0 || !strings.Contains(out, "c-new") || !strings.Contains(out, "指定库正文") {
		t.Fatalf("show literal exit %d\n%s\n%s", code, out, errb)
	}
	code, out, errb = callCLI(t, []string{"--home", aliasHome, "--json", "card", "show", "c-new"})
	if code == 0 || strings.Contains(out, "指定库正文") {
		t.Fatalf("show alias exit %d\n%s\n%s", code, out, errb)
	}
	code, out, errb = callCLI(t, []string{"--home", literalHome, "--json", "card", "import", "--objective", "o1", "--file", manifest})
	if code == 0 || (!strings.Contains(out, "already exists") && !strings.Contains(errb, "already exists")) {
		t.Fatalf("second preview exit %d\n%s\n%s", code, out, errb)
	}
	if ids := literalCardIDs(t, literalHome); strings.Join(ids, ",") != "c-keep-literal,c-new" {
		t.Fatalf("literal ids after second preview %v", ids)
	}
	code, out, errb = callCLI(t, []string{"--home", aliasHome, "--json", "card", "import", "--objective", "o1", "--file", manifest})
	if code != 0 {
		t.Fatalf("alias preview exit %d\n%s\n%s", code, out, errb)
	}
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Mode != "preview" || len(preview.Conflicts) != 0 {
		t.Fatalf("alias still holds the new card: %+v", preview)
	}
	if ids := literalCardIDs(t, aliasHome); strings.Join(ids, ",") != "c-keep-alias" {
		t.Fatalf("alias preview wrote %v", ids)
	}
}

func TestCardImportRejectsTrailingJSON(t *testing.T) {
	home, _ := seedImportHome(t)
	dir := t.TempDir()
	manifest := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-trail", "kind": "dev", "title": "尾部", "body": "不要入库",
		}},
	})
	raw := readBytes(t, manifest)
	if err := os.WriteFile(manifest, append(raw, ']'), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		args := []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest}
		if apply {
			args = append(args, "--apply")
		}
		before := listCardIDs(t, home)
		code, _, errb := callCLI(t, args)
		if code == 0 || !strings.Contains(errb, "trailing data") {
			t.Fatalf("apply %v exit %d stderr %s", apply, code, errb)
		}
		if strings.Join(before, ",") != strings.Join(listCardIDs(t, home), ",") {
			t.Fatalf("apply %v wrote cards", apply)
		}
	}
}

func seedNamedHome(t *testing.T, home, keepID string) {
	t.Helper()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo)
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "目标")
	mustHome(t, home, "card", "add", "--id", keepID, "--objective", "o1", "--title", "保留", "--body", keepID, "--kind", "dev")
}

func literalCardIDs(t *testing.T, home string) []string {
	t.Helper()
	db := openLiteralSQLite(t, home)
	rows, err := db.Query(`SELECT id FROM cards ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func literalCardBody(t *testing.T, home, id string) string {
	t.Helper()
	db := openLiteralSQLite(t, home)
	var body string
	if err := db.QueryRow(`SELECT body FROM cards WHERE id=?`, id).Scan(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func importFixtureURI(path, query string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // file:///C:/... rather than file://C:/...
	}
	return (&url.URL{Scheme: "file", Path: p, RawQuery: query}).String()
}

func openImportSQLite(t *testing.T, path, query string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", importFixtureURI(path, query))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openLiteralSQLite(t *testing.T, home string) *sql.DB {
	t.Helper()
	db := openImportSQLite(t, filepath.Join(home, "cardex.db"), "mode=ro&immutable=1")
	db.SetMaxOpenConns(1)
	var opened string
	if err := db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&opened); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(opened, filepath.Base(home)) {
		t.Fatalf("opened %s, want a file inside %s", opened, home)
	}
	return db
}

func seedDispatchChannelQuota(t *testing.T, home string) {
	t.Helper()
	now := time.Now().UTC()
	withDB(t, home, func(db *store.Store) {
		ctx := context.Background()
		ch, err := db.GetChannel(ctx, "ch-deploy")
		if err != nil {
			t.Fatal(err)
		}
		ch.QuotaWindows = []model.QuotaWindow{{
			Name:        "5h",
			ResetRule:   "rolling",
			ResetAt:     now.Add(time.Hour),
			LimitTokens: 100,
			UsedTokens:  0,
			Remaining:   1,
			ObservedAt:  &now,
		}}
		if err := db.UpdateChannel(ctx, &ch); err != nil {
			t.Fatal(err)
		}
	})
}

func seedImportHome(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo)
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "目标")
	mustHome(t, home, "card", "add", "--id", "c-keep", "--objective", "o1", "--title", "保留", "--body", "keep-body", "--kind", "dev", "--acceptance", "go test ./keep")
	withDB(t, home, func(db *store.Store) {
		ch := model.Channel{
			ID: "ch-deploy", Runner: model.RunnerClaude, Tier: model.TierT2, Health: model.HealthOK,
			Models: []string{"deploy-model"},
		}
		if err := db.CreateChannel(context.Background(), &ch); err != nil {
			t.Fatal(err)
		}
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte("{\"schedules\":[]}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return home, filepath.Join(home, "cardex.db")
}

func writeManifest(t *testing.T, dir string, v any) string {
	t.Helper()
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

type importReportJSON struct {
	Objective string `json:"objective"`
	Mode      string `json:"mode"`
	Cards     []struct {
		ID         string   `json:"id"`
		Kind       string   `json:"kind"`
		Title      string   `json:"title"`
		Deps       []string `json:"deps"`
		Claims     []string `json:"claims"`
		Acceptance []string `json:"acceptance"`
	} `json:"cards"`
	Conflicts []string `json:"conflicts"`
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func listCardIDs(t *testing.T, home string) []string {
	t.Helper()
	var ids []string
	withDB(t, home, func(db *store.Store) {
		cards, err := db.ListCards(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range cards {
			ids = append(ids, c.ID)
		}
	})
	return ids
}

func importGetCard(t *testing.T, home, id string) model.Card {
	t.Helper()
	var got model.Card
	withDB(t, home, func(db *store.Store) {
		c, err := db.GetCard(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		got = c
	})
	return got
}

func assertCardMissing(t *testing.T, home, id string) {
	t.Helper()
	withDB(t, home, func(db *store.Store) {
		_, err := db.GetCard(context.Background(), id)
		if err == nil {
			t.Fatalf("card %s was written", id)
		}
	})
}

func mustGetChannel(t *testing.T, home, id string) model.Channel {
	t.Helper()
	var got model.Channel
	withDB(t, home, func(db *store.Store) {
		c, err := db.GetChannel(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		got = c
	})
	return got
}

func mustOrigin(t *testing.T, home, id string) string {
	t.Helper()
	var origin string
	withDB(t, home, func(db *store.Store) {
		got, err := loadCardOrigin(context.Background(), db, id)
		if err != nil {
			t.Fatal(err)
		}
		origin = got
	})
	return origin
}

func originCount(t *testing.T, home, id string) int {
	t.Helper()
	var n int
	withDB(t, home, func(db *store.Store) {
		evs, err := db.ListEvents(context.Background(), "card:"+id)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.Type == "origin" {
				n++
			}
		}
	})
	return n
}

func TestCardImportRollbackAfterPartialWrite(t *testing.T) {
	home, dbPath := seedImportHome(t)
	raw := openImportSQLite(t, dbPath, "mode=rw")
	if _, err := raw.Exec(`CREATE TRIGGER reject_second_origin BEFORE INSERT ON events
		WHEN NEW.entity='card:c-second' AND NEW.event_type='origin'
		BEGIN SELECT RAISE(ABORT, 'fixture origin failure'); END;`); err != nil {
		t.Fatal(err)
	}
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{
			map[string]any{"id": "c-first", "kind": "dev", "title": "First", "body": "one", "claims": []any{map[string]any{"path": "first.go"}}},
			map[string]any{"id": "c-second", "kind": "dev", "title": "Second", "body": "two", "claims": []any{map[string]any{"path": "second.go"}}},
		},
	})
	code, out, errb := callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", file, "--apply", "--origin", "file:fixture"})
	if code == 0 || !strings.Contains(errb, "fixture origin failure") {
		t.Fatalf("expected failure after both inserts, got %d %s %s", code, out, errb)
	}
	for _, stmt := range []string{
		`SELECT COUNT(*) FROM cards WHERE id IN ('c-first', 'c-second')`,
		`SELECT COUNT(*) FROM claims WHERE card_id IN ('c-first', 'c-second')`,
		`SELECT COUNT(*) FROM events WHERE entity IN ('card:c-first', 'card:c-second')`,
	} {
		var count int
		if err := raw.QueryRow(stmt).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rollback query %s: count=%d err=%v", stmt, count, err)
		}
	}
}

func TestCardImportCompetingBatchesHaveOneWinner(t *testing.T) {
	home, _ := seedImportHome(t)
	type result struct {
		code int
		out  string
		err  string
		id   string
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, id := range []string{"c-red", "c-blue"} {
		file := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards": []any{
				map[string]any{"id": id, "kind": "dev", "title": id, "body": "", "deps": []string{"c-common"}},
				map[string]any{"id": "c-common", "kind": "dev", "title": "Shared", "body": ""},
			},
		})
		go func() {
			<-start
			code, out, err := callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file, "--apply"})
			results <- result{code, out, err, id}
		}()
	}
	close(start)
	success := 0
	for range 2 {
		r := <-results
		if r.code == 0 {
			success++
			if !strings.Contains(r.out, "applied") {
				t.Fatalf("winner has no commit report: %+v", r)
			}
			_ = importGetCard(t, home, r.id)
		} else {
			if !strings.Contains(r.err, "c-common already exists") {
				t.Fatalf("loser should report the shared ID conflict: %+v", r)
			}
			assertCardMissing(t, home, r.id)
		}
	}
	if success != 1 {
		t.Fatalf("committed batches: %d", success)
	}
	if ids := listCardIDs(t, home); len(ids) != 3 {
		t.Fatalf("expected existing card plus winning batch: %v", ids)
	}
}

func TestCardImportManagedExecutorCannotApply(t *testing.T) {
	t.Setenv("CARDEX_MANAGED_EXECUTOR", "1")
	home := filepath.Join(t.TempDir(), "absent")
	args := []string{"--home", home, "card", "import"}
	code, out, errb := callCLI(t, append(append([]string{}, args...), "--help"))
	if code != 0 || !strings.Contains(out, "preview") {
		t.Fatalf("managed help: %d %s %s", code, out, errb)
	}
	code, _, errb = callCLI(t, append(args, "--objective", "o1", "--file", "--help", "--apply"))
	if code != 2 || !strings.Contains(errb, "cannot write cards") {
		t.Fatalf("managed write incorrectly permitted: %d %s", code, errb)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("managed write created a home: %v", err)
	}
}

func TestCardImportRejectsAmbiguousOrOversizedInput(t *testing.T) {
	for _, c := range []struct{ name, manifest, want string }{
		{"duplicate", `{"version":1,"cards":[{"id":"c-first","id":"c-second","kind":"dev","title":"Title","body":""}]}`, "duplicate field"},
		{"case", `{"version":1,"cards":[{"ID":"c-first","kind":"dev","title":"Title","body":""}]}`, "unsupported field"},
		{"large-manifest", strings.Repeat(" ", maxImportManifest+1), "exceeds"},
		{"overflowing-number", `{"version":` + strings.Repeat("12345", 10000) + `,"cards":[]}`, "requires int"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), "manifest.json")
			if err := os.WriteFile(f, []byte(c.manifest), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := loadCardManifest(f); err == nil || !strings.Contains(err.Error(), c.want) || len(err.Error()) > 260 {
				t.Fatal("manifest did not fail with a bounded diagnostic")
			}
		})
	}
	t.Run("large-body-file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "body.md"), []byte(strings.Repeat("x", maxImportBody+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		file := writeManifest(t, dir, map[string]any{
			"version": 1,
			"cards":   []any{map[string]any{"id": "c-bodied", "kind": "dev", "title": "File story", "body_file": "body.md"}},
		})
		if _, _, err := loadCardManifest(file); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("oversize body accepted: %v", err)
		}
	})
}

func TestCardImportCapsDiagnosticVolume(t *testing.T) {
	home, _ := seedImportHome(t)
	before := importFiles(t, home)
	longID := strings.Repeat("长", 40) // 120 UTF-8 bytes.
	deps := make([]string, 150)
	for i := range deps {
		deps[i] = fmt.Sprintf("m%03d-%s", i, longID)
	}
	cards := []any{map[string]any{
		"id": "c-" + longID, "kind": "dev", "title": "Invalid batch", "body": "", "deps": deps,
	}}
	file := writeManifest(t, t.TempDir(), map[string]any{"version": 1, "cards": cards})
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file}
	for _, apply := range []bool{false, true} {
		cmd := append([]string{}, args...)
		if apply {
			cmd = append(cmd, "--apply")
		}
		code, out, errb := callCLI(t, cmd)
		if code == 0 || len(errb) > maxImportIssueSum+maxImportIssues || !strings.Contains(errb, "additional conflicts omitted") {
			t.Fatalf("apply=%v: diagnostic budget was not enforced: code=%d stderr-bytes=%d", apply, code, len(errb))
		}
		var report importReportJSON
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Conflicts) > maxImportIssues || !strings.Contains(report.Conflicts[0], "m000-") {
			t.Fatalf("expected a bounded/deterministic report, got %d conflicts", len(report.Conflicts))
		}
	}
	assertImportFilesUnchanged(t, home, before)
}

func TestCardImportDenseCycleReportsOneEdgeAndWritesNothing(t *testing.T) {
	home, _ := seedImportHome(t)
	before := importFiles(t, home)
	ids := make([]string, 64)
	for i := range ids {
		ids[i] = fmt.Sprintf("c%02d-%s", i, strings.Repeat("x", maxImportIDBytes-4))
	}
	cards := make([]any, 0, len(ids))
	for i, id := range ids {
		// A long first DFS path plus thousands of possible back-edges.
		deps := append([]string{ids[(i+1)%len(ids)]}, ids...)
		cards = append(cards, map[string]any{"id": id, "kind": "dev", "title": "Cycle fixture", "body": "", "deps": deps})
	}
	file := writeManifest(t, t.TempDir(), map[string]any{"version": 1, "cards": cards})
	code, out, errb := callCLI(t, []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file, "--apply"})
	var report importReportJSON
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("invalid report: %v (exit %d; stderr bytes %d)", err, code, len(errb))
	}
	if code == 0 || len(errb) > maxImportIssue+1 || len(report.Conflicts) != 1 ||
		!strings.Contains(report.Conflicts[0], "dependency cycle: edge from "+ids[len(ids)-1]+" to "+ids[0]) {
		t.Fatalf("expected deterministic, bounded cycle evidence: code=%d conflicts=%d stderr-bytes=%d", code, len(report.Conflicts), len(errb))
	}
	assertImportFilesUnchanged(t, home, before)
}

func TestCardImportRejectsOversizedGraphBeforeWriterLock(t *testing.T) {
	home, dbPath := seedImportHome(t)
	db := openImportSQLite(t, dbPath, "mode=rw&_txlock=immediate")
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	const sentinel = "synthetic-malformed-id-not-for-output"
	longID := strings.Repeat(sentinel, maxImportIDBytes)
	deps := make([]string, maxImportDeps)
	for i := range deps {
		deps[i] = fmt.Sprintf("c-dep-%03d", i)
	}
	many := []any{}
	for i := 0; i <= maxImportEdges/maxImportDeps; i++ {
		many = append(many, map[string]any{"id": fmt.Sprintf("c-card-%03d", i), "kind": "dev", "title": "Edges", "body": "", "deps": deps})
	}
	for name, v := range map[string][]any{
		"oversized-id":         {map[string]any{"id": longID, "kind": "dev", "title": "Invalid", "body": ""}},
		"oversized-dep":        {map[string]any{"id": "c-invalid", "kind": "dev", "title": "Invalid dep", "body": "", "deps": []string{longID}}},
		"oversized-edge-count": many,
	} {
		t.Run(name, func(t *testing.T) {
			file := writeManifest(t, t.TempDir(), map[string]any{"version": 1, "cards": v})
			type outcome struct {
				code   int
				out    string
				stderr string
			}
			done := make(chan outcome, 1)
			go func() {
				code, out, errb := callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", file, "--apply"})
				done <- outcome{code, out, errb}
			}()
			select {
			case got := <-done:
				if got.code == 0 || got.out != "" || len(got.stderr) > 160 || strings.Contains(got.stderr, sentinel) ||
					!(strings.Contains(got.stderr, "128 bytes") || strings.Contains(got.stderr, "unique dependency edges")) {
					t.Fatalf("expected a small parse failure before acquiring a writer lock: code=%d stderr-bytes=%d", got.code, len(got.stderr))
				}
			case <-time.After(3 * time.Second):
				t.Fatal("invalid manifest blocked on the database writer")
			}
		})
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM cards WHERE id<>'c-keep'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unexpected rows %d, err %v", n, err)
	}
}

func TestCardImportMissingTransitiveDependencyAndDedup(t *testing.T) {
	home, _ := seedImportHome(t)
	mustHome(t, home, "card", "add", "--id", "c-parent", "--objective", "o1", "--kind", "dev", "--title", "Existing card", "--dep", "c-missing-child")
	file := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards":   []any{map[string]any{"id": "c-imported", "kind": "dev", "title": "Card", "body": "", "deps": []string{"c-parent", "c-parent", "c-keep", "c-parent"}}},
	})
	before := importFiles(t, home)
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file}
	for _, apply := range []bool{false, true} {
		cmd := append([]string{}, args...)
		if apply {
			cmd = append(cmd, "--apply")
		}
		code, _, errb := callCLI(t, cmd)
		if code == 0 || !strings.Contains(errb, "dependency c-missing-child of c-parent not found") {
			t.Fatalf("transitive dependency was not rejected: %d %s", code, errb)
		}
	}
	assertImportFilesUnchanged(t, home, before)
	mustHome(t, home, "card", "add", "--id", "c-missing-child", "--objective", "o1", "--kind", "dev", "--title", "Now exists")
	code, _, errb := callCLI(t, append(args, "--apply"))
	if code != 0 {
		t.Fatalf("apply corrected graph: %d %s", code, errb)
	}
	if got := strings.Join(importGetCard(t, home, "c-imported").Deps, ","); got != "c-parent,c-keep" {
		t.Fatalf("dependencies not deduplicated in first order: %q", got)
	}
}

func TestCardImportExistingStrictGraphUsesLogicalDependencies(t *testing.T) {
	home, _ := seedImportHome(t)
	mustCLI(t, "--home", home, "card", "add", "--objective", "o1", "--id", "strict-empty", "--title", "empty strict", "--strict-deps")
	mustCLI(t, "--home", home, "card", "add", "--objective", "o1", "--id", "strict-bound", "--title", "bound strict", "--strict-deps", "--dep", "c-keep")
	file := writeManifest(t, t.TempDir(), map[string]any{"version": 1, "cards": []any{
		map[string]any{"id": "downstream", "kind": "dev", "title": "synthetic", "body": "", "deps": []string{"strict-empty", "strict-bound"}},
	}})
	before := importFiles(t, home)
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", file}
	code, out, errb := callCLI(t, args)
	if code != 0 || !strings.Contains(out, "preview") {
		t.Fatalf("preview: %d %s %s", code, out, errb)
	}
	assertImportFilesUnchanged(t, home, before)
	code, out, errb = callCLI(t, append(args, "--apply"))
	if code != 0 || !strings.Contains(out, "applied") {
		t.Fatalf("apply: %d %s %s", code, out, errb)
	}
	db := openHome(t, home)
	t.Cleanup(func() { _ = db.Close() })
	got := mustGetCard(t, db, "downstream")
	if len(got.Deps) != 2 || got.Deps[0] != "strict-empty" || got.Deps[1] != "strict-bound" || got.StrictDeps {
		t.Fatalf("changed downstream declared deps: %+v", got)
	}
}

func TestCardImportFreezesExplicitAcceptanceSpec(t *testing.T) {
	dir := t.TempDir()
	bad := writeManifest(t, dir, map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-bad", "kind": "dev", "title": "坏", "body": "SYNTHETIC-AUTHOR-TASK-BODY",
			"acceptance_spec": map[string]any{"version": 2, "purpose": "no", "requirements": []string{}, "non_goals": []string{}},
		}},
	})
	if _, _, err := loadCardManifest(bad); err == nil || !strings.Contains(err.Error(), "version mismatch") {
		t.Fatalf("illegal spec accepted: %v", err)
	}
	home, _ := seedImportHome(t)
	body := "SYNTHETIC-AUTHOR-TASK-BODY\n{\"purpose\":\"BODY-FAKE-PURPOSE\"}\n"
	manifest := writeManifest(t, t.TempDir(), map[string]any{
		"version": 1,
		"cards": []any{map[string]any{
			"id": "c-frozen", "kind": "dev", "title": "冻结验收", "body": body,
			"acceptance": []string{"go test ./internal/model"},
			"acceptance_spec": map[string]any{
				"version": 1, "purpose": "FROZEN-ACCEPTANCE-PURPOSE",
				"requirements": []string{"FROZEN-REQUIREMENT"}, "non_goals": []string{"FROZEN-NON-GOAL"},
			},
		}},
	})
	args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest}
	code, _, errb := callCLI(t, args)
	if code != 0 {
		t.Fatalf("preview: %d %s", code, errb)
	}
	assertCardMissing(t, home, "c-frozen")
	code, _, errb = callCLI(t, append(args, "--apply"))
	if code != 0 {
		t.Fatalf("apply: %d %s", code, errb)
	}
	db := openHome(t, home)
	t.Cleanup(func() { _ = db.Close() })
	got := mustGetCard(t, db, "c-frozen")
	if got.Body != body || len(got.Acceptance) != 1 || got.Acceptance[0] != "go test ./internal/model" {
		t.Fatalf("spec replaced the card: %+v", got)
	}
	rec, ok, err := db.LoadAcceptanceSpec(context.Background(), got)
	if err != nil || !ok || rec.Spec.Purpose != "FROZEN-ACCEPTANCE-PURPOSE" || rec.Source != model.AcceptanceSpecSourceCardImport {
		t.Fatalf("freeze %+v %v %v", rec, ok, err)
	}
	if strings.Contains(rec.Spec.Purpose, "BODY-FAKE") {
		t.Fatal("author body became the spec")
	}
}

func TestCardImportDesignNode(t *testing.T) {
	t.Run("stores an existing node and leaves omitted cards unattached", func(t *testing.T) {
		home, _ := seedImportHome(t)
		seedImportNode(t, home, "n-own", "o1", model.NodeFrozen)
		nodesBefore := importNodeSnapshot(t, home)
		manifest := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards": []any{
				map[string]any{"id": "c-bound", "kind": "dev", "title": "挂上节点", "body": "bound-body", "node": "n-own"},
				map[string]any{"id": "c-plain", "kind": "dev", "title": "不挂节点", "body": "plain-body"},
				map[string]any{"id": "c-empty", "kind": "dev", "title": "空节点", "body": "empty-body", "node": ""},
			},
		})
		args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest}
		before := importFiles(t, home)
		code, out, errb := callCLI(t, args)
		if code != 0 {
			t.Fatalf("preview: %d %s %s", code, out, errb)
		}
		assertImportFilesUnchanged(t, home, before)
		var preview cardImportReport
		if err := json.Unmarshal([]byte(out), &preview); err != nil {
			t.Fatal(err)
		}
		if preview.Mode != "preview" || len(preview.Cards) != 3 || preview.Cards[0].Node != "n-own" || preview.Cards[1].Node != "" || preview.Cards[2].Node != "" {
			t.Fatalf("preview nodes: %+v", preview.Cards)
		}
		if strings.Count(out, `"node"`) != 1 {
			t.Fatalf("omitted nodes appeared in preview json:\n%s", out)
		}
		code, out, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest})
		if code != 0 || strings.Count(out, "\n  node:") != 1 || !strings.Contains(out, "  node: \"n-own\"\n") {
			t.Fatalf("text preview: %d %s %s", code, out, errb)
		}
		code, out, errb = callCLI(t, append(args, "--apply"))
		if code != 0 || !strings.Contains(out, `"applied"`) {
			t.Fatalf("apply: %d %s %s", code, out, errb)
		}
		if !strings.Contains(out, `"node": "n-own"`) || strings.Count(out, `"node"`) != 1 {
			t.Fatalf("apply json:\n%s", out)
		}
		if literalCardNodeID(t, home, "c-bound") != "n-own" {
			t.Fatalf("node_id %q", literalCardNodeID(t, home, "c-bound"))
		}
		for _, id := range []string{"c-plain", "c-empty", "c-keep"} {
			if got := literalCardNodeID(t, home, id); got != "" {
				t.Fatalf("%s node_id %q", id, got)
			}
		}
		bound := importGetCard(t, home, "c-bound")
		if bound.Node != "n-own" || bound.Objective != "o1" || bound.Kind != model.KindDev || bound.Status != model.CardReady || bound.Title != "挂上节点" || bound.Body != "bound-body" {
			t.Fatalf("bound card %+v", bound)
		}
		if ids := listCardIDs(t, home); strings.Join(ids, ",") != "c-bound,c-empty,c-keep,c-plain" {
			t.Fatalf("cards %v", ids)
		}
		assertImportDidNotOpenDesign(t, home)
		if strings.Join(nodesBefore, "\n") != strings.Join(importNodeSnapshot(t, home), "\n") {
			t.Fatalf("nodes changed\nbefore %v\nafter %v", nodesBefore, importNodeSnapshot(t, home))
		}
	})

	t.Run("omitted node matches the current report and row", func(t *testing.T) {
		home, _ := seedImportHome(t)
		nodesBefore := importNodeSnapshot(t, home)
		manifest := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards":   []any{map[string]any{"id": "c-plain", "kind": "dev", "title": "plain", "body": "plain-body"}},
		})
		args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest}
		code, out, errb := callCLI(t, args)
		if code != 0 || strings.Contains(out, `"node"`) {
			t.Fatalf("preview json: %d %s %s", code, out, errb)
		}
		var preview cardImportReport
		if err := json.Unmarshal([]byte(out), &preview); err != nil || preview.Mode != "preview" || len(preview.Cards) != 1 || preview.Cards[0].Node != "" || preview.Cards[0].ID != "c-plain" {
			t.Fatalf("preview %+v %s", preview, out)
		}
		code, out, errb = callCLI(t, []string{"--home", home, "card", "import", "--objective", "o1", "--file", manifest, "--apply"})
		if code != 0 || errb != "" {
			t.Fatalf("apply: %d %s %s", code, out, errb)
		}
		want := "card import applied\nobjective: o1\ncards:\n- c-plain\tdev\t\"plain\"\n  deps: -\n  claims: -\n  acceptance: -\nconflicts:\n- none\n"
		if out != want {
			t.Fatalf("text report\n%s", out)
		}
		plain := importGetCard(t, home, "c-plain")
		if plain.Node != "" || plain.Status != model.CardReady || plain.Tier != "" || plain.Objective != "o1" || plain.Kind != model.KindDev || plain.Title != "plain" || plain.Body != "plain-body" || len(plain.Deps) != 0 || len(plain.Acceptance) != 0 {
			t.Fatalf("plain card %+v", plain)
		}
		if literalCardNodeID(t, home, "c-plain") != "" {
			t.Fatal("omitted node was stored")
		}
		if strings.Join(nodesBefore, "\n") != strings.Join(importNodeSnapshot(t, home), "\n") {
			t.Fatal("omitted node created a design node or question")
		}
		assertImportDidNotOpenDesign(t, home)
	})

	t.Run("missing node rejects the whole batch", func(t *testing.T) {
		home, _ := seedImportHome(t)
		seedImportNode(t, home, "n-own", "o1", model.NodeFrozen)
		manifest := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "会写入吗", "body": "no", "node": "n-own"},
				map[string]any{"id": "c-bad", "kind": "dev", "title": "缺节点", "body": "no", "node": "n-missing"},
			},
		})
		rejectImportBatch(t, home, manifest, "node n-missing of c-bad not found")
		assertCardMissing(t, home, "c-ok")
		assertCardMissing(t, home, "c-bad")
		if _, err := importNode(t, home, "n-missing"); err == nil {
			t.Fatal("missing node was created")
		}
	})

	t.Run("node from another objective rejects the whole batch", func(t *testing.T) {
		home, _ := seedImportHome(t)
		mustHome(t, home, "objective", "add", "--id", "o2", "--project", "p1", "--title", "别的目标")
		seedImportNode(t, home, "n-own", "o1", model.NodeFrozen)
		seedImportNode(t, home, "n-other", "o2", model.NodeDrafting)
		manifest := writeManifest(t, t.TempDir(), map[string]any{
			"version": 1,
			"cards": []any{
				map[string]any{"id": "c-ok", "kind": "dev", "title": "本目标", "body": "no", "node": "n-own"},
				map[string]any{"id": "c-cross", "kind": "dev", "title": "跨目标", "body": "no", "node": "n-other"},
			},
		})
		rejectImportBatch(t, home, manifest, "node n-other of c-cross does not belong to this objective")
		assertCardMissing(t, home, "c-ok")
		assertCardMissing(t, home, "c-cross")
		other, err := importNode(t, home, "n-other")
		if err != nil || other.Objective != "o2" || other.Status != model.NodeDrafting {
			t.Fatalf("foreign node changed: %+v %v", other, err)
		}
	})

	t.Run("malformed node writes nothing", func(t *testing.T) {
		home, _ := seedImportHome(t)
		long := strings.Repeat("n", maxImportIDBytes+1)
		for _, tc := range []struct{ name, node, want string }{
			{name: "null", node: "null", want: "node must be a string"},
			{name: "number", node: "1", want: "node must be a string"},
			{name: "blank", node: `"   "`, want: "not a valid design node id"},
			{name: "too long", node: strconv.Quote(long), want: "not a valid design node id"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				manifest := filepath.Join(t.TempDir(), "manifest.json")
				raw := `{"version":1,"cards":[{"id":"c-bad","kind":"dev","title":"坏","body":"no","node":` + tc.node + `}]}`
				if err := os.WriteFile(manifest, []byte(raw), 0o644); err != nil {
					t.Fatal(err)
				}
				rejectImportBatch(t, home, manifest, tc.want)
				assertCardMissing(t, home, "c-bad")
			})
		}
	})
}

func seedImportNode(t *testing.T, home, id, objective string, status model.NodeStatus) {
	t.Helper()
	withDB(t, home, func(db *store.Store) {
		node := model.DesignNode{
			ID: id, Objective: objective, Layer: model.LayerModule, Status: status,
			DocPath: "docs/design/" + objective + "/" + id + ".md",
		}
		if err := db.CreateNode(context.Background(), &node); err != nil {
			t.Fatal(err)
		}
	})
}

func rejectImportBatch(t *testing.T, home, manifest, want string) {
	t.Helper()
	beforeCards := listCardIDs(t, home)
	beforeNodes := importNodeSnapshot(t, home)
	for _, apply := range []bool{false, true} {
		args := []string{"--home", home, "--json", "card", "import", "--objective", "o1", "--file", manifest}
		if apply {
			args = append(args, "--apply")
		}
		code, out, errb := callCLI(t, args)
		if code == 0 || !strings.Contains(errb, want) || (out != "" && !strings.Contains(out, want)) {
			t.Fatalf("apply %v exit %d\nstdout:\n%s\nstderr:\n%s", apply, code, out, errb)
		}
		if strings.Contains(out, `"applied"`) {
			t.Fatalf("rejected batch was applied:\n%s", out)
		}
	}
	if strings.Join(beforeCards, ",") != strings.Join(listCardIDs(t, home), ",") {
		t.Fatalf("cards %v -> %v", beforeCards, listCardIDs(t, home))
	}
	if strings.Join(beforeNodes, "\n") != strings.Join(importNodeSnapshot(t, home), "\n") {
		t.Fatalf("nodes changed\nbefore %v\nafter %v", beforeNodes, importNodeSnapshot(t, home))
	}
	assertImportDidNotOpenDesign(t, home)
}

func assertImportDidNotOpenDesign(t *testing.T, home string) {
	t.Helper()
	withDB(t, home, func(db *store.Store) {
		cards, err := db.ListCards(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, card := range cards {
			switch card.Kind {
			case model.KindDesign, model.KindPlan, model.KindReplan, model.KindResearch, model.KindSpike:
				t.Fatalf("import opened %s card %s", card.Kind, card.ID)
			}
		}
	})
}

func importNodeSnapshot(t *testing.T, home string) []string {
	t.Helper()
	var lines []string
	withDB(t, home, func(db *store.Store) {
		nodes, err := db.ListNodes(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, node := range nodes {
			lines = append(lines, node.ID+"\t"+node.Objective+"\t"+string(node.Status))
		}
		questions, err := db.ListQuestions(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		for _, question := range questions {
			lines = append(lines, "q:"+question.ID)
		}
	})
	return lines
}

func importNode(t *testing.T, home, id string) (model.DesignNode, error) {
	t.Helper()
	var node model.DesignNode
	var err error
	withDB(t, home, func(db *store.Store) {
		node, err = db.GetNode(context.Background(), id)
	})
	return node, err
}

func literalCardNodeID(t *testing.T, home, id string) string {
	t.Helper()
	db := openLiteralSQLite(t, home)
	var node string
	if err := db.QueryRow(`SELECT node_id FROM cards WHERE id=?`, id).Scan(&node); err != nil {
		t.Fatal(err)
	}
	return node
}
