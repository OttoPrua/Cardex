package quota

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestEvaluateRedline(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	ch := signalChannel("a", "shared", "profile")
	m := confirm(ch, "codex", now.Add(-time.Hour))
	hold := &RedlineHold{Key: m.Key, Provider: m.Provider, Fingerprint: m.Fingerprint, Floor: .1, Redline: .2,
		ResetAt: reset, CapturedAt: now.Add(-time.Hour), HeldAt: now.Add(-time.Hour)}
	stale := SubscriptionSignal{State: SignalUnknown, UnknownWhy: ReasonStale}
	live := SubscriptionSignal{State: SignalUsable, Floor: ptr(.2), FloorReset: reset, CapturedAt: now}
	noReset := live
	noReset.FloorReset = time.Time{}
	recovery := live
	recovery.Floor = ptr(.4)
	oldRecovery := recovery
	oldRecovery.CapturedAt = hold.CapturedAt
	other := *hold
	other.Key = "group:other"
	wrongProvider := *m
	wrongProvider.Provider = "claude"
	for _, tc := range []struct {
		name  string
		sig   SubscriptionSignal
		hold  *RedlineHold
		match *MappingConfirmation
		limit float64
		now   time.Time
		want  RedlineEval
	}{
		{"stale with valid hold", stale, hold, m, .2, now, RedlineEval{Active: true, Source: "persisted_hold", Until: reset}},
		{"at reset", stale, hold, m, .2, reset, RedlineEval{ShouldClearHold: true}},
		{"lower threshold", stale, hold, m, .05, now, RedlineEval{}},
		{"off", live, hold, m, 0, now, RedlineEval{}},
		{"revoked confirmation", stale, hold, nil, .2, now, RedlineEval{}},
		{"another key", stale, &other, m, .2, now, RedlineEval{}},
		{"another provider", stale, hold, &wrongProvider, .2, now, RedlineEval{}},
		{"unknown without prior hold", stale, nil, m, .2, now, RedlineEval{}},
		{"new redline", live, nil, m, .2, now, RedlineEval{Active: true, Source: "live", ShouldPersistHold: true, Until: reset}},
		{"no reset", noReset, nil, m, .2, now, RedlineEval{Active: true, Source: "live"}},
		{"new signal recovered", recovery, hold, m, .2, now, RedlineEval{ShouldClearHold: true}},
		{"same snapshot recovered", oldRecovery, hold, m, .2, now, RedlineEval{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := EvaluateRedline(tc.sig, tc.hold, tc.match, ch, tc.limit, tc.now); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
	ch.EngineProfile = "changed"
	if got := EvaluateRedline(stale, hold, m, ch, .2, now); got.Active {
		t.Fatalf("old fingerprint blocked a changed channel: %+v", got)
	}
}

func TestRedlineHoldFile(t *testing.T) {
	home := t.TempDir()
	if got, err := ReadRedlineHold(home, "group:shared"); got != nil || err != nil {
		t.Fatalf("missing hold: %+v %v", got, err)
	}
	if err := DeleteRedlineHold(home, "group:shared"); err != nil {
		t.Fatal(err)
	}
	hold := RedlineHold{Key: "group:shared", Provider: "codex", Fingerprint: "fingerprint", Window: "week", Floor: .1, Redline: .2,
		ResetAt: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}
	for _, floor := range []float64{.1, .05} {
		hold.Floor = floor
		if err := SaveRedlineHold(home, hold); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadRedlineHold(home, hold.Key); got == nil || *got != hold || err != nil {
			t.Fatalf("round-trip: %+v %v", got, err)
		}
	}
	dir := filepath.Join(home, "subscription-usage")
	path := filepath.Join(dir, fmt.Sprintf("redline-hold-%x.json", sha256.Sum256([]byte(hold.Key))))
	for path, mode := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != mode {
			t.Fatalf("%s mode %o, want %o", path, info.Mode().Perm(), mode)
		}
	}
	if err := DeleteRedlineHold(home, hold.Key); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadRedlineHold(home, hold.Key); got != nil || err != nil {
		t.Fatalf("deleted hold: %+v %v", got, err)
	}
}
