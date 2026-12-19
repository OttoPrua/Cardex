package loop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1GuardManualDevBlocksNewDiscovery(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())

	t.Run("manual_dev_blocks", func(t *testing.T) {
		st := openLoop(t)
		obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
		seedCard(t, st, obj.ID, "", model.KindDev, model.CardReady, "手工开发任务")
		if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
		cards := cardsOf(t, st, obj.ID)
		if len(cards) != 1 || cards[0].Kind != model.KindDev {
			t.Fatalf("expected no inventory card with manual dev present, got %+v", cards)
		}
	})

	t.Run("pure_objective_starts", func(t *testing.T) {
		st := openLoop(t)
		obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
		if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
		cards := cardsOf(t, st, obj.ID)
		if len(cards) != 1 || cards[0].Kind != model.KindResearch {
			t.Fatalf("expected pure objective to start inventory card, got %+v", cards)
		}
	})

	t.Run("existing_discovery_finishes", func(t *testing.T) {
		st := openLoop(t)
		obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
		seedCard(t, st, obj.ID, "", model.KindDev, model.CardReady, "手工开发任务")
		inv := &model.Card{
			Objective: obj.ID,
			Kind:      model.KindResearch,
			Title:     "代码库盘点",
			Body:      "盘点 Q0",
			Tier:      model.TierT2,
			Status:    model.CardDone,
		}
		if err := st.CreateCard(t.Context(), inv); err != nil {
			t.Fatal(err)
		}
		q0Raw, err := json.Marshal(model.OpenQuestion{
			ID:     "Q0",
			Text:   "现状盘点",
			Type:   model.OQFact,
			Status: model.OQAnswered,
			Answer: "已完成盘点",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEvent(t.Context(), &model.Event{
			Entity: "card:" + inv.ID,
			Type:   evAbsorbed,
			Data:   q0Raw,
		}); err != nil {
			t.Fatal(err)
		}
		if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
		nodes, err := st.ListNodes(t.Context(), obj.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(nodes) != 1 || nodes[0].Layer != model.LayerDirection {
			t.Fatalf("expected existing inventory to finish into direction node, got %+v", nodes)
		}
	})
}

func TestS1GuardResearchBatchGatedAndCountedOnce(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	st := openLoop(t)
	d := depsOf(st)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)
	node.OpenQuestions = model.OpenQuestionList{
		{ID: "Q1", Text: "检查本地路由实现", Type: model.OQFact, Status: model.OQOpen},
		{ID: "Q2", Text: "[fact web] 查询外部文档", Type: model.OQFact, Status: model.OQOpen},
	}
	if err := st.UpdateNode(t.Context(), &node); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	ctx := WithClock(t.Context(), now)
	if err := d.dispatchResearch(ctx, obj); err != nil {
		t.Fatal(err)
	}
	cards := cardsOf(t, st, obj.ID)
	if len(cards) != 2 {
		t.Fatalf("expected 2 research cards (local + web), got %d", len(cards))
	}
	events, err := st.ListEvents(ctx, "node:"+node.ID)
	if err != nil {
		t.Fatal(err)
	}
	dispatches := 0
	for _, e := range events {
		if e.Type == designDispatched {
			dispatches++
		}
	}
	if dispatches != 1 {
		t.Fatalf("expected 1 designDispatched event for multi-card research batch, got %d", dispatches)
	}

	// Mark prior research cards done and add 2 more dispatches in the 10m window to hit limit (3).
	for i := range cards {
		cards[i].Status = model.CardDone
		if err := st.UpdateCard(ctx, &cards[i]); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := st.AppendEvent(ctx, &model.Event{
			Entity: "node:" + node.ID,
			Type:   designDispatched,
			TS:     now.Add(time.Duration(i+1) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}

	node = nodeOf(t, st, node.ID)
	node.OpenQuestions = append(node.OpenQuestions, model.OpenQuestion{
		ID: "Q3", Text: "检查另一个本地文件", Type: model.OQFact, Status: model.OQOpen,
	})
	if err := st.UpdateNode(ctx, &node); err != nil {
		t.Fatal(err)
	}

	// Within 10m window: rate limit must block dispatch.
	if err := d.dispatchResearch(WithClock(t.Context(), now.Add(5*time.Minute)), obj); err != nil {
		t.Fatal(err)
	}
	if got := len(cardsOf(t, st, obj.ID)); got != 2 {
		t.Fatalf("expected rate limit to block 4th batch in 10m, got %d cards", got)
	}

	if got := nodeOf(t, st, node.ID).DesignHoldReason; got != designRate {
		t.Fatalf("expected node held with %q after rate limit, got %q", designRate, got)
	}
	// Answer "恢复" while still inside 10m window -> must wait out window.
	qs, err := st.ListQuestions(t.Context(), obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range qs {
		if qs[i].Scope == node.ID && qs[i].Kind == model.QuestionBreaker {
			qs[i].Answer = "恢复"
			if err := st.UpdateQuestion(t.Context(), &qs[i]); err != nil {
				t.Fatal(err)
			}
		}
	}
	cur := nodeOf(t, st, node.ID)
	if err := d.resumeDesign(WithClock(t.Context(), now.Add(5*time.Minute)), &cur, qs); err != nil {
		t.Fatal(err)
	}
	if nodeOf(t, st, node.ID).DesignHoldReason != designRate {
		t.Fatal("rate limit hold must wait out 10m window even after 恢复 answer")
	}

	// After 10m window expires: resumeDesign unlocks and dispatch creates 3rd card.
	cur = nodeOf(t, st, node.ID)
	if err := d.resumeDesign(WithClock(t.Context(), now.Add(13*time.Minute)), &cur, qs); err != nil {
		t.Fatal(err)
	}
	if got := nodeOf(t, st, node.ID).DesignHoldReason; got != "" {
		t.Fatalf("expected rate limit hold to clear after 10m window, got %q", got)
	}
	if err := d.dispatchResearch(WithClock(t.Context(), now.Add(13*time.Minute)), obj); err != nil {
		t.Fatal(err)
	}
	if got := len(cardsOf(t, st, obj.ID)); got != 3 {
		t.Fatalf("expected dispatch after 10m window + resume to create 3rd card, got %d", got)
	}
}

func TestS1GuardResearchHeldStillReusesAnsweredFacts(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	st := openLoop(t)
	d := depsOf(st)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)
	qText := "当前配置路径在哪里"
	fk := objectiveFactKey(node, qText)
	if err := st.UpsertObjectiveFact(t.Context(), model.ObjectiveFact{
		ObjectiveID:  obj.ID,
		FactKey:      fk,
		QuestionText: qText,
		Answer:       "/etc/cardex/config.json",
		Evidence:     "config.go:10",
		Status:       "answered",
	}); err != nil {
		t.Fatal(err)
	}
	node.DesignHoldReason = designStagnant
	node.OpenQuestions = model.OpenQuestionList{
		{ID: "Q1", Text: qText, Type: model.OQFact, Status: model.OQOpen},
		{ID: "Q2", Text: "全新未回答问题", Type: model.OQFact, Status: model.OQOpen},
	}
	if err := st.UpdateNode(t.Context(), &node); err != nil {
		t.Fatal(err)
	}
	if err := d.dispatchResearch(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	if got := len(cardsOf(t, st, obj.ID)); got != 0 {
		t.Fatalf("held node must not spawn research cards, got %d", got)
	}
	updated := nodeOf(t, st, node.ID)
	if updated.OpenQuestions[0].Status != model.OQAnswered {
		t.Fatalf("expected reused fact Q1 to be persisted as answered, got %+v", updated.OpenQuestions[0])
	}
	if updated.OpenQuestions[1].Status != model.OQOpen {
		t.Fatalf("expected uncached Q2 to remain open while held, got %+v", updated.OpenQuestions[1])
	}
}

func TestS1GuardApplyDesignSpikeSelfExclusionOverflowAndResumeBackfill(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	st := openLoop(t)
	d := depsOf(st)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)

	// 1. Absorbing a running design card must not self-block spike creation.
	designCard := seedCard(t, st, obj.ID, node.ID, model.KindDesign, model.CardRunning, "")
	result := "## 开放问题\n- [experiment] 验证并发吞吐上限\n"
	if err := d.applyDesign(t.Context(), obj, designCard, result); err != nil {
		t.Fatal(err)
	}
	spikes := 0
	for _, c := range cardsOf(t, st, obj.ID) {
		if c.Kind == model.KindSpike {
			spikes++
		}
	}
	if spikes != 1 {
		t.Fatalf("expected absorbing design card to spawn 1 spike without self-blocking, got %d", spikes)
	}

	// 2. Overflow (>=15 active open questions) holds node and spawns no spike or child.
	node2 := seedNode(t, st, obj.ID, "", model.LayerModule)
	for i := 0; i < maxActiveOpenQuestions; i++ {
		node2.OpenQuestions = append(node2.OpenQuestions, model.OpenQuestion{
			ID: "Q" + string(rune('A'+i)), Text: "existing", Type: model.OQFact, Status: model.OQOpen,
		})
	}
	if err := st.UpdateNode(t.Context(), &node2); err != nil {
		t.Fatal(err)
	}
	designCard2 := seedCard(t, st, obj.ID, node2.ID, model.KindDesign, model.CardRunning, "")
	overflowResult := "## 开放问题\n- [experiment] 溢出问题\n\n## 子节点\n- [detail] 子模块一\n"
	if err := d.applyDesign(t.Context(), obj, designCard2, overflowResult); err != nil {
		t.Fatal(err)
	}
	gotNode2 := nodeOf(t, st, node2.ID)
	if gotNode2.DesignHoldReason != designQuestionsOverflow {
		t.Fatalf("expected open_questions_overflow hold, got %q", gotNode2.DesignHoldReason)
	}
	for _, c := range cardsOf(t, st, obj.ID) {
		if c.Node == node2.ID && c.Kind == model.KindSpike {
			t.Fatalf("overflowed node must not spawn spike card: %+v", c)
		}
	}
	allNodes, err := st.ListNodes(t.Context(), obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(allNodes) != 2 {
		t.Fatalf("overflowed node must not create child nodes, got %d nodes", len(allNodes))
	}

	// 3. Held node with open experiment question: wrong answer stays held; "恢复" unlocks and backfills spike once.
	node3 := seedNode(t, st, obj.ID, "", model.LayerModule)
	node3.OpenQuestions = model.OpenQuestionList{
		{ID: "Q1", Text: "恢复后需要补派的实验", Type: model.OQExperiment, Status: model.OQOpen},
	}
	if err := st.UpdateNode(t.Context(), &node3); err != nil {
		t.Fatal(err)
	}
	if err := d.holdDesign(t.Context(), &node3, designLimit); err != nil {
		t.Fatal(err)
	}
	qs, err := st.ListQuestions(t.Context(), obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	var holdQ model.Question
	for _, q := range qs {
		if q.Scope == node3.ID && q.Kind == model.QuestionBreaker {
			holdQ = q
		}
	}
	if holdQ.ID == "" {
		t.Fatal("expected hold question for node3")
	}
	holdQ.Answer = "保持暂停"
	if err := st.UpdateQuestion(t.Context(), &holdQ); err != nil {
		t.Fatal(err)
	}
	if err := d.progressNodes(t.Context(), obj, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if nodeOf(t, st, node3.ID).DesignHoldReason == "" {
		t.Fatal("non-恢复 answer must not unlock design hold")
	}

	holdQ.Answer = "恢复"
	if err := st.UpdateQuestion(t.Context(), &holdQ); err != nil {
		t.Fatal(err)
	}
	if err := d.progressNodes(t.Context(), obj, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	if nodeOf(t, st, node3.ID).DesignHoldReason != "" {
		t.Fatal("恢复 answer must unlock design hold")
	}
	node3Spikes := 0
	for _, c := range cardsOf(t, st, obj.ID) {
		if c.Node == node3.ID && c.Kind == model.KindSpike {
			node3Spikes++
		}
	}
	if node3Spikes != 1 {
		t.Fatalf("expected 1 backfilled spike after resume, got %d", node3Spikes)
	}
	// Running progressNodes again must deduplicate by question ID.
	if err := d.progressNodes(t.Context(), obj, map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	node3Spikes = 0
	for _, c := range cardsOf(t, st, obj.ID) {
		if c.Node == node3.ID && c.Kind == model.KindSpike {
			node3Spikes++
		}
	}
	if node3Spikes != 1 {
		t.Fatalf("expected spike backfill deduplicated by question, got %d", node3Spikes)
	}
}

func TestS1GuardMaxNodesConfigAndHold(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)

	// Empty config -> unlimited (0), no warnings.
	if cfg := LoadConfig(home); cfg.MaxNodes != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("empty config MaxNodes=%d warnings=%v", cfg.MaxNodes, cfg.Warnings)
	}

	// max_nodes: 0 -> unlimited (0), no warnings.
	cfgPath := filepath.Join(home, "config.json")
	rawZero, _ := json.Marshal(map[string]any{"loop": map[string]any{"max_nodes": 0}})
	if err := os.WriteFile(cfgPath, rawZero, 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg := LoadConfig(home); cfg.MaxNodes != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("zero config MaxNodes=%d warnings=%v", cfg.MaxNodes, cfg.Warnings)
	}

	// max_nodes: 2 -> parsed cleanly, enforces limit after dedup.
	rawTwo, _ := json.Marshal(map[string]any{"loop": map[string]any{"max_nodes": 2}})
	if err := os.WriteFile(cfgPath, rawTwo, 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg := LoadConfig(home); cfg.MaxNodes != 2 || len(cfg.Warnings) != 0 {
		t.Fatalf("max_nodes=2 got MaxNodes=%d warnings=%v", cfg.MaxNodes, cfg.Warnings)
	}

	st := openLoop(t)
	d := depsOf(st)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	parent := seedNode(t, st, obj.ID, "", model.LayerDirection)
	existingChild := seedNode(t, st, obj.ID, parent.ID, model.LayerModule)
	existingChild.Title = "已存在子节点"
	if err := st.UpdateNode(t.Context(), &existingChild); err != nil {
		t.Fatal(err)
	}

	// Duplicate child spec must dedup without triggering hold!
	created, err := d.createChild(t.Context(), obj, parent, childSpec{layer: model.LayerModule, title: "已存在子节点"})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("duplicate child should not be created")
	}
	if got := nodeOf(t, st, parent.ID).DesignHoldReason; got != "" {
		t.Fatalf("duplicate child dedup should not trigger hold, got %q", got)
	}

	// Distinct 3rd node exceeds max_nodes=2 -> holds parent and does not create child.
	created, err = d.createChild(t.Context(), obj, parent, childSpec{layer: model.LayerModule, title: "超限子节点"})
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("child exceeding max_nodes should not be created")
	}
	if got := nodeOf(t, st, parent.ID).DesignHoldReason; got != designNodesLimit {
		t.Fatalf("expected parent held with %q, got %q", designNodesLimit, got)
	}
	nodes, err := st.ListNodes(t.Context(), obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("expected node count to stay at 2, got %d", len(nodes))
	}
}
