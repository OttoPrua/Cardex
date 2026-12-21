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

func TestSchema18MigratesToSingleShotThenAttemptBudget(t *testing.T) {
	db := openDB(t)
	path := db.path
	rewindSchema(t, db, append(append(append([]string{}, attemptBudgetObjects...), singleShotObjects...),
		"DELETE FROM schema_migrations WHERE version>=19")...)
	if v, err := db.SchemaVersion(t.Context()); err != nil || v != designP1Schema {
		t.Fatalf("fixture schema = %d %v, want %d", v, err, designP1Schema)
	}
	_ = db.Close()
	db = openAt(t, path)
	if v, err := db.SchemaVersion(t.Context()); err != nil || v != latestSchema {
		t.Fatalf("schema = %d %v, want %d", v, err, latestSchema)
	}
	for _, v := range []int{17, 18, 19, 20} {
		var n int
		if err := db.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM schema_migrations WHERE version=?`, v).Scan(&n); err != nil || n != 1 {
			t.Fatalf("migration %d receipts = %d %v", v, n, err)
		}
	}
	var reserved int
	if err := db.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM schema_migrations WHERE version=?`, strongWorkflowPrototypeVersion).Scan(&reserved); err != nil || reserved != 0 {
		t.Fatalf("schema 16 was stamped: %d %v", reserved, err)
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

func TestSchemaSingleShotV19UpgradesToBudgetV20(t *testing.T) {
	db := openDB(t)
	path := db.path
	var v19 string
	if err := db.db.QueryRowContext(t.Context(), `SELECT applied_at FROM schema_migrations WHERE version=19`).Scan(&v19); err != nil {
		t.Fatal(err)
	}
	rewindSchema(t, db, append(append([]string{}, attemptBudgetObjects...),
		"DELETE FROM schema_migrations WHERE version>=20")...)
	_ = db.Close()
	db = openAt(t, path)
	if v, err := db.SchemaVersion(t.Context()); err != nil || v != attemptBudgetSchema {
		t.Fatalf("schema = %d %v, want %d", v, err, attemptBudgetSchema)
	}
	var got string
	if err := db.db.QueryRowContext(t.Context(), `SELECT applied_at FROM schema_migrations WHERE version=19`).Scan(&got); err != nil || got != v19 {
		t.Fatalf("v19 receipt changed: %q -> %q %v", v19, got, err)
	}
}

func TestSchemaMissingSingleShotFenceFailsClosed(t *testing.T) {
	db := openDB(t)
	path := db.path
	rewindSchema(t, db, singleShotObjects...)
	_ = db.Close()
	got, err := Open(path)
	if got != nil {
		_ = got.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "no valid single-shot spike storage fence") {
		t.Fatalf("damaged single-shot home opened: %v", err)
	}
}
