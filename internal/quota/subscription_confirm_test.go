package quota

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSaveReadRevokeMappingConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	ch := signalChannel("codex-a", "otto", "opus")

	t.Run("list-and-revoke-create-nothing", func(t *testing.T) {
		home := t.TempDir()
		listed, err := ListMappingConfirmations(home)
		if err != nil || len(listed) != 0 {
			t.Fatalf("list: %+v %v", listed, err)
		}
		if err := RevokeMappingConfirmation(home, ch); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(home, "subscription-usage")); !os.IsNotExist(err) {
			t.Fatalf("empty home gained storage: %v", err)
		}
	})

	t.Run("unknown-provider", func(t *testing.T) {
		home := t.TempDir()
		if _, err := SaveMappingConfirmation(home, ch, "openai", now); err == nil {
			t.Fatal("accepted unknown provider")
		}
		if _, err := os.Stat(filepath.Join(home, "subscription-usage")); !os.IsNotExist(err) {
			t.Fatalf("unknown provider created storage: %v", err)
		}
	})

	t.Run("save-read-revoke", func(t *testing.T) {
		home := t.TempDir()
		dir := filepath.Join(home, "subscription-usage")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		sub := fileSub(now, now.Add(-time.Minute), 7, SubscriptionWindow{Name: "weekly", Remaining: ptr(0.8), ResetAt: future, WindowMinutes: 10080})
		if err := SaveSubscription(home, ch.SourceGroup, ch.ID, sub); err != nil {
			t.Fatal(err)
		}
		snapPath := subscriptionPath(home, ch.SourceGroup, ch.ID)
		before, err := os.ReadFile(snapPath)
		if err != nil {
			t.Fatal(err)
		}

		saved, err := SaveMappingConfirmation(home, ch, "codex", now)
		if err != nil {
			t.Fatal(err)
		}
		wantPrint := fmt.Sprintf("%x", sha256.Sum256([]byte(string(ch.Runner)+"|"+ch.EngineProfile+"|"+ch.SourceGroup+"|codex")))
		if saved.Key != subscriptionKey(ch.SourceGroup, ch.ID) || saved.Provider != "codex" || saved.Fingerprint != wantPrint || !saved.ConfirmedAt.Equal(now) {
			t.Fatalf("saved: %+v", saved)
		}
		path := filepath.Join(dir, "confirm-"+fmt.Sprintf("%x", sha256.Sum256([]byte(saved.Key)))+".json")
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && (info.Mode().Perm() != 0o600 || dirInfo.Mode().Perm() != 0o700) {
			t.Fatalf("file %o dir %o", info.Mode().Perm(), dirInfo.Mode().Perm())
		}
		got, err := readMappingConfirmation(home, saved.Key)
		if err != nil || got == nil || got.Fingerprint != saved.Fingerprint || got.Provider != "codex" || !got.ConfirmedAt.Equal(now) {
			t.Fatalf("read: %+v %v", got, err)
		}
		signals := LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if signals[ch.ID].State != SignalUsable || signals[ch.ID].CycleWindow != "weekly" || signals[ch.ID].CycleMinutes != 10080 {
			t.Fatalf("signal: %+v", signals[ch.ID])
		}
		listed, err := ListMappingConfirmations(home)
		if err != nil || len(listed) != 1 || listed[0].Key != saved.Key || listed[0].Fingerprint != saved.Fingerprint {
			t.Fatalf("list: %+v %v", listed, err)
		}

		replaced, err := SaveMappingConfirmation(home, ch, "claude", now.Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if replaced.Provider != "claude" || replaced.Fingerprint == saved.Fingerprint {
			t.Fatalf("replace: %+v", replaced)
		}
		listed, err = ListMappingConfirmations(home)
		if err != nil || len(listed) != 1 || listed[0].Provider != "claude" {
			t.Fatalf("list after replace: %+v %v", listed, err)
		}

		if err := RevokeMappingConfirmation(home, ch); err != nil {
			t.Fatal(err)
		}
		got, err = readMappingConfirmation(home, saved.Key)
		if err != nil || got != nil {
			t.Fatalf("revoked confirmation remained: %+v %v", got, err)
		}
		after, err := os.ReadFile(snapPath)
		if err != nil || string(after) != string(before) {
			t.Fatalf("revoke changed the snapshot: %v", err)
		}
		signals = LoadSignals(home, []model.Channel{ch}, now, SubscriptionMaxAge)
		if signals[ch.ID].UnknownWhy != ReasonUnconfirmed || signals[ch.ID].CycleWindow != "" {
			t.Fatalf("after revoke: %+v", signals[ch.ID])
		}
		listed, err = ListMappingConfirmations(home)
		if err != nil || len(listed) != 0 {
			t.Fatalf("list after revoke: %+v %v", listed, err)
		}
		if err := RevokeMappingConfirmation(home, ch); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("list-sorts-keys", func(t *testing.T) {
		home := t.TempDir()
		beta := signalChannel("b", "beta", "opus")
		alpha := signalChannel("a", "alpha", "opus")
		if _, err := SaveMappingConfirmation(home, beta, "grok", now); err != nil {
			t.Fatal(err)
		}
		if _, err := SaveMappingConfirmation(home, alpha, "codex", now); err != nil {
			t.Fatal(err)
		}
		listed, err := ListMappingConfirmations(home)
		if err != nil || len(listed) != 2 || listed[0].Key != "group:alpha" || listed[1].Key != "group:beta" {
			t.Fatalf("%+v %v", listed, err)
		}
	})
}

func TestMappingFingerprintStability(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	future := now.Add(2 * time.Hour)
	ch := signalChannel("codex-a", "otto", "opus")
	home := t.TempDir()
	saved, err := SaveMappingConfirmation(home, ch, "codex", now)
	if err != nil {
		t.Fatal(err)
	}
	sub := knownSub(now, 99, SubscriptionWindow{Name: "weekly", Remaining: ptr(0.8), ResetAt: future, WindowMinutes: 10080})

	moved := ch
	moved.SourceGroup = "other"
	if MappingFingerprint(moved, "codex") == saved.Fingerprint {
		t.Fatal("source_group change kept the fingerprint")
	}
	stale := saved
	stale.Key = subscriptionKey(moved.SourceGroup, moved.ID)
	got := Signal(sub, nil, &stale, moved, now, SubscriptionMaxAge)
	if got.UnknownWhy != ReasonMappingChanged || got.CycleWindow != "" {
		t.Fatalf("moved group: %+v", got)
	}

	tuned := ch
	tuned.Redline = 0.95
	tuned.Models = []string{"other-model"}
	if MappingFingerprint(tuned, "codex") != saved.Fingerprint {
		t.Fatal("redline or models changed the fingerprint")
	}
	got = Signal(sub, nil, &saved, tuned, now, SubscriptionMaxAge)
	if got.State != SignalUsable || got.CycleWindow != "weekly" || got.CycleMinutes != 10080 {
		t.Fatalf("tuned channel: %+v", got)
	}
}
