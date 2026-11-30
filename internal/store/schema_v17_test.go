package store

import (
	"strings"
	"testing"
)

var singleShotObjects = []string{
	"DROP TRIGGER single_shot_attempt_fence",
	"DROP TRIGGER single_shot_host_fence",
	"DROP TRIGGER single_shot_attempt_identity",
	"DROP TRIGGER single_shot_attempt_keep",
	"DROP TRIGGER single_shot_card_definition",
	"DROP TRIGGER single_shot_card_keep",
	"DROP TRIGGER single_shot_card_status",
	"DROP TRIGGER single_shot_pass_fence",
	"DROP TRIGGER single_shot_terminal_fence",
	"DROP TABLE single_shot_spikes",
}

var attemptBudgetObjects = []string{
	"DROP TRIGGER require_strict_attempt_reservation",
	"DROP TABLE strict_attempt_policies",
	"DROP TABLE strict_attempt_reservations",
}

func rewindSchema(t *testing.T, db *Store, stmts ...string) {
	t.Helper()
	for _, stmt := range stmts {
		if _, err := db.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func schemaObject(t *testing.T, db *Store, kind, name string) bool {
	t.Helper()
	var ok bool
	if err := db.db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type=? AND name=?)`, kind, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func assertV17(t *testing.T, db *Store) {
	t.Helper()
	if v, err := db.SchemaVersion(t.Context()); err != nil || v != attemptBudgetSchema {
		t.Fatalf("schema = %d %v, want %d", v, err, attemptBudgetSchema)
	}
	for _, o := range [][2]string{
		{"table", "single_shot_spikes"}, {"trigger", "single_shot_pass_fence"},
		{"table", "strict_attempt_policies"}, {"table", "strict_attempt_reservations"},
		{"trigger", "require_strict_attempt_reservation"},
	} {
		if !schemaObject(t, db, o[0], o[1]) {
			t.Fatalf("missing %s %s", o[0], o[1])
		}
	}
}

func TestSchemaV15UpgradesThroughSingleShotThenBudget(t *testing.T) {
	db := openDB(t)
	path := db.path
	rewindSchema(t, db, append(append(append([]string{}, attemptBudgetObjects...), singleShotObjects...),
		"DELETE FROM schema_migrations WHERE version>=16")...)
	if v, err := db.SchemaVersion(t.Context()); err != nil || v != 15 {
		t.Fatalf("fixture schema = %d %v, want 15", v, err)
	}
	_ = db.Close()
	db = openAt(t, path)
	assertV17(t, db)
	for _, v := range []int{16, 17} {
		var n int
		if err := db.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM schema_migrations WHERE version=?`, v).Scan(&n); err != nil || n != 1 {
			t.Fatalf("migration %d receipts = %d %v", v, n, err)
		}
	}
}

func TestSchemaSingleShotV16UpgradesToBudgetV17(t *testing.T) {
	db := openDB(t)
	path := db.path
	var v16 string
	if err := db.db.QueryRowContext(t.Context(), `SELECT applied_at FROM schema_migrations WHERE version=16`).Scan(&v16); err != nil {
		t.Fatal(err)
	}
	rewindSchema(t, db, append(append([]string{}, attemptBudgetObjects...),
		"DELETE FROM schema_migrations WHERE version>=17")...)
	_ = db.Close()
	db = openAt(t, path)
	assertV17(t, db)
	var got string
	if err := db.db.QueryRowContext(t.Context(), `SELECT applied_at FROM schema_migrations WHERE version=16`).Scan(&got); err != nil || got != v16 {
		t.Fatalf("v16 receipt changed: %q -> %q %v", v16, got, err)
	}
}

// A home that ran the unreleased budget checkpoint recorded budget as v16.
// It must not be treated as having the single-shot fences.
func TestSchemaBudgetCheckpointV16FailsClosed(t *testing.T) {
	db := openDB(t)
	path := db.path
	rewindSchema(t, db, append(append([]string{}, singleShotObjects...),
		"DELETE FROM schema_migrations WHERE version>=17")...)
	_ = db.Close()
	got, err := Open(path)
	if got != nil {
		_ = got.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "no valid single-shot spike storage fence") {
		t.Fatalf("budget-numbered v16 home opened: %v", err)
	}
}
