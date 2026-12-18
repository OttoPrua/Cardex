package loop

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestMonotonicQIDAfterDropPersists(t *testing.T) {
	ctx := context.Background()
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := model.DesignNode{ID: "n-qid", Objective: obj.ID, Layer: model.LayerModule, DocPath: "docs/a.md", Status: model.NodeDrafting}
	if err := st.CreateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}
	q1, ok := addOpenQuestion(&node, "模块 A 的初始化顺序是什么", model.OQFact)
	if !ok || q1.ID != "Q1" {
		t.Fatalf("q1=%+v ok=%v", q1, ok)
	}
	q2, ok := addOpenQuestion(&node, "模块 B 的超时配置是多少", model.OQFact)
	if !ok || q2.ID != "Q2" {
		t.Fatalf("q2=%+v ok=%v", q2, ok)
	}
	dropOpenQuestion(&node, "Q2")
	if err := st.UpdateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}
	reloaded, err := st.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	q3, ok := addOpenQuestion(&reloaded, "模块 C 的重试策略如何设计", model.OQDecision)
	if !ok || q3.ID != "Q3" {
		t.Fatalf("expected monotonic Q3 after dropping Q2, got %+v ok=%v", q3, ok)
	}
}

func TestNearDuplicateQuestionDedup(t *testing.T) {
	node := model.DesignNode{ID: "n-dup"}
	if _, added := addOpenQuestion(&node, "数据库迁移版本号目前是多少？", model.OQFact); !added {
		t.Fatal("first question should be added")
	}
	if _, added := addOpenQuestion(&node, "数据库迁移版本号目前是多少", model.OQFact); added {
		t.Fatal("punctuation variant should be deduped")
	}
	if _, added := addOpenQuestion(&node, "当前数据库迁移版本号是多少？", model.OQFact); added {
		t.Fatal("near-duplicate phrasing should be deduped")
	}
	if _, added := addOpenQuestion(&node, "HTTP 路由鉴权中间件放在哪个包？", model.OQFact); !added {
		t.Fatal("distinct question should be added")
	}
	if len(node.OpenQuestions) != 2 {
		t.Fatalf("expected 2 questions, got %d: %+v", len(node.OpenQuestions), node.OpenQuestions)
	}
}

func TestOpenQuestionsHardCapHoldsDesign(t *testing.T) {
	ctx := context.Background()
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := model.DesignNode{ID: "n-cap", Objective: obj.ID, Layer: model.LayerModule, DocPath: "docs/cap.md", Status: model.NodeDrafting}
	if err := st.CreateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}
	card := model.Card{Objective: obj.ID, Node: node.ID, Kind: model.KindDesign, Title: "设计", Tier: model.TierT1, Status: model.CardRunning}
	if err := st.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("## 开放问题\n")
	topics := []string{"鉴权", "缓存", "限流", "重试", "监控", "日志", "路由", "备份", "迁移", "并发", "超时", "压缩", "加密", "签名", "分片", "审计", "告警", "灰度"}
	for i, tp := range topics {
		fmt.Fprintf(&b, "- [decision] 子系统 %02d 的 %s 策略需要如何落地？\n", i+1, tp)
	}
	deps := Deps{Store: st}
	if err := deps.applyDesign(ctx, obj, card, b.String()); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetNode(ctx, node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.OpenQuestions) != maxActiveOpenQuestions {
		t.Fatalf("expected %d open questions, got %d", maxActiveOpenQuestions, len(got.OpenQuestions))
	}
	if got.DesignHoldReason != designQuestionsOverflow {
		t.Fatalf("DesignHoldReason = %q, want %q", got.DesignHoldReason, designQuestionsOverflow)
	}
}

