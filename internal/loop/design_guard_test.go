package loop

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

func TestDesignNoProgressStops(t *testing.T) {
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerModule)
	ctx := WithClock(t.Context(), time.Now())
	for i := 0; i < 2; i++ {
		if err := designStep(ctx, depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
		next := readyKind(t, st, obj.ID, node.ID, model.KindDesign)
		card, err := st.GetCard(ctx, next)
		if err != nil || card.Tier != model.TierT2 || !strings.Contains(card.Title, node.ID) {
			t.Fatalf("card %+v: %v", card, err)
		}
		finishCard(t, st, next, "## 结论\n没有新的结论\n")
	}
	for i := 0; i < 5; i++ {
		if err := designStep(ctx, depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
	}
	cards, questions := cardsOf(t, st, obj.ID), questionsOf(t, st, obj.ID)
	if len(cards) != 2 || nodeOf(t, st, node.ID).DesignHoldReason != designStagnant || len(questions) != 1 || questions[0].Kind != model.QuestionBreaker {
		t.Fatalf("cards=%d questions=%+v node=%+v", len(cards), questions, nodeOf(t, st, node.ID))
	}
	if _, err := question.New(st, nil).Answer(ctx, questions[0].ID, "恢复"); err != nil {
		t.Fatal(err)
	}
	if err := designStep(ctx, depsOf(st), obj.ID); err != nil {
		t.Fatal(err)
	}
	if readyCount(t, st, obj.ID, node.ID, model.KindDesign) != 1 {
		t.Fatal("human resume did not permit another round")
	}
}

func TestPausedDesignDoesNotMultiply(t *testing.T) {
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)
	seedCard(t, st, obj.ID, node.ID, model.KindDesign, model.CardPaused, "")
	for i := 0; i < 100; i++ {
		if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(cardsOf(t, st, obj.ID)); n != 1 {
		t.Fatalf("paused design multiplied to %d cards", n)
	}
}

func TestDesignHoldBlocksAutomaticReopenReplan(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	f.setNodeStatus(f.node.ID, model.NodeReopened)
	node := nodeOf(t, f.db, f.node.ID)
	if err := depsOf(f.db).holdDesign(f.ctx, &node, designStagnant); err != nil {
		t.Fatal(err)
	}
	f.step()
	if replans := cardsKind(f, model.KindReplan); len(replans) != 0 {
		t.Fatalf("unanswered design hold dispatched a replan: %+v", replans)
	}
}

func TestDesignBreakerRunsBeforeCardCreation(t *testing.T) {
	st := openLoop(t)
	t.Setenv("CARDEX_HOME", st.Home()) // Use the default three-failure threshold.
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)
	card := seedCard(t, st, obj.ID, node.ID, model.KindDesign, model.CardFailed, "")
	for i := 0; i < 3; i++ {
		if err := st.CreateAttempt(t.Context(), &model.Attempt{Card: card.ID, Index: i, Outcome: model.OutcomeNoOutput}); err != nil {
			t.Fatal(err)
		}
	}
	if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(cardsOf(t, st, obj.ID)); n != 1 {
		t.Fatalf("breaker failed to preempt dispatch: %d cards", n)
	}
}

func TestDesignSystemPausePreventsDispatch(t *testing.T) {
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
	node := seedNode(t, st, obj.ID, "", model.LayerDirection)
	card := seedCard(t, st, obj.ID, node.ID, model.KindNormalize, model.CardPaused, "")
	d := depsOf(st)
	if err := d.noteSystemNodePause(t.Context(), card); err != nil {
		t.Fatal(err)
	}
	if err := designStep(t.Context(), d, obj.ID); err != nil {
		t.Fatal(err)
	}
	if n := len(cardsOf(t, st, obj.ID)); n != 1 {
		t.Fatalf("system pause permitted dispatch: %d cards", n)
	}
}

func TestDesignDispatchCaps(t *testing.T) {
	for _, tc := range []struct {
		name    string
		max     int
		spacing time.Duration
	}{
		{designRate, 3, time.Minute},
		{designLimit, 6, 11 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openLoop(t)
			obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
			node := seedNode(t, st, obj.ID, "", model.LayerDirection)
			start := time.Now()
			for i := 0; i <= tc.max; i++ {
				ctx := WithClock(t.Context(), start.Add(time.Duration(i)*tc.spacing))
				if err := designStep(ctx, depsOf(st), obj.ID); err != nil {
					t.Fatal(err)
				}
				if i == tc.max {
					break
				}
				id := readyKind(t, st, obj.ID, node.ID, model.KindDesign)
				card, err := st.GetCard(ctx, id)
				want := model.TierT2
				if i == 0 {
					want = model.TierT1
				}
				if err != nil || card.Tier != want {
					t.Fatalf("card tier=%s want=%s: %v", card.Tier, want, err)
				}
				finishCard(t, st, id, "## 开放问题\n- [decision] 须决定 "+id+"\n")
			}
			if n := len(cardsOf(t, st, obj.ID)); n != tc.max || nodeOf(t, st, node.ID).DesignHoldReason != tc.name {
				t.Fatalf("cap=%d cards=%d node=%+v", tc.max, n, nodeOf(t, st, node.ID))
			}
		})
	}
}

