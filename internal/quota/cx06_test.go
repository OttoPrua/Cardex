package quota

import (
	"encoding/json"
	"os"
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
		{"Resets in 3H58M", ended.Add(3*time.Hour + 58*time.Minute)},
		{"Resets in 1H 2M 3S.", ended.Add(time.Hour + 2*time.Minute + 3*time.Second)},
		{"try again in 45m", ended.Add(45 * time.Minute)},
		{"try again in 45M", ended.Add(45 * time.Minute)},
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
	for _, invalid := range []string{
		"Resets in 2months",
		"Resets in 2MONTHS",
		"Resets in 1h2months",
		"Resets in 2minutes",
		"Resets in -2h",
		"try again in: '-45m'",
	} {
		if got, ok := FindResetAt(invalid, ended); ok {
			t.Fatalf("FindResetAt(%q) unexpectedly parsed %v", invalid, got)
		}
	}
	if _, ok := FindReset("Resets in 3h58m17s"); ok {
		t.Fatal("relative reset used a floating wall clock")
	}
}

func TestPR4PartialSnapshotPreservesMissingWindow(t *testing.T) {
	home := cx06QuotaHome(t)
	now := time.Now().UTC()
	ch := model.Channel{ID: "partial", Runner: model.RunnerCodex}
	if _, err := SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	zero, positive := 0.0, 0.5
	reset := now.Add(time.Hour)
	secondary := SubscriptionWindow{ID: "secondary", Name: "Weekly", Remaining: &zero, ResetAt: reset}
	snapshot := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: now, Windows: []SubscriptionWindow{secondary}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, now, time.Hour); err != nil {
		t.Fatal(err)
	}
	snapshot.CapturedAt = now.Add(time.Second)
	snapshot.Windows = []SubscriptionWindow{{ID: "primary", Name: "Session", Remaining: &positive, ResetAt: reset}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, snapshot.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	if !ActiveExhaustion(home, pool, reset.Add(-time.Second))["*"] {
		t.Fatal("healthy primary cleared a still-empty secondary")
	}
	snapshot.CapturedAt = now.Add(2 * time.Second)
	secondary.Remaining = &positive
	snapshot.Windows = append(snapshot.Windows, secondary)
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, snapshot.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	if ActiveExhaustion(home, pool, snapshot.CapturedAt)["*"] {
		t.Fatal("healthy secondary did not clear its own block")
	}
}

