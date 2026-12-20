package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestQuestionListStatusLimitSince(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o-active", "--project", "p1", "--title", "live")
	mustHome(t, home, "objective", "add", "--id", "o-paused", "--project", "p1", "--title", "held")
	mustHome(t, home, "objective", "pause", "o-paused")
	mustHome(t, home, "objective", "add", "--id", "o-done", "--project", "p1", "--title", "finished", "--status", "done")

	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	withDB(t, home, func(db *store.Store) {
		ctx := context.Background()
		for _, q := range []model.Question{
			{ID: "q-old", Objective: "o-active", Kind: model.QuestionCustom, Text: "old pending", Options: []string{"yes", "no"}},
			{ID: "q-new", Objective: "o-active", Kind: model.QuestionCustom, Text: "new pending", Options: []string{"yes", "no"}},
			{ID: "q-answered", Objective: "o-active", Kind: model.QuestionCustom, Text: "settled", Answer: "yes"},
			{ID: "q-paused", Objective: "o-paused", Kind: model.QuestionBudget, Text: "paused budget"},
			{ID: "q-done", Objective: "o-done", Kind: model.QuestionDone, Text: "done leftover"},
			{ID: "q-untimed", Objective: "o-active", Kind: model.QuestionCustom, Text: "no clock"},
		} {
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
		}
		for _, ev := range []model.Event{
			{Entity: "question:q-old", Type: "opened", TS: old},
			{Entity: "question:q-new", Type: "opened", TS: newer},
			{Entity: "question:q-answered", Type: "opened", TS: newer},
			{Entity: "question:q-paused", Type: "opened", TS: newer},
			{Entity: "question:q-done", Type: "opened", TS: newer},
		} {
			if err := db.AppendEvent(ctx, &ev); err != nil {
				t.Fatal(err)
			}
		}
	})

	ids := func(out string) []string {
		t.Helper()
		var got []model.Question
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("json %s: %v", out, err)
		}
		list := make([]string, len(got))
		for i, q := range got {
			list[i] = q.ID
		}
		return list
	}
	same := func(got, want []string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v want %v", got, want)
		}
	}

	same(ids(mustHome(t, home, "question", "list", "--json")), []string{"q-answered", "q-done", "q-new", "q-old", "q-paused", "q-untimed"})
	same(ids(mustHome(t, home, "question", "list", "--pending", "--json")), []string{"q-done", "q-new", "q-old", "q-paused", "q-untimed"})
	same(ids(mustHome(t, home, "question", "list", "--pending", "--status", "active", "--json")), []string{"q-new", "q-old", "q-untimed"})
	same(ids(mustHome(t, home, "question", "list", "--status", "paused", "--json")), []string{"q-paused"})
	same(ids(mustHome(t, home, "question", "list", "--pending", "--limit", "2", "--json")), []string{"q-done", "q-new"})
	same(ids(mustHome(t, home, "question", "list", "--pending", "--since", cutoff.Format(time.RFC3339), "--json")), []string{"q-done", "q-new", "q-paused", "q-untimed"})
	same(ids(mustHome(t, home, "question", "list", "--pending", "--status", "active", "--limit", "1", "--since", cutoff.Format(time.RFC3339), "--json")), []string{"q-new"})

	text := mustHome(t, home, "question", "list", "--pending", "--status", "active", "--limit", "2")
	if text != "q-new\tnew pending\nq-old\told pending\n" {
		t.Fatalf("text %q", text)
	}

	payload := strings.Repeat("P", 32*1024)
	withDB(t, home, func(db *store.Store) {
		ctx := context.Background()
		for i := 0; i < 40; i++ {
			if err := db.AppendEvent(ctx, &model.Event{
				Entity: "card:noise", Type: "card_status", TS: newer.Add(time.Duration(i) * time.Millisecond),
				Data: []byte(`{"blob":"` + payload + `"}`),
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
	started := time.Now()
	same(ids(mustHome(t, home, "question", "list", "--pending", "--status", "active", "--limit", "1", "--since", cutoff.Format(time.RFC3339), "--json")), []string{"q-new"})
	filtered := time.Since(started)
	var listed time.Duration
	withDB(t, home, func(db *store.Store) {
		started = time.Now()
		events, err := db.ListEvents(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		listed = time.Since(started)
		payloadBytes := 0
		for _, event := range events {
			payloadBytes += len(event.Data)
		}
		if payloadBytes < 40*32*1024 {
			t.Fatalf("fixture payloads %d", payloadBytes)
		}
		latest, err := db.LatestQuestionEventTimes(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !latest["q-new"].Equal(newer) || !latest["q-old"].Equal(old) {
			t.Fatalf("latest question times %+v", latest)
		}
	})
	if filtered >= listed && listed > 20*time.Millisecond {
		t.Fatalf("question list --since %s; full event scan %s", filtered, listed)
	}
	t.Logf("question list --since %s; ListEvents %s", filtered, listed)

	code, _, errb := callCLI(t, []string{"--home", home, "question", "list", "--status", "running"})
	if code != 2 || !strings.Contains(errb, "unrecognized status") {
		t.Fatalf("bad status: %d %s", code, errb)
	}
	code, _, errb = callCLI(t, []string{"--home", home, "question", "list", "--limit", "-1"})
	if code != 2 || !strings.Contains(errb, "--limit") {
		t.Fatalf("bad limit: %d %s", code, errb)
	}
	code, _, errb = callCLI(t, []string{"--home", home, "question", "list", "--since", "yesterday"})
	if code != 2 || !strings.Contains(errb, "--since") {
		t.Fatalf("bad since: %d %s", code, errb)
	}
}

func TestObjectiveListStatusFilter(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "project", "add", "--id", "p2", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o-active", "--project", "p1", "--title", "live")
	mustHome(t, home, "objective", "add", "--id", "o-paused", "--project", "p1", "--title", "held")
	mustHome(t, home, "objective", "pause", "o-paused")
	mustHome(t, home, "objective", "add", "--id", "o-done", "--project", "p1", "--title", "finished", "--status", "done")
	mustHome(t, home, "objective", "add", "--id", "o-other", "--project", "p2", "--title", "other live")

	ids := func(out string) []string {
		t.Helper()
		var got []model.Objective
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("json %s: %v", out, err)
		}
		list := make([]string, len(got))
		for i, o := range got {
			list[i] = o.ID
		}
		return list
	}
	if got := ids(mustHome(t, home, "objective", "list", "--json")); strings.Join(got, ",") != "o-active,o-done,o-other,o-paused" {
		t.Fatalf("default list %v", got)
	}
	if got := ids(mustHome(t, home, "objective", "list", "--status", "active", "--json")); strings.Join(got, ",") != "o-active,o-other" {
		t.Fatalf("active %v", got)
	}
	if got := ids(mustHome(t, home, "objective", "list", "--project", "p1", "--status", "paused", "--json")); strings.Join(got, ",") != "o-paused" {
		t.Fatalf("paused %v", got)
	}
	if got := ids(mustHome(t, home, "objective", "list", "--status", "done", "--json")); strings.Join(got, ",") != "o-done" {
		t.Fatalf("done %v", got)
	}
	text := mustHome(t, home, "objective", "list", "--status", "active")
	if !strings.Contains(text, "o-active\tlive\n") || strings.Contains(text, "o-paused") {
		t.Fatalf("text %q", text)
	}
	code, _, errb := callCLI(t, []string{"--home", home, "objective", "list", "--status", "running"})
	if code != 2 || !strings.Contains(errb, "unrecognized status") {
		t.Fatalf("bad status: %d %s", code, errb)
	}
}

func TestBlockersPausedCountsAndJSONCompat(t *testing.T) {
	home := t.TempDir()
	db := openBriefDB(t, home)
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	for _, o := range []model.Objective{
		{ID: "o-live", Project: "p", Title: "live", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe},
		{ID: "o-held", Project: "p", Title: "held", Status: model.ObjectivePaused, Mode: model.ModeManual, FreezeMode: model.FreezeSafe},
	} {
		if err := db.CreateObjective(ctx, &o); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []model.Card{
		{ID: "c-fail", Objective: "o-live", Kind: model.KindDev, Status: model.CardFailed, WaitReason: "boom"},
		{ID: "c-paused", Objective: "o-live", Kind: model.KindDev, Status: model.CardPaused},
		{ID: "c-held", Objective: "o-held", Kind: model.KindDev, Status: model.CardFailed, WaitReason: "held boom"},
	} {
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}

	code, out, stderr := callCLI(t, []string{"--home", home, "blockers", "--json"})
	if code != 0 || stderr != "" {
		t.Fatalf("json: %d %s", code, stderr)
	}
	var rows []blockerRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("json compat: %v %s", err, out)
	}
	if len(rows) != 1 || rows[0].ID != "c-fail" || rows[0].Reason == "" || rows[0].Objective != "o-live" {
		t.Fatalf("default json %#v", rows)
	}
	if strings.Contains(out, "paused_objectives") || strings.Contains(out, "excluded") {
		t.Fatalf("json array gained wrapper fields: %s", out)
	}

	code, text, stderr := callCLI(t, []string{"--home", home, "blockers"})
	if code != 0 || stderr != "" || !strings.Contains(text, "c-fail") || strings.Contains(text, "c-paused") || strings.Contains(text, "c-held") ||
		!strings.Contains(text, "excluded 2 paused (1 objectives, 1 cards)\n") {
		t.Fatalf("text: %d %q %q", code, text, stderr)
	}

	code, pausedJSON, stderr := callCLI(t, []string{"--home", home, "blockers", "--include-paused", "--json"})
	if code != 0 || stderr != "" {
		t.Fatalf("include json: %d %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(pausedJSON), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("include json %#v %v", rows, err)
	}
}
