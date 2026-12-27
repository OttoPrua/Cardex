package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestListEventsKeepsAppendOrderOnClockTies(t *testing.T) {
	db := openDB(t)
	ctx := t.Context()
	const entity = "attempt:clock-tie"
	at := time.Unix(1700000000, 100000000).UTC()
	// Append .12Z and .11Z before .1Z, with reversed IDs on the .1Z tie.
	// Neither raw RFC3339Nano text, ID order nor append order alone suffices.
	for _, ev := range []model.Event{
		{ID: "120ms", Entity: entity, Type: "progress", TS: at.Add(20 * time.Millisecond)},
		{ID: "110ms", Entity: entity, Type: "progress", TS: at.Add(10 * time.Millisecond)},
		{ID: "z", Entity: entity, Type: "host_finish", TS: at},
		{ID: "a", Entity: entity, Type: "workspace_commit", TS: at},
		{ID: "b", Entity: entity, Type: "host_start", TS: at.Add(-100 * time.Millisecond)},
	} {
		if err := db.AppendEvent(ctx, &ev); err != nil {
			t.Fatal(err)
		}
	}
	got, err := db.ListEvents(ctx, entity)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"b", "z", "a", "110ms", "120ms"}
	if ids := eventIDs(got); !reflect.DeepEqual(ids, want) {
		t.Fatalf("event order %v, want %v", ids, want)
	}
}

func TestListObjectiveEventsMatchesFullScanSubset(t *testing.T) {
	ctx := t.Context()
	db := openLookupDB(t)
	seedObjectiveLookupFixture(t, db)

	all, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.ListObjectiveEvents(ctx, "keep")
	if err != nil {
		t.Fatal(err)
	}
	want := objectiveEventSubset(all, "keep", map[string]bool{
		"card:c-keep": true, "attempt:a-keep": true, "question:q-keep": true, "node:n-keep": true,
		"card:orphan-card": true, "objective:missing-objective": true,
	})
	if !reflect.DeepEqual(eventIDs(got), eventIDs(want)) {
		t.Fatalf("objective events %v, want %v", eventIDs(got), eventIDs(want))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("objective event rows differ from full scan subset")
	}
	for _, event := range got {
		if event.Entity == "card:c-other" || event.Entity == "question:q-other" || event.Entity == "objective:other" {
			t.Fatalf("loaded unrelated event %+v", event)
		}
	}
}

func TestListObjectiveEventsKeepsStallNoticeBadTimestamp(t *testing.T) {
	ctx := t.Context()
	db := openLookupDB(t)
	seedObjectiveLookupFixture(t, db)
	if _, err := db.db.ExecContext(ctx, `INSERT INTO events(id, ts, entity, event_type, data) VALUES (?,?,?,?,?)`,
		"e-bad-stall", "not-an-event-time", model.StallNoticeEntity, model.EventStallNotice, `{"question":"q-keep"}`); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListObjectiveEvents(ctx, "keep")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range got {
		if event.ID == "e-bad-stall" {
			found = true
			if event.Entity != model.StallNoticeEntity || !event.TS.IsZero() {
				t.Fatalf("stall event %+v", event)
			}
		}
	}
	if !found {
		t.Fatal("missing stall notice with unparsed timestamp")
	}
}

