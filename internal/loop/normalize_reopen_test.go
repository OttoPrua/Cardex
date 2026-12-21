package loop

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

// TestNormalizeStaysUndispatchableAfterPauseReopenReplan is the M1.1 fixture.
// On the clean baseline the unstarted normalize stayed paused after reopen
// and after the recovery replan was absorbed, so the next ready pass could
// not dispatch it. The recovered card is ready, and its source is waiting
// on the same normalize id.
func TestNormalizeStaysUndispatchableAfterPauseReopenReplan(t *testing.T) {
	f, ch := breakerWorld(t)
	src := f.card(model.Card{
		ID: "src", Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:norm", Title: "source design",
	})
	srcAttempt := f.attempt(src, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	norm := f.card(model.Card{
		ID: "norm", Kind: model.KindNormalize, Status: model.CardReady,
		Title: "normalize source", Deps: []string{src.ID},
	})
	dev := f.card(model.Card{ID: "dev", Status: model.CardReady, Channel: ch.ID, Title: "breaker fuel"})
	f.attempt(dev, 0, model.OutcomeTestsFailed, ch.ID, "boom")
	f.attempt(dev, 1, model.OutcomeTestsFailed, ch.ID, "boom")

	f.step()
	afterPause := snapshotNormalize(t, f, src.ID, norm.ID)
	t.Logf("after pauseNode\n%s", afterPause)

	answerReopen(t, f)
	afterReopen := snapshotNormalize(t, f, src.ID, norm.ID)
	t.Logf("after applyReopen\n%s", afterReopen)

	absorbReadyReplan(t, f, ch.ID)
	afterReplan := snapshotNormalize(t, f, src.ID, norm.ID)
	t.Logf("after replan absorb\n%s", afterReplan)
	t.Logf("source attempt %s outcome %s ended %s; normalize attempts %d",
		srcAttempt.ID, srcAttempt.Outcome, srcAttempt.EndedAt.Format(time.RFC3339), attemptCount(t, f, norm.ID))

	got := f.mustCard(norm.ID)
	reason := nextRoundBlock(got, attemptCount(t, f, norm.ID))
	if reason != "" {
		t.Fatalf("unstarted normalize %s is not dispatchable after pause -> reopen -> replan: %s\n%s", got.ID, reason, afterReplan)
	}
	source := f.mustCard(src.ID)
	if source.Status != model.CardWaiting || source.WaitReason != "normalize:norm" {
		t.Fatalf("source after recovery %+v", source)
	}
	if f.mustCard("sib").Status != model.CardPaused || f.mustCard("busy").Status != model.CardRunning || f.mustCard("else").Status != model.CardReady {
		t.Fatalf("sib %s busy %s else %s", f.mustCard("sib").Status, f.mustCard("busy").Status, f.mustCard("else").Status)
	}
	if f.mustCard(dev.ID).Status != model.CardPaused || attemptCount(t, f, norm.ID) != 0 || kindCount(f.cards(), model.KindNormalize) != 1 {
		t.Fatalf("dev %s normalize attempts %d count %d", f.mustCard(dev.ID).Status, attemptCount(t, f, norm.ID), kindCount(f.cards(), model.KindNormalize))
	}
	f.step()
	if again := f.mustCard(norm.ID); again.Status != model.CardReady || attemptCount(t, f, norm.ID) != 0 {
		t.Fatalf("latched breaker re-paused normalize %+v attempts %d", again, attemptCount(t, f, norm.ID))
	}
	if source = f.mustCard(src.ID); source.Status != model.CardWaiting || source.WaitReason != "normalize:norm" {
		t.Fatalf("second step source %+v", source)
	}
}

// TestNormalizeRecoveryDoesNotResumeManualRunningOrResetCards keeps pauses
// that were not an unstarted system pause of this normalize. A card that was
// put back to ready is paused again by reopen, then restored as the same card.
func TestNormalizeRecoveryDoesNotResumeManualRunningOrResetCards(t *testing.T) {
	f, ch := breakerWorld(t)
	handSrc := pausedNormalizePair(t, f, ch, "hand", model.CardPaused, false)
	againSrc := pausedNormalizePair(t, f, ch, "again", model.CardReady, false)
	usedSrc := pausedNormalizePair(t, f, ch, "used", model.CardReady, true)
	f.card(model.Card{ID: "live", Kind: model.KindNormalize, Status: model.CardRunning, Title: "already running"})
	f.card(model.Card{ID: "out", Node: f.mustCard("else").Node, Kind: model.KindNormalize, Status: model.CardReady, Title: "other node"})
	dev := f.card(model.Card{ID: "dev", Status: model.CardReady, Channel: ch.ID, Title: "breaker fuel"})
	f.attempt(dev, 0, model.OutcomeTestsFailed, ch.ID, "boom")
	f.attempt(dev, 1, model.OutcomeTestsFailed, ch.ID, "boom")

	f.step()
	resumed := f.mustCard("again")
	resumed.Status = model.CardReady
	if err := f.db.UpdateCard(f.ctx, &resumed); err != nil {
		t.Fatal(err)
	}
	answerReopen(t, f)
	if f.mustCard("again").Status != model.CardPaused {
		t.Fatal("reopen left an unstarted normalize running")
	}
	absorbReadyReplan(t, f, ch.ID)

	if got := f.mustCard("again"); got.Status != model.CardReady || attemptCount(t, f, "again") != 0 || !hasDepID(got, againSrc) {
		t.Fatalf("reset normalize %+v attempts %d", got, attemptCount(t, f, "again"))
	}
	if src := f.mustCard(againSrc); src.Status != model.CardWaiting || src.WaitReason != "normalize:again" {
		t.Fatalf("reset source %+v", src)
	}
	if f.mustCard("hand").Status != model.CardPaused || f.mustCard(handSrc).Status != model.CardPaused {
		t.Fatalf("manual normalize %s source %s", f.mustCard("hand").Status, f.mustCard(handSrc).Status)
	}
	if f.mustCard("used").Status != model.CardPaused || attemptCount(t, f, "used") != 1 || f.mustCard(usedSrc).Status != model.CardPaused {
		t.Fatalf("started normalize %s attempts %d source %s", f.mustCard("used").Status, attemptCount(t, f, "used"), f.mustCard(usedSrc).Status)
	}
	if f.mustCard("live").Status != model.CardRunning || f.mustCard("out").Status != model.CardReady {
		t.Fatalf("live %s out %s", f.mustCard("live").Status, f.mustCard("out").Status)
	}
	if f.mustCard("sib").Status != model.CardPaused || f.mustCard("busy").Status != model.CardRunning || f.mustCard("else").Status != model.CardReady || f.mustCard("dev").Status != model.CardPaused {
		t.Fatal("recovery changed unrelated cards")
	}
	if kindCount(f.cards(), model.KindNormalize) != 5 {
		t.Fatalf("normalize count %d", kindCount(f.cards(), model.KindNormalize))
	}
	f.step()
	if f.mustCard("again").Status != model.CardReady || f.mustCard(againSrc).Status != model.CardWaiting || f.mustCard("hand").Status != model.CardPaused || f.mustCard("used").Status != model.CardPaused || f.mustCard("live").Status != model.CardRunning || f.mustCard("out").Status != model.CardReady {
		t.Fatal("second step changed the negative controls")
	}
}

// TestReopenReplanRestoresNormalizeWithoutBreaker covers applyReopen as the
// only pauser. pauseNode never runs, so the mark has to be written there.
func TestReopenReplanRestoresNormalizeWithoutBreaker(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	ch := f.channel("ch-a", "a")
	src := f.card(model.Card{
		ID: "src", Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:norm", Title: "source design",
	})
	f.attempt(src, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	norm := f.card(model.Card{
		ID: "norm", Kind: model.KindNormalize, Status: model.CardReady,
		Title: "normalize source", Deps: []string{src.ID},
	})
	f.card(model.Card{ID: "dev", Status: model.CardReady, Channel: ch.ID, Title: "ordinary work"})
	f.card(model.Card{ID: "hand", Kind: model.KindNormalize, Status: model.CardPaused, Title: "manual pause"})
	f.card(model.Card{ID: "live", Kind: model.KindNormalize, Status: model.CardRunning, Title: "already running"})

	answerReopen(t, f)
	if f.mustCard(norm.ID).Status != model.CardPaused || f.mustCard(src.ID).Status != model.CardPaused || f.mustCard("dev").Status != model.CardPaused {
		t.Fatal("reopen did not pause unstarted cards")
	}
	absorbReadyReplan(t, f, ch.ID)
	if got := f.mustCard(norm.ID); got.Status != model.CardReady || attemptCount(t, f, norm.ID) != 0 || nextRoundBlock(got, 0) != "" {
		t.Fatalf("normalize after replan %+v", got)
	}
	if source := f.mustCard(src.ID); source.Status != model.CardWaiting || source.WaitReason != "normalize:norm" {
		t.Fatalf("source %+v", source)
	}
	if f.mustCard("hand").Status != model.CardPaused || f.mustCard("live").Status != model.CardRunning || f.mustCard("dev").Status != model.CardPaused {
		t.Fatalf("hand %s live %s dev %s", f.mustCard("hand").Status, f.mustCard("live").Status, f.mustCard("dev").Status)
	}
	f.step()
	if f.mustCard(norm.ID).Status != model.CardReady || f.mustCard(src.ID).Status != model.CardWaiting || f.mustCard("hand").Status != model.CardPaused || f.mustCard("live").Status != model.CardRunning {
		t.Fatal("second step without a breaker changed recovered cards")
	}
}

func TestLoopReopenDoesNotDuplicateReadyWaitingOrPausedReplan(t *testing.T) {
	for _, status := range []model.CardStatus{model.CardReady, model.CardWaiting, model.CardPaused} {
		t.Run(string(status), func(t *testing.T) {
			f := newFx(t, model.ModeAuto)
			f.card(model.Card{ID: "existing-replan", Kind: model.KindReplan, Status: status, Title: "existing replan"})
			f.card(model.Card{ID: "ordinary", Status: model.CardReady, Title: "ordinary work"})
			answerReopen(t, f)
			if n := len(cardsKind(f, model.KindReplan)); n != 1 {
				t.Fatalf("replans=%d, want 1", n)
			}
			if got := f.mustCard("existing-replan").Status; got != status {
				t.Fatalf("existing replan %s, want %s", got, status)
			}
			if f.mustCard("ordinary").Status != model.CardPaused {
				t.Fatal("ordinary card was not paused")
			}
			notes, err := depsOf(f.db).reopenNotes(f.ctx, f.node.ID)
			if err != nil || len(notes) != 1 || notes[0].Replan != "existing-replan" {
				t.Fatalf("reopen notes=%+v err=%v", notes, err)
			}
		})
	}
}

func TestLoopReopenKeepsWaitingReplanNormalization(t *testing.T) {
	for _, manuallyPaused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%t", manuallyPaused), func(t *testing.T) {
			f := newFx(t, model.ModeAuto)
			original := f.card(model.Card{ID: "original-replan", Kind: model.KindReplan, Status: model.CardHarvesting})
			sibling := f.card(model.Card{ID: "ordinary-ready", Status: model.CardReady})
			norm, attempt := recoverFixtureReplan(t, f, original)
			want := model.CardReady
			if manuallyPaused {
				want = model.CardPaused
				if err := setCardStatus(t, f.db, norm.ID, want); err != nil {
					t.Fatal(err)
				}
			}
			answerReopen(t, f)
			if got := f.mustCard(original.ID); got.Status != model.CardWaiting {
				t.Fatalf("source=%+v, want waiting", got)
			}
			if got := f.mustCard(norm.ID).Status; got != want {
				t.Fatalf("normalizer=%s, want %s", got, want)
			}
			if n := len(cardsKind(f, model.KindReplan)); n != 1 {
				t.Fatalf("replans=%d, want 1", n)
			}
			if f.mustCard(sibling.ID).Status != model.CardPaused {
				t.Fatal("ordinary unused card was not paused")
			}
			notes, err := depsOf(f.db).reopenNotes(f.ctx, f.node.ID)
			if err != nil || len(notes) != 1 || notes[0].Replan != original.ID {
				t.Fatalf("reopen notes=%+v, err=%v", notes, err)
			}
			if manuallyPaused {
				if hasNodePauseOp(t, f, norm.ID, "pause") {
					t.Fatal("manual pause was marked as a system pause")
				}
				return
			}
			finishFixtureReplan(t, f, original, f.mustCard(norm.ID), attempt)
			if err := loopStep(t, depsOf(f.db), f.obj.ID); err != nil {
				t.Fatal(err)
			}
			if len(cardsKind(f, model.KindReplan)) != 1 || len(normalizeCards(t, f.db, f.obj.ID, original.ID)) != 1 {
				t.Fatal("reopen created duplicate work after absorption")
			}
		})
	}
}

