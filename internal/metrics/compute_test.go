package metrics

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestComputeKnownUnknownUsageAndZeroDenominators(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o1")
	mustNode(t, db, model.DesignNode{ID: "n-frozen", Objective: "o1", Layer: model.LayerDirection, Status: model.NodeFrozen, OpenQuestions: model.OpenQuestionList{
		{ID: "Q1", Text: "port?", Type: model.OQFact, Status: model.OQAnswered, Answer: "9"},
	}})
	mustNode(t, db, model.DesignNode{ID: "n-draft", Objective: "o1", Layer: model.LayerModule, Status: model.NodeDrafting, OpenQuestions: model.OpenQuestionList{
		{ID: "Q1", Text: "shared fact", Type: model.OQFact, Status: model.OQAnswered, Answer: "yes"},
	}})
	mustNode(t, db, model.DesignNode{ID: "n-source", Objective: "o1", Layer: model.LayerModule, Status: model.NodeDrafting, OpenQuestions: model.OpenQuestionList{
		{ID: "Q1", Text: "shared fact", Type: model.OQFact, Status: model.OQAnswered, Answer: "yes"},
	}})
	mustCard(t, db, model.Card{ID: "c-known", Objective: "o1", Node: "n-frozen", Kind: model.KindDesign, Title: "design", Status: model.CardDone, Tier: model.TierT2})
	mustCard(t, db, model.Card{ID: "c-unknown", Objective: "o1", Node: "n-frozen", Kind: model.KindDesign, Title: "design 2", Status: model.CardDone, Tier: model.TierT3})
	mustCard(t, db, model.Card{ID: "c-borrow", Objective: "o1", Node: "n-draft", Kind: model.KindResearch, Title: "research", Status: model.CardDone, Tier: model.TierT3})
	started := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	mustAttempt(t, db, model.Attempt{
		ID: "a-known", Card: "c-known", Index: 0, Route: model.Route{Channel: "ch", Model: "m"},
		RouteReason: model.RouteReason{Candidates: []model.RouteCandidate{{Channel: "ch", Model: "m", Tier: model.TierT2}}},
		StartedAt:   started, EndedAt: started.Add(time.Minute),
		Usage: model.Usage{Tokens: 40, Source: "event", Confidence: 1}, Outcome: model.OutcomePassed,
	})
	mustAttempt(t, db, model.Attempt{
		ID: "a-unknown", Card: "c-unknown", Index: 0, Route: model.Route{Channel: "ch", Model: "m"},
		RouteReason: model.RouteReason{Candidates: []model.RouteCandidate{{Channel: "ch", Model: "m", Tier: model.TierT3}}},
		StartedAt:   started.Add(time.Hour), EndedAt: started.Add(2 * time.Hour),
		Usage: model.Usage{Tokens: 0}, Outcome: model.OutcomePassed,
	})
	mustAttempt(t, db, model.Attempt{
		ID: "a-borrow", Card: "c-borrow", Index: 0, Route: model.Route{Channel: "ch", Model: "m"},
		RouteReason: model.RouteReason{
			RequestedTier: model.TierT3, ActualTier: model.TierT2, BorrowReason: "tier_unavailable",
			Candidates: []model.RouteCandidate{{Channel: "ch", Model: "m", Tier: model.TierT2}},
		},
		StartedAt: started, EndedAt: started.Add(time.Minute),
		Usage: model.Usage{Tokens: 7, Source: "event", Confidence: 1}, Outcome: model.OutcomePassed,
	})
	if err := db.AppendEvent(ctx, &model.Event{Entity: "node:n-frozen", Type: "loop.design_round", TS: started, Data: []byte(`{"card":"c-known","progress":true}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "node:n-frozen", Type: "loop.design_round", TS: started, Data: []byte(`{"card":"c-unknown","progress":false}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertObjectiveFact(ctx, model.ObjectiveFact{
		ObjectiveID: "o1", FactKey: "obj:shared fact", QuestionText: "shared fact", Answer: "yes",
		SourceNodeID: "n-source", SourceCardID: "c-src", Status: "answered",
	}); err != nil {
		t.Fatal(err)
	}

	report, err := Compute(ctx, db, Filter{Objective: "o1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Objectives) != 1 {
		t.Fatalf("objectives %+v", report.Objectives)
	}
	obj := report.Objectives[0]
	if obj.FrozenNodes != 1 {
		t.Fatalf("frozen nodes %d", obj.FrozenNodes)
	}
	if obj.FrozenTokens.KnownTokens == nil || *obj.FrozenTokens.KnownTokens != 40 {
		t.Fatalf("frozen known tokens %+v", obj.FrozenTokens)
	}
	if obj.FrozenTokens.UnknownUsageAttempts != 1 {
		t.Fatalf("unknown usage treated as zero: %+v", obj.FrozenTokens)
	}
	if obj.Tokens.KnownTokens == nil || *obj.Tokens.KnownTokens != 47 {
		t.Fatalf("objective known tokens %+v", obj.Tokens)
	}
	if obj.TokensPerFrozenNode == nil || *obj.TokensPerFrozenNode != 40 {
		t.Fatalf("tokens per frozen node %+v", obj.TokensPerFrozenNode)
	}
	if obj.NoProgressAttempts.Value == nil || obj.NoProgressAttempts.Numerator != 1 || obj.NoProgressAttempts.Denominator != 2 {
		t.Fatalf("no progress %+v", obj.NoProgressAttempts)
	}
	if obj.ResearchReuse.Value == nil || obj.ResearchReuse.Numerator != 1 || obj.ResearchReuse.Denominator != 3 {
		t.Fatalf("research reuse %+v", obj.ResearchReuse)
	}
	if obj.TierBorrow.Value == nil || obj.TierBorrow.Numerator != 1 || obj.TierBorrow.Denominator != 3 {
		t.Fatalf("tier borrow %+v", obj.TierBorrow)
	}

	empty, err := Compute(ctx, db, Filter{Objective: "o1", Since: ptrTime(started.Add(24 * time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	got := empty.Objectives[0]
	if got.TokensPerFrozenNode == nil || *got.TokensPerFrozenNode != 0 {
		// Frozen node still exists; known tokens in range are 0 because no in-range known usage.
		// Unknown usage is also out of range, so known total is 0 with zero attempts.
		t.Fatalf("time filter tokens %+v %+v", got.FrozenTokens, got.TokensPerFrozenNode)
	}
	if got.NoProgressAttempts.Value != nil || got.NoProgressAttempts.Unavailable == "" {
		t.Fatalf("zero no-progress denominator %+v", got.NoProgressAttempts)
	}
	if got.TierBorrow.Value != nil || got.TierBorrow.Unavailable == "" {
		t.Fatalf("zero borrow denominator %+v", got.TierBorrow)
	}
}

func TestComputeZeroFrozenDenominator(t *testing.T) {
	db := openMetricsDB(t)
	ctx := context.Background()
	seedObjective(t, db, "o-empty")
	mustNode(t, db, model.DesignNode{ID: "n1", Objective: "o-empty", Layer: model.LayerDirection, Status: model.NodeDrafting})
	report, err := Compute(ctx, db, Filter{Objective: "o-empty"})
	if err != nil {
		t.Fatal(err)
	}
	row := report.Objectives[0]
	if row.TokensPerFrozenNode != nil || row.TokensPerFrozenStatus == "" {
		t.Fatalf("zero frozen denominator invented a value: %+v", row)
	}
	if row.NoProgressAttempts.Value != nil || row.ResearchReuse.Value != nil || row.TierBorrow.Value != nil {
		t.Fatalf("zero denominators invented rates: %+v", row)
	}
}

func openMetricsDB(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedObjective(t *testing.T, db *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{ID: "p-" + id, RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: id, Project: "p-" + id, Title: id, Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}); err != nil {
		t.Fatal(err)
	}
}

func mustNode(t *testing.T, db *store.Store, node model.DesignNode) {
	t.Helper()
	if err := db.CreateNode(context.Background(), &node); err != nil {
		t.Fatal(err)
	}
}

func mustCard(t *testing.T, db *store.Store, card model.Card) {
	t.Helper()
	if err := db.CreateCard(context.Background(), &card); err != nil {
		t.Fatal(err)
	}
}

func mustAttempt(t *testing.T, db *store.Store, attempt model.Attempt) {
	t.Helper()
	if err := db.CreateAttempt(context.Background(), &attempt); err != nil {
		t.Fatal(err)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
