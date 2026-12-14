package quota

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCollectedSubscriptionWindowOrder(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name            string
		storedAt, newAt time.Time
		window          string
		saved           bool
	}{
		{"same window older", now, now.Add(-time.Second), "primary", false},
		{"same window equal", now, now, "primary", true},
		{"different window older", now, now.Add(-time.Second), "secondary", true},
		{"stored clock skew within tolerance", now.Add(time.Minute), now, "primary", false},
		{"stored timestamp too far in future", now.Add(time.Minute + time.Second), now, "primary", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			oldLeft, newLeft := .8, .1
			old := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: tc.storedAt,
				Windows: []SubscriptionWindow{{ID: "primary", Remaining: &oldLeft}}}
			if err := SaveSubscription(home, "", "codex", old); err != nil {
				t.Fatal(err)
			}
			incoming := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: tc.newAt,
				Windows: []SubscriptionWindow{{ID: tc.window, Remaining: &newLeft}}}
			saved, err := SaveCollectedSubscription(home, "", "codex", incoming, now, SubscriptionMaxAge)
			if err != nil || saved != tc.saved {
				t.Fatalf("saved=%v, want %v: %v", saved, tc.saved, err)
			}
		})
	}
}

func TestCollectedSubscriptionCreditsRefreshIndependently(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	for _, mode := range []string{"older windows", "equal windows", "credits only"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			oldLeft, oldCredits, newCredits := .8, 1., 5.
			old := Subscription{Provider: "codex", Source: "codex-cli", CapturedAt: now.Add(-time.Minute),
				Windows: []SubscriptionWindow{{ID: "primary", Remaining: &oldLeft}}, Credits: &oldCredits, CreditsAt: now.Add(-time.Minute)}
			if err := SaveSubscription(home, "", "codex", old); err != nil {
				t.Fatal(err)
			}
			incoming := old
			incoming.Credits, incoming.CreditsAt = &newCredits, now
			switch mode {
			case "older windows":
				newLeft := .1
				incoming.CapturedAt = old.CapturedAt.Add(-time.Second)
				incoming.Windows = []SubscriptionWindow{{ID: "primary", Remaining: &newLeft}}
			case "credits only":
				incoming.CapturedAt, incoming.Windows = time.Time{}, nil
			}
			saved, err := SaveCollectedSubscription(home, "", "codex", incoming, now, SubscriptionMaxAge)
			if err != nil || !saved {
				t.Fatalf("credits not saved: %v", err)
			}
			got, err := ReadSubscription(home, "", "codex", now)
			if err != nil || got == nil || got.Credits == nil || *got.Credits != newCredits || !got.CreditsAt.Equal(now) ||
				!got.CapturedAt.Equal(old.CapturedAt) || len(got.Windows) != 1 ||
				got.Windows[0].Remaining == nil || *got.Windows[0].Remaining != oldLeft {
				t.Fatalf("expected new credits and unchanged usage: %+v %v", got, err)
			}
		})
	}
}

func TestCollectedSubscriptionCreditsOnlyPreserveOAuthWindows(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	oldAt := now.Add(-time.Minute)
	left := .75
	old := Subscription{Provider: "codex", Source: "oauth", CapturedAt: oldAt,
		Windows: []SubscriptionWindow{{ID: "primary", Remaining: &left}}}
	if err := SaveSubscription(home, "", "codex", old); err != nil {
		t.Fatal(err)
	}
	balance := 4.5
	incoming := Subscription{Provider: "codex", Source: "codex-cli", Credits: &balance, CreditsAt: now}
	if saved, err := SaveCollectedSubscription(home, "", "codex", incoming, now, SubscriptionMaxAge); err != nil || !saved {
		t.Fatalf("credits not saved: %v", err)
	}
	got, err := ReadSubscription(home, "", "codex", now)
	if err != nil || got == nil || got.Source != "oauth" || !got.CapturedAt.Equal(oldAt) || got.State != "known" ||
		len(got.Windows) != 1 || got.Windows[0].Remaining == nil || *got.Windows[0].Remaining != left ||
		got.Credits == nil || *got.Credits != balance || !got.CreditsAt.Equal(now) {
		t.Fatalf("expected OAuth window with original source and new CLI credits: %+v %v", got, err)
	}
}