func TestPR4GenericWindowsBlockNamedModelsAndPreserveRuntimeAndSuspect(t *testing.T) {
	home := cx06QuotaHome(t)
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "single", Runner: model.RunnerCodex, Models: []string{"limited", "other"}}
	if _, err := SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	zero, positive := 0.0, 0.6

	// Generic primary==0 blocks named models.
	snap1 := Subscription{
		Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now.Add(time.Second),
		Windows: []SubscriptionWindow{
			{ID: "primary", Name: "5 hours", Remaining: &zero, ResetAt: now.Add(time.Hour)},
			{ID: "secondary", Name: "Weekly", Remaining: &positive, ResetAt: now.Add(24 * time.Hour)},
		},
	}
	if err := ObserveSnapshotExhaustion(home, ch, snap1, snap1.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	active := ActiveExhaustion(home, pool, snap1.CapturedAt)
	if !active.Blocks(pool, "limited") || !active.Blocks(pool, "other") || !active.Blocks(pool, "") {
		t.Fatalf("primary==0 did not block named models: %v", active)
	}

	// Set both runtime:* and suspected exhaustion, then send primary>0 with secondary==0.
	if err := ObserveRuntimeExhaustion(home, pool, "", now.Add(2*time.Second), now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := ObserveSuspectedExhaustion(home, pool, "limited", "att-1", now.Add(2*time.Second), true, false, 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	snap2 := Subscription{
		Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now.Add(3 * time.Second),
		Windows: []SubscriptionWindow{
			{ID: "primary", Name: "5 hours", Remaining: &positive, ResetAt: now.Add(time.Hour)},
			{ID: "secondary", Name: "Weekly", Remaining: &zero, ResetAt: now.Add(24 * time.Hour)},
		},
	}
	if err := ObserveSnapshotExhaustion(home, ch, snap2, snap2.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	records, err := readPool(home, pool)
	if err != nil {
		t.Fatal(err)
	}
	if !records["runtime:*"].Empty {
		t.Fatalf("primary>0 with secondary==0 cleared runtime:*: %+v", records["runtime:*"])
	}
	if states := SuspectedExhaustions(home, pool); len(states) != 1 || states[0].Model != "limited" {
		t.Fatalf("primary>0 with secondary==0 cleared suspected exhaustion: %+v", states)
	}
	active = ActiveExhaustion(home, pool, snap2.CapturedAt)
	if !active.Blocks(pool, "limited") || !active.Blocks(pool, "other") || !active.Blocks(pool, "") {
		t.Fatalf("secondary==0 did not block named models: %v", active)
	}

	// Fresh positive snapshot across all generic windows clears runtime:* and suspected exhaustion.
	snap3 := Subscription{
		Provider: "codex", Source: "codex-cli", State: "known", CapturedAt: now.Add(4 * time.Second),
		Windows: []SubscriptionWindow{
			{ID: "primary", Name: "5 hours", Remaining: &positive, ResetAt: now.Add(time.Hour)},
			{ID: "secondary", Name: "Weekly", Remaining: &positive, ResetAt: now.Add(24 * time.Hour)},
		},
	}
	if err := ObserveSnapshotExhaustion(home, ch, snap3, snap3.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	if states := SuspectedExhaustions(home, pool); len(states) != 0 {
		t.Fatalf("fresh positive generic snapshot did not clear suspected exhaustion: %+v", states)
	}
	if active := ActiveExhaustion(home, pool, snap3.CapturedAt); active.Blocks(pool, "limited") || active.Blocks(pool, "") {
		t.Fatalf("fresh positive generic snapshot left pool blocked: %v", active)
	}
}

func TestPR4MultiModelWindowNameMatchingAndPartialZero(t *testing.T) {
	home := cx06QuotaHome(t)
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "multi", Runner: model.RunnerAGY}
	if _, err := SaveMappingConfirmation(home, ch, "antigravity", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	for _, m := range []string{"alpha-1", "beta-2", "gamma-3"} {
		if err := ObserveSuspectedExhaustion(home, pool, m, "att-"+m, now, true, false, 1, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	zero, positive := 0.0, 0.7
	// Multi-family window name with one positive and one zero window for Alpha/Beta must not clear suspected mark,
	// and must block Alpha and Beta without blocking Gamma.
	snap1 := Subscription{
		Provider: "antigravity", Source: "cli", State: "known", CapturedAt: now.Add(time.Second),
		Windows: []SubscriptionWindow{
			{ID: "secondary-weekly", Name: "Alpha and Beta weekly", Remaining: &positive, ResetAt: now.Add(24 * time.Hour)},
			{ID: "secondary", Name: "Alpha and Beta", Remaining: &zero, ResetAt: now.Add(time.Hour)},
		},
	}
	if err := ObserveSnapshotExhaustion(home, ch, snap1, snap1.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	active := ActiveExhaustion(home, pool, snap1.CapturedAt)
	if !active.Blocks(pool, "alpha-1") || !active.Blocks(pool, "beta-2") || active.Blocks(pool, "gamma-3") {
		t.Fatalf("multi-family window name scopes wrong: %v", active)
	}
	if states := SuspectedExhaustions(home, pool); len(states) != 3 {
		t.Fatalf("partial zero snapshot prematurely cleared suspected exhaustion: %+v", states)
	}

	// All Alpha/Beta windows positive clears alpha-1 and beta-2, leaving gamma-3 intact.
	snap2 := Subscription{
		Provider: "antigravity", Source: "cli", State: "known", CapturedAt: now.Add(2 * time.Second),
		Windows: []SubscriptionWindow{
			{ID: "secondary-weekly", Name: "Alpha and Beta weekly", Remaining: &positive, ResetAt: now.Add(24 * time.Hour)},
			{ID: "secondary", Name: "Alpha and Beta", Remaining: &positive, ResetAt: now.Add(time.Hour)},
		},
	}
	if err := ObserveSnapshotExhaustion(home, ch, snap2, snap2.CapturedAt, time.Hour); err != nil {
		t.Fatal(err)
	}
	if states := SuspectedExhaustions(home, pool); len(states) != 1 || states[0].Model != "gamma-3" {
		t.Fatalf("expected only gamma-3 suspected after Alpha/Beta recovery: %+v", states)
	}
	if active := ActiveExhaustion(home, pool, snap2.CapturedAt); active.Blocks(pool, "alpha-1") || active.Blocks(pool, "beta-2") {
		t.Fatalf("recovered Alpha/Beta still blocked: %v", active)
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
	data, err := os.ReadFile(exhaustionPoolPath(home, pool))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	if _, ok := stored["runtime:model:pool-a"]["reset"]; ok {
		t.Fatal("unknown reset was serialized as a timestamp")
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

func TestPR4NamedWindowCannotClearAccountExhaustion(t *testing.T) {
	home := cx06QuotaHome(t)
	now := time.Now().UTC()
	ch := model.Channel{ID: "shared", Runner: model.RunnerCodex}
	if _, err := SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	pool := PoolForChannel(home, ch)
	reset := now.Add(time.Hour)
	if err := ObserveRuntimeExhaustion(home, pool, "", now, reset); err != nil {
		t.Fatal(err)
	}
	positive := 0.5
	captured := now.Add(time.Second)
	snapshot := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: captured,
		Windows: []SubscriptionWindow{{ID: "primary", Name: "Beta Models", Remaining: &positive, ResetAt: reset}}}
	if err := ObserveSnapshotExhaustion(home, ch, snapshot, captured, time.Hour); err != nil {
		t.Fatal(err)
	}
	if !ActiveExhaustion(home, pool, captured)["*"] {
		t.Fatal("healthy model window cleared the account block")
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
