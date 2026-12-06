package merge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
	"github.com/OttoPrua/Cardex/internal/store"
)

const offlineGoTest = "go test -timeout 8m ./..."

func TestUnchangedCandidateStopsWithoutASignature(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	goLog := installOfflineGo(t)
	writeReworkLimit(t, db, 2)
	project := seedProject(t, db, repo, "p", offlineGoTest)
	obj := seedObjective(t, db, repo, project, "o", "main")
	root := commitCard(t, db, repo, obj, "main", "c", "a.txt", "changed\n")
	root.Card.Acceptance = []string{offlineGoTest}
	if err := db.UpdateCard(ctx, &root.Card); err != nil {
		t.Fatal(err)
	}
	otherProject := seedProject(t, db, repo, "p-other", "true")
	otherObj := seedObjective(t, db, repo, otherProject, "o-other", "other-main")
	other := model.Card{ID: "other-ready", Objective: otherObj, Kind: model.KindDev, Title: "other", Tier: model.TierT2, Status: model.CardReady}
	if err := db.CreateCard(ctx, &other); err != nil {
		t.Fatal(err)
	}
	commitA, err := gitRev(repo, CardBranch(obj, root.ID))
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 2)
	seedRepairAttempt(t, db, obj, root.ID, repairID(1, root.ID), commitA, commitA)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 4)
	seedRepairAttempt(t, db, obj, repairID(1, root.ID), repairID(2, root.ID), commitA, commitA)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertGoCalls(t, goLog, 6)
	assertStoppedRepair(t, db, repairID(2, root.ID), 2)
	assertNoCard(t, db, repairID(3, root.ID))
	for _, id := range []string{root.ID, repairID(1, root.ID)} {
		if _, err := db.GetCard(ctx, id); err != nil {
			t.Fatalf("preserved %s: %v", id, err)
		}
	}
	gotOther, err := db.GetCard(ctx, other.ID)
	if err != nil || gotOther.Status != model.CardReady {
		t.Fatalf("unrelated objective card %+v %v", gotOther, err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertStoppedRepair(t, db, repairID(2, root.ID), 2)
	assertNoCard(t, db, repairID(3, root.ID))

	// Independent queue instances exercise the database writer serialization,
	// rather than the per-Service objective mutex.
	tail, err := db.GetCard(ctx, repairID(2, root.ID))
	if err != nil {
		t.Fatal(err)
	}
	tail.Status = model.CardMergeQueued
	tail.WaitQuestionID = ""
	if err := db.UpdateCard(ctx, &tail); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- New(db).Step(ctx, obj)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent stopped failure: %v", err)
		}
	}
	assertStoppedRepair(t, db, repairID(2, root.ID), 2)
	assertNoCard(t, db, repairID(3, root.ID))

	legacyRoot := commitCard(t, db, repo, obj, "main", "legacy", "legacy.txt", "legacy\n")
	legacyA, err := gitRev(repo, CardBranch(obj, legacyRoot.ID))
	if err != nil {
		t.Fatal(err)
	}
	parent := legacyRoot.ID
	for depth := 1; depth <= 10; depth++ {
		id := repairID(depth, legacyRoot.ID)
		seedRepairAttempt(t, db, obj, parent, id, legacyA, legacyA)
		parent = id
	}
	legacyTail := model.Card{
		ID: repairID(11, legacyRoot.ID), Objective: obj, Kind: model.KindRepair,
		Title: "legacy ready tail", Tier: model.TierT2, Status: model.CardReady,
		Deps: []string{parent}, Base: CardBranch(obj, legacyRoot.ID), Acceptance: []string{offlineGoTest},
	}
	if err := db.CreateCard(ctx, &legacyTail); err != nil {
		t.Fatal(err)
	}
	held, err := HoldLegacyReadyTail(ctx, db, &legacyTail)
	if err != nil || !held {
		t.Fatalf("legacy hold=%v err=%v", held, err)
	}
	assertStoppedRepair(t, db, legacyTail.ID, 2)
	assertNoCard(t, db, repairID(12, legacyRoot.ID))
	attempts, err := db.ListAttempts(ctx, legacyTail.ID)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("legacy tail attempts %+v %v", attempts, err)
	}
	for depth := 0; depth <= 10; depth++ {
		id := legacyRoot.ID
		if depth > 0 {
			id = repairID(depth, legacyRoot.ID)
		}
		if _, err := db.GetCard(ctx, id); err != nil {
			t.Fatalf("legacy card %s: %v", id, err)
		}
	}
}

