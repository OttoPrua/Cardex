package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestChannelClearRedlineHold(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()
	ch := model.Channel{ID: "a", Runner: model.RunnerCodex, SourceGroup: "shared", Tier: model.TierT2, Health: model.HealthOK}
	withDB(t, home, func(db *store.Store) {
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
		ch.ID = "peer"
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
	})
	key := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	other := quota.SubscriptionKey("", "other")
	for _, k := range []string{key, other} {
		if err := quota.SaveRedlineHold(home, quota.RedlineHold{Key: k, ResetAt: now.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "codex", now); err != nil {
		t.Fatal(err)
	}
	if got := mustHome(t, home, "channel", "clear-redline-hold", "--id", "peer", "--json"); !strings.Contains(got, `"status": "cleared"`) || !strings.Contains(got, key) {
		t.Fatal(got)
	}
	if hold, err := quota.ReadRedlineHold(home, key); err != nil || hold != nil {
		t.Fatalf("hold=%+v err=%v", hold, err)
	}
	if hold, err := quota.ReadRedlineHold(home, other); err != nil || hold == nil {
		t.Fatalf("unrelated hold=%+v err=%v", hold, err)
	}
	if list, err := quota.ListMappingConfirmations(home); err != nil || len(list) != 1 {
		t.Fatalf("confirmations=%+v err=%v", list, err)
	}
	if code, _, err := callCLI(t, []string{"--home", home, "channel", "clear-redline-hold", "--id", "missing"}); code != 1 || !strings.Contains(err, "target channel not found") {
		t.Fatalf("unknown channel code=%d err=%q", code, err)
	}
}

func TestChannelClearGrokExhaustionHold(t *testing.T) {
	home := t.TempDir()
	ch := model.Channel{ID: "grok", Runner: model.RunnerGrok, Health: model.HealthOK}
	withDB(t, home, func(db *store.Store) {
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
	})
	if err := quota.SaveGrokExhaustion(home, ch, time.Now()); err != nil {
		t.Fatal(err)
	}
	if active, _ := quota.GrokExhaustion(home, ch, quota.SubscriptionSignal{}); !active {
		t.Fatal("missing exhaustion hold")
	}
	mustHome(t, home, "channel", "clear-redline-hold", "--id", ch.ID)
	if active, _ := quota.GrokExhaustion(home, ch, quota.SubscriptionSignal{}); active {
		t.Fatal("manual clear left the exhaustion hold")
	}
}

func TestChannelImportUsage(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "channel", "set", "--id", "sub", "--runner", "codex")
	before := mustHome(t, home, "--json", "channel", "show", "sub")
	input := filepath.Join(t.TempDir(), "usage.json")
	now := time.Now().UTC().Truncate(time.Second)
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","account":"secret-sentinel","diagnostic":"secret-sentinel","usage":{"updatedAt":%q,"primary":{"usedPercent":25,"windowMinutes":300}}}]`, now.Format(time.RFC3339))
	if err := os.WriteFile(input, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out := mustHome(t, home, "--json", "channel", "import-usage", "--id", "sub", "--provider", "codex", "--input", input)
	if !strings.Contains(out, `"state": "known"`) || strings.Contains(out, "secret-sentinel") {
		t.Fatal(out)
	}
	s, err := quota.ReadSubscription(home, "", "sub", now)
	if err != nil || s == nil || *s.Windows[0].Remaining != .75 {
		t.Fatalf("%+v %v", s, err)
	}
	after := mustHome(t, home, "--json", "channel", "show", "sub")
	if before != after {
		t.Fatal("import changed channel configuration/local quota")
	}
	for _, sample := range []struct {
		capturedAt, creditsAt time.Time
		used, credits         int
		wantLeft              float64
	}{
		{now.Add(-time.Minute), now, 90, 5, .75},
		{now, now.Add(-time.Minute), 50, 1, .50},
	} {
		raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":%d,"windowMinutes":300}},"credits":{"remaining":%d,"updatedAt":%q}}]`,
			sample.capturedAt.Format(time.RFC3339), sample.used, sample.credits, sample.creditsAt.Format(time.RFC3339))
		if err := os.WriteFile(input, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		out := mustHome(t, home, "--json", "channel", "import-usage", "--id", "sub", "--provider", "codex", "--input", input)
		var got quota.Subscription
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.Credits == nil || *got.Credits != 5 ||
			!got.CreditsAt.Equal(now) || !got.CapturedAt.Equal(now) || len(got.Windows) != 1 ||
			got.Windows[0].Remaining == nil || *got.Windows[0].Remaining != sample.wantLeft {
			t.Fatalf("expected independent quota and credit updates: %+v %v", got, err)
		}
	}
	for _, args := range [][]string{
		{"--id", "sub", "--provider", "codex"},
		{"--id", "missing", "--provider", "codex", "--input", input},
		{"--id", "sub", "--provider", "claude", "--input", input},
	} {
		code, _, _ := callCLI(t, append([]string{"--home", home, "channel", "import-usage"}, args...))
		if code == 0 {
			t.Fatal("accepted incomplete or mismatched import")
		}
	}
	if err := os.WriteFile(input, []byte(`[{"provider":"codex","source":"codex-cli","error":{"message":"secret-sentinel"}}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "channel", "import-usage", "--id", "sub", "--provider", "codex", "--input", input)
	s, err = quota.ReadSubscription(home, "", "sub", now)
	if err != nil || s == nil || s.State != "unavailable" || len(s.Windows) != 0 {
		t.Fatal("provider failure retained previously known balance")
	}
}

func TestChannelConfirmUsage(t *testing.T) {
	home := t.TempDir()
	if out := mustHome(t, home, "channel", "confirm-usage", "--list", "--json"); out != "[]\n" {
		t.Fatalf("empty listing: %s", out)
	}
	ch := model.Channel{ID: "a", Runner: model.RunnerCodex, SourceGroup: "shared", Tier: model.TierT2, Health: model.HealthOK, Redline: 0.9}
	withDB(t, home, func(db *store.Store) {
		for _, id := range []string{"z", "a", "unrelated"} {
			peer := ch
			peer.ID = id
			if id == "unrelated" {
				peer.SourceGroup = ""
			}
			if err := db.CreateChannel(context.Background(), &peer); err != nil {
				t.Fatal(err)
			}
		}
	})
	fail := func(wantCode int, wantError string, args ...string) {
		t.Helper()
		code, out, stderr := callCLI(t, append([]string{"--home", home, "channel", "confirm-usage"}, args...))
		if code != wantCode || out != "" || !strings.Contains(stderr, wantError) {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", args, code, out, stderr)
		}
	}
	fail(1, "import-usage", "--id", "a", "--provider", "codex")
	fail(1, "target channel not found", "--id", "missing", "--provider", "codex")
	fail(1, "unknown subscription provider", "--id", "a", "--provider", "other")
	fail(2, "channel confirm-usage", "--list", "--revoke")
	fail(2, "channel confirm-usage", "--id", "a", "--provider", "codex", "--revoke")
	if out := mustHome(t, home, "channel", "confirm-usage", "--list", "--json"); out != "[]\n" {
		t.Fatalf("rejected confirmations were written: %s", out)
	}

	now := time.Now().UTC().Truncate(time.Second)
	input := filepath.Join(t.TempDir(), "usage.json")
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":25,"windowMinutes":300,"resetsAt":%q}}}]`, now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(input, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	before := mustHome(t, home, "channel", "list", "--json")
	mustHome(t, home, "channel", "import-usage", "--id", "a", "--provider", "codex", "--input", input)
	fail(1, "import-usage", "--id", "z", "--provider", "claude")
	if got := quota.LoadSignals(home, []model.Channel{ch}, now, 0)[ch.ID]; got.UnknownWhy != quota.ReasonUnconfirmed || got.CycleRemaining != nil {
		t.Fatalf("import alone confirmed the mapping: %+v", got)
	}
	mustHome(t, home, "channel", "confirm-usage", "--id", "z", "--provider", "codex")
	if got := quota.LoadSignals(home, []model.Channel{ch}, now, 0)[ch.ID]; got.State != quota.SignalUsable || got.CycleMinutes != 300 {
		t.Fatalf("peer confirmation was not usable: %+v", got)
	}
	var listed []struct {
		quota.MappingConfirmation
		Channels []string `json:"channels"`
	}
	out := mustHome(t, home, "channel", "confirm-usage", "--list", "--json")
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("list: %s (%v)", out, err)
	}
	entry := listed[0]
	if entry.Key != "group:shared" || entry.Provider != "codex" || entry.ConfirmedAt.IsZero() ||
		entry.Fingerprint != quota.MappingFingerprint(ch, "codex") || !reflect.DeepEqual(entry.Channels, []string{"a", "z"}) {
		t.Fatalf("wrong association: %+v", entry)
	}
	wantText := fmt.Sprintf("group:shared\tcodex\t%s\ta,z\n", entry.ConfirmedAt.Format(time.RFC3339Nano))
	if text := mustHome(t, home, "channel", "confirm-usage", "--list"); text != wantText {
		t.Fatalf("got %q, want %q", text, wantText)
	}
	if after := mustHome(t, home, "channel", "list", "--json"); before != after {
		t.Fatalf("default channel/quota configuration changed:\nbefore: %s\nafter: %s", before, after)
	}
	wal := filepath.Join(home, "cardex.db-wal")
	if err := os.WriteFile(wal, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fail(1, "cannot inspect the WAL", "--list")
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "channel", "confirm-usage", "--id", "a", "--revoke")
	if out := mustHome(t, home, "channel", "confirm-usage", "--list", "--json"); out != "[]\n" {
		t.Fatalf("revoked mapping is still listed: %s", out)
	}
	if snapshot, err := quota.ReadSubscription(home, ch.SourceGroup, ch.ID, now); err != nil || snapshot == nil ||
		len(snapshot.Windows) != 1 || snapshot.Windows[0].WindowMinutes != 300 {
		t.Fatalf("revoke changed the snapshot: %+v (%v)", snapshot, err)
	}
}

func TestChannelConfirmUsageSeedsExhaustionPool(t *testing.T) {
	home := t.TempDir()
	ch := model.Channel{ID: "codex", Runner: model.RunnerCodex, Tier: model.TierT2, Health: model.HealthOK}
	withDB(t, home, func(db *store.Store) {
		if err := db.CreateChannel(t.Context(), &ch); err != nil {
			t.Fatal(err)
		}
	})
	now := time.Now().UTC()
	path := filepath.Join(t.TempDir(), "usage.json")
	raw := fmt.Sprintf(`[{"provider":"codex","source":"codex-cli","usage":{"updatedAt":%q,"primary":{"usedPercent":100,"resetsAt":%q}}}]`,
		now.Format(time.RFC3339Nano), now.Add(time.Hour).Format(time.RFC3339Nano))
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	mustHome(t, home, "channel", "import-usage", "--id", ch.ID, "--provider", "codex", "--input", path)
	pool := quota.PoolForChannel(home, ch)
	if quota.ActiveExhaustion(home, pool, now).Blocks(pool, "") {
		t.Fatal("unconfirmed import locked dispatch")
	}
	mustHome(t, home, "channel", "confirm-usage", "--id", ch.ID, "--provider", "codex")
	pool = quota.PoolForChannel(home, ch)
	if !quota.ActiveExhaustion(home, pool, now).Blocks(pool, "") {
		t.Fatal("first confirmation did not lock the exhausted pool")
	}
}
