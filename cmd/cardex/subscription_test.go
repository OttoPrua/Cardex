package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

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

func TestCursorQuotaImportUsesVerifiedPendingEvidenceBeforeSchedulerDrain(t *testing.T) {
	const name = "grok-4.7-high"
	for _, tc := range []struct {
		label, window string
		newer         time.Duration
		renewals      int
		held          bool
	}{
		{"valid_pending_rollover", name, 0, 1, false},
		{"newer_than_snapshot", name, -2 * time.Minute, 0, true},
		{"future_observation_not_import_authority", name, time.Hour, 1, true},
		{"wrong_quota_scope", "Other Models", 0, 0, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db, err := store.Open(filepath.Join(home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ch := model.Channel{ID: "sub", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{name}}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			card := model.Card{ID: "finished", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardDone}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			capture := now.Add(-5 * time.Minute)
			code := 1
			add := func(id string, index int, observed, day time.Time) {
				t.Helper()
				a := model.Attempt{ID: id, Card: card.ID, Index: index, PID: 7, Exit: &code, EndedAt: observed, StartedAt: observed.Add(-time.Minute),
					ErrorClass: model.ErrorQuotaHit, Route: model.Route{Channel: ch.ID, Model: name}}
				if err := db.CreateAttempt(ctx, &a); err != nil {
					t.Fatal(err)
				}
				launch, ok := quota.CursorLaunchEvent(a, ch, a.StartedAt)
				if !ok {
					t.Fatal("invalid fixture admission")
				}
				if _, err := db.AppendEventOnce(ctx, launch); err != nil {
					t.Fatal(err)
				}
				pending, ok := quota.CursorQuotaCompletionEvent(a, quota.CursorAccountKey(ch), "quota exhausted; reset on "+day.Format("2006-01-02"))
				if !ok {
					t.Fatal("invalid fixture completion")
				}
				if _, err := db.AppendEventOnce(ctx, pending); err != nil {
					t.Fatal(err)
				}
			}
			add("old", 0, now.AddDate(0, 0, -7), now.AddDate(0, 0, -4))
			count := 1
			if tc.newer != 0 {
				add("newer", 1, now.Add(tc.newer), now.AddDate(0, 0, 20))
				count++
			}
			input := filepath.Join(t.TempDir(), "usage.json")
			body := fmt.Sprintf(`[{"provider":"cursor","source":"web","usage":{"updatedAt":%q,"primary":{"title":%q,"usedPercent":25,"resetsAt":%q}}}]`,
				capture.Format(time.RFC3339), tc.window, now.AddDate(0, 1, 0).Format(time.RFC3339))
			if err := os.WriteFile(input, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			out := mustHome(t, home, "--json", "channel", "import-usage", "--id", ch.ID, "--provider", "cursor", "--input", input)
			if !strings.Contains(out, `"state": "known"`) {
				t.Fatal(out)
			}
			if pending, err := quota.CursorQuotaCompletionQueue(ctx, db); err != nil || len(pending) != count {
				t.Fatalf("import must not drain pending completions: %d err=%v", len(pending), err)
			}
			if renewals, err := db.ListEventsByType(ctx, quota.ResetRenewalEvent); err != nil || len(renewals) != tc.renewals {
				t.Fatalf("wrong renewal count=%d want=%d err=%v", len(renewals), tc.renewals, err)
			}
			importedAt := time.Now().UTC()
			check := func() {
				t.Helper()
				view, err := quota.CursorDispatchHolds(ctx, db, importedAt)
				if err != nil {
					t.Fatal(err)
				}
				if _, held := view.For(ch, name, importedAt); held != tc.held {
					t.Fatalf("held=%v want=%v", held, tc.held)
				}
			}
			check()
			if err := loop.RecoverCursorQuotaCompletions(ctx, db, home, importedAt); err != nil {
				t.Fatal(err)
			}
			check() // same result after verified pending scope becomes durable hold
		})
	}
}
