package merge

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestEffectiveMergeChecks(t *testing.T) {
	const (
		full          = "go test ./..."
		pkg           = "go test ./internal/foo"
		race          = "go test ./... -race"
		counted       = "go test ./... -count=1"
		countedSpaced = "go test -count 1 ./..."
		compound      = "go test ./... && go test ./internal/foo"
		prefixed      = "GOMAXPROCS=1 go test ./..."
		redirect      = "go test ./... > out.txt"
		compiled      = "go test -c -o bin ./..."
	)
	two := func(command string) []string { return []string{command, command} }
	tests := []struct {
		name       string
		acceptance []string
		project    string
		dedup      bool
		want       []string
	}{
		{name: "empty acceptance runs project", project: full, dedup: true, want: []string{full}},
		{name: "empty project runs acceptance", acceptance: []string{full}, project: "  \t", dedup: true, want: []string{full}},
		{name: "both empty", acceptance: []string{" ", ""}, project: "\n", dedup: true},
		{name: "identical simple test once", acceptance: []string{"  " + full + "\n"}, project: full, dedup: true, want: []string{full}},
		{name: "same safe flag once", acceptance: []string{race}, project: "  " + race, dedup: true, want: []string{race}},
		{name: "author duplicates kept", acceptance: []string{full, "  ", full}, project: full, dedup: true, want: two(full)},
		{name: "different commands keep order", acceptance: []string{full, pkg}, project: full, dedup: true, want: []string{full, pkg, full}},
		{name: "different flags kept", acceptance: []string{full}, project: race, dedup: true, want: []string{full, race}},
		{name: "shell compound kept", acceptance: []string{compound}, project: compound, dedup: true, want: two(compound)},
		{name: "env prefix kept", acceptance: []string{prefixed}, project: prefixed, dedup: true, want: two(prefixed)},
		{name: "redirect kept", acceptance: []string{redirect}, project: redirect, dedup: true, want: two(redirect)},
		{name: "explicit count equals kept", acceptance: []string{counted}, project: counted, dedup: true, want: two(counted)},
		{name: "explicit count arg kept", acceptance: []string{countedSpaced}, project: countedSpaced, dedup: true, want: two(countedSpaced)},
		{name: "compile flag kept", acceptance: []string{compiled}, project: compiled, dedup: true, want: two(compiled)},
		{name: "dedup off keeps identical", acceptance: []string{full}, project: full, want: two(full)},
		{name: "internal space is different", acceptance: []string{"go test  ./..."}, project: full, dedup: true, want: []string{"go test  ./...", full}},
		{name: "non-test kept", acceptance: []string{"true"}, project: "true", dedup: true, want: two("true")},
		{name: "blank acceptance still runs project", acceptance: []string{"", " "}, project: full, dedup: true, want: []string{full}},
		{name: "quoted run pattern can match", acceptance: []string{`go test -run "TestFoo" .`}, project: `go test -run "TestFoo" .`, dedup: true, want: []string{`go test -run "TestFoo" .`}},
		{name: "unmatched quote kept", acceptance: []string{`go test -run "TestFoo .`}, project: `go test -run "TestFoo .`, dedup: true, want: two(`go test -run "TestFoo .`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := effectiveMergeChecks(tt.acceptance, tt.project, tt.dedup)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("effectiveMergeChecks() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestRunChecksStopsAfterFirstFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command is POSIX")
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "ran")
	first := "printf first > '" + logPath + "'; exit 1"
	second := "printf second >> '" + logPath + "'"
	out, failed := runChecks(context.Background(), dir, []string{first, " "}, second, "")
	if !failed {
		t.Fatalf("expected failure:\n%s", out)
	}
	if !strings.Contains(out, "$ "+first) || strings.Contains(out, "$ "+second) {
		t.Fatalf("continued after failure:\n%s", out)
	}
	body, err := os.ReadFile(logPath)
	if err != nil || string(body) != "first" {
		t.Fatalf("log %q, error %v", body, err)
	}
}

func TestRunMergeChecksDedupExecutesSimpleGoTestOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("go test stub is a POSIX script")
	}
	logPath := filepath.Join(t.TempDir(), "go-calls")
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logPath + "'\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd := "go test ./..."
	assertGoLog := func(want int) {
		t.Helper()
		body, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		calls := splitLines(string(body))
		if len(calls) != want {
			t.Fatalf("go calls %d, want %d: %q", len(calls), want, calls)
		}
		for _, call := range calls {
			if call != "test ./..." {
				t.Fatalf("argv %q", call)
			}
		}
	}
	out, failed := runMergeChecks(context.Background(), t.TempDir(), []string{cmd}, cmd, "", true)
	if failed {
		t.Fatalf("dedup run failed:\n%s", out)
	}
	assertGoLog(1)
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	out, failed = runMergeChecks(context.Background(), t.TempDir(), []string{cmd}, cmd, "", false)
	if failed {
		t.Fatalf("historical run failed:\n%s", out)
	}
	assertGoLog(2)
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	out, failed = runMergeChecks(context.Background(), t.TempDir(), []string{cmd, cmd}, cmd, "", true)
	if failed {
		t.Fatalf("author duplicates failed:\n%s", out)
	}
	assertGoLog(2)
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	counted := "go test ./... -count=1"
	out, failed = runMergeChecks(context.Background(), t.TempDir(), []string{counted}, counted, "", true)
	if failed {
		t.Fatalf("counted run failed:\n%s", out)
	}
	body, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	calls := splitLines(string(body))
	if len(calls) != 2 || calls[0] != "test ./... -count=1" {
		t.Fatalf("counted calls %q", calls)
	}
}

