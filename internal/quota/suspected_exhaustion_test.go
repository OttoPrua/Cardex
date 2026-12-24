package quota

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSuspectedExhaustionFreshPositiveSnapshotClearsOnlyMatchingScope(t *testing.T) {
	home, now := t.TempDir(), time.Now().UTC()
	ch := model.Channel{ID: "agy", Runner: model.RunnerAGY}
	if _, err := SaveMappingConfirmation(home, ch, "antigravity", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	for _, name := range []string{"gemini", "claude"} {
		if err := ObserveSuspectedExhaustion(home, pool, name, name, now, true, false, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	ratio := .5
	snapshot := Subscription{Provider: "antigravity", Source: "cli", State: "known", CapturedAt: now.Add(time.Second),
		Windows: []SubscriptionWindow{{ID: "gemini-weekly", Remaining: &ratio}}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, snapshot.CapturedAt, SubscriptionMaxAge); err != nil {
		t.Fatal(err)
	}
	if states := SuspectedExhaustions(home, pool); len(states) != 1 || states[0].Model != "claude" {
		t.Fatalf("wrong scopes after positive snapshot: %+v", states)
	}
}