func TestListEventsLookupTimeWindowUsesParsedTime(t *testing.T) {
	ctx := t.Context()
	db := openLookupDB(t)
	seedObjectiveLookupFixture(t, db)
	exact := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	frac := exact.Add(100 * time.Millisecond)
	if err := db.AppendEvent(ctx, &model.Event{ID: "e-exact", Entity: "card:c-keep", Type: "window", TS: exact, Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{ID: "e-frac", Entity: "card:c-keep", Type: "window", TS: frac, Data: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListEventsLookup(ctx, EventLookup{
		Objective: "keep",
		Prefix:    "card:",
		Types:     []string{"window"},
		Since:     exact,
		Until:     frac.Add(time.Millisecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "e-frac" {
		t.Fatalf("window %+v", got)
	}
}

func TestListRouteEventsAndTypesMatchFullScan(t *testing.T) {
	ctx := t.Context()
	db := openLookupDB(t)
	seedObjectiveLookupFixture(t, db)
	all, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	route, err := db.ListRouteEvents(ctx, "c-keep")
	if err != nil {
		t.Fatal(err)
	}
	var wantRoute []model.Event
	for _, event := range all {
		if event.Entity == "card:c-keep" || event.Type == "quota_block" {
			wantRoute = append(wantRoute, event)
		}
	}
	if !reflect.DeepEqual(route, wantRoute) {
		t.Fatalf("route events %v want %v", eventIDs(route), eventIDs(wantRoute))
	}
	typed, err := db.ListEventsByTypes(ctx, "loop.review_pass", "loop.review_bind")
	if err != nil {
		t.Fatal(err)
	}
	var wantTyped []model.Event
	for _, event := range all {
		if event.Type == "loop.review_pass" || event.Type == "loop.review_bind" {
			wantTyped = append(wantTyped, event)
		}
	}
	if !reflect.DeepEqual(typed, wantTyped) {
		t.Fatalf("typed events %v want %v", eventIDs(typed), eventIDs(wantTyped))
	}
}

func TestTargetedEventLookupsSkipUnrelatedPayloads(t *testing.T) {
	ctx := t.Context()
	db := openLookupDB(t)
	seedObjectiveLookupFixture(t, db)
	payload := strings.Repeat("P", 64*1024)
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		if err := db.AppendEvent(ctx, &model.Event{
			Entity: "card:c-other", Type: "card_status", TS: base.Add(time.Duration(i) * time.Millisecond),
			Data: []byte(`{"blob":"` + payload + `"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(latestQuestionEventTimesSQL, "data") {
		t.Fatal("question timestamp lookup selects payload data")
	}

	started := time.Now()
	all, err := db.ListEvents(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	listed := time.Since(started)
	payloadBytes := 0
	for _, event := range all {
		payloadBytes += len(event.Data)
	}
	if payloadBytes < 400*64*1024 {
		t.Fatalf("fixture payloads %d", payloadBytes)
	}

	started = time.Now()
	objective, err := db.ListObjectiveEvents(ctx, "keep")
	if err != nil {
		t.Fatal(err)
	}
	objectiveAt := time.Since(started)
	started = time.Now()
	route, err := db.ListRouteEvents(ctx, "c-keep")
	if err != nil {
		t.Fatal(err)
	}
	routeAt := time.Since(started)
	started = time.Now()
	typed, err := db.ListEventsByTypes(ctx, "loop.review_pass", "loop.review_bind")
	if err != nil {
		t.Fatal(err)
	}
	typedAt := time.Since(started)
	started = time.Now()
	if _, err := db.LatestQuestionEventTimes(ctx); err != nil {
		t.Fatal(err)
	}
	questionAt := time.Since(started)

	for _, event := range objective {
		if event.Entity == "card:c-other" {
			t.Fatal("objective lookup read unrelated card payload")
		}
	}
	for _, event := range route {
		if event.Entity == "card:c-other" {
			t.Fatal("route lookup read unrelated card payload")
		}
	}
	for _, event := range typed {
		if strings.Contains(string(event.Data), payload) {
			t.Fatal("type lookup read unrelated payload")
		}
	}
	if objectiveAt >= listed || routeAt >= listed {
		t.Fatalf("targeted lookup slower than full scan: objective %s route %s list %s", objectiveAt, routeAt, listed)
	}
	t.Logf("ListEvents %s with %d payload bytes; objective %s (%d events); route %s (%d); types %s (%d); question times %s",
		listed, payloadBytes, objectiveAt, len(objective), routeAt, len(route), typedAt, len(typed), questionAt)

	plan := explainQuery(t, db, listObjectiveEventsSQL,
		"objective:keep", "keep", "keep", "keep", "keep",
		"notice:", "notice;", "channel:", "channel;", "manager:", "manager;",
		comparisonScopeNamespace, comparisonScopeNamespace[:len(comparisonScopeNamespace)-1]+string(comparisonScopeNamespace[len(comparisonScopeNamespace)-1]+1),
		"card:", "card;", "attempt:", "attempt;", "question:", "question;", "node:", "node;", "objective:", "objective;",
	)
	t.Logf("objective query plan:\n%s", plan)
	if !strings.Contains(plan, "events_entity_type") {
		t.Fatalf("objective lookup did not use events_entity_type:\n%s", plan)
	}
}

func openLookupDB(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedObjectiveLookupFixture(t *testing.T, db *Store) {
	t.Helper()
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"keep", "other"} {
		if err := db.CreateObjective(ctx, &model.Objective{ID: id, Project: "p", Title: id, Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateNode(ctx, &model.DesignNode{ID: "n-keep", Objective: "keep", Layer: model.LayerModule, Status: model.NodeFrozen}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateNode(ctx, &model.DesignNode{ID: "n-other", Objective: "other", Layer: model.LayerModule, Status: model.NodeFrozen}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c-keep", Objective: "keep", Node: "n-keep", Title: "keep", Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT1}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c-other", Objective: "other", Node: "n-other", Title: "other", Kind: model.KindDev, Status: model.CardReady, Tier: model.TierT1}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-keep", Card: "c-keep", Index: 0, Route: model.Route{Channel: "ch", Model: "m"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-other", Card: "c-other", Index: 0, Route: model.Route{Channel: "ch", Model: "m"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateQuestion(ctx, &model.Question{ID: "q-keep", Objective: "keep", Kind: model.QuestionCustom, Text: "keep", Options: []string{"yes"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateQuestion(ctx, &model.Question{ID: "q-other", Objective: "other", Kind: model.QuestionCustom, Text: "other", Options: []string{"yes"}}); err != nil {
		t.Fatal(err)
	}
	exact := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	frac := exact.Add(100 * time.Millisecond)
	events := []model.Event{
		{ID: "e-obj-keep", Entity: "objective:keep", Type: "config_warning", TS: exact},
		{ID: "e-obj-other", Entity: "objective:other", Type: "config_warning", TS: exact},
		{ID: "e-card-keep", Entity: "card:c-keep", Type: "auto_route", TS: frac, Data: []byte(`{"channel":"ch"}`)},
		{ID: "e-card-other", Entity: "card:c-other", Type: "card_status", TS: exact, Data: []byte(`{"blob":"other"}`)},
		{ID: "e-attempt-keep", Entity: "attempt:a-keep", Type: "dev_disposed", TS: exact},
		{ID: "e-attempt-other", Entity: "attempt:a-other", Type: "dev_disposed", TS: exact},
		{ID: "e-question-keep", Entity: "question:q-keep", Type: "opened", TS: exact},
		{ID: "e-question-other", Entity: "question:q-other", Type: "opened", TS: exact},
		{ID: "e-node-keep", Entity: "node:n-keep", Type: "reopen_gap", TS: exact},
		{ID: "e-node-other", Entity: "node:n-other", Type: "reopen_gap", TS: exact},
		{ID: "e-notice-keep", Entity: "notice:q-keep", Type: "notice_due", TS: exact, Data: []byte(`{"kind":"breaker"}`)},
		{ID: "e-notice-other", Entity: "notice:q-other", Type: "notice_due", TS: exact, Data: []byte(`{"kind":"breaker"}`)},
		{ID: "e-stall", Entity: model.StallNoticeEntity, Type: model.EventStallNotice, TS: exact, Data: []byte(`{}`)},
		{ID: "e-quota", Entity: "channel:ch", Type: "quota_block", TS: exact, Data: []byte(`{"channel":"ch","reset":"2026-03-01T01:00:00Z"}`)},
		{ID: "e-review-pass", Entity: "card:c-keep", Type: "loop.review_pass", TS: exact},
		{ID: "e-review-bind", Entity: "card:c-keep", Type: "loop.review_bind", TS: frac, Data: []byte(`{"design":"c-keep"}`)},
		{ID: "e-orphan-card", Entity: "card:orphan-card", Type: "card_status", TS: exact},
		{ID: "e-missing-obj", Entity: "objective:missing-objective", Type: "note", TS: exact},
	}
	for i := range events {
		if err := db.AppendEvent(ctx, &events[i]); err != nil {
			t.Fatal(err)
		}
	}
}

func objectiveEventSubset(all []model.Event, objectiveID string, extra map[string]bool) []model.Event {
	keep := map[string]bool{
		"objective:" + objectiveID: true,
	}
	for entity := range extra {
		keep[entity] = true
	}
	var out []model.Event
	for _, event := range all {
		switch {
		case keep[event.Entity]:
			out = append(out, event)
		case strings.HasPrefix(event.Entity, "notice:"),
			strings.HasPrefix(event.Entity, "channel:"),
			strings.HasPrefix(event.Entity, "manager:"),
			strings.HasPrefix(event.Entity, comparisonScopeNamespace):
			out = append(out, event)
		}
	}
	return out
}

func eventIDs(events []model.Event) []string {
	ids := make([]string, len(events))
	for i, event := range events {
		ids[i] = event.ID
	}
	return ids
}

func explainQuery(t *testing.T, db *Store, q string, args ...any) string {
	t.Helper()
	rows, err := db.db.Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		b.WriteString(detail)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestPrefixBounds(t *testing.T) {
	start, end := prefixBounds("question:")
	if start != "question:" || end != "question;" {
		t.Fatalf("bounds %q %q", start, end)
	}
}