func TestDedupMergeRunsMatchingTestOnce(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(`{"deduplicate_appended_test":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	goLog := installOfflineGo(t)
	project := seedProject(t, db, repo, "p", offlineGoTest)
	obj := seedObjective(t, db, repo, project, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "changed\n")
	card.Card.Acceptance = []string{"  " + offlineGoTest + "  "}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	before, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 1)
	got, err := db.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardMerged {
		t.Fatalf("merged %+v %v", got, err)
	}
	if len(got.Acceptance) != 1 || got.Acceptance[0] != "  "+offlineGoTest+"  " {
		t.Fatalf("stored acceptance changed: %#v", got.Acceptance)
	}
	after, err := gitRev(repo, "main")
	if err != nil || after == before {
		t.Fatalf("merge did not advance %s -> %s (%v)", before, after, err)
	}
	if _, err := db.GetCard(ctx, "rp-"+card.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("repair created after a single passing check: %v", err)
	}
}

func TestOldConfigMergeStillAppendsProjectTest(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(`{"loop":{"rework_limit":2}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	goLog := installOfflineGo(t)
	project := seedProject(t, db, repo, "p", offlineGoTest)
	obj := seedObjective(t, db, repo, project, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "changed\n")
	card.Card.Acceptance = []string{offlineGoTest}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 2)
	repair, err := db.GetCard(ctx, "rp-"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if repair.Kind != model.KindRepair || len(repair.Acceptance) != 1 || repair.Acceptance[0] != offlineGoTest {
		t.Fatalf("repair did not inherit acceptance: %+v", repair)
	}
}

func TestDedupKeepsAuthorDuplicatesOnRepair(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(`{"deduplicate_appended_test":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	goLog := installOfflineGo(t)
	project := seedProject(t, db, repo, "p", offlineGoTest)
	obj := seedObjective(t, db, repo, project, "o", "main")
	card := commitCard(t, db, repo, obj, "main", "c1", "a.txt", "changed\n")
	card.Card.Acceptance = []string{offlineGoTest, offlineGoTest}
	if err := db.UpdateCard(ctx, &card.Card); err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, card.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 2)
	repair, err := db.GetCard(ctx, "rp-"+card.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(repair.Acceptance) != 2 || repair.Acceptance[0] != offlineGoTest || repair.Acceptance[1] != offlineGoTest {
		t.Fatalf("author duplicates dropped on repair: %#v", repair.Acceptance)
	}
}
