package quota

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSignal(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	ch := signalChannel("codex-a", "otto", "opus")
	match := confirm(ch, "codex", now)
	readErr := errors.New("boom")
	window := func(name string, remaining float64, reset time.Time) SubscriptionWindow {
		return SubscriptionWindow{Name: name, Remaining: ptr(remaining), ResetAt: reset}
	}

	aged := func(age time.Duration, windows ...SubscriptionWindow) *Subscription {
		s := knownSub(now, 99, windows...)
		s.CapturedAt = now.Add(-age)
		return s
	}
	moved := ch
	moved.SourceGroup = "other"
	movedKey := confirm(ch, "codex", now)
	movedKey.Key = SubscriptionKey(moved.SourceGroup, moved.ID)
	profile := ch
	profile.EngineProfile = "sonnet"
	runner := ch
	runner.Runner = model.RunnerClaude
	elsewhere := confirm(ch, "codex", now)
	elsewhere.Key = "group:elsewhere"
	incomplete := &MappingConfirmation{Key: SubscriptionKey(ch.SourceGroup, ch.ID)}
	irrelevant := ch
	irrelevant.Models = []string{"other-model"}
	irrelevant.Concurrency = 9
	irrelevant.Redline = 0.9
	irrelevant.Health = model.HealthDegraded
	irrelevant.Family = "other-family"

	cases := []signalCase{
		{name: "read-error", readErr: readErr, ch: ch, why: ReasonReadFailed},
		{name: "read-error-keeps-snapshot-identity", sub: knownSub(now, 99, window("5h", 0.4, future)), readErr: readErr, ch: ch, why: ReasonReadFailed},
		{name: "missing", ch: ch, why: ReasonMissing},
		{name: "stale-state", sub: stateSub(knownSub(now, 99, window("5h", 0.4, future)), "stale"), mapping: match, ch: ch, why: ReasonStale},
		{name: "unavailable-state", sub: stateSub(knownSub(now, 99, window("5h", 0.4, future)), "unavailable"), mapping: match, ch: ch, why: ReasonUnavailable},
		{name: "unsupported-source", sub: stateSub(knownSub(now, 99, window("5h", 0.4, future)), "unsupported_source"), mapping: match, ch: ch, why: ReasonUnsupportedSource},
		{name: "non-enum-state", sub: stateSub(knownSub(now, 99, window("5h", 0.4, future)), "banana"), mapping: match, ch: ch, why: ReasonUnavailable},
		{name: "age-exactly-15m", sub: aged(SubscriptionMaxAge, window("5h", 0.4, future)), mapping: match, ch: ch, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "age-15m-plus-1ns", sub: aged(SubscriptionMaxAge+time.Nanosecond, window("5h", 0.4, future)), mapping: match, ch: ch, why: ReasonStale},
		{name: "tighter-max-age-exact", sub: aged(10*time.Minute, window("5h", 0.4, future)), mapping: match, ch: ch, maxAge: 10 * time.Minute, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "tighter-max-age-plus-1ns", sub: aged(10*time.Minute+time.Nanosecond, window("5h", 0.4, future)), mapping: match, ch: ch, maxAge: 10 * time.Minute, why: ReasonStale},
		{name: "extended-max-age", sub: aged(20*time.Minute, window("5h", 0.4, future)), mapping: match, ch: ch, maxAge: time.Hour, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "captured-plus-1m", sub: capturedSub(knownSub(now, 99, window("5h", 0.4, future)), now.Add(time.Minute)), mapping: match, ch: ch, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "captured-plus-1m-1ns", sub: capturedSub(knownSub(now, 99, window("5h", 0.4, future)), now.Add(time.Minute+time.Nanosecond)), mapping: match, ch: ch, why: ReasonStale},
		{name: "captured-zero", sub: capturedSub(knownSub(now, 99, window("5h", 0.4, future)), time.Time{}), mapping: match, ch: ch, why: ReasonUnavailable},
		{name: "unconfirmed", sub: knownSub(now, 99, window("5h", 0.4, future)), ch: ch, why: ReasonUnconfirmed},
		{name: "incomplete-confirmation", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: incomplete, ch: ch, why: ReasonUnconfirmed},
		{name: "confirmation-without-time", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: confirm(ch, "codex", time.Time{}), ch: ch, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "provider-mismatch", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: confirm(ch, "claude", now), ch: ch, why: ReasonProviderMismatch},
		{name: "engine-profile-mismatch", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: match, ch: profile, why: ReasonMappingChanged},
		{name: "runner-mismatch", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: match, ch: runner, why: ReasonMappingChanged},
		{name: "source-group-fingerprint", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: movedKey, ch: moved, why: ReasonMappingChanged},
		{name: "confirm-key-mismatch", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: elsewhere, ch: ch, why: ReasonMappingChanged},
		{name: "non-mapping-fields", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: match, ch: irrelevant, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "reset-exactly-now", sub: knownSub(now, 99, window("5h", 0.4, now)), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{name: "reset-past", sub: knownSub(now, 99, window("5h", 0.4, now.Add(-time.Second))), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{name: "zero-remaining-closed", sub: knownSub(now, 99, window("5h", 0, now)), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{name: "future-reset", sub: knownSub(now, 99, window("5h", 0.4, future)), mapping: match, ch: ch, floor: ptr(0.4), floorName: "5h", floorReset: future},
		{name: "zero-reset", sub: knownSub(now, 99, window("open", 0.5, time.Time{})), mapping: match, ch: ch, floor: ptr(0.5), floorName: "open"},
		{name: "true-zero-remaining", sub: knownSub(now, 99, window("5h", 0, future)), mapping: match, ch: ch, floor: ptr(0), floorName: "5h", floorReset: future},
		{name: "true-zero-and-zero-reset", sub: knownSub(now, 0, window("open", 0, time.Time{})), mapping: match, ch: ch, floor: ptr(0), floorName: "open"},
		{name: "credits-only", sub: knownSub(now, 0), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{name: "nil-remaining-with-zero-credits", sub: knownSub(now, 0, SubscriptionWindow{Name: "5h", ResetAt: future}), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{
			name: "multiple-windows",
			sub: knownSub(now, 99,
				window("late", 0.4, now.Add(3*time.Hour)),
				window("early", 0.4, now.Add(time.Hour)),
				window("high", 0.9, now.Add(time.Minute)),
				window("closed", 0.1, now),
				SubscriptionWindow{Name: "nan", Remaining: ptr(math.NaN()), ResetAt: future},
				window("over", 1.1, future),
			),
			mapping: match, ch: ch, floor: ptr(0.4), floorName: "early", floorReset: now.Add(time.Hour),
		},
		{
			name:    "tie-zero-reset",
			sub:     knownSub(now, 99, window("future", 0.2, now.Add(time.Hour)), window("open", 0.2, time.Time{})),
			mapping: match, ch: ch, floor: ptr(0.2), floorName: "open",
		},
		{
			name:    "minimum-beats-earlier-reset",
			sub:     knownSub(now, 99, window("open", 0.8, time.Time{}), window("soon", 0.1, now.Add(time.Hour))),
			mapping: match, ch: ch, floor: ptr(0.1), floorName: "soon", floorReset: now.Add(time.Hour),
		},
		{name: "nan-only", sub: knownSub(now, 99, SubscriptionWindow{Name: "nan", Remaining: ptr(math.NaN()), ResetAt: future}), mapping: match, ch: ch, why: ReasonNoKnownWindow},
		{name: "invalid-plus-valid", sub: knownSub(now, 99, SubscriptionWindow{Name: "nan", Remaining: ptr(math.Inf(1)), ResetAt: future}, window("ok", 0.3, future)), mapping: match, ch: ch, floor: ptr(0.3), floorName: "ok", floorReset: future},
		{name: "remaining-one", sub: knownSub(now, 99, window("full", 1, future)), mapping: match, ch: ch, floor: ptr(1), floorName: "full", floorReset: future},
		{name: "remaining-negative", sub: knownSub(now, 99, window("neg", -0.01, future)), mapping: match, ch: ch, why: ReasonNoKnownWindow},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maxAge := tc.maxAge
			if maxAge == 0 {
				maxAge = SubscriptionMaxAge
			}
			got := Signal(tc.sub, tc.readErr, tc.mapping, tc.ch, now, maxAge)
			checkSignal(t, now, tc, got)
		})
	}
}

func TestCycleWindow(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	ch := signalChannel("codex-a", "otto", "opus")
	match := confirm(ch, "codex", now)
	five := now.Add(5 * time.Hour)
	week := now.Add(7 * 24 * time.Hour)
	soon := now.Add(2 * time.Hour)
	later := now.Add(10 * 24 * time.Hour)
	w := func(name string, remaining float64, reset time.Time, minutes int) SubscriptionWindow {
		return SubscriptionWindow{Name: name, Remaining: ptr(remaining), ResetAt: reset, WindowMinutes: minutes}
	}
	cases := []struct {
		name      string
		windows   []SubscriptionWindow
		confirmed bool
		why       string
		cycle     string
		left      float64
		reset     time.Time
		minutes   int
		floor     string
		floorLeft float64
		noCycle   bool
	}{
		{
			name: "5h-plus-weekly", confirmed: true,
			windows: []SubscriptionWindow{w("5h", 0.25, five, 300), w("weekly", 0.8, week, 10080)},
			cycle:   "weekly", left: 0.8, reset: week, minutes: 10080, floor: "5h", floorLeft: 0.25,
		},
		{
			name: "single-window", confirmed: true,
			windows: []SubscriptionWindow{w("5h", 0.4, soon, 300)},
			cycle:   "5h", left: 0.4, reset: soon, minutes: 300, floor: "5h", floorLeft: 0.4,
		},
		{
			name: "no-window-minutes", confirmed: true,
			windows: []SubscriptionWindow{w("open", 0.1, time.Time{}, 0), w("5h", 0.4, five, 0), w("weekly", 0.7, week, 0)},
			cycle:   "weekly", left: 0.7, reset: week, minutes: 0, floor: "open", floorLeft: 0.1,
		},
		{
			name: "reset-expired", confirmed: true,
			windows: []SubscriptionWindow{w("weekly", 0.9, now, 10080), w("5h", 0.4, soon, 300)},
			cycle:   "5h", left: 0.4, reset: soon, minutes: 300, floor: "5h", floorLeft: 0.4,
		},
		{
			name: "reset-expired-only", confirmed: true, why: ReasonNoKnownWindow,
			windows: []SubscriptionWindow{w("weekly", 0.9, now.Add(-time.Second), 10080)},
		},
		{
			name: "same-minutes-later-reset", confirmed: true,
			windows: []SubscriptionWindow{w("early", 0.3, soon, 10080), w("late", 0.6, later, 10080)},
			cycle:   "late", left: 0.6, reset: later, minutes: 10080, floor: "early", floorLeft: 0.3,
		},
		{
			name: "duration-beats-later-reset", confirmed: true,
			windows: []SubscriptionWindow{w("mystery", 0.9, later, 0), w("5h", 0.4, soon, 300)},
			cycle:   "5h", left: 0.4, reset: soon, minutes: 300, floor: "5h", floorLeft: 0.4,
		},
		{
			name: "largest-minutes-even-with-nonpositive-input", confirmed: true,
			windows: []SubscriptionWindow{w("negative", 0.9, later, -1), w("legacy", 0.4, soon, 0)},
			cycle:   "legacy", left: 0.4, reset: soon, floor: "legacy", floorLeft: 0.4,
		},
		{
			name: "unconfirmed-skips-cycle", confirmed: false, why: ReasonUnconfirmed,
			windows: []SubscriptionWindow{w("5h", 0.25, five, 300), w("weekly", 0.8, week, 10080)},
		},
		{
			name: "zero-reset-only", confirmed: true, noCycle: true,
			windows:   []SubscriptionWindow{w("open", 0.5, time.Time{}, 1440)},
			floor:     "open",
			floorLeft: 0.5,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mapping *MappingConfirmation
			if tc.confirmed {
				mapping = match
			}
			sub := knownSub(now, 99, tc.windows...)
			got := Signal(sub, nil, mapping, ch, now, SubscriptionMaxAge)
			if tc.why != "" {
				if got.State != SignalUnknown || got.UnknownWhy != tc.why || got.CycleWindow != "" || got.CycleRemaining != nil || !got.CycleReset.IsZero() || got.CycleMinutes != 0 {
					t.Fatalf("%+v", got)
				}
				return
			}
			if tc.noCycle {
				if got.State != SignalUsable || got.FloorWindow != tc.floor || got.Floor == nil || *got.Floor != tc.floorLeft || got.CycleWindow != "" || got.CycleRemaining != nil || !got.CycleReset.IsZero() || got.CycleMinutes != 0 {
					t.Fatalf("open window should stay usable without a cycle: %+v", got)
				}
				return
			}
			if got.State != SignalUsable || got.CycleWindow != tc.cycle || got.CycleMinutes != tc.minutes || !got.CycleReset.Equal(tc.reset) || got.CycleRemaining == nil || *got.CycleRemaining != tc.left {
				t.Fatalf("cycle: %+v", got)
			}
			if got.FloorWindow != tc.floor || got.Floor == nil || *got.Floor != tc.floorLeft {
				t.Fatalf("floor: %+v", got)
			}
			if got.CycleRemaining == got.Floor {
				t.Fatal("cycle remaining aliases floor")
			}
			for _, window := range got.Windows {
				if window.Remaining == got.CycleRemaining {
					t.Fatal("cycle remaining aliases a window")
				}
			}
			for i := range sub.Windows {
				if sub.Windows[i].Remaining != nil {
					*sub.Windows[i].Remaining = 0
				}
				sub.Windows[i].Name = "mutated"
			}
			if got.CycleWindow != tc.cycle || got.CycleRemaining == nil || *got.CycleRemaining != tc.left {
				t.Fatalf("cycle aliased the snapshot: %+v", got)
			}
		})
	}
}

func TestSignalMaxAgeDefault(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ch := signalChannel("codex-a", "otto", "opus")
	m := confirm(ch, "codex", now)
	window := SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: now.Add(time.Hour)}
	for _, maxAge := range []time.Duration{0, -time.Minute} {
		exact := knownSub(now, 99, window)
		exact.CapturedAt = now.Add(-SubscriptionMaxAge)
		got := Signal(exact, nil, m, ch, now, maxAge)
		if got.State != SignalUsable || got.Floor == nil || *got.Floor != 0.4 {
			t.Fatalf("maxAge %s exact boundary: %+v", maxAge, got)
		}
		over := knownSub(now, 99, window)
		over.CapturedAt = now.Add(-SubscriptionMaxAge - time.Nanosecond)
		got = Signal(over, nil, m, ch, now, maxAge)
		if got.State != SignalUnknown || got.UnknownWhy != ReasonStale || got.Floor != nil {
			t.Fatalf("maxAge %s past boundary: %+v", maxAge, got)
		}
	}
}

func TestSignalDetachesSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	ch := signalChannel("codex-a", "otto", "opus")
	rem := 0.4
	sub := knownSub(now, 99, SubscriptionWindow{Name: "5h", Remaining: &rem, ResetAt: now.Add(time.Hour)})
	got := Signal(sub, nil, confirm(ch, "codex", now), ch, now, SubscriptionMaxAge)
	rem = 0
	sub.Windows[0].Name = "mutated"
	sub.Credits = ptr(0)
	if got.Windows[0].Name != "5h" || got.Windows[0].Remaining == nil || *got.Windows[0].Remaining != 0.4 {
		t.Fatalf("window aliased snapshot: %+v", got.Windows)
	}
	if got.Floor == nil || *got.Floor != 0.4 || got.Floor == got.Windows[0].Remaining {
		t.Fatalf("floor aliased snapshot: %+v", got)
	}
}

