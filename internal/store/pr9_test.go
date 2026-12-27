package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func openPR9TestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cardex.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, path
}

func explainPlan(t *testing.T, db *Store, query string, args ...any) string {
	t.Helper()
	rows, err := db.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %q: %v", query, err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows plan: %v", err)
	}
	return strings.Join(lines, "\n")
}

func TestPR9IndexesAndExplainQueryPlan(t *testing.T) {
	db, _ := openPR9TestStore(t)

	if latestSchema != 20 {
		t.Fatalf("latestSchema = %d, want 20", latestSchema)
	}
	wantIndexes := []string{
		"attempts_open_v20",
		"attempts_ended_v20",
		"attempts_harvest_v20",
		"attempts_live_host_v20",
		"attempts_branch_v20",
		"cards_objective_status_v20",
		"events_type_entity_v20",
	}
	for _, name := range wantIndexes {
		var count int
		if err := db.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&count); err != nil {
			t.Fatalf("query index %s: %v", name, err)
		}
		if count != 1 {
			t.Fatalf("missing index %s", name)
		}
	}

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "harvest",
			query:     attemptSelect + ` WHERE outcome = '' AND (ended_at <> '' OR exited <> 0) ORDER BY ended_at, id`,
			wantIndex: "attempts_harvest_v20",
		},
		{
			name:      "live_host",
			query:     attemptSelect + ` WHERE pid > 0 AND exited = 0 AND ended_at = '' ORDER BY pid, id`,
			wantIndex: "attempts_live_host_v20",
		},
		{
			name:      "branch",
			query:     attemptSelect + ` WHERE branch = ? OR branch = ? ORDER BY id`,
			args:      []any{"b1", "refs/heads/b1"},
			wantIndex: "attempts_branch_v20",
		},
		{
			name:      "cards_objective",
			query:     `SELECT id, title, status FROM cards WHERE objective_id = ? AND status = ? ORDER BY id`,
			args:      []any{"obj1", "ready"},
			wantIndex: "cards_objective_status_v20",
		},
		{
			name:      "ready_channels",
			query:     readyChannelsQuery,
			wantIndex: "COVERING INDEX cards_objective_status_v20",
		},
		{
			name:      "events_type_entity",
			query:     `SELECT entity, data FROM events WHERE event_type = ? AND entity IN ('card:c1','card:c2')` + eventTimeOrder,
			args:      []any{eventManualPin},
			wantIndex: "events_type_entity_v20",
		},
		{
			name:      "routing_usage",
			query:     `SELECT id FROM attempts WHERE ended_at <> '' AND rtrim(ended_at, 'Z') >= ? ORDER BY rtrim(ended_at, 'Z'), id`,
			args:      []any{"2026-01-01T00:00:00"},
			wantIndex: "attempts_ended_v20",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(t, db, tc.query, tc.args...)
			if !strings.Contains(plan, tc.wantIndex) {
				t.Fatalf("query plan for %s did not use %s:\n%s", tc.name, tc.wantIndex, plan)
			}
		})
	}
}

func TestListCardsObjectiveIndexV20(t *testing.T) {
	const index = "idx_cards_obj_created_id_v20"
	ctx := t.Context()
	db := openDB(t)
	if latestSchema != 20 {
		t.Fatalf("latestSchema = %d, want 20", latestSchema)
	}
	for _, id := range []string{"b", "a"} {
		card := model.Card{ID: id, Objective: "obj", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate an existing v20 home. Only a writable open may install the index.
	if _, err := db.db.ExecContext(ctx, "DROP INDEX "+index); err != nil {
		t.Fatal(err)
	}
	checkReadOnly := func(reader *Store) {
		cards, err := reader.ListCards(ctx, "obj")
		if err != nil || len(cards) != 2 || cards[0].ID != "a" || cards[1].ID != "b" {
			t.Fatalf("read-only ListCards = %v, err = %v", cards, err)
		}
		var count int
		if err := reader.db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name=?", index).Scan(&count); err != nil || count != 0 {
			t.Fatalf("read-only index count = %d, err = %v", count, err)
		}
	}
	if err := Inspect(db.path, checkReadOnly); err != nil {
		t.Fatal(err)
	}
	backup, err := OpenForBackup(db.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backup.Close() })
	checkReadOnly(backup)

	reopened := openAt(t, db.path)
	if version, err := reopened.SchemaVersion(ctx); err != nil || version != 20 {
		t.Fatalf("schema version = %d, err = %v", version, err)
	}
	// Explain the actual projection and ordering, before the batched claim and pin queries.
	counter := &countingExecer{execer: reopened.db}
	if _, err := reopened.ListCards(context.WithValue(ctx, txKey{}, counter), "obj"); err != nil {
		t.Fatal(err)
	}
	plan := explainPlan(t, reopened, counter.firstQuery, counter.firstArgs...)
	if !strings.Contains(plan, index) || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("ListCards plan:\n%s", plan)
	}
}

