package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/metrics"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestMetricsReadOnlyKnownUnknownAndZeroDenominators(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-home")
	code, _, stderr := callCLI(t, []string{"--home", missing, "metrics"})
	if code != 1 || !strings.Contains(stderr, "database does not exist") {
		t.Fatalf("missing db: %d %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("metrics created a home: %v", err)
	}

	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	started := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		if err := db.CreateNode(ctx, &model.DesignNode{ID: "n-frozen", Objective: "o1", Layer: model.LayerDirection, Status: model.NodeFrozen, OpenQuestions: model.OpenQuestionList{
			{ID: "Q1", Text: "own fact", Type: model.OQFact, Status: model.OQAnswered, Answer: "a"},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateNode(ctx, &model.DesignNode{ID: "n-open", Objective: "o1", Layer: model.LayerModule, Status: model.NodeDrafting}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateCard(ctx, &model.Card{ID: "c-known", Objective: "o1", Node: "n-frozen", Kind: model.KindDesign, Title: "known", Status: model.CardDone, Tier: model.TierT2}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateCard(ctx, &model.Card{ID: "c-unknown", Objective: "o1", Node: "n-frozen", Kind: model.KindDesign, Title: "unknown", Status: model.CardDone, Tier: model.TierT2}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "a-known", Card: "c-known", Route: model.Route{Channel: "ch", Model: "m"},
			RouteReason: model.RouteReason{Candidates: []model.RouteCandidate{{Channel: "ch", Model: "m", Tier: model.TierT2}}},
			StartedAt:   started, EndedAt: started.Add(time.Minute),
			Usage: model.Usage{Tokens: 12, Source: "event", Confidence: 1}, Outcome: model.OutcomePassed,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID: "a-unknown", Card: "c-unknown", Route: model.Route{Channel: "ch", Model: "m"},
			RouteReason: model.RouteReason{Candidates: []model.RouteCandidate{{Channel: "ch", Model: "m", Tier: model.TierT2}}},
			StartedAt:   started, EndedAt: started.Add(time.Minute),
			Usage: model.Usage{}, Outcome: model.OutcomePassed,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "node:n-frozen", Type: "loop.design_round", TS: started, Data: []byte(`{"card":"c-known","progress":true}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "node:n-frozen", Type: "loop.design_round", TS: started, Data: []byte(`{"card":"c-unknown","progress":false}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "card:noise", Type: "card_status", TS: started, Data: []byte(`{"blob":"` + strings.Repeat("Z", 8*1024) + `"}`)}); err != nil {
			t.Fatal(err)
		}
	})

	before := snapshotHome(t, home)
	code, text, stderr := callCLI(t, []string{"--home", home, "metrics", "--objective", "o1"})
	if code != 0 || stderr != "" {
		t.Fatalf("metrics text: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	for _, needle := range []string{
		"tokens_per_frozen_node", "no_progress_attempt_rate", "research_reuse_rate", "tier_borrow_rate",
		"unknown_usage_attempts=1", "known_tokens=12", "no design nodes",
	} {
		if needle == "no design nodes" {
			if strings.Contains(text, needle) {
				t.Fatalf("unexpected empty report\n%s", text)
			}
			continue
		}
		if !strings.Contains(text, needle) {
			t.Fatalf("text missing %q\n%s", needle, text)
		}
	}

	before = snapshotHome(t, home)
	code, raw, stderr := callCLI(t, []string{"--home", home, "--json", "metrics", "--objective", "o1"})
	if code != 0 || stderr != "" {
		t.Fatalf("metrics json: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	var report metrics.Report
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Objectives) != 1 || report.Objectives[0].FrozenTokens.KnownTokens == nil || *report.Objectives[0].FrozenTokens.KnownTokens != 12 {
		t.Fatalf("json known tokens %+v", report.Objectives)
	}
	if report.Objectives[0].FrozenTokens.UnknownUsageAttempts != 1 {
		t.Fatalf("json unknown usage %+v", report.Objectives[0].FrozenTokens)
	}
	if report.Objectives[0].TokensPerFrozenNode == nil || *report.Objectives[0].TokensPerFrozenNode != 12 {
		t.Fatalf("json tokens per frozen %+v", report.Objectives[0].TokensPerFrozenNode)
	}
	if report.Objectives[0].NoProgressAttempts.Denominator != 2 || report.Objectives[0].NoProgressAttempts.Numerator != 1 {
		t.Fatalf("json no progress %+v", report.Objectives[0].NoProgressAttempts)
	}

	code, _, stderr = callCLI(t, []string{"--home", home, "metrics", "--objective", "missing"})
	if code != 1 || !strings.Contains(stderr, `objective "missing" not found`) {
		t.Fatalf("missing objective: %d %s", code, stderr)
	}
	code, _, stderr = callCLI(t, []string{"--home", home, "metrics", "--since", "yesterday"})
	if code != 2 || !strings.Contains(stderr, "--since") {
		t.Fatalf("bad since: %d %s", code, stderr)
	}

	code, emptyJSON, stderr := callCLI(t, []string{"--home", home, "--json", "metrics", "--objective", "o1", "--since", started.Add(48 * time.Hour).Format(time.RFC3339)})
	if code != 0 || stderr != "" {
		t.Fatalf("filtered metrics: %d %s", code, stderr)
	}
	var filtered metrics.Report
	if err := json.Unmarshal([]byte(emptyJSON), &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.Objectives[0].NoProgressAttempts.Value != nil {
		t.Fatalf("zero denominator produced a rate: %+v", filtered.Objectives[0].NoProgressAttempts)
	}
	if filtered.Objectives[0].TierBorrow.Value != nil {
		t.Fatalf("zero borrow denominator produced a rate: %+v", filtered.Objectives[0].TierBorrow)
	}

	beforeCards := mustHome(t, home, "--json", "card", "list")
	beforeEvents := eventCount(t, home)
	mustHome(t, home, "metrics")
	if mustHome(t, home, "--json", "card", "list") != beforeCards {
		t.Fatal("metrics mutated cards")
	}
	if eventCount(t, home) != beforeEvents {
		t.Fatal("metrics mutated events")
	}
}