func TestCollectedSubscriptionCreditsOnlyReplaceUnsupportedSnapshot(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	if err := SaveSubscription(home, "", "codex", Subscription{Provider: "codex", State: "unsupported_source"}); err != nil {
		t.Fatal(err)
	}
	credits := 8.
	incoming := Subscription{Provider: "codex", Source: "codex-cli", Credits: &credits, CreditsAt: now}
	if saved, err := SaveCollectedSubscription(home, "", "codex", incoming, now, SubscriptionMaxAge); err != nil || !saved {
		t.Fatalf("credits not saved: %v", err)
	}
	got, err := ReadSubscription(home, "", "codex", now)
	if err != nil || got == nil || got.Source != "codex-cli" || got.Credits == nil || *got.Credits != credits ||
		!got.CreditsAt.Equal(now) || got.State != "unavailable" {
		t.Fatalf("expected supported balance without windows: %+v %v", got, err)
	}
}

func TestCollectedSubscriptionWindowSourceChangePreservesCredits(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	oldAt, creditsAt := now.Add(-2*time.Minute), now.Add(-time.Minute)
	oldLeft, newLeft, balance := .75, .5, 4.5
	old := Subscription{Provider: "codex", Source: "oauth", CapturedAt: oldAt,
		Windows: []SubscriptionWindow{{ID: "primary", Remaining: &oldLeft}}}
	if err := SaveSubscription(home, "", "codex", old); err != nil {
		t.Fatal(err)
	}
	for _, incoming := range []Subscription{
		{Provider: "codex", Source: "codex-cli", Credits: &balance, CreditsAt: creditsAt},
		{Provider: "codex", Source: "codex-cli", CapturedAt: now,
			Windows: []SubscriptionWindow{{ID: "primary", Remaining: &newLeft}}},
	} {
		if saved, err := SaveCollectedSubscription(home, "", "codex", incoming, now, SubscriptionMaxAge); err != nil || !saved {
			t.Fatalf("observation not saved: %v", err)
		}
	}
	got, err := ReadSubscription(home, "", "codex", now)
	if err != nil || got == nil || got.Source != "codex-cli" || !got.CapturedAt.Equal(now) || got.State != "known" ||
		len(got.Windows) != 1 || got.Windows[0].Remaining == nil || *got.Windows[0].Remaining != newLeft ||
		got.Credits == nil || *got.Credits != balance || !got.CreditsAt.Equal(creditsAt) {
		t.Fatalf("expected CLI windows and unchanged credits: %+v %v", got, err)
	}
}

func TestCodexBarSubscriptionProviders(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ provider, source string }{
		{"codex", "codex-cli"}, {"codex", "oauth"}, {"claude", "oauth"},
		{"cursor", "web"}, {"grok", "grok-cli"}, {"grok", "grok-cli-proxy"},
		{"gemini", "oauth-api"}, {"kimi", "Kimi Code API key"}, {"kimi", "Kimi Code CLI"},
	} {
		t.Run(tc.provider+"/"+tc.source, func(t *testing.T) {
			payload := subscriptionPayload(now)
			payload["provider"], payload["source"] = tc.provider, tc.source
			b, _ := json.Marshal([]any{payload})
			s, err := ParseCodexBar(strings.NewReader(string(b)), tc.provider, now)
			if err != nil || s.State != "known" || len(s.Windows) != 3 || *s.Windows[0].Remaining != .75 || *s.Windows[1].Remaining != 0 || s.Windows[2].Remaining != nil {
				t.Fatalf("%+v: %v", s, err)
			}
			if s.Windows[0].Name != "5 hours" || s.Windows[1].Name != "Weekly" || s.Windows[2].Name != "Monthly" {
				t.Fatalf("labels lost: %+v", s.Windows)
			}
		})
	}
}

