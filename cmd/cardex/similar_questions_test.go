package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestSimilarQuestionsReadOnlyChineseEnglishAndUnrelatedNodes(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o-1", "--project", "p1", "--title", "one")
	mustHome(t, home, "objective", "add", "--id", "o-2", "--project", "p1", "--title", "two")

	withDB(t, home, func(db *store.Store) {
		ctx := t.Context()
		nodes := []model.DesignNode{
			{
				ID: "n-a", Objective: "o-1", Layer: model.LayerModule, Status: model.NodeDrafting,
				OpenQuestions: model.OpenQuestionList{
					{ID: "Q1", Text: "数据库迁移版本号目前是多少？", Type: model.OQFact, Status: model.OQOpen},
					{ID: "Q2", Text: "当前数据库迁移版本号是多少？", Type: model.OQFact, Status: model.OQOpen},
					{ID: "Q3", Text: "HTTP 路由鉴权中间件放在哪个包？", Type: model.OQFact, Status: model.OQOpen},
					{ID: "Q4", Text: "How should the cache timeout be set?", Type: model.OQDecision, Status: model.OQOpen},
					{ID: "Q5", Text: "What should the cache timeout setting be?", Type: model.OQDecision, Status: model.OQOpen},
					{ID: "Q6", Text: "How should the log sampling rate be set?", Type: model.OQDecision, Status: model.OQOpen},
				},
			},
			{
				ID: "n-b", Objective: "o-1", Layer: model.LayerModule, Status: model.NodeDrafting,
				OpenQuestions: model.OpenQuestionList{
					{ID: "Q1", Text: "当前数据库迁移版本号是多少", Type: model.OQFact, Status: model.OQOpen},
				},
			},
			{
				ID: "n-c", Objective: "o-2", Layer: model.LayerModule, Status: model.NodeDrafting,
				OpenQuestions: model.OpenQuestionList{
					{ID: "Q1", Text: "数据库迁移版本号目前是多少？", Type: model.OQFact, Status: model.OQOpen},
					{ID: "Q2", Text: "当前数据库迁移版本号是多少？", Type: model.OQFact, Status: model.OQOpen},
				},
			},
		}
		for i := range nodes {
			if err := db.CreateNode(ctx, &nodes[i]); err != nil {
				t.Fatal(err)
			}
		}
	})

	before := snapshotHome(t, home)
	beforeNodes := nodeQuestionSnapshot(t, home)
	code, out, stderr := callCLI(t, []string{"--home", home, "--json", "node", "similar-questions"})
	if code != 0 || stderr != "" {
		t.Fatalf("similar-questions: %d %s", code, stderr)
	}
	assertHomeUnchanged(t, before, snapshotHome(t, home))
	if got := nodeQuestionSnapshot(t, home); got != beforeNodes {
		t.Fatal("similar-questions mutated stored open questions")
	}

	var report loop.SimilarQuestionReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	if report.Counts.Groups == 0 {
		t.Fatalf("expected groups, got %s", out)
	}

	var sawChinese, sawEnglish, sawCrossNode bool
	for _, g := range report.Groups {
		ids := map[string]bool{}
		nodes := map[string]bool{}
		objectives := map[string]bool{}
		for _, q := range g.Questions {
			ids[q.Node+"/"+q.ID] = true
			nodes[q.Node] = true
			objectives[q.Objective] = true
			if strings.Contains(q.Text, "鉴权") || strings.Contains(q.Text, "sampling") {
				if g.Scope == "node" && g.Node == "n-a" && (ids["n-a/Q1"] || ids["n-a/Q4"]) {
					t.Fatalf("dissimilar question mixed into similar group: %+v", g)
				}
			}
		}
		if len(objectives) != 1 {
			t.Fatalf("group crossed objectives: %+v", g)
		}
		if g.Objective == "o-1" && g.Scope == "node" && g.Node == "n-a" && ids["n-a/Q1"] && ids["n-a/Q2"] && !ids["n-a/Q3"] {
			sawChinese = true
		}
		if g.Objective == "o-1" && g.Scope == "node" && g.Node == "n-a" && ids["n-a/Q4"] && ids["n-a/Q5"] && !ids["n-a/Q6"] {
			sawEnglish = true
		}
		if g.Objective == "o-1" && g.Scope == "objective" && nodes["n-a"] && nodes["n-b"] && !nodes["n-c"] {
			sawCrossNode = true
		}
		if nodes["n-c"] && (nodes["n-a"] || nodes["n-b"]) {
			t.Fatalf("unrelated objective grouped together: %+v", g)
		}
	}
	if !sawChinese {
		t.Fatalf("missing Chinese similar group: %s", out)
	}
	if !sawEnglish {
		t.Fatalf("missing English similar group: %s", out)
	}
	if !sawCrossNode {
		t.Fatalf("missing same-objective cross-node group: %s", out)
	}

	code, filtered, stderr := callCLI(t, []string{"--home", home, "--json", "node", "similar-questions", "--objective", "o-2"})
	if code != 0 || stderr != "" {
		t.Fatalf("objective filter: %d %s", code, stderr)
	}
	var onlyTwo loop.SimilarQuestionReport
	if err := json.Unmarshal([]byte(filtered), &onlyTwo); err != nil {
		t.Fatal(err)
	}
	for _, g := range onlyTwo.Groups {
		if g.Objective != "o-2" {
			t.Fatalf("objective filter leaked %+v", g)
		}
	}

	code, text, stderr := callCLI(t, []string{"--home", home, "node", "similar-questions", "--node", "n-a"})
	if code != 0 || stderr != "" {
		t.Fatalf("text report: %d %s", code, stderr)
	}
	if !strings.Contains(text, "数据库迁移版本号目前是多少？") || !strings.Contains(text, "cache timeout") {
		t.Fatalf("compact text missing questions:\n%s", text)
	}
	if strings.Contains(text, "n-c") {
		t.Fatalf("node filter leaked unrelated node:\n%s", text)
	}
}

func TestSimilarQuestionsDoesNotCreateHomeOrWrite(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-home")
	code, _, stderr := callCLI(t, []string{"--home", missing, "node", "similar-questions"})
	if code != 1 || !strings.Contains(stderr, "database does not exist") {
		t.Fatalf("missing db: %d %s", code, stderr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("similar-questions created a home: %v", err)
	}

	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "live")
	beforeCards := mustHome(t, home, "--json", "card", "list")
	beforeQuestions := mustHome(t, home, "--json", "question", "list")
	beforeEvents := eventCount(t, home)
	mustHome(t, home, "node", "similar-questions", "--json")
	if mustHome(t, home, "--json", "card", "list") != beforeCards {
		t.Fatal("similar-questions mutated cards")
	}
	if mustHome(t, home, "--json", "question", "list") != beforeQuestions {
		t.Fatal("similar-questions mutated questions")
	}
	if eventCount(t, home) != beforeEvents {
		t.Fatal("similar-questions mutated events")
	}

	code, _, errb := callCLI(t, []string{"--home", home, "node", "similar-questions", "unexpected"})
	if code != 2 || !strings.Contains(errb, "similar-questions") {
		t.Fatalf("unexpected arg: %d %s", code, errb)
	}
}

func nodeQuestionSnapshot(t *testing.T, home string) string {
	t.Helper()
	var raw []byte
	withDB(t, home, func(db *store.Store) {
		nodes, err := db.ListNodes(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		raw, err = json.Marshal(nodes)
		if err != nil {
			t.Fatal(err)
		}
	})
	return string(raw)
}