func TestPR9VerifyAttemptBudgetSchema(t *testing.T) {
	drops := []struct {
		name string
		sql  string
		want string
	}{
		{"missing_policies", `DROP TABLE strict_attempt_policies`, "strict_attempt_policies"},
		{"missing_reservations", `DROP TABLE strict_attempt_reservations`, "strict_attempt_reservations"},
		{"missing_trigger", `DROP TRIGGER require_strict_attempt_reservation`, "require_strict_attempt_reservation"},
	}
	for _, tc := range drops {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cardex.db")
			db, err := Open(path)
			if err != nil {
				t.Fatalf("Open initial: %v", err)
			}
			if _, err := db.db.Exec(tc.sql); err != nil {
				_ = db.Close()
				t.Fatalf("drop: %v", err)
			}
			_ = db.Close()

			_, err = Open(path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Open after %s = %v, want error containing %q", tc.name, err, tc.want)
			}
		})
	}
}

func TestPR9Projections(t *testing.T) {
	ctx := context.Background()
	db, _ := openPR9TestStore(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	p := &model.Project{ID: "p1", RepoPath: "/tmp/p1"}
	if err := db.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	o1 := &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	o2 := &model.Objective{ID: "o2", Project: "p1", Title: "O2", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateObjective(ctx, o1); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, o2); err != nil {
		t.Fatal(err)
	}
	c1 := &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "C1", Status: model.CardRunning}
	c2 := &model.Card{ID: "c2", Objective: "o2", Kind: model.KindDev, Title: "C2", Status: model.CardDone}
	if err := db.CreateCard(ctx, c1); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, c2); err != nil {
		t.Fatal(err)
	}

	exit0 := 0
	attempts := []*model.Attempt{
		{ID: "a_open_nopid", Card: "c1", Index: 1, Route: model.Route{Channel: "ch1"}, Branch: "feat/x", StartedAt: now.Add(-10 * time.Minute)},
		{ID: "a_live_host", Card: "c1", Index: 2, Route: model.Route{Channel: "ch1"}, Branch: "refs/heads/feat/x", PID: 12345, StartedAt: now.Add(-5 * time.Minute)},
		{ID: "a_harvest", Card: "c1", Index: 3, Route: model.Route{Channel: "ch1"}, Branch: "feat/y", StartedAt: now.Add(-30 * time.Minute), EndedAt: now.Add(-20 * time.Minute), Exit: &exit0},
		{ID: "a_old_done", Card: "c2", Index: 1, Route: model.Route{Channel: "ch2"}, Branch: "feat/z", StartedAt: now.Add(-48 * time.Hour), EndedAt: now.Add(-47 * time.Hour), Exit: &exit0, Outcome: model.OutcomePassed},
	}
	for _, a := range attempts {
		if err := db.CreateAttempt(ctx, a); err != nil {
			t.Fatal(err)
		}
	}

	live, err := db.ListLiveHostAttempts(ctx)
	if err != nil || len(live) != 1 || live[0].ID != "a_live_host" {
		t.Fatalf("ListLiveHostAttempts = %+v, err=%v", live, err)
	}
	harv, err := db.ListHarvestableAttempts(ctx)
	if err != nil || len(harv) != 1 || harv[0].ID != "a_harvest" {
		t.Fatalf("ListHarvestableAttempts = %+v, err=%v", harv, err)
	}
	open, err := db.ListOpenAttempts(ctx)
	if err != nil || len(open) != 2 || open[0].ID != "a_live_host" || open[1].ID != "a_open_nopid" {
		t.Fatalf("ListOpenAttempts = %+v, err=%v", open, err)
	}
	byObj, err := db.ListAttemptsForObjective(ctx, "o1")
	if err != nil || len(byObj) != 3 {
		t.Fatalf("ListAttemptsForObjective = %+v, err=%v", byObj, err)
	}
	byBranch, err := db.ListAttemptsForBranch(ctx, "feat/x")
	if err != nil || len(byBranch) != 2 {
		t.Fatalf("ListAttemptsForBranch = %+v, err=%v", byBranch, err)
	}
	usage, err := db.ListRoutingUsage(ctx, now.Add(-1*time.Hour))
	if err != nil || len(usage) != 1 || usage[0].ID != "a_harvest" {
		t.Fatalf("ListRoutingUsage = %+v, err=%v", usage, err)
	}
}