func TestCodexBar086SubscriptionWindowIdentity(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		provider, source, windows string
		want                      []string
	}{
		{"antigravity", "cli", `"primary":{"usedPercent":80,"windowMinutes":10080},"secondary":{"usedPercent":4,"windowMinutes":300},"extraRateWindows":[{"id":"antigravity-quota-summary-gemini-weekly","title":"Gemini Models Weekly Limit","usageKnown":true,"window":{"usedPercent":80,"windowMinutes":10080}},{"id":"antigravity-quota-summary-gemini-5h limit","title":"Gemini Models Five-Hour Limit","usageKnown":false,"window":{"usedPercent":0,"windowMinutes":300}}]`, []string{"primary:weekly", "secondary:5h", "antigravity-quota-summary-gemini-weekly:weekly", "antigravity-quota-summary-gemini-5h limit:5h"}},
		{"minimax", "api", `"primary":{"usedPercent":32,"windowMinutes":300},"secondary":{"usedPercent":65,"windowMinutes":10080}`, []string{"primary:5h", "secondary:weekly"}},
		{"cursor", "web", `"primary":{"usedPercent":63,"windowMinutes":44640},"extraRateWindows":[{"id":"grok-bot","window":{"usedPercent":34,"windowMinutes":10080}},{"title":"Monthly trial display only","window":{"usedPercent":77}},{"id":"invalid id","window":{"usedPercent":25,"windowMinutes":240}}]`, []string{"primary:monthly", "grok-bot:weekly", ":", ":"}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			raw := `[{"provider":"` + tc.provider + `","source":"` + tc.source + `","diagnostic":"not-retained","usage":{"updatedAt":"2026-12-10T04:00:00Z",` + tc.windows + `}}]`
			s, err := ParseCodexBar(strings.NewReader(raw), tc.provider, now)
			if err != nil || s.State != "known" {
				t.Fatalf("parse: %+v %v", s, err)
			}
			home := t.TempDir()
			if err := SaveSubscription(home, "", "fixture", s); err != nil {
				t.Fatal(err)
			}
			stored, err := ReadSubscription(home, "", "fixture", now)
			if err != nil || stored == nil || len(stored.Windows) != len(tc.want) {
				t.Fatalf("read: %+v %v", stored, err)
			}
			for i, w := range stored.Windows {
				meta, err := json.Marshal(w)
				if err != nil {
					t.Fatal(err)
				}
				var match struct{ ID, Period string }
				if err := json.Unmarshal(meta, &match); err != nil {
					t.Fatal(err)
				}
				if got := match.ID + ":" + match.Period; got != tc.want[i] {
					t.Errorf("window %d: got %q want %q", i, got, tc.want[i])
				}
			}
			if tc.provider == "antigravity" && stored.Windows[3].Remaining != nil {
				t.Fatal("unknown bucket gained usable quota")
			}
		})
	}
}

func TestCodexBar086UnverifiedSources(t *testing.T) {
	for _, pair := range [][2]string{{"antigravity", "offline"}, {"antigravity", "oauth"}, {"minimax", "web"}} {
		raw := `[{"provider":"` + pair[0] + `","source":"` + pair[1] + `","usage":{"updatedAt":"2026-12-10T04:00:00Z","primary":{"usedPercent":15}}}]`
		s, err := ParseCodexBar(strings.NewReader(raw), pair[0], time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC))
		if err != nil || s.State != "unsupported_source" || len(s.Windows) != 0 {
			t.Fatalf("%v: %+v %v", pair, s, err)
		}
	}
}

