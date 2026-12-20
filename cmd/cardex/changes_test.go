package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestChangesIncrementalEmptyPendingAndReadOnly(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o-live", "--project", "p1", "--title", "live")
	mustHome(t, home, "objective", "add", "--id", "o-held", "--project", "p1", "--title", "held")
	mustHome(t, home, "objective", "pause", "o-held")
	mustHome(t, home, "card", "add", "--id", "c-quiet", "--objective", "o-live", "--title", "quiet", "--kind", "dev", "--body", "BODY MUST STAY PRIVATE")
	mustHome(t, home, "card", "add", "--id", "c-move", "--objective", "o-live", "--title", "move", "--kind", "dev", "--body", "BODY MUST STAY PRIVATE")
	mustHome(t, home, "card", "add", "--id", "c-paused", "--objective", "o-live", "--title", "paused", "--kind", "dev")
	mustHome(t, home, "card", "pause", "c-paused")
	mustHome(t, home, "card", "add", "--id", "c-held", "--objective", "o-held", "--title", "held card", "--kind", "dev")

	before := snapshotHome(t, home)
	code, firstJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes"})
	if code != 0 || stderr != "" {
		t.Fatalf("first poll: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	var first changesView
	if err := json.Unmarshal([]byte(firstJSON), &first); err != nil {
		t.Fatal(err)
	}
	if first.Cursor == "" || first.Counts.Cards < 2 {
		t.Fatalf("first snapshot %+v", first)
	}
	if strings.Contains(firstJSON, "BODY MUST STAY PRIVATE") {
		t.Fatal("changes printed a card body")
	}
	if changeIDs(first.StatusChanges, "c-paused") || changeIDs(first.StatusChanges, "c-held") {
		t.Fatalf("paused cards leaked into default snapshot: %+v", first.StatusChanges)
	}
	if first.Counts.PausedObjectives != 1 || first.Counts.PausedCards != 1 {
		t.Fatalf("paused counts %+v", first.Counts)
	}

	cutoff := first.Cursor
	time.Sleep(2 * time.Millisecond)
	mustHome(t, home, "card", "add", "--id", "c-fail", "--objective", "o-live", "--title", "fail", "--kind", "dev", "--status", "failed")
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		card, err := db.GetCard(ctx, "c-fail")
		if err != nil {
			t.Fatal(err)
		}
		card.WaitReason = "boom"
		if err := db.UpdateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateQuestion(ctx, &model.Question{
			ID: "q-new", Objective: "o-live", Scope: "c-fail", ScopeKind: "card", Kind: model.QuestionCustom, Text: "choose next", Options: []string{"retry", "stop"},
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "question:q-new", Type: "opened", TS: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateQuestion(ctx, &model.Question{
			ID: "q-held", Objective: "o-held", Kind: model.QuestionBudget, Text: "paused budget",
		}); err != nil {
			t.Fatal(err)
		}
	})

	before = snapshotHome(t, home)
	code, deltaJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--cursor", cutoff})
	if code != 0 || stderr != "" {
		t.Fatalf("cursor poll: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	var delta changesView
	if err := json.Unmarshal([]byte(deltaJSON), &delta); err != nil {
		t.Fatal(err)
	}
	if !changeIDs(delta.StatusChanges, "c-fail") || changeIDs(delta.StatusChanges, "c-quiet") {
		t.Fatalf("incremental status %+v", delta.StatusChanges)
	}
	if len(delta.Blockers) != 1 || delta.Blockers[0].ID != "c-fail" {
		t.Fatalf("new blockers %+v", delta.Blockers)
	}
	if len(delta.PendingDecisions) != 1 || delta.PendingDecisions[0].ID != "q-new" || delta.PendingDecisions[0].Text != "choose next" {
		t.Fatalf("pending %+v", delta.PendingDecisions)
	}
	if strings.Contains(deltaJSON, `"options"`) || strings.Contains(deltaJSON, "BODY MUST STAY PRIVATE") {
		t.Fatalf("incremental json leaked details: %s", deltaJSON)
	}

	later := delta.Cursor
	time.Sleep(2 * time.Millisecond)
	code, emptyJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--since", later})
	if code != 0 || stderr != "" {
		t.Fatalf("empty poll: %d %s", code, stderr)
	}
	var empty changesView
	if err := json.Unmarshal([]byte(emptyJSON), &empty); err != nil {
		t.Fatal(err)
	}
	if empty.Counts.StatusChanges != 0 || empty.Counts.Blockers != 0 || empty.Counts.PendingDecisions != 0 {
		t.Fatalf("expected empty changes %+v", empty)
	}
	if empty.Counts.PendingTotal < 1 || empty.Counts.BlockersTotal < 1 {
		t.Fatalf("empty poll dropped current totals %+v", empty.Counts)
	}
	text := mustHome(t, home, "changes", "--cursor", later)
	if !strings.Contains(text, "no changes\n") {
		t.Fatalf("empty text %q", text)
	}

	code, pausedJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--include-paused"})
	if code != 0 || stderr != "" {
		t.Fatalf("include paused: %d %s", code, stderr)
	}
	var paused changesView
	if err := json.Unmarshal([]byte(pausedJSON), &paused); err != nil {
		t.Fatal(err)
	}
	if !changeIDs(paused.StatusChanges, "c-paused") || !changeIDs(paused.StatusChanges, "c-held") {
		t.Fatalf("include paused missed cards %+v", paused.StatusChanges)
	}
	foundHeld := false
	for _, item := range paused.PendingDecisions {
		if item.ID == "q-held" {
			foundHeld = true
		}
	}
	if !foundHeld {
		t.Fatalf("include paused missed pending %+v", paused.PendingDecisions)
	}

	fullCards := mustHome(t, home, "--json", "card", "list")
	fullQuestions := mustHome(t, home, "--json", "question", "list")
	if len(deltaJSON) >= len(fullCards)+len(fullQuestions) {
		t.Fatalf("incremental json %d bytes was not smaller than full dumps %d", len(deltaJSON), len(fullCards)+len(fullQuestions))
	}
	t.Logf("output size: changes --json %d bytes; card list --json + question list --json %d bytes", len(deltaJSON), len(fullCards)+len(fullQuestions))
}

func TestChangesQuestionTimesUseEventsAndDeliveries(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	payload := strings.Repeat("E", 32*1024)
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		for _, q := range []model.Question{
			{ID: "q-old", Objective: "o1", Kind: model.QuestionCustom, Text: "old pending"},
			{ID: "q-event", Objective: "o1", Kind: model.QuestionCustom, Text: "event pending"},
			{ID: "q-delivery", Objective: "o1", Kind: model.QuestionCustom, Text: "delivery pending", Deliveries: []model.Delivery{{At: newer, Adapter: "file", Destination: "inbox"}}},
			{ID: "q-untimed", Objective: "o1", Kind: model.QuestionCustom, Text: "no clock"},
		} {
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 30; i++ {
			if err := db.AppendEvent(ctx, &model.Event{Entity: "card:noise", Type: "card_status", TS: newer, Data: []byte(`{"blob":"` + payload + `"}`)}); err != nil {
				t.Fatal(err)
			}
		}
		for _, ev := range []model.Event{
			{Entity: "question:q-old", Type: "opened", TS: old},
			{Entity: "question:q-event", Type: "opened", TS: newer},
		} {
			if err := db.AppendEvent(ctx, &ev); err != nil {
				t.Fatal(err)
			}
		}
	})

	started := time.Now()
	code, out, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--since", cutoff.Format(time.RFC3339)})
	elapsed := time.Since(started)
	if code != 0 || stderr != "" {
		t.Fatalf("changes: %d %s", code, stderr)
	}
	var view changesView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, item := range view.PendingDecisions {
		got[item.ID] = true
	}
	if got["q-old"] || !got["q-event"] || !got["q-delivery"] || !got["q-untimed"] {
		t.Fatalf("pending filter %+v", view.PendingDecisions)
	}
	t.Logf("changes --since with bulky unrelated events: %s, json %d bytes", elapsed, len(out))
}

func TestChangesRejectsWritesAndInvalidFlags(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-home")
	code, _, stderr := callCLI(t, []string{"--home", missing, "changes"})
	if code != 1 || !strings.Contains(stderr, "database does not exist") {
		t.Fatalf("missing db: %d %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("changes created a home: %v", err)
	}

	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"changes", "--since", "yesterday"}, "--since"},
		{[]string{"changes", "--cursor", "yesterday"}, "--cursor"},
		{[]string{"changes", "--since", time.Now().UTC().Format(time.RFC3339), "--cursor", time.Now().UTC().Format(time.RFC3339)}, "not both"},
		{[]string{"changes", "unexpected"}, "changes [--objective"},
	} {
		code, _, errb := callCLI(t, append([]string{"--home", home}, tc.args...))
		if code != 2 || !strings.Contains(errb, tc.want) {
			t.Fatalf("%v => %d %s", tc.args, code, errb)
		}
	}
	code, _, errb := callCLI(t, []string{"--home", home, "changes", "--objective", "missing"})
	if code != 1 || !strings.Contains(errb, `objective "missing" not found`) {
		t.Fatalf("missing objective: %d %s", code, errb)
	}

	beforeCards := mustHome(t, home, "--json", "card", "list")
	beforeQuestions := mustHome(t, home, "--json", "question", "list")
	beforeEvents := eventCount(t, home)
	mustHome(t, home, "changes", "--json")
	if mustHome(t, home, "--json", "card", "list") != beforeCards {
		t.Fatal("changes mutated cards")
	}
	if mustHome(t, home, "--json", "question", "list") != beforeQuestions {
		t.Fatal("changes mutated questions")
	}
	if eventCount(t, home) != beforeEvents {
		t.Fatal("changes mutated events")
	}
}

func changeIDs(rows []changesStatus, id string) bool {
	for _, row := range rows {
		if row.ID == id {
			return true
		}
	}
	return false
}

func eventCount(t *testing.T, home string) int {
	t.Helper()
	n := 0
	withDB(t, home, func(db *store.Store) {
		events, err := db.ListEvents(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		n = len(events)
	})
	return n
}
