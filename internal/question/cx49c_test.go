package question

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func blockedDecision(t *testing.T, withBinding bool) *store.Store {
	t.Helper()
	ctx := t.Context()
	db := openStore(t)
	db.SetLifecycleWake(func() {})
	obj := model.Objective{ID: "o", Events: "on", Origin: "file:manager", Status: model.ObjectiveActive, Mode: model.ModeManual, FreezeMode: model.FreezeSafe}
	parent := model.Card{ID: "dev", Objective: obj.ID, Kind: model.KindDev, Status: model.CardReviewing, AuthorFamily: "author", Review: "auto"}
	prior := model.Card{ID: "rv", Objective: obj.ID, Kind: model.KindReview, Deps: []string{parent.ID}, Status: model.CardDone, Review: "check",
		Tier: model.TierT3, Body: "PRIVATE\n" + model.ReviewHoldMarker + "\ntier=T3\nchannel=held\nmodel=prior\n"}
	q := model.Question{ID: "q", Objective: obj.ID, Scope: parent.ID, ScopeKind: "card", Kind: model.QuestionCustom,
		Text: "review blocked: not a binding", Options: []string{"rereview", "redev", "reject"}}
	for _, err := range []error{
		db.CreateObjective(ctx, &obj), db.CreateCard(ctx, &parent), db.CreateCard(ctx, &prior),
		db.CreateAttempt(ctx, &model.Attempt{ID: "source", Card: parent.ID, BaseCommit: "base", HeadCommit: "head", Outcome: model.OutcomePassed}),
		db.CreateAttempt(ctx, &model.Attempt{ID: "review", Card: prior.ID, BaseCommit: "head", Outcome: model.OutcomePassed}),
		db.CreateQuestion(ctx, &q),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if withBinding {
		data, err := json.Marshal(model.ReviewBlockedDecision{ParentCardID: parent.ID, SourceAttemptID: "source", CandidateBase: "base",
			CandidateHead: "head", ReviewCardID: prior.ID, ReviewAttemptID: "review"})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{Entity: "question:q", Type: model.EventReviewBlockedDecision, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	parent.Status, parent.WaitQuestionID, parent.WaitReason = model.CardNeedsInput, q.ID, "blocked"
	if err := db.UpdateCard(ctx, &parent); err != nil {
		t.Fatal(err)
	}
	checkDecisionLifecycle(t, db, 0)
	return db
}

func checkDecisionLifecycle(t *testing.T, db *store.Store, want int) {
	t.Helper()
	rows, err := db.ListLifecycle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var p store.Pulse
		if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
			t.Fatal(err)
		}
		if p.Status == "needs_input" && p.QuestionID == "q" && row.Done == want {
			return
		}
	}
	t.Fatalf("missing needs_input row with done=%d: %+v", want, rows)
}

func TestCX49RereviewConcurrent(t *testing.T) {
	ctx := t.Context()
	db := blockedDecision(t, true)
	raw, err := sql.Open("sqlite", filepath.Join(db.Home(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`CREATE TRIGGER forbid_dev_ready BEFORE UPDATE OF status ON cards
		WHEN NEW.id='dev' AND NEW.status IN ('ready','merge_queued')
		BEGIN SELECT RAISE(ABORT, 'review cannot queue dev or merge'); END`); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type result struct {
		id  string
		err error
	}
	done := make(chan result, 2)
	// Both callers submit the same data before the store bounds the note and paths.
	note := strings.Repeat("复核", 200)
	evidence := []string{"./proof", "proof", "a", "b", "c", "d", "e", "f", "g", "h"}
	for range 2 {
		go func() {
			<-start
			_, id, err := AnswerReviewBlocked(ctx, New(db, nil), "q", "rereview", ManualRoute{}, note, evidence)
			done <- result{id, err}
		}()
	}
	close(start)
	a, b := <-done, <-done
	if a.err != nil || b.err != nil || a.id == "" || a.id != b.id {
		t.Fatalf("concurrent answers: %q %v and %q %v", a.id, a.err, b.id, b.err)
	}
	if _, err := New(db, nil).Answer(ctx, "q", "rereview"); err != nil {
		t.Fatal(err)
	}
	created, err := db.GetCard(ctx, a.id)
	floor, channel, name, held, holdErr := model.ParseReviewHold(created.Body)
	if err != nil || holdErr != nil || !held || floor != model.TierT1 || created.Tier != floor || channel != "held" || name != "prior" ||
		created.Channel != channel || created.Model != name || created.ManualChannel != "" || created.Status != model.CardReady ||
		created.AuthorFamily != "author" || created.Review != "check" || !strings.HasPrefix(created.Body, "复核模式：check") ||
		!slices.Equal(created.Deps, []string{"dev"}) || strings.Contains(created.Body, "PRIVATE") {
		t.Fatalf("rereview %+v err=%v hold=%v", created, err, holdErr)
	}
	if cards, err := db.ListCards(ctx, "o"); err != nil || len(cards) != 3 {
		t.Fatalf("cards %+v: %v", cards, err)
	}
	if p, err := db.GetCard(ctx, "dev"); err != nil || p.Status != model.CardReviewing || p.WaitQuestionID != "" || p.WaitReason != "" {
		t.Fatalf("parent %+v: %v", p, err)
	}
	for _, pair := range [][2]string{{"question:q", model.EventBlockedReviewRereview}, {"question:q", "question_answered"}, {"objective:o", model.EventObjectiveDecision}, {"card:dev", model.EventReviewSupplement}, {"card:dev", "review_planned"}} {
		if events, err := db.ListEntityEvents(ctx, pair[0], pair[1]); err != nil || len(events) != 1 {
			t.Fatalf("%v events %+v: %v", pair, events, err)
		}
	}
	checkDecisionLifecycle(t, db, 3)
	created.Status = model.CardDone
	if err := db.UpdateCard(ctx, &created); err != nil {
		t.Fatal(err)
	}
	if _, err := New(db, nil).Answer(ctx, "q", "rereview"); err == nil {
		t.Fatal("accepted a completed round")
	}
}

func TestCX49ReviewBlockedReplay(t *testing.T) {
	for _, option := range []string{"rereview", "redev"} {
		t.Run(option, func(t *testing.T) {
			db, ctx := blockedDecision(t, true), t.Context()
			svc := New(db, nil)
			pin := ManualRoute{SetChannel: true, Channel: "new", SetModel: true, Model: "replacement"}
			var note string
			var paths []string
			if option == "rereview" {
				note, paths = " verify ", []string{"./proof", "report"}
			}
			_, id, err := AnswerReviewBlocked(ctx, svc, "q", option, pin, note, paths)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name    string
				pin     ManualRoute
				note    string
				paths   []string
				wantErr bool
			}{
				{"empty", ManualRoute{}, "", nil, false},
				{"identical", pin, note, paths, false},
				{"channel", ManualRoute{SetChannel: true, Channel: "other"}, "", nil, true},
				{"model", ManualRoute{SetModel: true, Model: "other"}, "", nil, true},
				{"note", pin, "different", paths, true},
				{"evidence", pin, note, []string{"proof", "new"}, true},
			} {
				_, got, err := AnswerReviewBlocked(ctx, svc, "q", option, tc.pin, tc.note, tc.paths)
				if (err != nil) != tc.wantErr || (!tc.wantErr && got != id) {
					t.Errorf("%s replay got %q, %v", tc.name, got, err)
				}
			}
			if option == "rereview" {
				if hints, err := db.ListReviewSupplements(ctx, "dev", "head"); err != nil || len(hints) != 1 || hints[0].Note != "verify" ||
					!slices.Equal(hints[0].EvidencePaths, []string{"proof", "report"}) {
					t.Fatalf("supplements after replay %+v: %v", hints, err)
				}
			}
		})
	}
}

func TestCX49ReviewBlockedGuards(t *testing.T) {
	for _, tc := range []string{"missing binding", "duplicate binding", "head drift", "no pass", "new attempt same head", "budget", "other question", "invalid evidence", "stale wait"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			db := blockedDecision(t, tc != "missing binding")
			var err error
			note := "verify"
			switch tc {
			case "duplicate binding":
				err = db.AppendEvent(ctx, &model.Event{Entity: "question:q", Type: model.EventReviewBlockedDecision, Data: []byte("{}")})
			case "head drift", "no pass":
				a, getErr := db.GetAttempt(ctx, "source")
				if getErr != nil {
					t.Fatal(getErr)
				}
				if tc == "head drift" {
					a.HeadCommit = "other"
				} else {
					a.Outcome = model.OutcomeTestsFailed
				}
				err = db.UpdateAttempt(ctx, &a)
			case "new attempt same head":
				err = db.CreateAttempt(ctx, &model.Attempt{ID: "next", Card: "dev", Index: 1, Outcome: model.OutcomePassed, BaseCommit: "base", HeadCommit: "head"})
			case "budget":
				err = db.CreateQuestion(ctx, &model.Question{Kind: model.QuestionBudget, Scope: "o", ScopeKind: "objective", Objective: "o"})
			case "other question":
				err = db.CreateQuestion(ctx, &model.Question{Kind: model.QuestionCustom, Scope: "dev", ScopeKind: "card", Objective: "o"})
			case "invalid evidence":
				note = " "
			case "stale wait":
				p, getErr := db.GetCard(ctx, "dev")
				if getErr != nil {
					t.Fatal(getErr)
				}
				p.WaitQuestionID = "other"
				err = db.UpdateCard(ctx, &p)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := AnswerReviewBlocked(ctx, New(db, nil), "q", "rereview", ManualRoute{}, note, nil); err == nil {
				t.Fatal("unexpected success")
			}
			if tc == "budget" || tc == "other question" || tc == "missing binding" {
				if _, err := New(db, nil).Answer(ctx, "q", "redev"); err == nil {
					t.Fatal("redev bypassed blocker")
				}
			}
			if q, err := db.GetQuestion(ctx, "q"); err != nil || q.Answer != "" {
				t.Fatalf("question %+v %v", q, err)
			}
			if p, err := db.GetCard(ctx, "dev"); err != nil || p.Status != model.CardNeedsInput {
				t.Fatalf("parent %+v %v", p, err)
			}
			if cards, err := db.ListCards(ctx, "o"); err != nil || len(cards) != 2 {
				t.Fatalf("cards %+v %v", cards, err)
			}
			if events, err := db.ListEntityEvents(ctx, "question:q", "question_answered"); err != nil || len(events) != 0 {
				t.Fatalf("answer leaked %+v %v", events, err)
			}
			checkDecisionLifecycle(t, db, 0)
		})
	}
}

func TestCX49ReviewBlockedRedevAndReject(t *testing.T) {
	for _, option := range []string{"redev", "reject"} {
		t.Run(option, func(t *testing.T) {
			db, ctx := blockedDecision(t, true), t.Context()
			pin := ManualRoute{}
			if option == "redev" {
				pin = ManualRoute{SetChannel: true, Channel: "new", SetModel: true, Model: "replacement"}
			}
			q, err := AnswerWithManualRoute(ctx, db, nil, "q", option, pin)
			if err != nil || q.Answer != option {
				t.Fatalf("answer %+v %v", q, err)
			}
			parent, err := db.GetCard(ctx, "dev")
			if err != nil {
				t.Fatal(err)
			}
			if option == "redev" {
				if parent.Status != model.CardReady || parent.WaitQuestionID != "" || parent.WaitReason != "" || parent.ManualChannel != pin.Channel || parent.ManualModel != pin.Model {
					t.Fatalf("redev %+v", parent)
				}
			} else if parent.Status != model.CardNeedsInput || parent.ManualChannel != "" {
				t.Fatalf("reject %+v", parent)
			}
			if _, err := New(db, nil).Answer(ctx, "q", "rereview"); err == nil {
				t.Fatal("changed a settled answer")
			}
			if cards, err := db.ListCards(ctx, "o"); err != nil || len(cards) != 2 {
				t.Fatalf("cards %+v %v", cards, err)
			}
			checkDecisionLifecycle(t, db, 3)
		})
	}
}

func TestRereviewBlankChannel(t *testing.T) {
	checkRereviewBlankPin(t, ManualRoute{SetChannel: true, Channel: "   "}, "--channel")
}

func TestRereviewBlankModel(t *testing.T) {
	checkRereviewBlankPin(t, ManualRoute{SetModel: true, Model: "   "}, "--model")
}

func checkRereviewBlankPin(t *testing.T, pin ManualRoute, flag string) {
	t.Helper()
	ctx := t.Context()
	db := blockedDecision(t, true)
	snapshot := func() string {
		q, err := db.GetQuestion(ctx, "q")
		if err != nil {
			t.Fatal(err)
		}
		cards, err := db.ListCards(ctx, "o")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal([]any{q, cards})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	before := snapshot()
	_, id, err := AnswerReviewBlocked(ctx, New(db, nil), "q", "rereview", pin, "note", nil)
	if err == nil || !strings.Contains(err.Error(), flag+" must not be blank") || id != "" {
		t.Fatalf("child %q, error %v", id, err)
	}
	if snapshot() != before {
		t.Fatalf("blank %s changed question or cards", flag)
	}
	checkDecisionLifecycle(t, db, 0)
}

func TestRereviewEmptyModeDefaultsToFull(t *testing.T) {
	ctx := t.Context()
	db := blockedDecision(t, true)
	prior, err := db.GetCard(ctx, "rv")
	if err != nil {
		t.Fatal(err)
	}
	prior.Review = ""
	if err := db.UpdateCard(ctx, &prior); err != nil {
		t.Fatal(err)
	}
	_, id, err := AnswerReviewBlocked(ctx, New(db, nil), "q", "rereview", ManualRoute{}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	child, err := db.GetCard(ctx, id)
	if err != nil || child.Review != string(model.ReviewFull) {
		t.Fatalf("review mode %q, error %v", child.Review, err)
	}
	events, err := db.ListEntityEvents(ctx, "card:dev", "review_planned")
	var plan map[string]string
	if err != nil || len(events) != 1 || json.Unmarshal(events[0].Data, &plan) != nil || plan["review"] != id || plan["mode"] != "review" {
		t.Fatalf("plan %+v, error %v", events, err)
	}
}
