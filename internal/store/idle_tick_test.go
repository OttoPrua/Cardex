package store

import (
	"slices"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestIdleMergeAndNotifyPlans(t *testing.T) {
	db, _ := openPR9TestStore(t)
	for _, tc := range []struct {
		name, query, index string
		args               []any
	}{
		{"merge", objectiveSelect + mergeObjectivesWhere + " ORDER BY id", "cards_merge_work_v20", nil},
		{"merge-tail", mergeClosedThroughSQL, "events_merge_closed_v20", []any{"last"}},
		{"questions", notificationQuestionsSQL, "questions_unanswered_v20", nil},
		{"wake-history", "SELECT id, ts, entity, event_type, data FROM events WHERE entity=?" + eventTimeOrder, "events_entity_type", []any{model.StallNoticeEntity}},
		{"due", dueLifecycleSQL, "lifecycle_outbox_pending", []any{LifecycleMaxAttempts, 1}},
		{"stuck", stuckLifecycleSQL, "lifecycle_outbox_pending", []any{LifecycleMaxAttempts, 1}},
		{"digest", pendingLifecycleDigestSQL, "lifecycle_outbox_pending", []any{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := explainPlan(t, db, tc.query, tc.args...)
			if !strings.Contains(plan, tc.index) || strings.Contains(strings.ReplaceAll(plan, "SCAN CONSTANT ROW", ""), "SCAN ") {
				t.Fatalf("unexpected plan:\n%s", plan)
			}
		})
	}
}

func TestIdleMergeRecoveryAndNotificationPeers(t *testing.T) {
	db, _ := openPR9TestStore(t)
	ctx := t.Context()
	for _, id := range []string{"idle", "queued", "paused", "isolated", "tail", "batch"} {
		obj := model.Objective{ID: id, Mode: model.ModeAuto, Status: model.ObjectiveActive, FreezeMode: model.FreezeSafe}
		switch id {
		case "batch":
			obj.Mode, obj.Review = model.ModeManual, string(model.ReviewBatch)
		case "paused":
			obj.Status = model.ObjectivePaused
		case "queued":
			obj.Status = model.ObjectiveDoneCandidate
		}
		if err := db.CreateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
		card := model.Card{ID: "c-" + id, Objective: id, Kind: model.KindDev, Status: model.CardMerged, Tier: model.TierT1}
		switch id {
		case "paused", "queued":
			card.Status = model.CardMergeQueued
		case "isolated":
			card.Status, card.WaitReason = model.CardNeedsInput, PersistentMergeWaitReason
		case "tail":
			card.Kind = model.KindRebase
		}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
	}
	objs, err := db.ListMergeObjectives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, obj := range objs {
		ids = append(ids, obj.ID)
	}
	if !slices.Equal(ids, []string{"batch", "isolated", "queued", "tail"}) {
		t.Fatalf("merge objectives = %v", ids)
	}

	for _, q := range []model.Question{
		{ID: "a", Objective: "idle", Kind: model.QuestionCustom, Answer: "done"},
		{ID: "b", Objective: "batch", Kind: model.QuestionCustom, Answer: "done"},
		{ID: "c", Objective: "batch", Kind: model.QuestionCustom},
	} {
		if err := db.CreateQuestion(ctx, &q); err != nil {
			t.Fatal(err)
		}
	}
	qs, err := db.ListNotificationQuestions(ctx)
	if err != nil || len(qs) != 2 || qs[0].ID != "b" || qs[1].ID != "c" {
		t.Fatalf("retry peers = %+v, %v", qs, err)
	}
	qs[1].Answer = "done"
	if err := db.UpdateQuestion(ctx, &qs[1]); err != nil {
		t.Fatal(err)
	}
	if qs, err := db.ListNotificationQuestions(ctx); err != nil || len(qs) != 0 {
		t.Fatalf("settled = %+v, %v", qs, err)
	}
}

func TestCX37NormEvents(t *testing.T) {
	for input, want := range map[string]string{"  BLOCKERS ": "blockers", "true": "on", "false": "off", "inherit": "", "": "", "on": "on", "off": "off"} {
		got := input
		if err := normEvents(&got); err != nil || got != want {
			t.Fatalf("normEvents(%q)=%q want %q err=%v", input, got, want, err)
		}
	}
	bad := "blocker"
	if normEvents(&bad) == nil {
		t.Fatal("invalid events accepted")
	}
}