func TestLoadSignals(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)

	t.Run("missing-creates-nothing", func(t *testing.T) {
		home := t.TempDir()
		got := LoadSignals(home, []model.Channel{signalChannel("a", "otto", "opus")}, now, 0)
		if got == nil || got["a"].UnknownWhy != ReasonMissing || got["a"].Provider != "" || got["a"].Floor != nil {
			t.Fatalf("%+v", got)
		}
		if _, err := os.Stat(filepath.Join(home, "subscription-usage")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("load created storage: %v", err)
		}
		if empty := LoadSignals(home, nil, now, 0); empty == nil || len(empty) != 0 {
			t.Fatalf("empty load: %+v", empty)
		}
	})

	t.Run("shared-key-one-read", func(t *testing.T) {
		home := t.TempDir()
		a := signalChannel("a", "otto", "opus")
		b := signalChannel("b", "otto", "sonnet")
		c := signalChannel("c", "other", "opus")
		d := signalChannel("d", "", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7,
			SubscriptionWindow{Name: "week", Remaining: ptr(0.7), ResetAt: now.Add(24 * time.Hour)},
			SubscriptionWindow{Name: "5h", Remaining: ptr(0.25), ResetAt: future},
			SubscriptionWindow{Name: "closed", Remaining: ptr(0.1), ResetAt: now},
		)
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(b, "codex", now))
		writeBytes(t, mappingPath(home, SubscriptionKey("other", "c")), []byte("{"))

		subs, maps := countLoads(t)
		got := LoadSignals(home, []model.Channel{a, c, b, d}, now, SubscriptionMaxAge)
		if *subs != 3 || *maps != 1 {
			t.Fatalf("snapshot reads %d, mapping reads %d", *subs, *maps)
		}
		if got["b"].State != SignalUsable || got["b"].Floor == nil || *got["b"].Floor != 0.25 || got["b"].FloorWindow != "5h" || !got["b"].FloorReset.Equal(future) {
			t.Fatalf("shared floor: %+v", got["b"])
		}
		for _, w := range got["b"].Windows {
			if w.Name == "closed" && w.Remaining != nil {
				t.Fatal("exactly-now window remained")
			}
		}
		if got["a"].State != SignalUnknown || got["a"].UnknownWhy != ReasonMappingChanged || got["a"].Floor != nil {
			t.Fatalf("profile mismatch: %+v", got["a"])
		}
		if got["a"].Key != "group:otto" || got["b"].Key != got["a"].Key {
			t.Fatalf("keys %s %s", got["a"].Key, got["b"].Key)
		}
		if got["c"].UnknownWhy != ReasonMissing || got["d"].UnknownWhy != ReasonMissing || got["d"].Key != "channel:d" {
			t.Fatalf("c=%+v d=%+v", got["c"], got["d"])
		}
		*subs, *maps = 0, 0
		signals, mappings := LoadSignalsWithConfirmations(home, []model.Channel{a, c, b, d}, now, SubscriptionMaxAge)
		if *subs != 3 || *maps != 3 || len(mappings) != 1 || mappings["group:otto"] == nil || signals["b"].State != SignalUsable {
			t.Fatalf("tick inputs: snapshot reads=%d mapping reads=%d mappings=%+v signals=%+v", *subs, *maps, mappings, signals)
		}
	})

	t.Run("channel-key", func(t *testing.T) {
		home := t.TempDir()
		solo := signalChannel("solo", "", "opus")
		other := signalChannel("other", "", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "", "solo", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("", "solo"), *confirm(solo, "codex", now))
		subs, maps := countLoads(t)
		got := LoadSignals(home, []model.Channel{solo, other}, now, SubscriptionMaxAge)
		if *subs != 2 || *maps != 1 {
			t.Fatalf("snapshot reads %d, mapping reads %d", *subs, *maps)
		}
		if got["solo"].State != SignalUsable || got["solo"].Key != "channel:solo" || got["solo"].Floor == nil || *got["solo"].Floor != 0.4 {
			t.Fatalf("solo: %+v", got["solo"])
		}
		if got["other"].UnknownWhy != ReasonMissing {
			t.Fatalf("other: %+v", got["other"])
		}
	})

	t.Run("age-exactly-15m", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		sub := fileSub(now, now.Add(-SubscriptionMaxAge), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "codex", now))
		stored, err := ReadSubscription(home, "otto", "a", now)
		if err != nil || stored == nil || stored.State != "known" || stored.Windows[0].Remaining == nil {
			t.Fatalf("reader dropped inclusive boundary: %+v %v", stored, err)
		}
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].State != SignalUsable || got["a"].Age != SubscriptionMaxAge || got["a"].Floor == nil || *got["a"].Floor != 0.4 {
			t.Fatalf("%+v", got["a"])
		}
		stale := LoadSignals(home, []model.Channel{ch}, now.Add(time.Second), SubscriptionMaxAge)
		if stale["a"].State != SignalUnknown || stale["a"].UnknownWhy != ReasonStale || stale["a"].Floor != nil {
			t.Fatalf("past inclusive boundary: %+v", stale["a"])
		}
	})

	t.Run("tighter-max-age", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		sub := fileSub(now, now.Add(-10*time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "codex", now))
		stored, err := ReadSubscription(home, "otto", "a", now)
		if err != nil || stored == nil || stored.State != "known" {
			t.Fatalf("reader should still know a 10m snapshot: %+v %v", stored, err)
		}
		got := LoadSignals(home, []model.Channel{ch}, now, 5*time.Minute)
		if got["a"].UnknownWhy != ReasonStale || got["a"].Floor != nil {
			t.Fatalf("%+v", got["a"])
		}
	})

	t.Run("reset-zero-now-and-zero-remaining", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "codex", now))
		open := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "open", Remaining: ptr(0.5), ResetAt: time.Time{}})
		if err := SaveSubscription(home, "otto", "a", open); err != nil {
			t.Fatal(err)
		}
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].State != SignalUsable || got["a"].Floor == nil || *got["a"].Floor != 0.5 || !got["a"].FloorReset.IsZero() || got["a"].FloorWindow != "open" {
			t.Fatalf("zero reset: %+v", got["a"])
		}

		zero := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", zero); err != nil {
			t.Fatal(err)
		}
		got = LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].State != SignalUsable || got["a"].Floor == nil || *got["a"].Floor != 0 || got["a"].FloorWindow != "5h" {
			t.Fatalf("true zero: %+v", got["a"])
		}

		closed := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: now})
		if err := SaveSubscription(home, "otto", "a", closed); err != nil {
			t.Fatal(err)
		}
		got = LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].UnknownWhy != ReasonUnavailable || got["a"].Floor != nil || len(got["a"].Windows) != 1 || got["a"].Windows[0].Remaining != nil {
			t.Fatalf("exactly-now reset: %+v", got["a"])
		}
	})

	t.Run("credits-do-not-fill-floor", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "codex", now))
		sub := fileSub(now, now.Add(-time.Minute), 0, SubscriptionWindow{Name: "5h", ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].State != SignalUnknown || got["a"].Floor != nil || got["a"].UnknownWhy != ReasonUnavailable {
			t.Fatalf("%+v", got["a"])
		}
	})

	t.Run("provider-mismatch", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "claude", now))
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].UnknownWhy != ReasonProviderMismatch || got["a"].Provider != "codex" || got["a"].Floor != nil {
			t.Fatalf("%+v", got["a"])
		}
	})

	t.Run("read-failed", func(t *testing.T) {
		home := t.TempDir()
		a := signalChannel("a", "otto", "opus")
		b := signalChannel("b", "otto", "opus")
		writeBytes(t, subscriptionPath(home, "otto", "a"), []byte("{"))
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(a, "codex", now))
		subs, maps := countLoads(t)
		got := LoadSignals(home, []model.Channel{a, b}, now, SubscriptionMaxAge)
		if *subs != 1 || *maps != 0 {
			t.Fatalf("snapshot reads %d, mapping reads %d", *subs, *maps)
		}
		if got["a"].UnknownWhy != ReasonReadFailed || got["b"].UnknownWhy != ReasonReadFailed || got["a"].Provider != "" || got["a"].Floor != nil {
			t.Fatalf("a=%+v b=%+v", got["a"], got["b"])
		}
	})

	t.Run("corrupt-confirmation", func(t *testing.T) {
		home := t.TempDir()
		a := signalChannel("a", "otto", "opus")
		b := signalChannel("b", "otto", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeBytes(t, mappingPath(home, SubscriptionKey("otto", "a")), []byte("{"))
		subs, maps := countLoads(t)
		got := LoadSignals(home, []model.Channel{a, b}, now, SubscriptionMaxAge)
		if *subs != 1 || *maps != 1 {
			t.Fatalf("snapshot reads %d, mapping reads %d", *subs, *maps)
		}
		if got["a"].UnknownWhy != ReasonReadFailed || got["b"].UnknownWhy != ReasonReadFailed || got["a"].Provider != "codex" || got["a"].Floor != nil {
			t.Fatalf("a=%+v b=%+v", got["a"], got["b"])
		}
	})

	t.Run("empty-confirmation", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeBytes(t, mappingPath(home, SubscriptionKey("otto", "a")), []byte("{}"))
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].UnknownWhy != ReasonUnconfirmed || got["a"].Floor != nil || got["a"].Provider != "codex" {
			t.Fatalf("%+v", got["a"])
		}
	})

	t.Run("unsupported-source", func(t *testing.T) {
		home := t.TempDir()
		ch := signalChannel("a", "otto", "opus")
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "5h", Remaining: ptr(0.4), ResetAt: future})
		sub.Source = "openai-web"
		if err := SaveSubscription(home, "otto", "a", sub); err != nil {
			t.Fatal(err)
		}
		writeMapping(t, home, SubscriptionKey("otto", "a"), *confirm(ch, "codex", now))
		got := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if got["a"].UnknownWhy != ReasonUnsupportedSource || got["a"].Floor != nil {
			t.Fatalf("%+v", got["a"])
		}
	})
}

