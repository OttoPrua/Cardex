package notify

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCX37VerifiedQuestion(t *testing.T) {
	for _, tc := range []struct {
		name, bound, answer, scopeKind string
		status                         model.CardStatus
		extra, suppress                bool
	}{
		{"bound", "q", "", "card", model.CardNeedsInput, false, true},
		{"legacy-bound", "q", "", "", model.CardNeedsInput, false, true},
		{"no-channel", "", "", "card", model.CardNeedsInput, false, true},
		{"failed", "q", "", "card", model.CardFailed, false, true},
		{"rejected", "q", "reject", "card", model.CardNeedsInput, false, false},
		{"stale-with-open", "q", "reject", "card", model.CardNeedsInput, true, true},
		{"wrong-scope", "q", "", "objective", model.CardNeedsInput, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openLifeDB(t, t.TempDir())
			seedLife(t, db, "blockers", "inherit")
			calls := collectLifecycleDigest(t)
			c := mustLifeCard(t, db)
			c.Status, c.WaitQuestionID = tc.status, tc.bound
			q := model.Question{ID: "q", Scope: c.ID, ScopeKind: tc.scopeKind, Objective: c.Objective, Kind: model.QuestionCustom, Text: "review", Answer: tc.answer}
			if err := db.WithTx(ctx, func(tx context.Context) error {
				if err := db.UpdateCard(tx, &c); err != nil {
					return err
				}
				if err := db.CreateQuestion(tx, &q); err != nil {
					return err
				}
				if tc.extra {
					q.ID, q.Answer = "other", ""
					return db.CreateQuestion(tx, &q)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			want := 1
			if tc.suppress {
				want = 0
			}
			if len(*calls) != want {
				t.Fatalf("transition calls=%v want %d", *calls, want)
			}
			if err := db.NoteReworkLimit(ctx, c, "limit", "q"); err != nil {
				t.Fatal(err)
			}
			rows, err := db.ListLifecycle(ctx)
			if err != nil || len(rows) != 2*want || len(*calls) != 2*want {
				t.Fatalf("rows=%+v calls=%v err=%v", rows, *calls, err)
			}
			if want == 1 && mustLifecyclePayload(t, rows[0].Payload).Status != string(tc.status) {
				t.Fatal("missing transition wake")
			}
		})
	}
}

func TestCX37ImmediateBlockers(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "off", "blockers")
	obj, err := db.GetObjective(ctx, "o1")
	if err != nil {
		t.Fatal(err)
	}
	obj.Origin = "file:box"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
		t.Fatal(err)
	}
	c := lifeDigestCard(t, db, "quiet", model.CardMerged, "", model.ErrorNone)
	if err := db.NoteChannelDegraded(ctx, c, model.Attempt{}, "offline"); err != nil {
		t.Fatal(err)
	}
	if rows, err := db.ListLifecycle(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("noise rows=%+v err=%v", rows, err)
	}
	lifeDigestCard(t, db, "input", model.CardNeedsInput, "", model.ErrorNone)
	lifeDigestCard(t, db, "failure", model.CardFailed, "broken", model.ErrorNone)
	for _, kind := range []string{"blocked", "decision_required"} {
		if err := db.NoteProgressNotice(ctx, mustLifeCard(t, db), model.Attempt{ID: "a"}, store.ProgressNotice{Kind: kind, Blocker: "wait", RequestedAction: "choose"}); err != nil {
			t.Fatal(err)
		}
	}
	rows := waitNotices(t, db, 4)
	for i, status := range []string{"needs_input", "failed", "blocked", "decision_required"} {
		p := mustLifecyclePayload(t, rows[i].Payload)
		if p.Status != status || p.Digest != nil || rows[i].Done != store.LifecycleDelivered {
			t.Fatalf("want immediate %s, got %+v", status, rows[i])
		}
	}
}

