package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestChannelSetClearWindows(t *testing.T) {
	seedChannel := func(t *testing.T, home, id, lastErr string) {
		t.Helper()
		code, out, errb := runMain(t, "--home", home, "channel", "set", "--id", id, "--runner", "grok", "--model", "m1", "--window", "5h:rolling:1000")
		if code != 0 {
			t.Fatalf("seed channel failed: code=%d out=%q err=%q", code, out, errb)
		}
		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ch, err := db.GetChannel(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		ch.QuotaWindows = []model.QuotaWindow{{
			Name:        "5h",
			ResetRule:   "rolling",
			ResetAt:     time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC),
			LimitTokens: 1000,
			UsedTokens:  1000,
		}}
		ch.LastError = lastErr
		if err := db.UpdateChannel(context.Background(), &ch); err != nil {
			t.Fatal(err)
		}
	}

	readRawWindows := func(t *testing.T, home, id string) string {
		t.Helper()
		rawDB, err := sql.Open("sqlite", filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rawDB.Close() })
		var windows string
		if err := rawDB.QueryRow(`SELECT quota_windows FROM channels WHERE id = ?`, id).Scan(&windows); err != nil {
			t.Fatal(err)
		}
		return windows
	}

	t.Run("clears quota_windows to empty JSON array and clears stale quota blocked last_error", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "ch1", "quota blocked until 2026-12-24T15:00:00Z")

		code, out, errb := runMain(t, "--home", home, "--json", "channel", "set", "--id", "ch1", "--clear-windows")
		if code != 0 || errb != "" {
			t.Fatalf("code=%d out=%q err=%q", code, out, errb)
		}
		if !strings.Contains(out, `"quota_windows": []`) && !strings.Contains(out, `"quota_windows":[]`) {
			t.Fatalf("expected empty JSON array for quota_windows in output, got: %s", out)
		}
		if strings.Contains(out, `"quota_windows": null`) || strings.Contains(out, `"quota_windows":null`) {
			t.Fatalf("quota_windows marshaled as null: %s", out)
		}

		var got model.Channel
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("unmarshal set output: %v\n%s", err, out)
		}
		if len(got.QuotaWindows) != 0 {
			t.Fatalf("expected empty quota_windows, got %+v", got.QuotaWindows)
		}
		if got.LastError != "" {
			t.Fatalf("expected cleared last_error, got %q", got.LastError)
		}

		if raw := readRawWindows(t, home, "ch1"); raw != "[]" {
			t.Fatalf("SQLite quota_windows = %q, want %q", raw, "[]")
		}

		showCode, showOut, showErr := runMain(t, "--home", home, "--json", "channel", "show", "ch1")
		if showCode != 0 || showErr != "" {
			t.Fatalf("show failed: code=%d out=%q err=%q", showCode, showOut, showErr)
		}
		if strings.Contains(showOut, `"quota_windows": null`) || strings.Contains(showOut, `"quota_windows":null`) {
			t.Fatalf("channel show marshaled quota_windows as null: %s", showOut)
		}
		var shown model.Channel
		if err := json.Unmarshal([]byte(showOut), &shown); err != nil {
			t.Fatal(err)
		}
		if len(shown.QuotaWindows) != 0 || shown.LastError != "" {
			t.Fatalf("persisted channel = %+v", shown)
		}
	})

	t.Run("preserves unrelated last_error while clearing quota_windows", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "ch2", "auth token expired")

		code, out, errb := runMain(t, "--home", home, "--json", "channel", "set", "--id", "ch2", "--clear-windows")
		if code != 0 || errb != "" {
			t.Fatalf("code=%d out=%q err=%q", code, out, errb)
		}
		var got model.Channel
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.QuotaWindows) != 0 {
			t.Fatalf("expected empty quota_windows, got %+v", got.QuotaWindows)
		}
		if got.LastError != "auth token expired" {
			t.Fatalf("unrelated last_error changed: got %q", got.LastError)
		}
	})

	t.Run("preserves health scope when clearing scoped quota blocked diagnostic", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "ch-scoped", model.MarkManualDegraded("quota blocked until 2026-12-24T15:00:00Z"))

		code, out, errb := runMain(t, "--home", home, "--json", "channel", "set", "--id", "ch-scoped", "--clear-windows")
		if code != 0 || errb != "" {
			t.Fatalf("code=%d out=%q err=%q", code, out, errb)
		}
		var got model.Channel
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.QuotaWindows) != 0 {
			t.Fatalf("expected empty quota_windows, got %+v", got.QuotaWindows)
		}
		if got.LastError != "[health-scope:manual]" {
			t.Fatalf("expected preserved health scope without quota blocked text, got %q", got.LastError)
		}
	})

	t.Run("rejects combining --clear-windows with --window without writing", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "ch3", "quota blocked until 2026-12-24T15:00:00Z")

		code, _, errb := runMain(t, "--home", home, "channel", "set", "--id", "ch3", "--clear-windows", "--window", "daily:fixed:500")
		if code != 2 || !strings.Contains(errb, "--clear-windows cannot be combined with --window") {
			t.Fatalf("expected exit 2 with clear stderr, got code=%d err=%q", code, errb)
		}

		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ch, err := db.GetChannel(context.Background(), "ch3")
		if err != nil {
			t.Fatal(err)
		}
		if len(ch.QuotaWindows) != 1 || ch.QuotaWindows[0].Name != "5h" || ch.LastError != "quota blocked until 2026-12-24T15:00:00Z" {
			t.Fatalf("rejected command mutated channel: %+v", ch)
		}
	})

	t.Run("rejects combining --clear-windows with model preview or delta flags", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "ch4", "quota blocked until 2026-12-24T15:00:00Z")

		for _, tc := range []struct {
			name string
			args []string
		}{
			{name: "dry-run", args: []string{"channel", "set", "--id", "ch4", "--clear-windows", "--dry-run", "--model", "m2"}},
			{name: "add-model", args: []string{"channel", "set", "--id", "ch4", "--clear-windows", "--add-model", "m2"}},
			{name: "remove-model", args: []string{"channel", "set", "--id", "ch4", "--clear-windows", "--remove-model", "m1"}},
			{name: "if-models", args: []string{"channel", "set", "--id", "ch4", "--clear-windows", "--if-models", "tok", "--add-model", "m2"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				code, _, errb := runMain(t, append([]string{"--home", home}, tc.args...)...)
				if code != 2 || !strings.Contains(errb, "--clear-windows cannot be mixed") {
					t.Fatalf("expected exit 2, got code=%d err=%q", code, errb)
				}
			})
		}

		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ch, err := db.GetChannel(context.Background(), "ch4")
		if err != nil {
			t.Fatal(err)
		}
		if len(ch.QuotaWindows) != 1 || ch.LastError != "quota blocked until 2026-12-24T15:00:00Z" {
			t.Fatalf("rejected command mutated channel: %+v", ch)
		}
	})

	t.Run("rejects trailing positional arguments with --clear-windows without writing", func(t *testing.T) {
		home := t.TempDir()
		seedChannel(t, home, "normal", "quota blocked until 2026-12-24T15:00:00Z")

		for _, tc := range []struct {
			name string
			args []string
		}{
			{
				name: "separate false token before --window",
				args: []string{"channel", "set", "--id", "normal", "--clear-windows", "false", "--window", "daily:fixed:500"},
			},
			{
				name: "extra trailing positional with --clear-windows=false",
				args: []string{"channel", "set", "--id", "normal", "--clear-windows=false", "extra"},
			},
			{
				name: "extra trailing positional without --id",
				args: []string{"channel", "set", "--clear-windows", "normal", "extra"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				code, _, errb := runMain(t, append([]string{"--home", home}, tc.args...)...)
				if code != 2 || !strings.Contains(errb, "unexpected argument") {
					t.Fatalf("expected exit 2 with unexpected argument error, got code=%d err=%q", code, errb)
				}
			})
		}

		db, err := store.Open(filepath.Join(home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		ch, err := db.GetChannel(context.Background(), "normal")
		if err != nil {
			t.Fatal(err)
		}
		if len(ch.QuotaWindows) != 1 || ch.QuotaWindows[0].Name != "5h" || ch.LastError != "quota blocked until 2026-12-24T15:00:00Z" {
			t.Fatalf("malformed --clear-windows invocation mutated channel: %+v", ch)
		}

		// Single positional channel id without --id still works cleanly.
		code, out, errb := runMain(t, "--home", home, "--json", "channel", "set", "--clear-windows", "normal")
		if code != 0 || errb != "" {
			t.Fatalf("positional id clear failed: code=%d out=%q err=%q", code, out, errb)
		}
		var cleared model.Channel
		if err := json.Unmarshal([]byte(out), &cleared); err != nil {
			t.Fatal(err)
		}
		if len(cleared.QuotaWindows) != 0 || cleared.LastError != "" {
			t.Fatalf("positional id clear did not clear windows/last_error: %+v", cleared)
		}
	})

	t.Run("channel help documents --clear-windows", func(t *testing.T) {
		code, out, errb := runMain(t, "channel", "--help")
		if code != 0 || errb != "" || !strings.Contains(out, "--clear-windows") {
			t.Fatalf("help code=%d err=%q out=%s", code, errb, out)
		}
	})
}