type signalCase struct {
	name       string
	sub        *Subscription
	readErr    error
	mapping    *MappingConfirmation
	ch         model.Channel
	maxAge     time.Duration
	why        string
	floor      *float64
	floorName  string
	floorReset time.Time
}

func checkSignal(t *testing.T, now time.Time, tc signalCase, got SubscriptionSignal) {
	t.Helper()
	wantState := SignalUnknown
	if tc.why == "" {
		wantState = SignalUsable
	}
	if got.State != wantState || got.UnknownWhy != tc.why || got.Key != SubscriptionKey(tc.ch.SourceGroup, tc.ch.ID) {
		t.Fatalf("state/why/key: %+v", got)
	}
	if (got.State == SignalUsable) != (got.UnknownWhy == "") || (got.Floor == nil) != (got.State != SignalUsable) {
		t.Fatalf("usable/floor mismatch: %+v", got)
	}
	if tc.sub == nil {
		if got.Provider != "" || got.Source != "" || !got.CapturedAt.IsZero() || got.Age != 0 || got.Windows != nil {
			t.Fatalf("missing snapshot was filled in: %+v", got)
		}
	} else {
		if got.Provider != tc.sub.Provider || got.Source != tc.sub.Source || !got.CapturedAt.Equal(tc.sub.CapturedAt) {
			t.Fatalf("identity: %+v", got)
		}
		wantAge := time.Duration(0)
		if !tc.sub.CapturedAt.IsZero() {
			wantAge = now.Sub(tc.sub.CapturedAt)
		}
		if got.Age != wantAge || len(got.Windows) != len(tc.sub.Windows) {
			t.Fatalf("age/windows: %+v", got)
		}
		for i := range tc.sub.Windows {
			if got.Windows[i].Name != tc.sub.Windows[i].Name || !got.Windows[i].ResetAt.Equal(tc.sub.Windows[i].ResetAt) || !sameFloatPtr(got.Windows[i].Remaining, tc.sub.Windows[i].Remaining) {
				t.Fatalf("window %d: %+v", i, got.Windows[i])
			}
			if got.Windows[i].WindowMinutes != tc.sub.Windows[i].WindowMinutes {
				t.Fatalf("window %d lost its duration: %+v", i, got.Windows[i])
			}
			if tc.sub.Windows[i].Remaining != nil && got.Windows[i].Remaining == tc.sub.Windows[i].Remaining {
				t.Fatal("window remaining aliased the snapshot")
			}
		}
	}
	if got.State == SignalUsable {
		if got.FloorWindow != tc.floorName || !got.FloorReset.Equal(tc.floorReset) || !sameFloatPtr(got.Floor, tc.floor) {
			t.Fatalf("floor: %+v want %v %s %s", got, *tc.floor, tc.floorName, tc.floorReset)
		}
		for _, w := range got.Windows {
			if w.Remaining == got.Floor {
				t.Fatal("floor aliases a window")
			}
		}
	} else {
		if got.Floor != nil || got.FloorWindow != "" || !got.FloorReset.IsZero() {
			t.Fatalf("unknown signal kept a floor: %+v", got)
		}
		if got.CycleWindow != "" || got.CycleRemaining != nil || !got.CycleReset.IsZero() || got.CycleMinutes != 0 {
			t.Fatalf("unknown signal kept a cycle: %+v", got)
		}
	}
}