func TestCX37SwitchQueuedNoise(t *testing.T) {
	ctx := t.Context()
	db := openLifeDB(t, t.TempDir())
	seedLife(t, db, "", "on")
	calls := collectLifecycleDigest(t)
	hook := store.PublishCardNote
	store.PublishCardNote = nil
	t.Cleanup(func() { store.PublishCardNote = hook })
	for _, id := range []string{"ordinary", "digest"} {
		if id == "digest" {
			if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
				t.Fatal(err)
			}
		}
		c := lifeDigestCard(t, db, id, model.CardMerged, "", model.ErrorNone)
		if err := db.NoteChannelDegraded(ctx, c, model.Attempt{}, "offline"); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().Add(time.Hour)
	ids, err := db.DueLifecycle(ctx, now)
	if err != nil || len(ids) != 2 {
		t.Fatalf("ordinary ids=%v err=%v", ids, err)
	}
	sources, err := db.LifecycleDigestSources(ctx, "o1")
	if err != nil || len(sources) != 2 {
		t.Fatalf("sources=%v err=%v", sources, err)
	}
	for _, mode := range []string{"off", "blockers"} {
		setEvents(t, db, "on", mode)
		for _, obj := range []string{"", "o1"} {
			if pending, err := db.HasPendingLifecycleDigest(ctx, obj); err != nil || pending {
				t.Fatalf("%s pending=%t err=%v", mode, pending, err)
			}
		}
		if err := flushLifecycle(ctx, db, now); err != nil || len(*calls) != 0 {
			t.Fatalf("%s calls=%v err=%v", mode, *calls, err)
		}
	}
	rows, err := db.ListLifecycle(ctx)
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}
	for _, row := range rows[:2] {
		if row.Done == 0 || row.Attempts != 0 {
			t.Fatalf("not suppressed: %+v", row)
		}
	}
}

func TestCX37QueuedQuestion(t *testing.T) {
	for _, mode := range []string{"ordinary", "digest"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := openLifeDB(t, t.TempDir())
			seedLife(t, db, "", "on")
			calls := collectLifecycleDigest(t)
			hook := store.PublishCardNote
			store.PublishCardNote = nil
			t.Cleanup(func() { store.PublishCardNote = hook })
			kind := ""
			if mode == "digest" {
				kind = "card"
				if err := db.SetLifecycleDigest(ctx, "o1", "30m"); err != nil {
					t.Fatal(err)
				}
			}
			c := lifeDigestCard(t, db, "queued", model.CardFailed, "broken", model.ErrorNone)
			rows, err := db.ListLifecycle(ctx)
			if err != nil || len(rows) != 1 || rows[0].Done != 0 || (mustLifecyclePayload(t, rows[0].Payload).Digest != nil) != (mode == "digest") {
				t.Fatalf("queued=%v err=%v", rows, err)
			}
			q := model.Question{ID: "q", Scope: c.ID, ScopeKind: kind, Objective: c.Objective, Kind: model.QuestionCustom, Text: "review"}
			if err := db.CreateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			c.WaitQuestionID = q.ID
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			setEvents(t, db, "on", "blockers")
			now := time.Now().Add(time.Hour)
			if err := flushLifecycle(ctx, db, now); err != nil || len(*calls) != 0 {
				t.Fatalf("pending question calls=%v err=%v", *calls, err)
			}
			rows, err = db.ListLifecycle(ctx)
			if err != nil || len(rows) != 1 || rows[0].Done == 0 || rows[0].Attempts != 0 {
				t.Fatalf("expected retirement without delivery, rows=%v err=%v", rows, err)
			}
			q.Answer = "retry"
			if err := db.UpdateQuestion(ctx, &q); err != nil {
				t.Fatal(err)
			}
			c.Status, c.WaitReason, c.WaitQuestionID = model.CardReady, "", ""
			if err := db.UpdateCard(ctx, &c); err != nil {
				t.Fatal(err)
			}
			if err := flushLifecycle(ctx, db, now.Add(time.Hour)); err != nil || len(*calls) != 0 {
				t.Fatalf("after recovery calls=%v err=%v", *calls, err)
			}
			if pending, err := db.HasPendingLifecycleDigest(ctx, "o1"); err != nil || pending {
				t.Fatalf("pending=%v err=%v", pending, err)
			}
		})
	}
}
