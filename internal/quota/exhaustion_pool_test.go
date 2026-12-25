package quota

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestExhaustionPoolUsesCursorResetRegardlessOfObservationOrder(t *testing.T) {
	const name = "limited"
	at := time.Now().UTC()
	undatedAt := at.Add(time.Minute)
	reset := at.Add(time.Hour)
	pool := ChannelExhaustionPool(model.Channel{ID: "cursor", Runner: model.RunnerCursor})
	for _, tc := range []struct {
		name         string
		reset        time.Time
		undatedFirst bool
		wantRecheck  bool
	}{
		{name: "dated first", reset: reset},
		{name: "undated first", reset: reset, undatedFirst: true},
		{name: "reset predates undated failure", reset: undatedAt, undatedFirst: true, wantRecheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			dated := func() error { return ObserveModelExhaustion(home, pool, name, at, tc.reset) }
			undated := func() error {
				return ObserveModelExhaustionForRecheck(home, pool, name, "undated", undatedAt, 12*time.Hour)
			}
			first, second := dated, undated
			if tc.undatedFirst {
				first, second = undated, dated
			}
			if err := first(); err != nil {
				t.Fatal(err)
			}
			if err := second(); err != nil {
				t.Fatal(err)
			}
			if blocked := SuspectedExhaustionBlocks(home, pool, undatedAt, true).Blocks(pool, name); blocked != tc.wantRecheck {
				t.Fatalf("fallback hold blocks = %v, want %v", blocked, tc.wantRecheck)
			}
			if !tc.wantRecheck && !ActiveExhaustion(home, pool, reset.Add(-time.Second)).Blocks(pool, name) {
				t.Fatal("trusted reset was lost")
			}
			if ActiveExhaustion(home, pool, tc.reset).Blocks(pool, name) {
				t.Fatal("dated hold did not expire at reset")
			}
		})
	}
}

func TestExhaustionPoolScopesAndRecovery(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	a := model.Channel{ID: "a", Runner: model.RunnerAGY, SourceGroup: "account"}
	b := a
	b.ID = "b"
	if PoolForChannel(home, a) == PoolForChannel(home, b) {
		t.Fatal("unconfirmed channels share a pool")
	}
	if _, err := SaveMappingConfirmation(home, a, "antigravity", now); err != nil {
		t.Fatal(err)
	}
	p := PoolForChannel(home, a)
	if p != PoolForChannel(home, b) {
		t.Fatal("confirmed channels do not share a pool")
	}
	b.EngineProfile = "other"
	if p == PoolForChannel(home, b) {
		t.Fatal("different mapping fingerprint uses shared pool")
	}
	check := func(at time.Time, want bool) {
		t.Helper()
		active := ActiveExhaustion(home, p, at)
		if active.Blocks(p, "gemini-3") != want || active.Blocks(p, "claude-opus") || active.Blocks(p, "gpt-5") {
			t.Fatalf("scope at %v = %v", at, active)
		}
	}
	if err := ObserveRuntimeExhaustion(home, p, "gemini-3", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	check(now, true)
	check(now.Add(time.Hour), false)
	positive := .4
	zero := 0.
	snapshot := Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now.Add(-time.Minute),
		Windows: []SubscriptionWindow{
			{ID: "primary", Name: "Gemini Models", Remaining: &positive, ResetAt: now.Add(time.Hour)},
			{ID: "secondary", Name: "Claude and GPT", Remaining: &positive},
		}}
	save := func() {
		t.Helper()
		if err := ObserveSnapshotExhaustion(home, a, snapshot, now.Add(time.Minute), time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	save()
	check(now, true)
	snapshot.CapturedAt = now.Add(time.Second)
	snapshot.Windows[0].Remaining = &zero
	save()
	check(now, true)
	snapshot.CapturedAt = now.Add(2 * time.Second)
	snapshot.Windows[0].ID = "antigravity-quota-summary-gemini-weekly"
	snapshot.Windows[0].Remaining = &positive
	save()
	check(now, false)
	check(now.Add(2*time.Hour), false)
	if err := ObserveRuntimeExhaustion(home, p, "gemini-3", now.Add(3*time.Second), time.Time{}); err != nil {
		t.Fatal(err)
	}
	check(now, true)
	if err := ClearExhaustionPool(home, p, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := ObserveRuntimeExhaustion(home, p, "gemini-3", now.Add(3*time.Second), time.Time{}); err != nil {
		t.Fatal(err)
	}
	check(now, false)
	if _, err := SaveMappingConfirmation(home, a, "antigravity", now.Add(time.Minute)); err != nil || p != PoolForChannel(home, a) {
		t.Fatalf("confirming same mapping changed identity: %v", err)
	}
	if err := RevokeMappingConfirmation(home, a); err != nil {
		t.Fatal(err)
	}
	if _, err := SaveMappingConfirmation(home, a, "antigravity", now.Add(time.Minute)); err != nil || p == PoolForChannel(home, a) {
		t.Fatalf("revoked mapping identity was reused: %v", err)
	}
}

func TestExhaustionPoolRejectsSnapshotNotNewerThanLock(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex}
	if _, err := SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	reset := now.Add(time.Minute)
	if err := ObserveRuntimeExhaustion(home, pool, "", now, reset); err != nil {
		t.Fatal(err)
	}
	empty := 0.
	for _, at := range []time.Time{now.Add(-time.Second), now} {
		s := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: at,
			Windows: []SubscriptionWindow{{ID: "primary", Remaining: &empty}}}
		if err := ObserveSnapshotExhaustion(home, ch, s, now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if ActiveExhaustion(home, pool, reset).Blocks(pool, "") {
		t.Fatal("stale snapshot extended a newer lock beyond its trusted reset")
	}
}

func TestExhaustionPoolUsesSnapshotResetForUndatedRuntimeHold(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex}
	if _, err := SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	if err := ObserveRuntimeExhaustion(home, pool, "", now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	reset := now.Add(time.Hour)
	zero := 0.
	snapshot := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: now.Add(time.Second),
		Windows: []SubscriptionWindow{{ID: "primary", Remaining: &zero, ResetAt: reset}}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, snapshot.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	if !ActiveExhaustion(home, pool, reset.Add(-time.Second)).Blocks(pool, "") ||
		ActiveExhaustion(home, pool, reset).Blocks(pool, "") {
		t.Fatal("pool must block until the snapshot's reset and release at that reset")
	}
}

func TestExhaustionPoolAntigravityFiveHourWindow(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	ch := model.Channel{ID: "agy", Runner: model.RunnerAGY}
	if _, err := SaveMappingConfirmation(home, ch, "antigravity", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	if err := ObserveRuntimeExhaustion(home, pool, "gemini-3", now, time.Time{}); err != nil {
		t.Fatal(err)
	}
	reset := now.Add(time.Hour)
	positive, zero := .8, 0.
	snapshot := Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now.Add(time.Second),
		Windows: []SubscriptionWindow{
			{ID: "antigravity-quota-summary-gemini-weekly", Remaining: &positive, ResetAt: now.Add(24 * time.Hour)},
			{ID: "antigravity-quota-summary-gemini-5h limit", Remaining: &zero, ResetAt: reset},
		}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, snapshot.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	scopes := ActiveExhaustion(home, pool, snapshot.CapturedAt)
	if !scopes.Blocks(pool, "gemini-3") || scopes.Blocks(pool, "claude-sonnet") {
		t.Fatalf("unexpected scopes: %v", scopes)
	}
	if ActiveExhaustion(home, pool, reset).Blocks(pool, "gemini-3") {
		t.Fatal("positive weekly window should not extend the five-hour hold")
	}
}