func TestBoundedResearchRecheckDispatchLimits(t *testing.T) {
	recheck := model.OpenQuestion{ID: "Q1", Type: model.OQFact, Status: model.OQOpen, Asks: 1, Text: "复查既有事实"}
	newFact := model.OpenQuestion{ID: "Q2", Type: model.OQFact, Status: model.OQOpen, Text: "调查新事实"}
	for _, tc := range []struct {
		name      string
		questions model.OpenQuestionList
		rounds    int
		allowed   bool
		hold      string
	}{
		{name: "pure recheck bypasses rate limit", questions: model.OpenQuestionList{recheck}, rounds: 3, allowed: true},
		{name: "new fact remains rate limited", questions: model.OpenQuestionList{recheck, newFact}, rounds: 3, hold: designRate},
		{name: "recheck remains round limited", questions: model.OpenQuestionList{recheck}, rounds: 6, hold: designLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("CARDEX_HOME", root+"/home")
			t.Setenv("GOCACHE", root+"/go-build")
			st := openLoop(t)
			obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeSafe)
			node := seedNode(t, st, obj.ID, "", model.LayerModule)
			node.OpenQuestions = tc.questions
			if err := st.UpdateNode(t.Context(), &node); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			for i := 0; i < tc.rounds; i++ {
				if err := st.AppendEvent(t.Context(), &model.Event{
					TS: now.Add(-time.Minute), Entity: "node:" + node.ID,
					Type: designDispatched, Data: designEventCard(fmt.Sprintf("research-%d", i)),
				}); err != nil {
					t.Fatal(err)
				}
			}
			allowed, err := depsOf(st).designDispatchAllowedExcluding(WithClock(t.Context(), now), obj, node, nil, model.KindResearch, false, "")
			if err != nil {
				t.Fatal(err)
			}
			if allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v", allowed, tc.allowed)
			}
			if got := nodeOf(t, st, node.ID).DesignHoldReason; got != tc.hold {
				t.Fatalf("DesignHoldReason = %q, want %q", got, tc.hold)
			}
		})
	}
}

func TestEmptyQuestionDoesNotBlockFreeze(t *testing.T) {
	empty := []string{"无", "暂无", "没有", "NONE", "N/A", "n/a.", "不适用", "nil", "无开放问题", "暂无开放问题", "没有开放问题",
		"No open questions", "No outstanding questions", "无影响方向冻结的开放问题", "没有影响模块冻结的问题",
		"无。以下验收条件…", "- **无**", "1) `none`", "> 没有。", "- [x] N/A", "Q7: 无", "[decision]: 无"}
	for _, text := range empty {
		if got := parseQuestionLines(text); len(got) != 0 {
			t.Errorf("sentinel %q parsed as %+v", text, got)
		}
	}
	st := openLoop(t)
	obj := seedObjective(t, st, "", model.ModeAuto, model.FreezeFast)
	node := seedNode(t, st, obj.ID, "", model.LayerModule)
	seedCard(t, st, obj.ID, node.ID, model.KindDesign, model.CardDone, "## 开放问题\n- **无影响方向冻结的开放问题**\n## 可冻结\n是\n")
	if err := designStep(t.Context(), depsOf(st), obj.ID); err != nil {
		t.Fatal(err)
	}
	if n := nodeOf(t, st, node.ID); n.Status != model.NodeFrozen || len(n.OpenQuestions) != 0 {
		t.Fatalf("sentinel prevented freeze: %+v", n)
	}
}

func TestQuestionTagsWithMarkdown(t *testing.T) {
	for _, tc := range []struct {
		text string
		kind model.OpenQuestionType
		web  bool
	}{
		{"- **[fact]** 要求", model.OQFact, false},
		{"Q1: [ FACT ] 要求", model.OQFact, false},
		{"[ Fact-Web ]： 要求", model.OQFact, true},
		{"[fact  web] 要求", model.OQFact, true},
		{"[fact_web] 要求", model.OQFact, true},
		{"- `[experiment]` 要求", model.OQExperiment, false},
		{"1) [owner] 要求", model.OQOwner, false},
		{"- [ ] Q23: __[OWNER]__ 要求", model.OQOwner, false},
		{"- [otto] 要求", model.OQOwner, false},
	} {
		got := parseQuestionLines(tc.text)
		if len(got) != 1 || got[0].qtype != tc.kind || isWebText(got[0].text) != tc.web || dedupKey(got[0].text) != "要求" {
			t.Errorf("%q: %+v", tc.text, got)
		}
	}
	if got := parseQuestionLines("- **关闭 Q8**"); len(got) != 1 || got[0].kind != "drop" || got[0].id != "Q8" {
		t.Fatalf("explicit close: %+v", got)
	}
}
