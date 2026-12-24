package quota

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func cx06QuotaHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	return home
}

func TestPR4RelativeResetAnchoredToAttemptEnd(t *testing.T) {
	cx06QuotaHome(t)
	ended := time.Date(2026, 12, 25, 8, 1, 43, 0, time.UTC)
	for _, tc := range []struct {
		text string
		want time.Time
	}{
		{"Resets in 3h58m17s", ended.Add(3*time.Hour + 58*time.Minute + 17*time.Second)},
		{"try again in 45m", ended.Add(45 * time.Minute)},
		{"reset in 1h 2m 3s", ended.Add(time.Hour + 2*time.Minute + 3*time.Second)},
	} {
		first, ok := FindResetAt(tc.text, ended)
		if !ok || !first.Equal(tc.want) {
			t.Fatalf("FindResetAt(%q) = %v, %v; want %v", tc.text, first, ok, tc.want)
		}
		replayed, ok := FindResetAt(tc.text, ended)
		if !ok || !replayed.Equal(first) {
			t.Fatalf("replay FindResetAt(%q) = %v, %v; first %v", tc.text, replayed, ok, first)
		}
	}
	if _, ok := FindReset("Resets in 3h58m17s"); ok {
		t.Fatal("relative reset used a floating wall clock")
	}
}

func TestPR4UnknownResetHasBoundedRetryWithoutForgingReset(t *testing.T) {
	home := cx06QuotaHome(t)
	pool := ChannelExhaustionPool(model.Channel{ID: "shared", Runner: "neutral"})
	ended := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	if err := ObserveRuntimeExhaustion(home, pool, "pool-a", ended, time.Time{}); err != nil {
		t.Fatal(err)
	}
	records, err := readPool(home, pool)
	if err != nil {
		t.Fatal(err)
	}
	observation := records["runtime:model:pool-a"]
	if !observation.Reset.IsZero() {
		t.Fatalf("unknown reset became %v", observation.Reset)
	}
	wantRetry := ended.Add(ExhaustionRecheckCooldown)
	if !observation.RetryAfter.Equal(wantRetry) {
		t.Fatalf("retry_after = %v, want %v", observation.RetryAfter, wantRetry)
	}
	if !ActiveExhaustion(home, pool, ended).Blocks(pool, "pool-a") {
		t.Fatal("unknown reset did not hold the local recheck interval")
	}
	if ActiveExhaustion(home, pool, wantRetry).Blocks(pool, "pool-a") {
		t.Fatal("unknown reset remained active after retry_after")
	}
}

func TestPR4SubPoolIsolationAndWholePoolScope(t *testing.T) {
	home := cx06QuotaHome(t)
	pool := ChannelExhaustionPool(model.Channel{ID: "shared", Runner: "neutral"})
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	if err := ObserveRuntimeExhaustion(home, pool, "pool-a", now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	active := ActiveExhaustion(home, pool, now)
	if !active.Blocks(pool, "pool-a") || active.Blocks(pool, "pool-b") {
		t.Fatalf("sub-pool scopes = %v", active)
	}
	if err := ObserveRuntimeExhaustion(home, pool, "", now.Add(time.Second), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	active = ActiveExhaustion(home, pool, now.Add(time.Second))
	if !active.Blocks(pool, "pool-a") || !active.Blocks(pool, "pool-b") {
		t.Fatalf("whole-pool scopes = %v", active)
	}
}