func signalChannel(id, group, profile string) model.Channel {
	return model.Channel{
		ID: id, Runner: model.RunnerCodex, EngineProfile: profile, SourceGroup: group,
		Models: []string{"gpt-5"}, Concurrency: 2, Redline: 0.2, Family: "codex",
	}
}

func confirm(ch model.Channel, provider string, at time.Time) *MappingConfirmation {
	return &MappingConfirmation{
		Key:         SubscriptionKey(ch.SourceGroup, ch.ID),
		Provider:    provider,
		Fingerprint: MappingFingerprint(ch, provider),
		ConfirmedAt: at,
	}
}

func knownSub(now time.Time, credits float64, windows ...SubscriptionWindow) *Subscription {
	c := credits
	return &Subscription{
		Provider: "codex", Source: "codex-cli", CapturedAt: now.Add(-time.Minute),
		State: "known", Windows: windows, Credits: &c,
	}
}

func stateSub(s *Subscription, state string) *Subscription {
	s.State = state
	return s
}

func capturedSub(s *Subscription, at time.Time) *Subscription {
	s.CapturedAt = at
	return s
}

func fileSub(now, captured time.Time, credits float64, windows ...SubscriptionWindow) Subscription {
	c := credits
	return Subscription{
		Provider: "codex", Source: "codex-cli", CapturedAt: captured, CreditsAt: captured,
		State: "known", Windows: windows, Credits: &c,
	}
}

func ptr(v float64) *float64 { return &v }

func sameFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if math.IsNaN(*a) && math.IsNaN(*b) {
		return true
	}
	return *a == *b
}

func writeMapping(t *testing.T, home, key string, m MappingConfirmation) {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeBytes(t, mappingPath(home, key), b)
}

func writeBytes(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func countLoads(t *testing.T) (*int, *int) {
	t.Helper()
	var subs, maps int
	prevSub, prevMap := readSubscription, readMappingConfirm
	readSubscription = func(home, group, channel string, now time.Time, maxAge time.Duration) (*Subscription, error) {
		subs++
		return prevSub(home, group, channel, now, maxAge)
	}
	readMappingConfirm = func(home, key string) (*MappingConfirmation, error) {
		maps++
		return prevMap(home, key)
	}
	t.Cleanup(func() {
		readSubscription = prevSub
		readMappingConfirm = prevMap
	})
	return &subs, &maps
}
