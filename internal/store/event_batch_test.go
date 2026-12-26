package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

type countingExecer struct {
	execer
	queries    int
	firstQuery string
	firstArgs  []any
}

func (c *countingExecer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if c.queries == 0 {
		c.firstQuery, c.firstArgs = query, args
	}
	c.queries++
	return c.execer.QueryContext(ctx, query, args...)
}

func TestUnsentAttemptIDsBatchesAndUsesLatestFinish(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	db := openDB(t)
	counter := &countingExecer{execer: db.db}
	ctx := context.WithValue(t.Context(), txKey{}, counter)

	empty, err := db.UnsentAttemptIDs(ctx, nil)
	if err != nil || empty == nil || len(empty) != 0 || counter.queries != 0 {
		t.Fatalf("empty=%v queries=%d err=%v", empty, counter.queries, err)
	}

	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	finishes := []struct {
		id      string
		at      time.Time
		payload string
	}{
		{id: "unsent", at: base, payload: `{"started":false}`},
		{id: "sent", at: base, payload: `{"started":true}`},
		{id: "became-sent", at: base, payload: `{"started":false}`},
		{id: "became-sent", at: base.Add(time.Second), payload: `{"started":true}`},
		{id: "became-unsent", at: base, payload: `{"started":true}`},
		{id: "became-unsent", at: base.Add(time.Second), payload: `{"started":false}`},
		{id: "ambiguous", at: base, payload: `{"started":false}`},
		{id: "ambiguous", at: base.Add(time.Second), payload: `{`},
	}
	for i, finish := range finishes {
		event := model.Event{
			ID:     fmt.Sprintf("finish-%02d", i),
			Entity: "attempt:" + finish.id,
			Type:   "host_finish",
			TS:     finish.at,
			Data:   []byte(finish.payload),
		}
		if err := db.AppendEvent(t.Context(), &event); err != nil {
			t.Fatal(err)
		}
	}
	other := model.Event{ID: "other", Entity: "attempt:unsent", Type: "host_note", TS: base.Add(2 * time.Second), Data: []byte(`{"started":true}`)}
	if err := db.AppendEvent(t.Context(), &other); err != nil {
		t.Fatal(err)
	}

	ids := []string{"unsent", "sent", "missing", "became-sent", "became-unsent", "ambiguous", "unsent", ""}
	got, err := db.UnsentAttemptIDs(ctx, ids)
	want := map[string]bool{"unsent": true, "became-unsent": true}
	if err != nil || !reflect.DeepEqual(got, want) || counter.queries != 1 {
		t.Fatalf("got=%v want=%v queries=%d err=%v", got, want, counter.queries, err)
	}

	large := make([]string, 0, 2*unsentAttemptIDChunkSize+1)
	for i := 0; i < 2*unsentAttemptIDChunkSize+1; i++ {
		large = append(large, fmt.Sprintf("large-%04d", i))
	}
	large[0] = "unsent"
	counter.queries = 0
	got, err = db.UnsentAttemptIDs(ctx, large)
	if err != nil || !got["unsent"] || counter.queries != 3 {
		t.Fatalf("large got=%v queries=%d err=%v", got, counter.queries, err)
	}
}

func TestQuotaActiveRecentBlocksAndIndex(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	db := openDB(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	since := now.Add(-7 * 24 * time.Hour)
	events := []model.Event{
		{ID: "old-expired", Entity: "channel:old-expired", Type: "quota_block", TS: now.Add(-30 * 24 * time.Hour), Data: []byte(`{"channel":"old-expired","reset":"2026-11-26T12:00:00Z"}`)},
		{ID: "old-active", Entity: "channel:old-active", Type: "quota_block", TS: now.Add(-29 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"old-active","reset":%q}`, now.Add(2*time.Hour).Format(time.RFC3339Nano)))},
		{ID: "old-retry", Entity: "channel:old-retry", Type: "quota_block", TS: now.Add(-28 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"old-retry","retry_after":%q}`, now.Add(time.Hour).Format(time.RFC3339Nano)))},
		{ID: "recent-expired", Entity: "channel:recent-expired", Type: "quota_block", TS: now.Add(-time.Hour), Data: []byte(`{"channel":"recent-expired","reset":"2026-12-26T11:00:00Z"}`)},
	}
	for i := range events {
		if err := db.AppendEvent(ctx, &events[i]); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.ListActiveRecentQuotaBlocks(ctx, since, now)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(got))
	for _, event := range got {
		ids = append(ids, event.ID)
	}
	want := []string{"old-active", "old-retry", "recent-expired"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids=%v want=%v", ids, want)
	}
	plan := explainPlan(t, db, listActiveRecentQuotaBlocksSQL, formatTime(since), formatTime(now), formatTime(now))
	if !strings.Contains(plan, "events_type_entity_v20") {
		t.Fatalf("query plan does not use events_type_entity_v20:\n%s", plan)
	}
}