func recoverFixtureReplan(t *testing.T, f *fx, source model.Card) (model.Card, model.Attempt) {
	t.Helper()
	a := f.attempt(source, 0, model.OutcomePassed, "", "")
	const result = "## 可冻结\n仍需讨论\n"
	if err := AbsorbDisposed(f.ctx, depsOf(f.db), a.ID, model.OutcomePassed, result); err != nil {
		t.Fatal(err)
	}
	norms := normalizeCards(t, f.db, f.obj.ID, source.ID)
	if len(norms) != 1 || norms[0].Status != model.CardReady || f.mustCard(source.ID).Status != model.CardWaiting {
		t.Fatalf("invalid recovery fixture: source=%+v normalizers=%+v", f.mustCard(source.ID), norms)
	}
	return norms[0], a
}

func finishFixtureReplan(t *testing.T, f *fx, source, norm model.Card, sourceAttempt model.Attempt) {
	t.Helper()
	a := f.attempt(norm, 0, model.OutcomePassed, "", "")
	const result = "## 可冻结\n是\n"
	if err := AbsorbDisposed(f.ctx, depsOf(f.db), a.ID, model.OutcomePassed, result); err != nil {
		t.Fatal(err)
	}
	if got := f.mustCard(source.ID).Status; got != model.CardDone {
		t.Fatalf("replan did not absorb: status=%s sourceAttempt=%s", got, sourceAttempt.ID)
	}
}