func TestPR9BatchedClaimsAndManualPins(t *testing.T) {
	ctx := context.Background()
	db, _ := openPR9TestStore(t)

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: "/tmp/p1"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	const n = 450
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%04d", i)
		ids = append(ids, id)
		c := &model.Card{ID: id, Objective: "o1", Kind: model.KindDev, Title: "Card " + id, Status: model.CardReady}
		if i%2 == 0 {
			c.Claims = []model.Claim{{Path: "pkg/" + id + ".go", Symbol: "F"}}
		}
		if err := db.CreateCard(ctx, c); err != nil {
			t.Fatal(err)
		}
		if i == 10 || i == 420 {
			c.ManualChannel = "ch-manual"
			c.ManualModel = "m-manual"
			if err := db.SetManualPin(ctx, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Extra manual_pin event for a non-existent card should be ignored cleanly.
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:ghost", Type: eventManualPin, Data: []byte(`{"channel":"x","model":"y"}`)}); err != nil {
		t.Fatal(err)
	}

	cards, err := db.ListCards(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != n {
		t.Fatalf("len(cards) = %d, want %d", len(cards), n)
	}
	if len(cards[0].Claims) != 1 || cards[0].Claims[0].Path != "pkg/c0000.go" {
		t.Fatalf("card 0 claims = %+v", cards[0].Claims)
	}
	if cards[1].Claims == nil || len(cards[1].Claims) != 0 {
		t.Fatalf("card 1 claims should be empty non-nil slice, got %#v", cards[1].Claims)
	}
	if cards[10].ManualChannel != "ch-manual" || cards[420].ManualChannel != "ch-manual" {
		t.Fatalf("manual pins missing: c10=%q c420=%q", cards[10].ManualChannel, cards[420].ManualChannel)
	}

	scopes, err := db.ListQuestionCardScopes(ctx, append(ids, "c0010", ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(scopes) != n || scopes["c0010"].Title != "Card c0010" {
		t.Fatalf("ListQuestionCardScopes len=%d c0010=%+v", len(scopes), scopes["c0010"])
	}
}

func BenchmarkPR9ListCardsClaims(b *testing.B) {
	ctx := context.Background()
	path := filepath.Join(b.TempDir(), "bench.db")
	db, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: "/tmp/p1"}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "hist", Project: "p1", Title: "Hist", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveDone}); err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	tx, err := db.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		b.Fatal(err)
	}
	const insertCardSQL = `INSERT INTO cards(id, objective_id, node_id, kind, title, body, tier, requires, deps, acceptance, base, status, wait_reason, rework_count, legacy, channel, model, rework_note, author_family, soft_tokens, hard_tokens, changed_at)
		VALUES (?, ?, '', 'dev', ?, '', '', '[]', '[]', '[]', '', ?, '', 0, '{}', '', '', '', '', 0, 0, ?)`
	for i := 0; i < 50; i++ {
		id := fmt.Sprintf("act_%03d", i)
		if _, err := tx.Exec(insertCardSQL, id, "o1", "Active "+id, "ready", formatTime(now)); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO claims(id, card_id, path, symbol) VALUES (?,?,?,?)`,
			"cl_"+id, id, "internal/"+id+".go", "Run"); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 10000; i++ {
		cid := fmt.Sprintf("hcard_%05d", i)
		if _, err := tx.Exec(insertCardSQL, cid, "hist", "Hist "+cid, "done", formatTime(now.Add(-24*time.Hour))); err != nil {
			b.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO events(id, entity, event_type, ts, data) VALUES (?,?,?,?,?)`,
			fmt.Sprintf("ev_mp_%05d", i), "card:"+cid, eventManualPin, formatTime(now.Add(-24*time.Hour)), `{"channel":"old","model":"old"}`); err != nil {
			b.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cards, err := db.ListCards(ctx, "o1")
		if err != nil || len(cards) != 50 {
			b.Fatalf("ListCards = %d, err=%v", len(cards), err)
		}
	}
}