func TestObjectiveFactCrossNodeSharingAndScope(t *testing.T) {
	ctx := context.Background()
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	sharedQ := "仓库默认 Go 测试命令是什么"
	localQ := "本模块的入口文件在哪个路径"

	nodeA := model.DesignNode{
		ID: "n-a", Objective: obj.ID, Layer: model.LayerModule, DocPath: "docs/a.md", Status: model.NodeDrafting,
		OpenQuestions: model.OpenQuestionList{
			{ID: "Q1", Text: sharedQ, Type: model.OQFact, Status: model.OQOpen},
			{ID: "Q2", Text: localQ, Type: model.OQFact, Status: model.OQOpen},
		},
	}
	nodeB := model.DesignNode{
		ID: "n-b", Objective: obj.ID, Layer: model.LayerModule, DocPath: "docs/b.md", Status: model.NodeDrafting,
		OpenQuestions: model.OpenQuestionList{
			{ID: "Q1", Text: sharedQ, Type: model.OQFact, Status: model.OQOpen},
			{ID: "Q2", Text: localQ, Type: model.OQFact, Status: model.OQOpen},
		},
	}
	if err := st.CreateNode(ctx, &nodeA); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateNode(ctx, &nodeB); err != nil {
		t.Fatal(err)
	}

	deps := Deps{Store: st}
	if err := deps.dispatchResearch(ctx, obj); err != nil {
		t.Fatal(err)
	}
	cards, err := st.ListCards(ctx, obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	var cardA, cardB model.Card
	for _, c := range cards {
		if c.Kind == model.KindResearch {
			if c.Node == "n-a" {
				cardA = c
			} else if c.Node == "n-b" {
				cardB = c
			}
		}
	}
	if cardA.ID == "" || cardB.ID == "" {
		t.Fatalf("expected research cards for n-a and n-b, got %+v", cards)
	}
	// n-b's research card must only ask its node-local Q2, not the shared Q1 already in-flight on n-a.
	if strings.Contains(cardB.Body, sharedQ) {
		t.Fatalf("n-b duplicated in-flight shared fact in body: %s", cardB.Body)
	}
	if !strings.Contains(cardB.Body, localQ) {
		t.Fatalf("n-b should still research its own relative-pronoun fact: %s", cardB.Body)
	}

	// Absorb n-a's research card -> should fan out sharedQ answer to n-b immediately, but NOT localQ!
	ansA := "## 事实\n### Q1\n结论: 运行 go test ./...\n依据: Makefile\n置信度: 高\n### Q2\n结论: cmd/a/main.go\n依据: cmd/a\n置信度: 高\n"
	if err := deps.absorbResearch(ctx, obj, cardA, ansA, "abc123"); err != nil {
		t.Fatal(err)
	}
	gotB, err := st.GetNode(ctx, "n-b")
	if err != nil {
		t.Fatal(err)
	}
	if gotB.OpenQuestions[0].Status != model.OQAnswered || !strings.Contains(gotB.OpenQuestions[0].Answer, "运行 go test ./...") {
		t.Fatalf("n-b shared Q1 not fanned out: %+v", gotB.OpenQuestions[0])
	}
	if gotB.OpenQuestions[1].Status == model.OQAnswered {
		t.Fatalf("n-b local Q2 was falsely overwritten by n-a: %+v", gotB.OpenQuestions[1])
	}

	// A third node n-c asking sharedQ later should reuse immediately with zero new research cards.
	nodeC := model.DesignNode{
		ID: "n-c", Objective: obj.ID, Layer: model.LayerModule, DocPath: "docs/c.md", Status: model.NodeDrafting,
		OpenQuestions: model.OpenQuestionList{{ID: "Q1", Text: sharedQ, Type: model.OQFact, Status: model.OQOpen}},
	}
	if err := st.CreateNode(ctx, &nodeC); err != nil {
		t.Fatal(err)
	}
	if err := deps.dispatchResearch(ctx, obj); err != nil {
		t.Fatal(err)
	}
	gotC, err := st.GetNode(ctx, "n-c")
	if err != nil {
		t.Fatal(err)
	}
	if gotC.OpenQuestions[0].Status != model.OQAnswered || !strings.Contains(gotC.OpenQuestions[0].Answer, "运行 go test ./...") {
		t.Fatalf("n-c did not reuse cached objective fact: %+v", gotC.OpenQuestions[0])
	}
	cardsAfter, err := st.ListCards(ctx, obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cardsAfter {
		if c.Node == "n-c" && c.Kind == model.KindResearch {
			t.Fatalf("unexpected duplicate research card created for n-c: %+v", c)
		}
	}
}