func TestCodexBarUnknownNeverBecomesZero(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
	}{
		{"missing-percent", func(p map[string]any) { delete(primary(p), "usedPercent") }},
		{"null-percent", func(p map[string]any) { primary(p)["usedPercent"] = nil }},
		{"negative-percent", func(p map[string]any) { primary(p)["usedPercent"] = -1 }},
		{"over-100-percent", func(p map[string]any) { primary(p)["usedPercent"] = 101 }},
		{"placeholder", func(p map[string]any) { primary(p)["isSyntheticPlaceholder"] = true }},
		{"expired-reset", func(p map[string]any) { primary(p)["resetsAt"] = now }},
		{"estimated", func(p map[string]any) { usage(p)["dataConfidence"] = "estimated" }},
		{"unknown-confidence", func(p map[string]any) { usage(p)["dataConfidence"] = "unknown" }},
		{"future-confidence", func(p map[string]any) { usage(p)["dataConfidence"] = "new-value" }},
		{"old", func(p map[string]any) { usage(p)["updatedAt"] = now.Add(-SubscriptionMaxAge - time.Second) }},
		{"future", func(p map[string]any) { usage(p)["updatedAt"] = now.Add(2 * time.Minute) }},
		{"no-time", func(p map[string]any) { delete(usage(p), "updatedAt") }},
		{"error-with-cached-usage", func(p map[string]any) { p["error"] = map[string]any{"message": "secret-sentinel"} }},
		{"unsupported-source", func(p map[string]any) { p["source"] = "openai-web" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := subscriptionPayload(now)
			tc.edit(p)
			b, _ := json.Marshal([]any{p})
			s, err := ParseCodexBar(strings.NewReader(string(b)), "codex", now)
			if err != nil {
				t.Fatal(err)
			}
			if len(s.Windows) > 0 && s.Windows[0].Remaining != nil {
				t.Fatalf("invalid usage became known: %+v", s)
			}
		})
	}
	for _, raw := range []string{"[]", "{}", "null", "[{},{}]", "[", strings.Repeat(" ", subscriptionMaxBytes+1)} {
		if _, err := ParseCodexBar(strings.NewReader(raw), "codex", now); err == nil {
			t.Fatal("accepted malformed/ambiguous input")
		}
	}
	for _, percent := range []string{"NaN", "Infinity", "1e1000", `"secret-sentinel"`} {
		raw := `[{"provider":"codex","source":"codex-cli","usage":{"primary":{"usedPercent":` + percent + `}}}]`
		if _, err := ParseCodexBar(strings.NewReader(raw), "codex", now); err == nil || strings.Contains(err.Error(), "secret-sentinel") {
			t.Fatal("accepted non-numeric usage or leaked its value")
		}
	}
	for _, pair := range [][2]string{{"claude", "admin-api"}, {"claude", "web"}, {"grok", "grok-web"}, {"gemini", "Gemini app"}, {"kimi", "Kimi web cookie"}} {
		if subscriptionSource(pair[0], pair[1]) {
			t.Fatalf("accepted unsupported subscription source %v", pair)
		}
	}
}

func TestSubscriptionPrivacyFreshnessAndGroups(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	p := subscriptionPayload(now)
	p["account"] = "secret-sentinel"
	p["diagnostic"] = "secret-sentinel"
	p["cacheAccountKey"] = "secret-sentinel"
	p["access_token"] = "secret-sentinel"
	usage(p)["identity"] = map[string]any{"email": "secret-sentinel"}
	p["credits"] = map[string]any{"remaining": 0, "updatedAt": now, "balanceReadSucceeded": true, "events": []any{"secret-sentinel"}}
	b, _ := json.Marshal([]any{p})
	s, err := ParseCodexBar(strings.NewReader(string(b)), "codex", now)
	if err != nil || s.Credits == nil || *s.Credits != 0 {
		t.Fatalf("zero credits lost: %+v %v", s, err)
	}
	home := t.TempDir()
	if err := SaveSubscription(home, "shared", "a", s); err != nil {
		t.Fatal(err)
	}
	path := subscriptionPath(home, "shared", "a")
	stored, _ := os.ReadFile(path)
	if strings.Contains(string(stored), "secret-sentinel") {
		t.Fatal("non-allowlisted fields retained")
	}
	info, _ := os.Stat(path)
	// Go on Windows reports 0666 or 0444 and does not carry Unix permission bits.
	// CreateTemp still opens the snapshot with 0600; that mode is visible here only off Windows.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatal("snapshot is not private")
	}
	shared, err := ReadSubscription(home, "shared", "b", now)
	if err != nil || shared == nil || *shared.Windows[0].Remaining != .75 {
		t.Fatal("subscription group was not shared")
	}
	for _, scope := range [][2]string{{"other", "a"}, {"", "a"}, {"", "b"}} {
		other, err := ReadSubscription(home, scope[0], scope[1], now)
		if err != nil || other != nil {
			t.Fatal("subscription crossed group/channel boundary")
		}
	}
	old, err := ReadSubscription(home, "shared", "b", now.Add(SubscriptionMaxAge+time.Second))
	if err != nil || old.State != "stale" || old.Windows[0].Remaining != nil || old.Credits != nil {
		t.Fatalf("stale snapshot remained known: %+v %v", old, err)
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), -.1, 1.1} {
		s.Windows[0].Remaining = &value
		if s.current(now).Windows[0].Remaining != nil {
			t.Fatal("invalid persisted ratio was accepted")
		}
	}
}

