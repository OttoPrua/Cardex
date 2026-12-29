package notify

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDecisionReminderLongTail(t *testing.T) {
	for _, kind := range append(model.AllQuestionKinds(), "") {
		t.Run(string(kind), func(t *testing.T) {
			ctx := context.Background()
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			msg := Message{Home: t.TempDir(), QuestionID: "q", Text: "decision body", Objective: "o", Kind: string(kind), Origin: "codex:manager", Fallback: "lark:chat"}
			switch kind {
			case model.QuestionFreeze, model.QuestionReopen, model.QuestionBreaker, model.QuestionBudget,
				model.QuestionManualIntegration, model.QuestionDone:
				msg.OwnerOnly = true
			}
			calls := map[string]int{}
			newService := func() *Service {
				return New(func(_ context.Context, argv []string) error {
					calls[argv[0]]++
					round := calls[argv[0]]
					want := msg.Text
					if round > 1 {
						want = "[reminder #" + strconv.Itoa(round) + "] question q still awaiting answer (objective=o); run: cardex --json question show -- q"
					}
					if msg.OwnerOnly {
						want = "owner-only\n" + want
					}
					if got := argv[len(argv)-1]; got != want {
						t.Fatalf("%s round %d: %q", argv[0], round, got)
					}
					return nil
				}, func() time.Time { return now })
			}
			svc := newService()
			deliver := func(want int) {
				t.Helper()
				if err := svc.Deliver(ctx, msg); err != nil {
					t.Fatal(err)
				}
				if calls["codex"] != want || calls["lark-cli"] != want {
					t.Fatalf("at %s: %v deliveries, want %d per adapter", now, calls, want)
				}
			}
			deliver(1)
			for i, gap := range []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour} {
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
				if msg.OwnerOnly {
					want++
				}
				deliver(want)
				deliver(want)
			}
		})
	}
}
