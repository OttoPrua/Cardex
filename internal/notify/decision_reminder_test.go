package notify

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDecisionReminderLongTail(t *testing.T) {
	for _, kind := range append(model.AllQuestionKinds(), "") {
		t.Run(string(kind), func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			msg := Message{Home: t.TempDir(), QuestionID: "q", Kind: string(kind), Origin: "codex:manager"}
			calls := 0
			newService := func() *Service {
				return New(func(context.Context, []string) error { calls++; return nil }, func() time.Time { return now })
			}
			svc := newService()
			deliver := func(want int) {
				t.Helper()
				if err := svc.Deliver(ctx, msg); err != nil {
					t.Fatal(err)
				}
				if calls != want {
					t.Fatalf("at %s: %d deliveries, want %d", now, calls, want)
				}
			}
			deliver(1)
			for i, gap := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
				now = now.Add(gap)
				deliver(i + 1)
				now = now.Add(time.Nanosecond)
				deliver(i + 2)
			}
			want := 5
			for range 2 {
				svc = newService()
				now = now.Add(6*time.Hour - time.Nanosecond)
				deliver(want)
				now = now.Add(time.Nanosecond)
				switch kind {
				case model.QuestionFreeze, model.QuestionReopen, model.QuestionBreaker, model.QuestionBudget,
					model.QuestionManualIntegration, model.QuestionDone:
					want++
				}
				deliver(want)
				deliver(want)
			}
		})
	}
}
