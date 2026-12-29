package quota

import (
	"os"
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

func TestPoolProbeLifecycle(t *testing.T) {
	home, pool := t.TempDir(), ExhaustionPool{Key: "shared"}
	at := time.Now().UTC()
	now := at.Add(ExhaustionRecheckCooldown)
	for _, name := range []string{"", "alpha"} {
		if err := ObserveRuntimeExhaustion(home, pool, name, at, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(name, id string, when time.Time, want, blocked bool) {
		t.Helper()
		got, held, err := ClaimPoolProbe(home, pool, name, id, when)
		if err != nil || got != want || held != blocked {
			t.Fatalf("claim %s = %v %v %v", id, got, held, err)
		}
	}
	claim("alpha", "first", at, false, false)
	claim("alpha", "first", now, true, false)
	claim("alpha", "first", now, true, false)
	claim("beta", "second", now, false, true)
	if !OwnsPoolProbe(home, pool, "first", now) {
		t.Fatal("missing owner")
	}
	read := func() string {
		b, err := os.ReadFile(exhaustionPoolPath(home, pool))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	before := read()
	expiry := now.Add(PoolProbeLeaseTTL)
	if !ActiveExhaustion(home, pool, now).Blocks(pool, "beta") || ActiveExhaustion(home, pool, expiry).Blocks(pool, "alpha") || before != read() {
		t.Fatal("incorrect or mutating lease read")
	}
	claim("alpha", "second", expiry, true, false)
	if err := ReleasePoolProbe(home, pool, "first"); err != nil {
		t.Fatal(err)
	}
	claim("alpha", "third", expiry, false, true)
	if err := ObservePoolProbeResult(home, pool, "second", false, at); err != nil {
		t.Fatal(err)
	}
	claim("alpha", "third", expiry, true, false)
	if err := ObservePoolProbeResult(home, pool, "third", true, expiry); err != nil {
		t.Fatal(err)
	}
	claim("alpha", "fourth", expiry, false, false)
	if ActiveExhaustion(home, pool, expiry).Blocks(pool, "alpha") {
		t.Fatal("success still blocked")
	}
}

func TestPoolProbeRearmSkew(t *testing.T) {
	pool := ExhaustionPool{Key: "test"}
	at := time.Now().UTC()
	now := at.Add(ExhaustionRecheckCooldown)
	for _, end := range []time.Time{at, at.Add(-time.Second), now.Add(-time.Second)} {
		home := t.TempDir()
		if err := ObserveRuntimeExhaustion(home, pool, "", at, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := ClaimPoolProbe(home, pool, "any", "probe", at.Add(ExhaustionRecheckCooldown)); err != nil || !ok {
			t.Fatalf("claim %v %v", ok, err)
		}
		if err := ObserveRuntimeExhaustion(home, pool, "", at.Add(-time.Second), time.Time{}); err != nil {
			t.Fatal(err)
		}
		if !OwnsPoolProbe(home, pool, "probe", now) {
			t.Fatal("stale observation displaced probe")
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", end, time.Time{}, now); err != nil {
			t.Fatal(err)
		}
		if !ActiveExhaustion(home, pool, now).Blocks(pool, "any") {
			t.Fatal("re-exhausted pool immediately eligible")
		}
		records, err := readPool(home, pool)
		o := records["runtime:*"]
		if err != nil || o.Probe != "" || !o.Lease.IsZero() || !o.RetryAfter.Equal(now.Add(ExhaustionRecheckCooldown)) || o.At.Before(at) {
			t.Fatalf("rearm %+v %v", o, err)
		}
	}
}

func TestPoolProbeWindowGroup(t *testing.T) {
	home, pool := t.TempDir(), ExhaustionPool{Key: "group"}
	at := time.Now().UTC()
	now := at.Add(ExhaustionRecheckCooldown)
	zero := 0.
	records := map[string]exhaustionObservation{}
	snapshot := Subscription{CapturedAt: at, Windows: []SubscriptionWindow{{ID: "alpha weekly", Remaining: &zero}}}
	if !applyPoolSnapshot(records, pool, snapshot, at) {
		t.Fatal("missing window observation")
	}
	if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
		t.Fatal(err)
	}
	if ok, held, err := ClaimPoolProbe(home, pool, "alpha-1", "first", now); err != nil || !ok || held {
		t.Fatalf("claim: %v %v %v", ok, held, err)
	}
	scopes := ActiveExhaustion(home, pool, now)
	if !scopes.Blocks(pool, "alpha-2") || scopes.Blocks(pool, "beta") {
		t.Fatalf("window scopes %v", scopes)
	}
	if ok, held, err := ClaimPoolProbe(home, pool, "alpha-2", "second", now); err != nil || ok || !held {
		t.Fatalf("sibling: %v %v %v", ok, held, err)
	}
	if err := ObserveRuntimeExhaustion(home, pool, "alpha-1", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !ActiveExhaustionForAttempt(home, pool, "first", now).Blocks(pool, "alpha-1") {
		t.Fatal("probe bypassed unrelated hold")
	}
}

func TestPoolProbeWindowRearm(t *testing.T) {
	home, pool := t.TempDir(), ExhaustionPool{Key: "window"}
	at := time.Now().UTC().Truncate(time.Second)
	now := at.Add(ExhaustionRecheckCooldown)
	records := map[string]exhaustionObservation{
		"window:weekly": {Scope: "*", At: at, Empty: true, RetryAfter: now},
		"runtime:*":     {Scope: "*", At: at},
	}
	if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := ClaimPoolProbe(home, pool, "any", "probe", now); err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if err := ObserveAttemptExhaustion(home, pool, "probe", at, time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	records, err := readPool(home, pool)
	o := records["runtime:*"]
	if err != nil || !o.Empty || !o.RetryAfter.Equal(now.Add(ExhaustionRecheckCooldown)) || records["window:weekly"].Probe != "" || !records["window:weekly"].Lease.IsZero() {
		t.Fatalf("window rearm %+v %v", records, err)
	}
	if claimed, held, err := ClaimPoolProbe(home, pool, "any", "pinned", now.Add(time.Minute)); err != nil || claimed || held {
		t.Fatalf("claim during cooldown = %v %v %v", claimed, held, err)
	}
	if records["window:weekly"].Empty {
		t.Fatal("expired window survived runtime cooldown")
	}
}

func TestPoolProbeOverlappingHold(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	at := now.Add(-ExhaustionRecheckCooldown)
	for _, kind := range []string{"cooldown", "known-reset"} {
		t.Run(kind, func(t *testing.T) {
			home, pool := t.TempDir(), ExhaustionPool{Key: kind}
			reset := time.Time{}
			until := now.Add(ExhaustionRecheckCooldown)
			if kind == "known-reset" {
				reset = now.Add(time.Hour)
				until = reset
			}
			records := map[string]exhaustionObservation{
				"runtime:*":           {Scope: "*", At: now, Empty: true, Reset: reset},
				"runtime:model:alpha": {Scope: "model:alpha", At: at, Empty: true},
				"window:group:alpha":  {Scope: "group:alpha", At: at, Empty: true},
			}
			if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
				t.Fatal(err)
			}
			if claimed, held, err := ClaimPoolProbe(home, pool, "alpha", "pinned", until.Add(-time.Second)); err != nil || claimed || held {
				t.Fatalf("blocked claim = %v %v %v", claimed, held, err)
			}
			if OwnsPoolProbe(home, pool, "pinned", until) {
				t.Fatal("pin acquired overlapping lease")
			}
			if claimed, held, err := ClaimPoolProbe(home, pool, "alpha", "next", until); err != nil || !claimed || held {
				t.Fatalf("due claim = %v %v %v", claimed, held, err)
			}
		})
	}
}

func TestPoolProbeAttemptExhaustionPreservesKnownReset(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	now := at.Add(ExhaustionRecheckCooldown)
	reset := now.Add(time.Hour)
	laterReset := now.Add(2 * time.Hour)

	t.Run("window probe undated preserves known reset", func(t *testing.T) {
		home, pool := t.TempDir(), ExhaustionPool{Key: "window-known-reset"}
		records := map[string]exhaustionObservation{
			"window:weekly": {Scope: "*", At: at, Empty: true, RetryAfter: now, Probe: "probe", Lease: now.Add(PoolProbeLeaseTTL)},
			"runtime:*":     {Scope: "*", At: now.Add(10 * time.Second), Reset: reset, Empty: true},
		}
		if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
			t.Fatal(err)
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", now, time.Time{}, now); err != nil {
			t.Fatal(err)
		}
		if OwnsPoolProbe(home, pool, "probe", now) {
			t.Fatal("probe lease was not released")
		}
		records, err := readPool(home, pool)
		if err != nil {
			t.Fatal(err)
		}
		rt := records["runtime:*"]
		if !rt.Empty || !rt.Reset.Equal(reset) {
			t.Fatalf("known reset downgraded: %+v", rt)
		}
		if w := records["window:weekly"]; w.Probe != "" || !w.Lease.IsZero() || w.Empty {
			t.Fatalf("window placeholder not cleared: %+v", w)
		}
		if !ActiveExhaustion(home, pool, reset.Add(-time.Second)).Blocks(pool, "any") {
			t.Fatal("known reset no longer blocks before reset")
		}
		if ActiveExhaustion(home, pool, reset).Blocks(pool, "any") {
			t.Fatal("pool still blocked at reset")
		}
	})

	t.Run("model probe undated preserves known reset", func(t *testing.T) {
		home, pool := t.TempDir(), ExhaustionPool{Key: "model-known-reset"}
		if err := ObserveRuntimeExhaustion(home, pool, "alpha", at, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := ClaimPoolProbe(home, pool, "alpha", "probe", now); err != nil || !ok {
			t.Fatalf("claim %v %v", ok, err)
		}
		if err := ObserveRuntimeExhaustion(home, pool, "", now.Add(10*time.Second), reset); err != nil {
			t.Fatal(err)
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", now, time.Time{}, now); err != nil {
			t.Fatal(err)
		}
		if OwnsPoolProbe(home, pool, "probe", now) {
			t.Fatal("model probe lease was not released")
		}
		records, err := readPool(home, pool)
		if err != nil {
			t.Fatal(err)
		}
		if m := records["runtime:model:alpha"]; m.Probe != "" || !m.Lease.IsZero() {
			t.Fatalf("model probe not cleared: %+v", m)
		}
		if rt := records["runtime:*"]; !rt.Empty || !rt.Reset.Equal(reset) {
			t.Fatalf("known reset downgraded: %+v", rt)
		}
	})

	t.Run("probe older earlier reset preserves newer later reset", func(t *testing.T) {
		home, pool := t.TempDir(), ExhaustionPool{Key: "newer-reset"}
		records := map[string]exhaustionObservation{
			"window:weekly": {Scope: "*", At: at, Empty: true, RetryAfter: now, Probe: "probe", Lease: now.Add(PoolProbeLeaseTTL)},
			"runtime:*":     {Scope: "*", At: now.Add(10 * time.Second), Reset: laterReset, Empty: true},
		}
		if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
			t.Fatal(err)
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", now, reset, now.Add(10*time.Second)); err != nil {
			t.Fatal(err)
		}
		records, err := readPool(home, pool)
		if err != nil {
			t.Fatal(err)
		}
		if rt := records["runtime:*"]; !rt.Empty || !rt.Reset.Equal(laterReset) {
			t.Fatalf("newer later reset downgraded: %+v", rt)
		}
		if w := records["window:weekly"]; w.Probe != "" || !w.Lease.IsZero() || w.Empty {
			t.Fatalf("window placeholder not cleared: %+v", w)
		}
	})

	t.Run("model probe undated does not shorten later retry_after", func(t *testing.T) {
		home, pool := t.TempDir(), ExhaustionPool{Key: "later-retry"}
		laterRetry := now.Add(ExhaustionRecheckCooldown + 2*time.Minute)
		records := map[string]exhaustionObservation{
			"runtime:model:alpha": {Scope: "model:alpha", At: at, Empty: true, RetryAfter: now, Probe: "probe", Lease: now.Add(PoolProbeLeaseTTL)},
			"runtime:*":           {Scope: "*", At: now.Add(2 * time.Minute), Empty: true, RetryAfter: laterRetry},
		}
		if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
			t.Fatal(err)
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", now, time.Time{}, now); err != nil {
			t.Fatal(err)
		}
		records, err := readPool(home, pool)
		if err != nil {
			t.Fatal(err)
		}
		if m := records["runtime:model:alpha"]; m.Probe != "" || !m.Lease.IsZero() {
			t.Fatalf("model probe not cleared: %+v", m)
		}
		if rt := records["runtime:*"]; !rt.Empty || !rt.RetryAfter.Equal(laterRetry) || !rt.At.Equal(now.Add(2*time.Minute)) {
			t.Fatalf("later retry_after shortened: %+v", rt)
		}
	})

	t.Run("window probe dated exhaustion clears expired window placeholder", func(t *testing.T) {
		home, pool := t.TempDir(), ExhaustionPool{Key: "window-dated"}
		records := map[string]exhaustionObservation{
			"window:weekly": {Scope: "*", At: at, Empty: true, RetryAfter: now},
			"runtime:*":     {Scope: "*", At: at},
		}
		if err := writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := ClaimPoolProbe(home, pool, "any", "probe", now); err != nil || !ok {
			t.Fatalf("claim %v %v", ok, err)
		}
		if err := ObserveAttemptExhaustion(home, pool, "probe", now, reset, now); err != nil {
			t.Fatal(err)
		}
		records, err := readPool(home, pool)
		if err != nil {
			t.Fatal(err)
		}
		if rt := records["runtime:*"]; !rt.Empty || !rt.Reset.Equal(reset) {
			t.Fatalf("dated runtime missing: %+v", rt)
		}
		if w := records["window:weekly"]; w.Empty || w.Probe != "" || !w.Lease.IsZero() || !w.At.Equal(now) {
			t.Fatalf("expired window placeholder survived dated reset: %+v", w)
		}
		if claimed, held, err := ClaimPoolProbe(home, pool, "any", "pinned", now.Add(time.Minute)); err != nil || claimed || held {
			t.Fatalf("pinned claim during known reset = %v %v %v", claimed, held, err)
		}
		if ActiveExhaustion(home, pool, reset).Blocks(pool, "any") {
			t.Fatal("pool still blocked after reset")
		}
		if claimed, held, err := ClaimPoolProbe(home, pool, "any", "after-reset", reset); err != nil || claimed || held {
			t.Fatalf("extra probe after reset = %v %v %v", claimed, held, err)
		}
	})
}