func TestCodexCreditsMustBeFreshAndConfirmed(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, tc := range []struct {
		at time.Time
		ok bool
	}{
		{now.Add(-SubscriptionMaxAge - time.Second), true},
		{now.Add(2 * time.Minute), true},
		{now, false},
	} {
		p := subscriptionPayload(now)
		p["credits"] = map[string]any{"remaining": 5, "updatedAt": tc.at, "balanceReadSucceeded": tc.ok}
		b, _ := json.Marshal([]any{p})
		s, err := ParseCodexBar(strings.NewReader(string(b)), "codex", now)
		if err != nil || s.Credits != nil {
			t.Fatal("unconfirmed or stale credits were accepted")
		}
	}
}

func TestSubscriptionWindowMinutes(t *testing.T) {
	now := time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC)
	p := subscriptionPayload(now)
	primary(p)["windowMinutes"] = 300
	usage(p)["secondary"].(map[string]any)["windowMinutes"] = 10080
	b, err := json.Marshal([]any{p})
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseCodexBar(strings.NewReader(string(b)), "codex", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Windows) != 3 || s.Windows[0].WindowMinutes != 300 || s.Windows[1].WindowMinutes != 10080 || s.Windows[2].WindowMinutes != 0 {
		t.Fatalf("window minutes: %+v", s.Windows)
	}
	if s.Windows[0].Name != "5 hours" || s.Windows[0].Remaining == nil || *s.Windows[0].Remaining != .75 {
		t.Fatalf("minutes replaced the parsed window: %+v", s.Windows[0])
	}

	home := t.TempDir()
	if err := SaveSubscription(home, "shared", "a", s); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(subscriptionPath(home, "shared", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), `"window_minutes":300`) || !strings.Contains(string(stored), `"window_minutes":10080`) {
		t.Fatalf("stored snapshot dropped window minutes: %s", stored)
	}
	got, err := ReadSubscription(home, "shared", "a", now)
	if err != nil || got == nil || got.Windows[0].WindowMinutes != 300 || got.Windows[1].WindowMinutes != 10080 || got.Windows[2].WindowMinutes != 0 {
		t.Fatalf("read back: %+v %v", got, err)
	}

	legacy := Subscription{
		Provider: "codex", Source: "codex-cli", CapturedAt: now, State: "known",
		Windows: []SubscriptionWindow{{Name: "5 hours", Remaining: ptr(0.5), ResetAt: now.Add(time.Hour)}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "window_minutes") {
		t.Fatalf("zero minutes were persisted: %s", raw)
	}
	legacyHome := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(subscriptionPath(legacyHome, "old", "a")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subscriptionPath(legacyHome, "old", "a"), append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := ReadSubscription(legacyHome, "old", "a", now)
	if err != nil || old == nil || old.State != "known" || old.Windows[0].WindowMinutes != 0 || old.Windows[0].Remaining == nil || *old.Windows[0].Remaining != 0.5 {
		t.Fatalf("old snapshot: %+v %v", old, err)
	}
}

func TestCodexCreditsDoNotValidateSubscriptionUsage(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, state := range []string{"unavailable", "stale"} {
		t.Run(state, func(t *testing.T) {
			p := subscriptionPayload(now)
			if state == "stale" {
				usage(p)["updatedAt"] = now.Add(-SubscriptionMaxAge - time.Second)
			} else {
				delete(p, "usage")
			}
			p["credits"] = map[string]any{"remaining": 0, "updatedAt": now, "balanceReadSucceeded": true}
			b, _ := json.Marshal([]any{p})
			s, err := ParseCodexBar(strings.NewReader(string(b)), "codex", now)
			if err != nil || s.State != state || s.Credits == nil || *s.Credits != 0 {
				t.Fatalf("credits must remain independent from subscription usage: %+v %v", s, err)
			}
		})
	}
}

func subscriptionPayload(now time.Time) map[string]any {
	return map[string]any{
		"provider": "codex", "source": "codex-cli",
		"rateWindowLabels": map[string]any{"primary": "5 hours", "secondary": "Weekly"},
		"usage": map[string]any{
			"updatedAt":        now,
			"primary":          map[string]any{"usedPercent": 25, "resetsAt": now.Add(time.Hour)},
			"secondary":        map[string]any{"usedPercent": 100},
			"extraRateWindows": []any{map[string]any{"title": "Monthly", "usageKnown": false, "window": map[string]any{"usedPercent": 100}}},
		},
	}
}

func usage(p map[string]any) map[string]any   { return p["usage"].(map[string]any) }
func primary(p map[string]any) map[string]any { return usage(p)["primary"].(map[string]any) }
