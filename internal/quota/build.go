package quota

import (
	"context"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// LimitObservation is a quota block evidence record replayed by BuildLedger.
// ResetAt is set when a real provider reset time is known. When ResetAt is nil,
// RetryAfter holds the local re-check time (D-11) and Reset remains unknown.
type LimitObservation struct {
	Channel    string
	AttemptID  string
	ObservedAt time.Time
	Scope      string
	ResetAt    *time.Time
	RetryAfter *time.Time
	Source     string
}

// BuildInput is the immutable snapshot of facts passed to BuildLedger.
type BuildInput struct {
	Channels []model.Channel
	Attempts []model.Attempt
	Blocks   []LimitObservation
	// Unsent records attempt IDs with explicit proof that no request was sent
	// (for example, a host_finish event with started: false). Launch failures
	// without explicit unsent proof are counted as potentially consuming quota.
	Unsent map[string]bool
	Now    time.Time
}

// BuildLedger builds a unified quota Ledger from channels, local finished
// attempts, and quota block observations. Dispatch, failover, and route
// simulation all call BuildLedger so they agree on window usage and blocks.
func BuildLedger(ctx context.Context, in BuildInput) (*Ledger, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := in.Now.UTC()
	if in.Now.IsZero() {
		now = time.Now().UTC()
	}
	led := New()
	led.SetClock(func() time.Time { return now })
	known := make(map[string]bool, len(in.Channels))
	for _, ch := range in.Channels {
		led.Configure(ch)
		known[ch.ID] = true
	}
	seenAttempts := make(map[string]bool, len(in.Attempts))
	for i := range in.Attempts {
		a := in.Attempts[i]
		if a.ID != "" {
			if seenAttempts[a.ID] {
				continue
			}
			seenAttempts[a.ID] = true
		}
		chID := a.Route.Channel
		if chID == "" || !known[chID] || !attemptFinishedForLedger(a) {
			continue
		}
		// Only exclude launch_failed when there is explicit unsent proof.
		if a.Usage.Source == "strict_budget_no_send" {
			continue
		}
		if (a.ErrorClass == model.ErrorLaunchFailed || a.Outcome == model.OutcomeLaunchFailed) && in.Unsent[a.ID] {
			continue
		}
		ended := a.EndedAt
		if ended.IsZero() {
			ended = a.StartedAt
		}
		if ended.IsZero() {
			continue
		}
		ended = ended.UTC()
		// Clock rollback / future attempt: ignore until now catches up.
		if ended.After(now) {
			continue
		}
		usage := a.Usage
		if usage.Tokens > 0 && strings.TrimSpace(usage.Source) == "" {
			usage.Source = "attempt"
		}
		if err := led.Record(ctx, chID, usage, a.StartedAt, ended); err != nil {
			return nil, err
		}
	}

	type bestReset struct {
		observed time.Time
		reset    time.Time
		ok       bool
	}
	resets := map[string]bestReset{}
	retries := map[string]time.Time{}
	for _, b := range in.Blocks {
		if b.Channel == "" || b.Scope != "" && b.Scope != "*" {
			continue
		}
		if b.ResetAt != nil && !b.ResetAt.IsZero() {
			reset := b.ResetAt.UTC()
			if !reset.After(now) {
				continue
			}
			obs := b.ObservedAt.UTC()
			cur := resets[b.Channel]
			if !cur.ok || obs.After(cur.observed) || (obs.Equal(cur.observed) && reset.After(cur.reset)) {
				resets[b.Channel] = bestReset{observed: obs, reset: reset, ok: true}
			}
			continue
		}
		if b.RetryAfter != nil && !b.RetryAfter.IsZero() {
			ra := b.RetryAfter.UTC()
			if !ra.After(now) {
				continue
			}
			if ra.After(retries[b.Channel]) {
				retries[b.Channel] = ra
			}
		}
	}
	for chID, r := range resets {
		if err := led.ObserveLimit(ctx, chID, r.reset); err != nil {
			return nil, err
		}
	}
	for chID, ra := range retries {
		if err := led.ObserveRetryAfter(ctx, chID, ra); err != nil {
			return nil, err
		}
	}
	return led, nil
}

func attemptFinishedForLedger(a model.Attempt) bool {
	return a.Outcome != "" || a.Exit != nil || !a.EndedAt.IsZero()
}
