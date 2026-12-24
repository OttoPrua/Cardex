package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR5BalanceQueryPlanAndMerge(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "cardex.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := t.Context()
	// Verify schema version stays at 20.
	var ver int
	if err := db.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != 20 {
		t.Fatalf("schema version changed: got %d, want 20", ver)
	}

	proj := model.Project{ID: "p1", RepoPath: home}
	if err := db.CreateProject(ctx, &proj); err != nil {
		t.Fatal(err)
	}
	obj := model.Objective{ID: "o1", Project: proj.ID, Title: "o1", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c1", Objective: obj.ID, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC)
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "open-1", Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"}, StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "recent-1", Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: now.Add(-5 * time.Minute), EndedAt: now.Add(-2 * time.Minute), Outcome: model.OutcomePassed,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{
		ID: "old-1", Card: card.ID, Route: model.Route{Channel: "alpha", Model: "workhorse"},
		StartedAt: now.Add(-2 * time.Hour), EndedAt: now.Add(-time.Hour), Outcome: model.OutcomePassed,
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := db.ListBalanceAttempts(ctx, now.Add(-10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]BalanceAttemptRow{}
	for _, row := range rows {
		got[row.AttemptID] = row
	}
	if len(got) != 2 {
		t.Fatalf("want open-1 and recent-1, got %+v", rows)
	}
	if _, ok := got["open-1"]; !ok {
		t.Fatalf("missing open-1: %+v", rows)
	}
	if _, ok := got["recent-1"]; !ok {
		t.Fatalf("missing recent-1: %+v", rows)
	}
	if !got["open-1"].CardFound || got["open-1"].Kind != model.KindDev || got["open-1"].Tier != model.TierT2 {
		t.Fatalf("unexpected card join fields: %+v", got["open-1"])
	}

	// Verify EXPLAIN QUERY PLAN uses both v20 partial indexes.
	for _, tc := range []struct {
		name  string
		query string
		args  []any
		index string
	}{
		{
			name:  "open",
			query: `EXPLAIN QUERY PLAN SELECT a.id FROM attempts AS a LEFT JOIN cards AS c ON c.id = a.card_id LEFT JOIN single_shot_spikes AS ss ON ss.card_id = a.card_id WHERE a.outcome = '' AND a.exited = 0 AND a.ended_at = ''`,
			index: "attempts_open_v20",
		},
		{
			name:  "ended",
			query: `EXPLAIN QUERY PLAN SELECT a.id FROM attempts AS a LEFT JOIN cards AS c ON c.id = a.card_id LEFT JOIN single_shot_spikes AS ss ON ss.card_id = a.card_id WHERE a.ended_at <> '' AND rtrim(a.ended_at, 'Z') >= ?`,
			args:  []any{strings.TrimSuffix(formatTime(now.Add(-10*time.Minute)), "Z")},
			index: "attempts_ended_v20",
		},
	} {
		qrows, err := db.db.QueryContext(ctx, tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s explain: %v", tc.name, err)
		}
		var details []string
		for qrows.Next() {
			var id, parent, notused int
			var detail string
			if err := qrows.Scan(&id, &parent, &notused, &detail); err != nil {
				_ = qrows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		_ = qrows.Close()
		joined := strings.Join(details, " | ")
		if !strings.Contains(joined, tc.index) {
			t.Fatalf("%s query plan did not use %s: %s", tc.name, tc.index, joined)
		}
		t.Logf("%s plan: %s", tc.name, fmt.Sprint(joined))
	}
}