func TestMovedHeadResetsUnchangedBudget(t *testing.T) {
	ctx := context.Background()
	db, repo := openFixture(t)
	goLog := installOfflineGo(t)
	writeReworkLimit(t, db, 2)
	project := seedProject(t, db, repo, "p", offlineGoTest)
	obj := seedObjective(t, db, repo, project, "o", "main")
	root := commitCard(t, db, repo, obj, "main", "c", "a.txt", "changed\n")
	root.Card.Acceptance = []string{offlineGoTest}
	if err := db.UpdateCard(ctx, &root.Card); err != nil {
		t.Fatal(err)
	}
	r0, err := gitRev(repo, CardBranch(obj, root.ID))
	if err != nil {
		t.Fatal(err)
	}
	r1, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "moved.txt"), []byte("moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "add", "moved.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCmd(repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "moved"); err != nil {
		t.Fatal(err)
	}
	r2, err := gitRev(repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	q := New(db)
	if err := q.Enqueue(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	seedRepairAttempt(t, db, obj, root.ID, repairID(1, root.ID), r1, r0)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, repairID(2, root.ID))
	seedRepairAttempt(t, db, obj, repairID(1, root.ID), repairID(2, root.ID), r2, r0)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, repairID(3, root.ID))
	assertGoCalls(t, goLog, 6)
	seedRepairAttempt(t, db, obj, repairID(2, root.ID), repairID(3, root.ID), r2, r2)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, repairID(4, root.ID))
	seedRepairAttempt(t, db, obj, repairID(3, root.ID), repairID(4, root.ID), r2, r2)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	stopped := assertStoppedRepair(t, db, repairID(4, root.ID), 2)
	assertNoCard(t, db, repairID(5, root.ID))
	if _, err := question.New(db, nil).Answer(ctx, stopped.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	if _, err := question.New(db, nil).Answer(ctx, stopped.ID, "approve"); err != nil {
		t.Fatal(err)
	}
	approvedTail, err := db.GetCard(ctx, repairID(4, root.ID))
	if err != nil || approvedTail.Status != model.CardWaiting || approvedTail.WaitReason != "repair "+repairID(5, root.ID) {
		t.Fatalf("approved tail %+v %v", approvedTail, err)
	}
	follow := assertCardExists(t, db, repairID(5, root.ID))
	if follow.Base != CardBranch(obj, root.ID) || len(follow.Deps) != 1 || follow.Deps[0] != repairID(4, root.ID) ||
		len(follow.Acceptance) != 1 || follow.Acceptance[0] != offlineGoTest {
		t.Fatalf("approved follow %+v", follow)
	}
	queueExistingRepair(t, db, follow.ID, r2, r2)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	assertCardExists(t, db, repairID(6, root.ID))
	queueExistingRepair(t, db, repairID(6, root.ID), r2, r2)
	if err := q.Step(ctx, obj); err != nil {
		t.Fatal(err)
	}
	rejected := assertStoppedRepair(t, db, repairID(6, root.ID), 2)
	assertNoCard(t, db, repairID(7, root.ID))
	before, err := db.ListCards(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := question.New(db, nil).Answer(ctx, rejected.ID, "reject"); err != nil {
		t.Fatal(err)
	}
	after, err := db.ListCards(ctx, obj)
	if err != nil || len(after) != len(before) {
		t.Fatalf("reject changed card count %d -> %d (%v)", len(before), len(after), err)
	}
	assertNoCard(t, db, repairID(7, root.ID))
	assertStoppedRepair(t, db, repairID(6, root.ID), 2)
	if got := stoppedQuestions(t, db, repairID(4, root.ID)); len(got) != 1 || got[0].Answer != "approve" {
		t.Fatalf("approve questions %+v", got)
	}
	if got := stoppedQuestions(t, db, repairID(6, root.ID)); len(got) != 1 || got[0].Answer != "reject" {
		t.Fatalf("reject questions %+v", got)
	}
	if calls := readGoCalls(t, goLog); len(calls) < 12 {
		t.Fatalf("project test_cmd was not retained in every merge check: %q", calls)
	}

	// A moved legacy tail also resets the budget; older unchanged cards above
	// it must not hold its unstarted descendant.
	progressRoot := model.Card{ID: "progress-root", Objective: obj, Kind: model.KindDev, Title: "progress root", Tier: model.TierT2, Status: model.CardWaiting}
	if err := db.CreateCard(ctx, &progressRoot); err != nil {
		t.Fatal(err)
	}
	seedRepairAttempt(t, db, obj, progressRoot.ID, repairID(1, progressRoot.ID), r2, r2)
	seedRepairAttempt(t, db, obj, repairID(1, progressRoot.ID), repairID(2, progressRoot.ID), r2, r2)
	seedRepairAttempt(t, db, obj, repairID(2, progressRoot.ID), repairID(3, progressRoot.ID), r2, r0)
	progressTail := model.Card{
		ID: repairID(4, progressRoot.ID), Objective: obj, Kind: model.KindRepair,
		Title: "ready after progress", Tier: model.TierT2, Status: model.CardReady,
		Deps: []string{repairID(3, progressRoot.ID)}, Base: CardBranch(obj, progressRoot.ID),
	}
	if err := db.CreateCard(ctx, &progressTail); err != nil {
		t.Fatal(err)
	}
	held, err := HoldLegacyReadyTail(ctx, db, &progressTail)
	if err != nil || held {
		t.Fatalf("progress reset hold=%v err=%v", held, err)
	}
	progressTail = assertCardExists(t, db, progressTail.ID)
	if progressTail.Status != model.CardReady || len(stoppedQuestions(t, db, progressTail.ID)) != 0 {
		t.Fatalf("progress reset tail %+v", progressTail)
	}
	assertNoCard(t, db, repairID(5, progressRoot.ID))
}

func repairID(depth int, root string) string {
	return strings.Repeat("rp-", depth) + root
}

func writeReworkLimit(t *testing.T, db *store.Store, limit int) {
	t.Helper()
	body := fmt.Sprintf(`{"loop":{"rework_limit":%d}}`, limit)
	if err := os.WriteFile(filepath.Join(db.Home(), "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func installOfflineGo(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "go-calls")
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> \"$CARDEX_TEST_GO_LOG\"\n" +
		"if [ ! -e .cardex-offline-acceptance ]; then touch .cardex-offline-acceptance; exit 0; fi\n" +
		"echo 'offline merge test failure without a test signature'\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARDEX_TEST_GO_LOG", filepath.ToSlash(log))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func readGoCalls(t *testing.T, path string) []string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return splitLines(string(body))
}

func assertGoCalls(t *testing.T, path string, want int) {
	t.Helper()
	calls := readGoCalls(t, path)
	if len(calls) != want {
		t.Fatalf("go calls %d, want %d: %q", len(calls), want, calls)
	}
	for _, call := range calls {
		if call != "test -timeout 8m ./..." {
			t.Fatalf("unexpected offline go argv %q", call)
		}
	}
}

func seedRepairAttempt(t *testing.T, db *store.Store, obj, parent, id, head, base string) {
	t.Helper()
	card := model.Card{
		ID: id, Objective: obj, Kind: model.KindRepair, Title: id, Tier: model.TierT2,
		Status: model.CardMergeQueued, Deps: []string{parent}, Base: CardBranch(obj, "c"),
		Acceptance: []string{offlineGoTest},
	}
	if strings.Contains(id, "legacy") {
		card.Base = CardBranch(obj, "legacy")
	}
	if _, err := db.GetCard(context.Background(), id); errors.Is(err, sql.ErrNoRows) {
		if err := db.CreateCard(context.Background(), &card); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	queueExistingRepair(t, db, id, head, base)
}

func queueExistingRepair(t *testing.T, db *store.Store, id, head, base string) {
	t.Helper()
	ctx := context.Background()
	card, err := db.GetCard(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	card.Status = model.CardMergeQueued
	card.WaitReason = ""
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	exit := 1
	attempt := model.Attempt{
		ID: "a-" + id, Card: id, BaseCommit: base, HeadCommit: head,
		EndedAt: time.Now().UTC(), Outcome: model.OutcomeTestsFailed, Exit: &exit,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
}

func assertCardExists(t *testing.T, db *store.Store, id string) model.Card {
	t.Helper()
	card, err := db.GetCard(context.Background(), id)
	if err != nil {
		t.Fatalf("card %s: %v", id, err)
	}
	return card
}

func assertNoCard(t *testing.T, db *store.Store, id string) {
	t.Helper()
	card, err := db.GetCard(context.Background(), id)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("card %s should not exist: %+v %v", id, card, err)
	}
}

func stoppedQuestions(t *testing.T, db *store.Store, cardID string) []model.Question {
	t.Helper()
	all, err := db.ListQuestions(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	var out []model.Question
	for _, q := range all {
		if q.Scope == cardID && store.IsUnchangedMergeRepairQuestion(q) {
			out = append(out, q)
		}
	}
	return out
}

func assertStoppedRepair(t *testing.T, db *store.Store, id string, limit int) model.Question {
	t.Helper()
	card := assertCardExists(t, db, id)
	questions := stoppedQuestions(t, db, id)
	if card.Status != model.CardNeedsInput || card.WaitReason != "" || card.WaitQuestionID == "" || len(questions) != 1 {
		t.Fatalf("stopped card %+v questions %+v", card, questions)
	}
	q := questions[0]
	if card.WaitQuestionID != q.ID || q.Text != store.UnchangedMergeRepairReason(limit) {
		t.Fatalf("stopped card %+v question %+v", card, q)
	}
	return q
}
