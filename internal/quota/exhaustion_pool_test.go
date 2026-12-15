package quota

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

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
		Windows: []SubscriptionWindow{{ID: "primary", Remaining: &positive}, {ID: "secondary", Remaining: &positive}}}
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
