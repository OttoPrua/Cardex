package main

import (
	"context"
	"database/sql"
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
	// Age initial cards past the cursor overlap window so incremental polling
	// distinguishes pre-window quiet cards from newly changed cards.
	ageChangesTimestamps(t, home, time.Now().UTC().Add(-2*changesCursorOverlap))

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
	// Age recorded changes past the overlap window before verifying an empty
	// incremental poll against later.
	ageChangesTimestamps(t, home, time.Now().UTC().Add(-2*changesCursorOverlap))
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

func ageChangesTimestamps(t *testing.T, home string, at time.Time) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "cardex.db"))+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	ts := at.UTC().Format(time.RFC3339Nano)
	if _, err := raw.ExecContext(t.Context(), `UPDATE cards SET changed_at=?`, ts); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(t.Context(), `UPDATE events SET ts=?`, ts); err != nil {
		t.Fatal(err)
	}
}

func TestChangesLateCommitNotSkippedAcrossCursor(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	mustHome(t, home, "card", "add", "--id", "c-old", "--objective", "o1", "--title", "old", "--kind", "dev")
	ageChangesTimestamps(t, home, time.Now().UTC().Add(-2*changesCursorOverlap))

	// Connection 1 (writer): keep open in WAL mode and commit one prior event
	// so live -wal/-shm sidecars exist on disk while the uncommitted write
	// transaction is in flight (exercising SQLite WAL snapshot isolation).
	writer, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := writer.AppendEvent(t.Context(), &model.Event{
		Entity: "objective:o1",
		Type:   "wal_prime",
		TS:     time.Now().UTC().Add(-2 * changesCursorOverlap),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "cardex.db-wal")); err != nil {
		t.Fatalf("expected live WAL sidecar before concurrent poll: %v", err)
	}

	stamped := make(chan struct{})
	allowCommit := make(chan struct{})
	writeDone := make(chan error, 1)
	released := false
	waited := false
	var writeErr error
	releaseWriter := func() {
		if !released {
			released = true
			close(allowCommit)
		}
	}
	waitWriter := func() error {
		if !waited {
			waited = true
			writeErr = <-writeDone
		}
		return writeErr
	}
	t.Cleanup(func() {
		releaseWriter()
		_ = waitWriter()
	})

	go func() {
		writeDone <- writer.WithWriteTx(t.Context(), func(ctx context.Context) error {
			card := &model.Card{
				ID:         "c-late",
				Objective:  "o1",
				Kind:       model.KindDev,
				Title:      "late commit",
				Body:       "late commit body",
				Status:     model.CardFailed,
				WaitReason: "late boom",
			}
			if err := writer.CreateCard(ctx, card); err != nil {
				return err
			}
			if err := writer.CreateQuestion(ctx, &model.Question{
				ID:        "q-late",
				Objective: "o1",
				Scope:     "c-late",
				ScopeKind: "card",
				Kind:      model.QuestionCustom,
				Text:      "late decision",
				Options:   []string{"retry", "stop"},
			}); err != nil {
				return err
			}
			if err := writer.AppendEvent(ctx, &model.Event{
				Entity: "question:q-late",
				Type:   "opened",
				TS:     time.Now().UTC(),
			}); err != nil {
				return err
			}
			close(stamped)
			select {
			case <-allowCommit:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()

	select {
	case <-stamped:
	case err := <-writeDone:
		waited = true
		writeErr = err
		t.Fatalf("writer finished before stamping late records: %v", err)
	}
	// Ensure poll #1's pre-read wall-clock timestamp is strictly AFTER the
	// uncommitted row timestamps (without the overlap window, cursor_1 would
	// skip these rows once committed).
	time.Sleep(25 * time.Millisecond)

	poll1Start := time.Now().UTC()
	code, poll1JSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes"})
	if code != 0 || stderr != "" {
		t.Fatalf("poll #1: %d %s", code, stderr)
	}
	var poll1 changesView
	if err := json.Unmarshal([]byte(poll1JSON), &poll1); err != nil {
		t.Fatal(err)
	}
	if poll1.Cursor == "" {
		t.Fatal("poll #1 returned empty cursor")
	}
	if changeIDs(poll1.StatusChanges, "c-late") {
		t.Fatalf("poll #1 saw uncommitted card: %+v", poll1.StatusChanges)
	}
	for _, b := range poll1.Blockers {
		if b.ID == "c-late" {
			t.Fatalf("poll #1 saw uncommitted blocker: %+v", poll1.Blockers)
		}
	}
	for _, p := range poll1.PendingDecisions {
		if p.ID == "q-late" {
			t.Fatalf("poll #1 saw uncommitted question: %+v", poll1.PendingDecisions)
		}
	}
	cursor1, err := time.Parse(time.RFC3339Nano, poll1.Cursor)
	if err != nil {
		t.Fatalf("parse poll #1 cursor %q: %v", poll1.Cursor, err)
	}
	if !cursor1.Before(poll1Start) {
		t.Fatalf("expected poll #1 cursor %s to include overlap before %s", cursor1, poll1Start)
	}

	// Commit the late transaction AFTER poll #1 has returned cursor_1.
	releaseWriter()
	if err := waitWriter(); err != nil {
		t.Fatalf("late writer commit failed: %v", err)
	}

	// Poll #2 with cursor_1 must return the late-committed card, blocker, and
	// pending decision while still excluding the older pre-overlap card.
	code, poll2JSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--cursor", poll1.Cursor})
	if code != 0 || stderr != "" {
		t.Fatalf("poll #2: %d %s", code, stderr)
	}
	var poll2 changesView
	if err := json.Unmarshal([]byte(poll2JSON), &poll2); err != nil {
		t.Fatal(err)
	}
	if !changeIDs(poll2.StatusChanges, "c-late") {
		t.Fatalf("poll #2 missed late-committed card: %+v", poll2.StatusChanges)
	}
	if changeIDs(poll2.StatusChanges, "c-old") {
		t.Fatalf("poll #2 unexpectedly included aged card outside overlap: %+v", poll2.StatusChanges)
	}
	foundBlocker := false
	for _, b := range poll2.Blockers {
		if b.ID == "c-late" {
			foundBlocker = true
		}
	}
	if !foundBlocker {
		t.Fatalf("poll #2 missed late-committed blocker: %+v", poll2.Blockers)
	}
	foundPending := false
	for _, p := range poll2.PendingDecisions {
		if p.ID == "q-late" {
			foundPending = true
		}
	}
	if !foundPending {
		t.Fatalf("poll #2 missed late-committed pending decision: %+v", poll2.PendingDecisions)
	}
}

func TestChangesCursorOverlapClampingBoundaryAndHelp(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 10, 0, time.UTC)

	if got := changesCursor(base, nil); !got.Equal(base.Add(-changesCursorOverlap)) {
		t.Fatalf("nil cutoff cursor = %s, want %s", got, base.Add(-changesCursorOverlap))
	}

	oldCutoff := base.Add(-2 * changesCursorOverlap)
	if got := changesCursor(base, &oldCutoff); !got.Equal(base.Add(-changesCursorOverlap)) {
		t.Fatalf("past cutoff cursor = %s, want %s", got, base.Add(-changesCursorOverlap))
	}

	recentCutoff := base.Add(-time.Second)
	if got := changesCursor(base, &recentCutoff); !got.Equal(recentCutoff) {
		t.Fatalf("recent cutoff regressed: got %s, want %s", got, recentCutoff)
	}

	futureCutoff := base.Add(time.Hour)
	if got := changesCursor(base, &futureCutoff); !got.Equal(futureCutoff) {
		t.Fatalf("future cutoff regressed: got %s, want %s", got, futureCutoff)
	}

	tzCutoff := futureCutoff.In(time.FixedZone("UTC+8", 8*3600))
	if got := changesCursor(base, &tzCutoff); !got.Equal(futureCutoff) || got.Location() != time.UTC {
		t.Fatalf("non-UTC cutoff cursor = %s (%s), want UTC %s", got, got.Location(), futureCutoff)
	}

	if changedAfter(base.Add(-time.Nanosecond), base) {
		t.Fatal("expected timestamp before strict cutoff to be excluded")
	}
	if changedAfter(base, base) {
		t.Fatal("expected timestamp equal to strict cutoff to be excluded")
	}
	if !changedAfter(base.Add(time.Nanosecond), base) {
		t.Fatal("expected timestamp after strict cutoff to be included")
	}
	if !changedAfter(time.Time{}, base) {
		t.Fatal("expected untimed row to stay visible with strict cutoff")
	}
	if changedAtOrAfter(base.Add(-time.Nanosecond), base) {
		t.Fatal("expected timestamp before inclusive cutoff to be excluded")
	}
	if !changedAtOrAfter(base, base) {
		t.Fatal("expected timestamp equal to inclusive cutoff to be included")
	}
	if !changedAtOrAfter(base.Add(time.Nanosecond), base) {
		t.Fatal("expected timestamp after cutoff to be included")
	}
	if !changedAtOrAfter(time.Time{}, base) {
		t.Fatal("expected untimed row to stay visible")
	}

	// End-to-end check: --cursor includes an exact boundary while --since
	// excludes it, plus future clamping, overlap repetition, and help guidance.
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	mustHome(t, home, "card", "add", "--id", "c-edge", "--objective", "o1", "--title", "edge", "--kind", "dev", "--status", "failed")
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	card, err := db.GetCard(ctx, "c-edge")
	if err != nil {
		t.Fatal(err)
	}
	card.WaitReason = "edge boom"
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateQuestion(ctx, &model.Question{
		ID: "q-edge", Objective: "o1", Scope: "c-edge", ScopeKind: "card", Kind: model.QuestionCustom, Text: "edge decision",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "question:q-edge", Type: "opened", TS: base}); err != nil {
		t.Fatal(err)
	}
	ageChangesTimestamps(t, home, base)

	code, edgeJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--cursor", base.Format(time.RFC3339Nano)})
	if code != 0 || stderr != "" {
		t.Fatalf("exact cursor boundary poll: %d %s", code, stderr)
	}
	var edgeView changesView
	if err := json.Unmarshal([]byte(edgeJSON), &edgeView); err != nil {
		t.Fatal(err)
	}
	if !changeIDs(edgeView.StatusChanges, "c-edge") || len(edgeView.Blockers) != 1 || len(edgeView.PendingDecisions) != 1 {
		t.Fatalf("exact cursor boundary missed items: %+v", edgeView)
	}

	code, sinceJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--since", base.Format(time.RFC3339Nano)})
	if code != 0 || stderr != "" {
		t.Fatalf("exact since boundary poll: %d %s", code, stderr)
	}
	var sinceView changesView
	if err := json.Unmarshal([]byte(sinceJSON), &sinceView); err != nil {
		t.Fatal(err)
	}
	if len(sinceView.StatusChanges) != 0 || len(sinceView.Blockers) != 0 || len(sinceView.PendingDecisions) != 0 {
		t.Fatalf("exact since boundary should exclude all items: %+v", sinceView)
	}

	future := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	code, futureJSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--since", future.Format(time.RFC3339)})
	if code != 0 || stderr != "" {
		t.Fatalf("future cutoff poll: %d %s", code, stderr)
	}
	var futureView changesView
	if err := json.Unmarshal([]byte(futureJSON), &futureView); err != nil {
		t.Fatal(err)
	}
	gotFutureCursor, err := time.Parse(time.RFC3339Nano, futureView.Cursor)
	if err != nil {
		t.Fatalf("parse future cursor %q: %v", futureView.Cursor, err)
	}
	if !gotFutureCursor.Equal(future) {
		t.Fatalf("future cursor regressed: got %s, want %s", gotFutureCursor, future)
	}

	// Verify overlapping cursor repeats a recent change; status deduplication
	// uses both ID and changed_at so a later state remains observable.
	mustHome(t, home, "card", "add", "--id", "c-recent", "--objective", "o1", "--title", "recent", "--kind", "dev")
	code, recentPoll1JSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes"})
	if code != 0 || stderr != "" {
		t.Fatalf("recent poll #1: %d %s", code, stderr)
	}
	var recentPoll1 changesView
	if err := json.Unmarshal([]byte(recentPoll1JSON), &recentPoll1); err != nil {
		t.Fatal(err)
	}
	code, recentPoll2JSON, stderr := callCLI(t, []string{"--home", home, "--json", "changes", "--cursor", recentPoll1.Cursor})
	if code != 0 || stderr != "" {
		t.Fatalf("recent poll #2: %d %s", code, stderr)
	}
	var recentPoll2 changesView
	if err := json.Unmarshal([]byte(recentPoll2JSON), &recentPoll2); err != nil {
		t.Fatal(err)
	}
	if !changeIDs(recentPoll2.StatusChanges, "c-recent") {
		t.Fatalf("expected recent card to stay within overlap window: %+v", recentPoll2.StatusChanges)
	}

	code, helpOut, helpErr := callCLI(t, []string{"changes", "--help"})
	if code != 0 || helpErr != "" {
		t.Fatalf("changes --help: %d %s", code, helpErr)
	}
	if !strings.Contains(helpOut, "overlap") || !strings.Contains(helpOut, "deduplicate") ||
		!strings.Contains(helpOut, "id + changed_at") || !strings.Contains(helpOut, "strictly after") {
		t.Fatalf("changes --help should document boundaries and record deduplication:\n%s", helpOut)
	}
}