func hasNodePauseOp(t *testing.T, f *fx, cardID, op string) bool {
	t.Helper()
	events, err := f.db.ListEvents(f.ctx, "card:"+cardID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Type != nodePauseEvent || len(event.Data) == 0 {
			continue
		}
		var mark nodePauseMark
		if json.Unmarshal(event.Data, &mark) == nil && mark.Op == op {
			return true
		}
	}
	return false
}

// TestMaterializeReplanRestoresUnstartedNormalize is the design-list path.
// A frozen node, a failed recovery replan, or a different replan does not
// resume the normalize. Committing the reopen replan does.
func TestMaterializeReplanRestoresUnstartedNormalize(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	ch := f.channel("ch-a", "a")
	src := f.card(model.Card{
		ID: "src", Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:norm", Title: "source design",
	})
	f.attempt(src, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	f.card(model.Card{
		ID: "norm", Kind: model.KindNormalize, Status: model.CardReady,
		Title: "normalize source", Deps: []string{src.ID},
	})
	markSystemPause(t, f, "src")
	markSystemPause(t, f, "norm")
	f.card(model.Card{ID: "hand", Kind: model.KindNormalize, Status: model.CardPaused, Title: "manual pause"})
	f.card(model.Card{ID: "live", Kind: model.KindNormalize, Status: model.CardRunning, Title: "already running"})
	idleSrc := f.card(model.Card{
		ID: "idle-src", Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:idle", Title: "already waiting",
	})
	f.attempt(idleSrc, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	f.card(model.Card{
		ID: "idle", Kind: model.KindNormalize, Status: model.CardReady,
		Title: "never paused", Deps: []string{idleSrc.ID},
	})
	f.card(model.Card{ID: "dev", Status: model.CardReady, Channel: ch.ID, Title: "ordinary work"})
	replan := f.card(model.Card{ID: "recovery", Kind: model.KindReplan, Status: model.CardReady, Title: "recovery replan"})
	other := f.card(model.Card{ID: "other-replan", Kind: model.KindReplan, Status: model.CardReady, Title: "breaker replan"})
	noteReopenReplan(t, f, replan.ID)
	d := Deps{Store: f.db}

	if err := d.materializeReplan(f.ctx, f.objective(), replan, CardList{}, f.cards()); err != nil {
		t.Fatal(err)
	}
	if f.mustCard("norm").Status != model.CardPaused || f.mustCard("src").Status != model.CardPaused {
		t.Fatal("frozen node resumed a normalize")
	}
	f.setNodeStatus(f.node.ID, model.NodeReopened)
	failed := f.mustCard(replan.ID)
	failed.Status = model.CardFailed
	if err := f.db.UpdateCard(f.ctx, &failed); err != nil {
		t.Fatal(err)
	}
	if err := d.materializeReplan(f.ctx, f.objective(), failed, CardList{}, f.cards()); err != nil {
		t.Fatal(err)
	}
	if f.mustCard("norm").Status != model.CardPaused {
		t.Fatal("failed recovery replan resumed a normalize")
	}
	ready := f.mustCard(replan.ID)
	ready.Status = model.CardReady
	if err := f.db.UpdateCard(f.ctx, &ready); err != nil {
		t.Fatal(err)
	}
	if err := d.materializeReplan(f.ctx, f.objective(), other, CardList{}, f.cards()); err != nil {
		t.Fatal(err)
	}
	if f.mustCard("norm").Status != model.CardPaused || f.mustCard("src").Status != model.CardPaused {
		t.Fatal("a different replan resumed a normalize")
	}
	if err := d.materializeReplan(f.ctx, f.objective(), ready, CardList{}, f.cards()); err != nil {
		t.Fatal(err)
	}
	if got := f.mustCard("norm"); got.Status != model.CardReady || attemptCount(t, f, "norm") != 0 || !hasDepID(got, "src") {
		t.Fatalf("normalize %+v", got)
	}
	if source := f.mustCard("src"); source.Status != model.CardWaiting || source.WaitReason != "normalize:norm" {
		t.Fatalf("source %+v", source)
	}
	if f.mustCard("hand").Status != model.CardPaused || f.mustCard("live").Status != model.CardRunning || f.mustCard("dev").Status != model.CardReady {
		t.Fatalf("hand %s live %s dev %s", f.mustCard("hand").Status, f.mustCard("live").Status, f.mustCard("dev").Status)
	}
	if f.mustCard("idle").Status != model.CardReady || attemptCount(t, f, "idle") != 0 || f.mustCard("idle-src").Status != model.CardWaiting || f.mustCard("idle-src").WaitReason != "normalize:idle" {
		t.Fatal("already ready normalize was rewritten")
	}
}

// TestPausedSourceMakesNormalizeStale shows that dispatching the normalize
// while its source is still paused does not restore the source. applyNormalize
// records normalization_source_not_current and leaves the source paused.
func TestPausedSourceMakesNormalizeStale(t *testing.T) {
	f, ch := breakerWorld(t)
	src := f.card(model.Card{
		ID: "src", Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:norm", Title: "source design",
	})
	f.attempt(src, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	norm := f.card(model.Card{
		ID: "norm", Kind: model.KindNormalize, Status: model.CardReady,
		Title: "normalize source", Deps: []string{src.ID},
	})
	dev := f.card(model.Card{ID: "dev", Status: model.CardReady, Channel: ch.ID})
	f.attempt(dev, 0, model.OutcomeTestsFailed, ch.ID, "boom")
	f.attempt(dev, 1, model.OutcomeTestsFailed, ch.ID, "boom")
	f.step()

	ready := f.mustCard(norm.ID)
	ready.Status = model.CardReady
	if err := f.db.UpdateCard(f.ctx, &ready); err != nil {
		t.Fatal(err)
	}
	attempt := f.attempt(ready, 0, model.OutcomePassed, ch.ID, "")
	attempt.Worktree = writeResult(t, "## 结论\n可以继续\n## 开放问题\n- [owner] 是否继续\n")
	attempt.EndedAt = time.Now().UTC()
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	f.step()
	source := f.mustCard(src.ID)
	events := f.events(normalizeResolvedEvent)
	t.Logf("source after forced normalize %+v", source)
	for _, event := range events {
		t.Logf("resolved %s %s", event.Entity, string(event.Data))
	}
	if source.Status != model.CardPaused {
		t.Fatalf("expected paused source to stay paused, got %s", source.Status)
	}
}

func answerReopen(t *testing.T, f *fx) {
	t.Helper()
	q, err := question.New(f.db, nil).Create(f.ctx, model.Question{
		Objective: f.obj.ID, Scope: f.node.ID, ScopeKind: "node",
		Kind: model.QuestionReopen, Text: "reopen the paused node",
		Options: []string{"同意", "拒绝"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := question.New(f.db, nil).Answer(f.ctx, q.ID, q.Options[0]); err != nil {
		t.Fatal(err)
	}
	if err := designStep(f.ctx, Deps{Store: f.db}, f.obj.ID); err != nil {
		t.Fatal(err)
	}
}

func absorbReadyReplan(t *testing.T, f *fx, channelID string) {
	t.Helper()
	replan := newestReadyReplan(t, f)
	attempt := f.attempt(replan, 0, model.OutcomePassed, channelID, "")
	attempt.Worktree = writeResult(t, "## 结论\n保持现有卡\n## 新卡\n[]\n")
	attempt.EndedAt = time.Now().UTC()
	if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	f.step()
}

func pausedNormalizePair(t *testing.T, f *fx, ch model.Channel, id string, status model.CardStatus, started bool) string {
	t.Helper()
	src := f.card(model.Card{
		ID: "src-" + id, Kind: model.KindDesign, Status: model.CardWaiting,
		WaitReason: "normalize:" + id, Title: "source " + id,
	})
	f.attempt(src, 0, model.OutcomeResultUnparsable, ch.ID, "unparsable")
	f.card(model.Card{
		ID: id, Kind: model.KindNormalize, Status: status,
		Title: "normalize " + id, Deps: []string{src.ID},
	})
	if started {
		attempt := f.attempt(f.mustCard(id), 0, model.OutcomePassed, ch.ID, "")
		if err := f.db.AppendEvent(f.ctx, &model.Event{
			Entity: attemptKey(attempt.ID), Type: "dev_disposed",
			Data: json.RawMessage(`{"outcome":"passed"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	return src.ID
}

func markSystemPause(t *testing.T, f *fx, id string) {
	t.Helper()
	card := f.mustCard(id)
	card.Status = model.CardPaused
	if err := f.db.UpdateCard(f.ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := (Deps{Store: f.db}).noteSystemNodePause(f.ctx, card); err != nil {
		t.Fatal(err)
	}
}

func noteReopenReplan(t *testing.T, f *fx, replanID string) {
	t.Helper()
	raw, err := json.Marshal(reopenNote{Question: "q-reopen", Replan: replanID})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "node:" + f.node.ID, Type: evReopenUsed, Data: raw}); err != nil {
		t.Fatal(err)
	}
}

func newestReadyReplan(t *testing.T, f *fx) model.Card {
	t.Helper()
	var found model.Card
	for _, card := range cardsKind(f, model.KindReplan) {
		if card.ID == "src" || card.Node != f.node.ID || card.Status != model.CardReady {
			continue
		}
		found = card
	}
	if found.ID == "" {
		t.Fatalf("no ready recovery replan in %+v", cardsKind(f, model.KindReplan))
	}
	return found
}

func attemptCount(t *testing.T, f *fx, cardID string) int {
	t.Helper()
	attempts, err := f.db.ListAttempts(f.ctx, cardID)
	if err != nil {
		t.Fatal(err)
	}
	return len(attempts)
}

func snapshotNormalize(t *testing.T, f *fx, sourceID, normID string) string {
	t.Helper()
	node, err := f.db.GetNode(f.ctx, f.node.ID)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "node %s status %s\n", node.ID, node.Status)
	for _, card := range []string{sourceID, normID} {
		got := f.mustCard(card)
		fmt.Fprintf(&b, "card %s kind %s status %s wait %q deps %v attempts %d\n",
			got.ID, got.Kind, got.Status, got.WaitReason, got.Deps, attemptCount(t, f, got.ID))
	}
	for _, card := range cardsKind(f, model.KindReplan) {
		if card.ID == sourceID {
			continue
		}
		fmt.Fprintf(&b, "recovery replan %s status %s\n", card.ID, card.Status)
	}
	fmt.Fprintf(&b, "next round: %s\n", nextRoundBlock(f.mustCard(normID), attemptCount(t, f, normID)))
	return b.String()
}

// nextRoundBlock mirrors sched.canDispatch plus the ready-set rule in
// internal/sched/loop.go. An unstarted paused card is not ready, not a claim
// wait, and not resumable.
func nextRoundBlock(card model.Card, attempts int) string {
	switch card.Status {
	case model.CardReady, model.CardRunning:
		if card.Kind == model.KindNormalize && attempts == 0 && card.Status == model.CardReady {
			return ""
		}
		if card.Status == model.CardRunning && attempts == 0 {
			return "running without an open attempt is not resumable from a fresh start"
		}
		return ""
	case model.CardPaused:
		return "status paused fails canDispatch; ready filter skips paused cards even when they have no attempt"
	default:
		return fmt.Sprintf("status %s is not ready and has no open attempt to resume", card.Status)
	}
}
