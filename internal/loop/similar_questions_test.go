package loop

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCompareOpenQuestionTextChineseAndEnglish(t *testing.T) {
	similar := [][2]string{
		{"数据库迁移版本号目前是多少？", "当前数据库迁移版本号是多少？"},
		{"缓存超时时间应该如何设置？", "缓存的超时时间该怎么设置？"},
		{"模块初始化顺序是什么", "模块的初始化顺序是什么？"},
		{"What is the current database migration version?", "What is the database migration version currently?"},
		{"How should the cache timeout be set?", "What should the cache timeout setting be?"},
		{"Where is the HTTP auth middleware package?", "Which package holds the HTTP auth middleware?"},
	}
	for _, pair := range similar {
		got := CompareOpenQuestionText(pair[0], pair[1])
		if !got.Similar {
			t.Errorf("expected similar: %q vs %q (%+v)", pair[0], pair[1], got)
		}
		if got.Reason == "" || got.Score <= 0 {
			t.Errorf("similar pair missing explanation: %q vs %q (%+v)", pair[0], pair[1], got)
		}
	}

	dissimilar := [][2]string{
		{"数据库迁移版本号目前是多少？", "HTTP 路由鉴权中间件放在哪个包？"},
		{"缓存超时时间应该如何设置？", "日志采样率应该如何设置？"},
		{"模块初始化顺序是什么", "模块超时配置是多少"},
		{"What is the current database migration version?", "Where is the HTTP auth middleware package?"},
		{"How should the cache timeout be set?", "How should the log sampling rate be set?"},
		{"What is the module init order?", "What is the module timeout config?"},
	}
	for _, pair := range dissimilar {
		got := CompareOpenQuestionText(pair[0], pair[1])
		if got.Similar {
			t.Errorf("expected dissimilar: %q vs %q (%+v)", pair[0], pair[1], got)
		}
	}
}

func TestGroupSimilarOpenQuestionsKeepsUnrelatedNodesSeparate(t *testing.T) {
	nodes := []model.DesignNode{
		{
			ID: "n-a", Objective: "o-1",
			OpenQuestions: model.OpenQuestionList{
				{ID: "Q1", Text: "数据库迁移版本号目前是多少？", Type: model.OQFact, Status: model.OQOpen},
				{ID: "Q2", Text: "当前数据库迁移版本号是多少？", Type: model.OQFact, Status: model.OQOpen},
				{ID: "Q3", Text: "HTTP 路由鉴权中间件放在哪个包？", Type: model.OQFact, Status: model.OQOpen},
				{ID: "Q4", Text: "已经回答的迁移版本问题", Type: model.OQFact, Status: model.OQAnswered, Answer: "12"},
			},
		},
		{
			ID: "n-b", Objective: "o-1",
			OpenQuestions: model.OpenQuestionList{
				{ID: "Q1", Text: "当前数据库迁移版本号是多少", Type: model.OQFact, Status: model.OQOpen},
				{ID: "Q2", Text: "How should the cache timeout be set?", Type: model.OQFact, Status: model.OQResearching},
			},
		},
		{
			ID: "n-c", Objective: "o-2",
			OpenQuestions: model.OpenQuestionList{
				{ID: "Q1", Text: "数据库迁移版本号目前是多少？", Type: model.OQFact, Status: model.OQOpen},
				{ID: "Q2", Text: "What is the current database migration version?", Type: model.OQFact, Status: model.OQOpen},
			},
		},
	}

	report := GroupSimilarOpenQuestions(nodes)
	if report.Counts.Groups == 0 {
		t.Fatal("expected similar groups")
	}

	var nodeGroup, crossNode bool
	for _, g := range report.Groups {
		if g.Objective == "o-2" {
			for _, q := range g.Questions {
				if q.Node != "n-c" {
					t.Fatalf("objective o-2 grouped with another objective: %+v", g)
				}
			}
		}
		if g.Scope == "node" && g.Node == "n-a" && g.Objective == "o-1" {
			ids := map[string]bool{}
			for _, q := range g.Questions {
				ids[q.ID] = true
				if q.ID == "Q3" || q.ID == "Q4" {
					t.Fatalf("dissimilar or answered question entered node group: %+v", g)
				}
			}
			if ids["Q1"] && ids["Q2"] {
				nodeGroup = true
			}
		}
		if g.Scope == "objective" && g.Objective == "o-1" {
			nodesSeen := map[string]bool{}
			for _, q := range g.Questions {
				nodesSeen[q.Node] = true
				if q.Objective != "o-1" {
					t.Fatalf("cross-objective member: %+v", g)
				}
			}
			if nodesSeen["n-a"] && nodesSeen["n-b"] {
				crossNode = true
			}
		}
		if g.Scope == "objective" && g.Objective == "o-2" {
			t.Fatalf("objective o-2 formed an unexpected cross-node group: %+v", g)
		}
	}
	if !nodeGroup {
		t.Fatalf("missing same-node Chinese similar group: %+v", report.Groups)
	}
	if !crossNode {
		t.Fatalf("missing same-objective similar group: %+v", report.Groups)
	}

	beforeText := nodes[0].OpenQuestions[0].Text
	beforeStatus := nodes[0].OpenQuestions[3].Status
	_ = GroupSimilarOpenQuestions(nodes)
	if nodes[0].OpenQuestions[0].Text != beforeText || nodes[0].OpenQuestions[3].Status != beforeStatus {
		t.Fatal("grouping mutated stored questions")
	}
}

func TestGroupSimilarOpenQuestionsEmptyAndReadOnlyShape(t *testing.T) {
	report := GroupSimilarOpenQuestions(nil)
	if report.Groups == nil || len(report.Groups) != 0 || report.Counts.Groups != 0 {
		t.Fatalf("empty report %+v", report)
	}
}
