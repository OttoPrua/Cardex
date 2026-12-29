package sched

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
)

func TestTerminalObjectiveStopsOnlyLongTailDecisionReminders(t *testing.T) {
	for _, tc := range []struct {
		status model.ObjectiveStatus
		want   int
	}{
		{model.ObjectiveCanceled, 5},
		{model.ObjectiveDone, 5},
		{model.ObjectivePaused, 6},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			ctx := t.Context()
			db, home := stallWakeTestDB(t)
			q := plantWakeQuestion(t, db, "a", "q-done", model.QuestionDone, "approve completion?")
			now := time.Unix(1000, 0)
			deliveries := 0
			r := New(home)
			r.Now = func() time.Time { return now }
			r.mail = notify.New(func(context.Context, []string) error { deliveries++; return nil }, r.Now)
			wake := func() {
				t.Helper()
				if err := r.notify(ctx, db); err != nil {
					t.Fatal(err)
				}
			}
			wake()
			obj, err := db.GetObjective(ctx, q.Objective)
			if err != nil {
				t.Fatal(err)
			}
			obj.Status = tc.status
			if err := db.UpdateObjective(ctx, &obj); err != nil {
				t.Fatal(err)
			}
			for _, gap := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour} {
				now = now.Add(gap + time.Nanosecond)
				wake()
			}
			if deliveries != 5 {
				t.Fatalf("regular delivery rounds: got %d, want 5", deliveries)
			}
			now = now.Add(6 * time.Hour)
			wake()
			if deliveries != tc.want {
				t.Fatalf("delivery rounds after long-tail deadline: got %d, want %d", deliveries, tc.want)
			}
		})
	}
}
