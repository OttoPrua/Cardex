package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

func TestObjectiveResumeBriefCLI(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	db := openBriefDB(t, home)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	o := model.Objective{ID: "o-demo", Project: "p-demo", Title: "Synthetic project recovery", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		n := model.DesignNode{ID: fmt.Sprintf("frozen-%d", i), Objective: o.ID, Layer: model.LayerDirection, DocPath: fmt.Sprintf("design/part-%d.md", i), Status: model.NodeFrozen}
		if err := db.CreateNode(ctx, &n); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateNode(ctx, &model.DesignNode{ID: "reopened", Objective: o.ID, Layer: model.LayerDirection, Status: model.NodeReopened}); err != nil {
		t.Fatal(err)
	}
	svc := question.New(db, nil)
	for i := 0; i < 12; i++ {
		q := model.Question{ID: fmt.Sprintf("q-%02d", i), Objective: o.ID, Scope: "frozen-0", ScopeKind: "node", Kind: model.QuestionCustom, Text: fmt.Sprintf("Synthetic decision %d\nDO NOT PRINT THIS LINE %s", i, strings.Repeat("x", 300)), Options: []string{"approve", "decline"}}
		if i == 0 {
			q.Answer = "approve"
		}
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	// Answer out of ID order; repeated answer must not move the earlier decision.
	for _, id := range []string{"q-05", "q-03", "q-02", "q-01", "q-05"} {
		if _, err := svc.Answer(ctx, id, "approve"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Times follow the answer order. IDs sort the other way, so a tie would surface q-05.
	answered := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	pinObjectiveDecisions(t, home, []pinnedDecision{
		{question: "q-05", id: "e-dec-9", ts: answered},
		{question: "q-03", id: "e-dec-7", ts: answered.Add(time.Second)},
		{question: "q-02", id: "e-dec-5", ts: answered.Add(2 * time.Second)},
		{question: "q-01", id: "e-dec-1", ts: answered.Add(3 * time.Second)},
	})
	code, out, stderr := runMain(t, "--home", home, "objective", "brief", o.ID)
	if code != 0 || stderr != "" {
		t.Fatalf("code %d: %s", code, stderr)
	}
	for _, want := range []string{"awaiting_approval", "frozen-0", "q-04", "q-01", "approve", "4 dated / 5 total"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	for _, unwanted := range []string{"DO NOT PRINT", "reopened", "frozen-5", "q-05"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, out)
		}
	}
	if strings.Count(out, "\n") > 15 {
		t.Fatalf("brief is too tall: %s", out)
	}
	code, jout, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--json")
	var v objectiveResumeView
	if code != 0 || stderr != "" {
		t.Fatalf("code %d: %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(jout), &v); err != nil {
		t.Fatal(err)
	}
	if v.ScopeTotal != 6 || v.PendingTotal != 7 || v.DecisionTotal != 5 || v.UndatedDecisions != 1 || len(v.Scope) != 3 || len(v.Pending) != 3 || len(v.Recent) != 3 || v.Recent[0].ID != "q-01" || v.Recent[2].ID != "q-03" {
		t.Fatalf("unexpected brief: %+v", v)
	}
	var legacyBytes int
	for _, args := range [][]string{
		{"objective", "show", o.ID, "--json"},
		{"node", "list", "--objective", o.ID, "--json"},
		{"question", "list", "--objective", o.ID, "--json"},
	} {
		code, legacy, errText := runMain(t, append([]string{"--home", home}, args...)...)
		if code != 0 || errText != "" {
			t.Fatalf("legacy CLI %v returned %d: %s", args, code, errText)
		}
		legacyBytes += len(legacy)
	}
	t.Logf("synthetic recovery: existing 3 CLI outputs %d bytes; objective brief 1 output %d bytes (text), %d bytes (JSON)", legacyBytes, len(out), len(jout))
}

func TestObjectiveResumeBriefOmitsNonactionableManualHandoff(t *testing.T) {
	home := t.TempDir()
	ctx := t.Context()
	db := openBriefDB(t, home)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	o := model.Objective{ID: "o-demo", Project: "p-demo", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectivePaused}
	if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	manual := model.Question{ID: "held-handoff", Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionManualIntegration,
		Text: "Old manual fast-forward instructions", Options: []string{"confirm", "reject"}}
	ordinary := model.Question{ID: "ordinary-question", Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionCustom, Text: "Other question"}
	for _, q := range []model.Question{manual, ordinary} {
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	for _, extra := range [][]string{nil, {"--json"}} {
		args := append([]string{"--home", home, "objective", "brief", o.ID}, extra...)
		code, out, stderr := runMain(t, args...)
		if code != 0 || stderr != "" || strings.Contains(out, manual.ID) || strings.Contains(out, manual.Text) || !strings.Contains(out, ordinary.ID) {
			t.Fatalf("brief included nonactionable handoff or hid unrelated question: code %d, %q %q", code, out, stderr)
		}
	}
	stored, err := db.GetQuestion(ctx, manual.ID)
	if err != nil || stored.Answer != "" || stored.Text != manual.Text {
		t.Fatalf("brief changed durable question: %+v %v", stored, err)
	}
}

func TestObjectivePendingBriefCLI(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	db := openBriefDB(t, home)
	o := model.Objective{ID: "o-demo", Project: "p-demo", Title: "Pending recovery", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	answered := model.Question{ID: "q-answered", Objective: o.ID, Scope: "n-1", ScopeKind: "node", Kind: model.QuestionCustom, Text: "Already decided", Options: []string{"approve", "decline"}, Answer: "approve"}
	manual := model.Question{ID: "held-handoff", Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionManualIntegration, Text: "Old manual fast-forward instructions", Options: []string{"confirm", "reject"}}
	pending := []model.Question{
		{ID: "q-01", Objective: o.ID, Scope: "c-fail", ScopeKind: "card", Kind: model.QuestionCustom, Text: "Approve rework?\nDO NOT PRINT THIS LINE", Options: []string{"approve", "reject"}},
		{ID: "q-02", Objective: o.ID, Scope: "n-1", ScopeKind: "node", Kind: model.QuestionCustom, Text: "Pick a direction", Options: []string{"keep", "rewrite"}},
		{ID: "q-03", Objective: o.ID, Scope: "n-2", ScopeKind: "node", Kind: model.QuestionCustom, Text: "Budget exception", Options: []string{"raise", "stop"}},
		{ID: "q-04", Objective: o.ID, Scope: "n-3", ScopeKind: "node", Kind: model.QuestionCustom, Text: "Release now", Options: []string{"yes", "wait"}},
	}
	for _, q := range append([]model.Question{answered, manual}, pending...) {
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	early := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	later := early.Add(2 * time.Hour)
	cards := []model.Card{
		{ID: "c-ready", Objective: o.ID, Title: "Still running later", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady},
		{ID: "c-fail", Objective: o.ID, Title: "Failed impl", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardFailed},
		{ID: "c-input", Objective: o.ID, Title: "Needs a decision", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardNeedsInput, WaitReason: "rework cap reached"},
		{ID: "c-old-merge", Objective: o.ID, Title: "Older merge title", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardMerged},
		{ID: "c-new-merge", Objective: o.ID, Title: "Newer merge title", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardMerged},
	}
	for i := range cards {
		if err := db.CreateCard(ctx, &cards[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-fail", Card: "c-fail", Index: 1, EndedAt: early, ErrorExcerpt: "acceptance exit 1"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-old", Card: "c-old-merge", Index: 1, EndedAt: early}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-new", Card: "c-new-merge", Index: 1, EndedAt: later, PromptPath: filepath.Join(home, "attempts", "a-new", "prompt.txt")}); err != nil {
		t.Fatal(err)
	}
	writeSummaryFile(t, filepath.Join(home, "attempts", "a-new"), harvest.Summary{
		AttemptID: "a-new", Runner: "fake", Channel: "cha", Model: "model-a", Match: true,
		HeadCommit: "def456", Files: []harvest.FileChange{{Path: "internal/loop/x.go", Added: 3, Deleted: 1}},
		Acceptance: []harvest.AcceptanceResult{{Command: "go test ./internal/loop/...", Exit: 0}},
		Review:     &harvest.ReviewSummary{Verdict: "approve"},
	})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	code, out, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending")
	if code != 0 || stderr != "" {
		t.Fatalf("text code %d: %s", code, stderr)
	}
	for _, want := range []string{"q-01", "q-02", "q-03", "q-04", "approve,reject", "c-fail", "c-input", "rework cap reached", "acceptance exit 1", "c-new-merge", "c-old-merge", "match head=def456 files=1 acceptance=1/1 review=approve"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	if strings.Index(out, "c-new-merge") > strings.Index(out, "c-old-merge") {
		t.Errorf("merged cards not newest first: %s", out)
	}
	for _, unwanted := range []string{"DO NOT PRINT", "held-handoff", "q-answered", "c-ready", "Still running later"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("unexpected %q in %s", unwanted, out)
		}
	}

	code, jout, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("json code %d: %s", code, stderr)
	}
	var view objectivePendingView
	if err := json.Unmarshal([]byte(jout), &view); err != nil {
		t.Fatal(err)
	}
	if view.PendingQuestionsTotal != 4 || len(view.PendingQuestions) != 4 {
		t.Fatalf("pending questions %+v", view.PendingQuestions)
	}
	if view.BlockedCardsTotal != 2 || len(view.BlockedCards) != 2 || view.BlockedCards[0].ID != "c-input" || view.BlockedCards[1].ID != "c-fail" {
		t.Fatalf("blocked %+v", view.BlockedCards)
	}
	if view.BlockedCards[0].Summary != "rework cap reached" || view.BlockedCards[1].Summary != "acceptance exit 1" {
		t.Fatalf("blocked summaries %+v", view.BlockedCards)
	}
	if view.RecentMergedTotal != 2 || len(view.RecentMerged) != 2 || view.RecentMerged[0].ID != "c-new-merge" || view.RecentMerged[1].ID != "c-old-merge" {
		t.Fatalf("merged %+v", view.RecentMerged)
	}
	if view.RecentMerged[0].Summary != "match head=def456 files=1 acceptance=1/1 review=approve" || view.RecentMerged[1].Summary != "Older merge title" {
		t.Fatalf("merged summaries %+v", view.RecentMerged)
	}
	foundOpts := false
	for _, q := range view.PendingQuestions {
		if q.ID == "q-01" && len(q.Options) == 2 && q.Options[0] == "approve" && q.Options[1] == "reject" && q.Text == "Approve rework?" {
			foundOpts = true
		}
	}
	if !foundOpts {
		t.Fatalf("question options %+v", view.PendingQuestions)
	}

	code, resume, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("resume code %d: %s", code, stderr)
	}
	if strings.Contains(resume, "pending_questions") || strings.Contains(resume, "blocked_cards") || strings.Contains(resume, "recent_merged") {
		t.Fatalf("default brief grew pending fields: %s", resume)
	}

	db = openBriefDB(t, home)
	stored, err := db.GetQuestion(ctx, "q-01")
	if err != nil || stored.Answer != "" {
		t.Fatalf("pending brief wrote an answer: %+v %v", stored, err)
	}
	card, err := db.GetCard(ctx, "c-fail")
	if err != nil || card.Status != model.CardFailed {
		t.Fatalf("pending brief changed card: %+v %v", card, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestObjectivePendingBriefLatestFailureExcerpt(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	db := openBriefDB(t, home)
	o := model.Objective{ID: "o-retry", Project: "p-retry", Title: "Retried failure", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &o); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "c-retry", Objective: o.ID, Title: "Retried impl", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardFailed}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	early := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	later := early.Add(4 * time.Hour)
	const stale = "stale acceptance exit 1"
	const latest = "latest runner timeout"
	// z-old sorts after a-new by ID, and it is the earlier attempt by both
	// start time and attempt index. ListAttempts orders by ID.
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "z-old-attempt", Card: card.ID, Index: 1, StartedAt: early, EndedAt: early.Add(time.Minute), ErrorExcerpt: stale}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-new-attempt", Card: card.ID, Index: 2, StartedAt: later, EndedAt: later.Add(time.Minute), ErrorExcerpt: latest}); err != nil {
		t.Fatal(err)
	}
	listed, err := db.ListAttempts(ctx, card.ID)
	if err != nil || len(listed) != 2 || listed[0].ID != "a-new-attempt" || listed[1].ID != "z-old-attempt" {
		t.Fatalf("ListAttempts ID order %+v %v", listed, err)
	}
	if !attemptNewer(listed[0], listed[1]) {
		t.Fatal("newer attempt is not newer by attemptNewer")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	code, text, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending")
	if code != 0 || stderr != "" {
		t.Fatalf("text code %d: %s", code, stderr)
	}
	if !strings.Contains(text, latest) || strings.Contains(text, stale) {
		t.Fatalf("text excerpt\n%s", text)
	}
	code, raw, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending", "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("json code %d: %s", code, stderr)
	}
	if strings.Contains(raw, stale) {
		t.Fatalf("json kept the stale excerpt: %s", raw)
	}
	var view objectivePendingView
	if err := json.Unmarshal([]byte(raw), &view); err != nil {
		t.Fatal(err)
	}
	if view.BlockedCardsTotal != 1 || len(view.BlockedCards) != 1 || view.BlockedCards[0].ID != card.ID || view.BlockedCards[0].Summary != latest {
		t.Fatalf("blocked %+v", view.BlockedCards)
	}
}

func TestObjectivePendingBriefReadOnlyCLI(t *testing.T) {
	t.Run("missing home", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "missing-home")
		code, out, stderr := runMain(t, "--home", home, "objective", "brief", "o-missing", "--pending")
		if code == 0 || out != "" || !strings.Contains(stderr, "database does not exist") {
			t.Fatalf("code %d out %q stderr %q", code, out, stderr)
		}
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatalf("missing home created files: %v", err)
		}
	})

	t.Run("empty home", func(t *testing.T) {
		home := t.TempDir()
		code, out, stderr := runMain(t, "--home", home, "--json", "objective", "brief", "o-empty", "--pending")
		if code == 0 || out != "" || !strings.Contains(stderr, "database does not exist") {
			t.Fatalf("code %d out %q stderr %q", code, out, stderr)
		}
		entries, err := os.ReadDir(home)
		if err != nil || len(entries) != 0 {
			t.Fatalf("empty home gained files: %v %v", entries, err)
		}
	})

	t.Run("default still provisions", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "provisioned")
		code, _, stderr := runMain(t, "--home", home, "objective", "brief", "missing")
		if code == 0 {
			t.Fatalf("missing objective succeeded: %s", stderr)
		}
		if _, err := os.Stat(filepath.Join(home, "cardex.db")); err != nil {
			t.Fatalf("default brief did not provision: %v %s", err, stderr)
		}
	})

	t.Run("old schema", func(t *testing.T) {
		home := t.TempDir()
		path := filepath.Join(home, "cardex.db")
		raw, err := sql.Open("sqlite", importFixtureURI(path, "_pragma=busy_timeout(5000)&_pragma=journal_mode(DELETE)"))
		if err != nil {
			t.Fatal(err)
		}
		raw.SetMaxOpenConns(1)
		_, err = raw.Exec(`
			CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY);
			INSERT INTO schema_migrations(version) VALUES (1);
			CREATE TABLE objectives (id TEXT PRIMARY KEY, title TEXT NOT NULL);
			INSERT INTO objectives(id, title) VALUES ('o-old', 'old');
			CREATE TABLE questions (id TEXT PRIMARY KEY, text TEXT NOT NULL);
			CREATE TABLE cards (id TEXT PRIMARY KEY);
		`)
		if err != nil {
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
		}
		before := snapshotHome(t, home)
		code, out, stderr := runMain(t, "--home", home, "objective", "brief", "o-old", "--pending")
		if code == 0 || out != "" || !strings.Contains(stderr, "database schema cannot be queried") {
			t.Fatalf("code %d out %q stderr %q", code, out, stderr)
		}
		code, out, stderr = runMain(t, "--home", home, "objective", "brief", "o-old", "--pending", "--json")
		if code == 0 || out != "" || !strings.Contains(stderr, "database schema cannot be queried") {
			t.Fatalf("json code %d out %q stderr %q", code, out, stderr)
		}
		assertHomeUnchanged(t, before, snapshotHome(t, home))
		if got := immutableSchemaVersion(t, path); got != 1 {
			t.Fatalf("schema version changed to %d", got)
		}
	})

	t.Run("active wal", func(t *testing.T) {
		home := t.TempDir()
		ctx := context.Background()
		db := openBriefDB(t, home)
		if err := db.CreateProject(ctx, &model.Project{ID: "p-wal"}); err != nil {
			t.Fatal(err)
		}
		o := model.Objective{ID: "o-wal", Project: "p-wal", Title: "WAL objective", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
		if err := db.CreateObjective(ctx, &o); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(home, "cardex.db")
		raw, err := sql.Open("sqlite", importFixtureURI(path, "_pragma=busy_timeout(5000)&_pragma=wal_autocheckpoint(0)"))
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		raw.SetMaxOpenConns(1)
		if _, err := raw.Exec("PRAGMA wal_autocheckpoint = 0"); err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			t.Fatal(err)
		}
		mainDB, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		qid := "q-wal-only"
		option := "from-wal\nkept<&"
		encoded, err := json.Marshal([]string{option, ""})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`INSERT INTO questions(id, objective_id, scope, scope_kind, kind, text, options, answer, deliveries) VALUES (?,?,?,?,?,?,?,?,?)`,
			qid, o.ID, o.ID, "objective", "custom", "Visible from WAL\nSECRET", string(encoded), "", "[]"); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
			t.Fatalf("WAL was checkpointed: %v", err)
		}
		if again, err := os.ReadFile(path); err != nil || !bytes.Equal(mainDB, again) {
			t.Fatal("uncheckpointed insert modified the main database")
		}
		imm, err := sql.Open("sqlite", importFixtureURI(path, "mode=ro&immutable=1"))
		if err != nil {
			t.Fatal(err)
		}
		var visible int
		if err := imm.QueryRow(`SELECT COUNT(*) FROM questions WHERE id=?`, qid).Scan(&visible); err != nil || visible != 0 {
			t.Fatalf("immutable reader saw the live WAL row: %d %v", visible, err)
		}
		if err := imm.Close(); err != nil {
			t.Fatal(err)
		}
		before := snapshotHome(t, home)
		code, out, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("code %d: %s", code, stderr)
		}
		var view objectivePendingView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, q := range view.PendingQuestions {
			if q.ID == qid && len(q.Options) == 2 && q.Options[0] == option && q.Options[1] == "" && q.Text == "Visible from WAL" {
				found = true
			}
		}
		if !found {
			t.Fatalf("WAL question missing: %+v", view.PendingQuestions)
		}
		if strings.Contains(out, "SECRET") || strings.Contains(out, `\u003c`) {
			t.Fatalf("json clipped or escaped the WAL option: %s", out)
		}
		code, text, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending")
		if code != 0 || stderr != "" || strings.Contains(text, "SECRET") || strings.Contains(text, "kept<&") {
			t.Fatalf("text code %d %q %s", code, stderr, text)
		}
		if !strings.Contains(text, "from-wal") || !strings.Contains(text, qid) {
			t.Fatalf("text missed the clipped WAL question: %s", text)
		}
		assertHomeUnchanged(t, before, snapshotHome(t, home))
	})

	t.Run("exact options", func(t *testing.T) {
		home := t.TempDir()
		ctx := context.Background()
		db := openBriefDB(t, home)
		o := model.Objective{ID: "o-exact", Project: "p-exact", Title: "Exact options", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
		if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateObjective(ctx, &o); err != nil {
			t.Fatal(err)
		}
		id := "q-exact\nDO NOT PRINT ID " + strings.Repeat("i", 300) + "IDTAIL"
		option := "keep\nDO NOT PRINT OPTION " + strings.Repeat("o", 300) + "OPTIONTAIL<&"
		q := model.Question{ID: id, Objective: o.ID, Scope: "n-1", ScopeKind: "node", Kind: model.QuestionCustom, Text: "Visible question\nDO NOT PRINT TEXT " + strings.Repeat("t", 300) + "TEXTTAIL", Options: []string{option, "", "reject"}}
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before := snapshotHome(t, home)
		code, out, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("code %d: %s", code, stderr)
		}
		var view objectivePendingView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatal(err)
		}
		if len(view.PendingQuestions) != 1 {
			t.Fatalf("questions %+v", view.PendingQuestions)
		}
		got := view.PendingQuestions[0]
		if got.ID != id || got.Text != "Visible question" || len(got.Options) != 3 || got.Options[0] != option || got.Options[1] != "" || got.Options[2] != "reject" {
			t.Fatalf("question %+v", got)
		}
		if !strings.Contains(out, "IDTAIL") || !strings.Contains(out, "OPTIONTAIL<&") || strings.Contains(out, "TEXTTAIL") || strings.Contains(out, `\u003c`) {
			t.Fatalf("json bytes: %s", out)
		}
		code, text, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending")
		if code != 0 || stderr != "" {
			t.Fatalf("text code %d: %s", code, stderr)
		}
		for _, unwanted := range []string{"IDTAIL", "OPTIONTAIL", "TEXTTAIL", "DO NOT PRINT"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("text leaked %s\n%s", unwanted, text)
			}
		}
		if !strings.Contains(text, "q-exact") || !strings.Contains(text, "Visible question") || !strings.Contains(text, "keep,reject") {
			t.Fatalf("text clipped too much: %s", text)
		}
		assertHomeUnchanged(t, before, snapshotHome(t, home))
		db = openBriefDB(t, home)
		stored, err := db.GetQuestion(ctx, id)
		if err != nil || stored.Answer != "" || stored.Text != q.Text || len(stored.Options) != 3 || stored.Options[0] != option {
			t.Fatalf("stored question changed: %+v %v", stored, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("merge order and default opener", func(t *testing.T) {
		home := t.TempDir()
		ctx := context.Background()
		db := openBriefDB(t, home)
		o := model.Objective{ID: "o-sort", Project: "p-sort", Title: "Sort target", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
		if err := db.CreateProject(ctx, &model.Project{ID: o.Project}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateObjective(ctx, &o); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateQuestion(ctx, &model.Question{ID: "q-sort", Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionCustom, Text: "Need a decision", Options: []string{"yes", "no"}}); err != nil {
			t.Fatal(err)
		}
		base := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
		for i := 0; i <= 10; i++ {
			id := fmt.Sprintf("c-%02d", i)
			card := model.Card{ID: id, Objective: o.ID, Title: id, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardMerged}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			ended := base.Add(time.Duration(i) * time.Hour)
			if i == 2 {
				ended = base.Add(time.Hour)
			}
			if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-" + id, Card: id, Index: 1, EndedAt: ended}); err != nil {
				t.Fatal(err)
			}
		}
		start := model.Card{ID: "m-start", Objective: o.ID, Title: "Started later", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardMerged}
		if err := db.CreateCard(ctx, &start); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a-start", Card: start.ID, Index: 1, StartedAt: base.Add(100 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		blocked := []model.Card{
			{ID: "n-b", Objective: o.ID, Title: "later input", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardNeedsInput, WaitReason: "need b"},
			{ID: "f-b", Objective: o.ID, Title: "later fail", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardFailed},
			{ID: "n-a", Objective: o.ID, Title: "earlier input", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardNeedsInput, WaitReason: "need a"},
			{ID: "f-a", Objective: o.ID, Title: "earlier fail", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardFailed},
			{ID: "c-ready", Objective: o.ID, Title: "Still running", Kind: model.KindDev, Tier: model.TierT1, Status: model.CardReady},
		}
		for i := range blocked {
			if err := db.CreateCard(ctx, &blocked[i]); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		code, resume, stderr := runMain(t, "--home", home, "objective", "brief", o.ID)
		if code != 0 || stderr != "" {
			t.Fatalf("default code %d: %s", code, stderr)
		}
		const opener = "o-sort\tSort target\nproject\tp-sort\nphase\tawaiting_approval\t(status: active)\n"
		if !strings.HasPrefix(resume, opener) {
			t.Fatalf("opener\n%s", resume)
		}
		code, resumeJSON, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--json")
		if code != 0 || stderr != "" || strings.Contains(resumeJSON, "pending_questions") || strings.Contains(resumeJSON, "recent_merged") || !strings.Contains(resumeJSON, `"phase": "awaiting_approval"`) {
			t.Fatalf("default json code %d %s %s", code, stderr, resumeJSON)
		}

		before := snapshotHome(t, home)
		code, out, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("pending code %d: %s", code, stderr)
		}
		var view objectivePendingView
		if err := json.Unmarshal([]byte(out), &view); err != nil {
			t.Fatal(err)
		}
		gotBlocked := make([]string, len(view.BlockedCards))
		for i, card := range view.BlockedCards {
			gotBlocked[i] = card.ID
		}
		if view.BlockedCardsTotal != 4 || strings.Join(gotBlocked, ",") != "n-a,n-b,f-a,f-b" {
			t.Fatalf("blocked %d %+v", view.BlockedCardsTotal, gotBlocked)
		}
		gotMerged := make([]string, len(view.RecentMerged))
		for i, card := range view.RecentMerged {
			gotMerged[i] = card.ID
		}
		wantMerged := []string{"m-start", "c-10", "c-09", "c-08", "c-07", "c-06", "c-05", "c-04", "c-03", "c-02"}
		if view.RecentMergedTotal != 12 || strings.Join(gotMerged, ",") != strings.Join(wantMerged, ",") {
			t.Fatalf("merged total %d %+v", view.RecentMergedTotal, gotMerged)
		}
		code, text, stderr := runMain(t, "--home", home, "objective", "brief", o.ID, "--pending")
		if code != 0 || stderr != "" || !strings.Contains(text, "recent merged\t10 shown / 12 total\n") || strings.Contains(text, "c-01") || strings.Contains(text, "c-00") || strings.Contains(text, "Still running") {
			t.Fatalf("text code %d %s\n%s", code, stderr, text)
		}
		if strings.Index(text, "m-start") > strings.Index(text, "c-10") || strings.Index(text, "n-a") > strings.Index(text, "f-a") {
			t.Fatalf("text order\n%s", text)
		}
		assertHomeUnchanged(t, before, snapshotHome(t, home))
	})
}

func snapshotHome(t *testing.T, home string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		path := filepath.Join(home, entry.Name())
		if entry.IsDir() {
			out[entry.Name()] = nil
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[entry.Name()] = body
	}
	return out
}

func assertHomeUnchanged(t *testing.T, before, after map[string][]byte) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("home files changed: before %d after %d (%v vs %v)", len(before), len(after), homeFileNames(before), homeFileNames(after))
	}
	for name, body := range before {
		got, ok := after[name]
		if !ok {
			t.Fatalf("home lost %s", name)
		}
		if strings.HasSuffix(name, "-shm") {
			continue
		}
		if !bytes.Equal(body, got) {
			t.Fatalf("%s changed (%d bytes to %d)", name, len(body), len(got))
		}
	}
}

func homeFileNames(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	return names
}

func immutableSchemaVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", importFixtureURI(path, "mode=ro&immutable=1"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

type pinnedDecision struct {
	question string
	id       string
	ts       time.Time
}

// pinObjectiveDecisions replaces live decision stamps with one explicit row per answer.
// A repeated answer must leave a single row, so each update matches exactly one event.
func pinObjectiveDecisions(t *testing.T, home string, rows []pinnedDecision) {
	t.Helper()
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(home, "cardex.db"))+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, row := range rows {
		body, err := json.Marshal(struct {
			Question string `json:"question"`
		}{row.question})
		if err != nil {
			t.Fatal(err)
		}
		res, err := raw.Exec(
			`UPDATE events SET id=?, ts=? WHERE event_type=? AND data=?`,
			row.id, row.ts.UTC().Format(time.RFC3339Nano), model.EventObjectiveDecision, string(body))
		if err != nil {
			t.Fatal(err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("decision %s updated %d rows", row.question, n)
		}
	}
}
