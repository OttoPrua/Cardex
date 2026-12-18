package question

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/store"
)

type deliverBox struct {
	msgs []notify.Message
	fail error
}

func (b *deliverBox) Deliver(_ context.Context, msg notify.Message) error {
	b.msgs = append(b.msgs, msg)
	return b.fail
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/cardex.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestCreateKeepsScopeAndKindAndDelivers(t *testing.T) {
	st := openStore(t)
	ctx := t.Context()
	obj := &model.Objective{
		Title: "范围", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe,
		Status: model.ObjectiveActive, Origin: "codex:thread",
	}
	if err := st.CreateObjective(ctx, obj); err != nil {
		t.Fatal(err)
	}
	box := &deliverBox{}
	svc := New(st, box)
	nodeQ, err := svc.Create(ctx, model.Question{
		Objective: obj.ID, Scope: "node-a", ScopeKind: "node",
		Kind: model.QuestionFreeze, Text: "冻结方向？", Options: []string{"同意", "拒绝"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cardQ, err := svc.Create(ctx, model.Question{
		Objective: obj.ID, Scope: "card-a", ScopeKind: "card",
		Kind: model.QuestionCustom, Text: "这张卡？", Options: []string{"是"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if nodeQ.Kind != model.QuestionFreeze || nodeQ.Scope != "node-a" || nodeQ.ScopeKind != "node" {
		t.Fatalf("node question %+v", nodeQ)
	}
	if cardQ.Kind != model.QuestionCustom || cardQ.Scope != "card-a" || cardQ.ScopeKind != "card" {
		t.Fatalf("card question %+v", cardQ)
	}
	if len(box.msgs) != 2 || box.msgs[0].QuestionID != nodeQ.ID || box.msgs[0].Origin != "codex:thread" || box.msgs[0].Text != "冻结方向？" {
		t.Fatalf("deliveries %+v", box.msgs)
	}
	if box.msgs[1].QuestionID != cardQ.ID || box.msgs[1].Objective != obj.ID {
		t.Fatalf("card delivery %+v", box.msgs[1])
	}

	pending, err := svc.Pending(ctx, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != nodeQ.ID {
		t.Fatalf("pending node %+v", pending)
	}
	blocked, err := svc.Blocked(ctx, "node-a")
	if err != nil || !blocked {
		t.Fatalf("node blocked %v %v", blocked, err)
	}
	for _, scope := range []string{"node-b", "card-b", ""} {
		on, err := svc.Blocked(ctx, scope)
		if err != nil || on {
			t.Fatalf("scope %q blocked %v %v", scope, on, err)
		}
	}
	if on, err := svc.Blocked(ctx, "card-a"); err != nil || !on {
		t.Fatalf("card scope %v %v", on, err)
	}

	kept, err := svc.Answer(ctx, nodeQ.ID, "")
	if !errors.Is(err, errEmptyAnswer) {
		t.Fatalf("empty answer err %v", err)
	}
	if kept.Answer != "" {
		t.Fatalf("empty answer stored %q", kept.Answer)
	}
	if on, err := svc.Blocked(ctx, "node-a"); err != nil || !on {
		t.Fatalf("still blocked after empty %v %v", on, err)
	}

	got, err := svc.Answer(ctx, nodeQ.ID, nodeQ.Options[0])
	if err != nil {
		t.Fatal(err)
	}
	if got.Answer != nodeQ.Options[0] {
		t.Fatalf("answer %q", got.Answer)
	}
	if on, err := svc.Blocked(ctx, "node-a"); err != nil || on {
		t.Fatalf("blocked after answer %v %v", on, err)
	}
	pending, err = svc.Pending(ctx, "node-a")
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after answer %+v %v", pending, err)
	}
	if on, err := svc.Blocked(ctx, "card-a"); err != nil || !on {
		t.Fatalf("other scope cleared %v %v", on, err)
	}
}

func TestCreateReusesStoredQuestionAndCardOrigin(t *testing.T) {
	ctx := t.Context()
	for _, kind := range []model.QuestionKind{model.QuestionReopen, model.QuestionFreeze} {
		t.Run(string(kind), func(t *testing.T) {
			st := openStore(t)
			obj := &model.Objective{
				Title: "重试", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe,
				Status: model.ObjectiveActive, Origin: "codex:goal",
			}
			if err := st.CreateObjective(ctx, obj); err != nil {
				t.Fatal(err)
			}
			box := &deliverBox{fail: errors.New("notify down")}
			svc := New(st, box)
			q := model.Question{
				Objective: obj.ID, Scope: "node-1", ScopeKind: "node",
				Kind: kind, Text: "接口不一致", Options: []string{"同意", "拒绝"},
			}
			first, err := svc.Create(ctx, q)
			if err == nil || first.ID == "" {
				t.Fatalf("stored %s err %v", first.ID, err)
			}
			again, err := svc.Create(ctx, q)
			if err == nil {
				t.Fatal("delivery still down")
			}
			if again.ID != first.ID {
				t.Fatalf("second row %s %s", first.ID, again.ID)
			}
			rows, err := st.ListQuestions(ctx, obj.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows %+v %v", rows, err)
			}
			if len(box.msgs) != 2 || box.msgs[0].QuestionID != first.ID || box.msgs[1].QuestionID != first.ID {
				t.Fatalf("deliveries %+v", box.msgs)
			}
			box.fail = nil
			got, err := svc.Create(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != first.ID {
				t.Fatalf("id %s want %s", got.ID, first.ID)
			}
			rows, err = st.ListQuestions(ctx, obj.ID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows after success %+v %v", rows, err)
			}
			if len(box.msgs) != 3 || box.msgs[2].Origin != "codex:goal" {
				t.Fatalf("success delivery %+v", box.msgs)
			}
			later, err := svc.Create(ctx, q)
			if err != nil || later.ID != first.ID {
				t.Fatalf("later %+v %v", later, err)
			}
			rows, err = st.ListQuestions(ctx, obj.ID)
			if err != nil || len(rows) != 1 || len(box.msgs) != 3 {
				t.Fatalf("duplicate rows %d msgs %d err %v", len(rows), len(box.msgs), err)
			}
			other := q
			other.Text = "另一处设计问题"
			second, err := svc.Create(ctx, other)
			if err != nil || second.ID == first.ID {
				t.Fatalf("different text %+v %v", second, err)
			}
			rows, err = st.ListQuestions(ctx, obj.ID)
			if err != nil || len(rows) != 2 {
				t.Fatalf("rows %+v %v", rows, err)
			}
		})
	}

	originCases := []struct {
		name       string
		scopeKind  string
		cardOrigin string
		want       string
	}{
		{name: "card-origin", scopeKind: "card", cardOrigin: "hermes:card", want: "hermes:card"},
		{name: "card-without-origin", scopeKind: "card", want: "codex:goal"},
		{name: "node-ignores-card-origin", scopeKind: "node", cardOrigin: "hermes:card", want: "codex:goal"},
	}
	for _, tc := range originCases {
		t.Run(tc.name, func(t *testing.T) {
			st := openStore(t)
			obj := &model.Objective{
				Title: "来源", Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
				Status: model.ObjectiveActive, Origin: "codex:goal",
			}
			if err := st.CreateObjective(ctx, obj); err != nil {
				t.Fatal(err)
			}
			card := &model.Card{
				Objective: obj.ID, Kind: model.KindDev, Title: "卡", Body: "任务\n",
				Tier: model.TierT1, Status: model.CardRunning,
			}
			if err := st.CreateCard(ctx, card); err != nil {
				t.Fatal(err)
			}
			if tc.cardOrigin != "" {
				raw, err := json.Marshal(map[string]string{"origin": tc.cardOrigin})
				if err != nil {
					t.Fatal(err)
				}
				if err := st.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: "origin", Data: raw}); err != nil {
					t.Fatal(err)
				}
			}
			box := &deliverBox{}
			got, err := New(st, box).Create(ctx, model.Question{
				Objective: obj.ID, Scope: card.ID, ScopeKind: tc.scopeKind,
				Kind: model.QuestionCustom, Text: "这张卡怎么处理", Options: []string{"是"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(box.msgs) != 1 || box.msgs[0].QuestionID != got.ID || box.msgs[0].Origin != tc.want {
				t.Fatalf("origin %q deliveries %+v", tc.want, box.msgs)
			}
		})
	}
}

type answerOnDeliver struct {
	svc    Service
	option string
}

func (a *answerOnDeliver) Deliver(ctx context.Context, msg notify.Message) error {
	_, err := a.svc.Answer(ctx, msg.QuestionID, a.option)
	return err
}

func TestAnswerDuringDeliveryIsKept(t *testing.T) {
	cases := []struct {
		name  string
		reuse bool
	}{
		{name: "new", reuse: false},
		{name: "reused-unanswered", reuse: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := openStore(t)
			ctx := t.Context()
			obj := &model.Objective{
				Title: "答复", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe,
				Status: model.ObjectiveActive, Origin: "codex:goal",
			}
			if err := st.CreateObjective(ctx, obj); err != nil {
				t.Fatal(err)
			}
			q := model.Question{
				Objective: obj.ID, Scope: "node-1", ScopeKind: "node",
				Kind: model.QuestionFreeze, Text: "可以冻结吗",
				Options: []string{"同意", "拒绝"},
			}
			if tc.reuse {
				stored, err := New(st, nil).Create(ctx, q)
				if err != nil || stored.ID == "" || stored.Answer != "" || len(stored.Deliveries) != 0 {
					t.Fatalf("seed %+v %v", stored, err)
				}
			}
			box := &answerOnDeliver{option: "同意"}
			svc := New(st, box)
			box.svc = svc
			got, err := svc.Create(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := st.GetQuestion(ctx, got.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Answer != "同意" || len(stored.Deliveries) != 1 {
				t.Fatalf("stored %+v", stored)
			}
			pending, err := svc.Pending(ctx, q.Scope)
			if err != nil || len(pending) != 0 {
				t.Fatalf("pending %+v %v", pending, err)
			}
			blocked, err := svc.Blocked(ctx, q.Scope)
			if err != nil || blocked {
				t.Fatalf("blocked %v %v", blocked, err)
			}
		})
	}
}

func TestConcurrentAnswerAddsOneDecision(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	svc := New(db, nil)
	q, err := svc.Create(ctx, model.Question{Objective: "synthetic-objective", Scope: "synthetic-node", Kind: model.QuestionFreeze, ScopeKind: "node", Text: "Synthetic approval", Options: []string{"yes", "no"}})
	if err != nil {
		t.Fatal(err)
	}
	const runs = 12
	start := make(chan struct{})
	errs := make(chan error, runs)
	for i := 0; i < runs; i++ {
		go func() {
			<-start
			_, err := svc.Answer(ctx, q.ID, "yes")
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < runs; i++ {
		if err := <-errs; err != nil {
			t.Errorf("competing answer failed: %v", err)
		}
	}
	fresh, err := db.GetQuestion(ctx, q.ID)
	if err != nil || fresh.Answer != "yes" {
		t.Fatalf("stored answer %q: %v", fresh.Answer, err)
	}
	events, err := db.ListEvents(ctx, "objective:"+q.Objective)
	if err != nil {
		t.Fatal(err)
	}
	var decisions int
	for _, ev := range events {
		if ev.Type == model.EventObjectiveDecision {
			decisions++
		}
	}
	if decisions != 1 {
		t.Fatalf("decision events %d, want 1", decisions)
	}
}

func TestApproveResumesBoundCardQuestion(t *testing.T) {
	st := openStore(t)
	ctx := t.Context()
	if err := st.CreateProject(ctx, &model.Project{ID: "p-resume", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	obj := &model.Objective{ID: "o-resume", Project: "p-resume", Title: "resume", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
	if err := st.CreateObjective(ctx, obj); err != nil {
		t.Fatal(err)
	}
	card := &model.Card{ID: "c-resume", Objective: obj.ID, Kind: model.KindDev, Title: "card", Status: model.CardNeedsInput, WaitQuestionID: "q-resume"}
	if err := st.CreateCard(ctx, card); err != nil {
		t.Fatal(err)
	}
	q := model.Question{ID: "q-resume", Objective: obj.ID, Scope: card.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "continue?", Options: []string{"approve", "reject"}}
	if err := st.CreateQuestion(ctx, &q); err != nil {
		t.Fatal(err)
	}
	if _, err := New(st, nil).Answer(ctx, q.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetCard(ctx, card.ID)
	if err != nil || got.Status != model.CardReady || got.WaitQuestionID != "" || got.WaitReason != "" {
		t.Fatalf("card %+v err %v", got, err)
	}

	held := &model.Card{ID: "c-reject", Objective: obj.ID, Kind: model.KindDev, Title: "held", Status: model.CardNeedsInput, WaitQuestionID: "q-reject"}
	if err := st.CreateCard(ctx, held); err != nil {
		t.Fatal(err)
	}
	reject := model.Question{ID: "q-reject", Objective: obj.ID, Scope: held.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "stop?", Options: []string{"approve", "reject"}}
	if err := st.CreateQuestion(ctx, &reject); err != nil {
		t.Fatal(err)
	}
	if _, err := New(st, nil).Answer(ctx, reject.ID, "reject"); err != nil {
		t.Fatal(err)
	}
	still, err := st.GetCard(ctx, held.ID)
	if err != nil || still.Status != model.CardNeedsInput || still.WaitQuestionID != reject.ID {
		t.Fatalf("reject resumed %+v err %v", still, err)
	}

	blocked := &model.Card{ID: "c-pending", Objective: obj.ID, Kind: model.KindDev, Title: "pending", Status: model.CardNeedsInput, WaitQuestionID: "q-pending"}
	if err := st.CreateCard(ctx, blocked); err != nil {
		t.Fatal(err)
	}
	pending := model.Question{ID: "q-pending", Objective: obj.ID, Scope: blocked.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "first?", Options: []string{"approve", "reject"}}
	if err := st.CreateQuestion(ctx, &pending); err != nil {
		t.Fatal(err)
	}
	other := model.Question{ID: "q-pending-other", Objective: obj.ID, Scope: blocked.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "second?", Options: []string{"approve", "reject"}}
	if err := st.CreateQuestion(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if _, err := New(st, nil).Answer(ctx, pending.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	heldPending, err := st.GetCard(ctx, blocked.ID)
	if err != nil || heldPending.Status != model.CardNeedsInput || heldPending.WaitQuestionID != pending.ID {
		t.Fatalf("other pending resumed %+v err %v", heldPending, err)
	}
}
