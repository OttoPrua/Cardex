package sched

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestNativeMiniMaxHTTP(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	intervalEnd, weeklyEnd := now.Add(time.Hour), now.Add(24*time.Hour)
	valid := fmt.Sprintf(`{"base_resp":{"status_code":0},"data":{"points_balance":"999","model_remains":[
		{"model_name":"video","current_interval_total_count":10,"current_interval_usage_count":2},
		{"model_name":"general","current_interval_total_count":1000,"current_interval_usage_count":750,
		"start_time":%d,"end_time":%d,
		"current_weekly_remaining_percent":"50%%","weekly_end_time":%d}]}}`,
		intervalEnd.Add(-5*time.Hour).UnixMilli(), intervalEnd.UnixMilli(), weeklyEnd.Unix())
	for _, tc := range []struct {
		name       string
		code       int
		body, want string
		legacy     bool
	}{
		{"success", 200, valid, "known", false},
		{"legacy endpoint", 200, valid, "known", true},
		{"unauthorized", 401, "redacted-response-sentinel", "collector_unauthorized", false},
		{"in-band unauthorized", 200, `{"base_resp":{"status_code":1004}}`, "collector_unauthorized", false},
		{"rate limited", 429, "redacted-response-sentinel", "collector_rate_limited", false},
		{"invalid JSON", 200, "{", "invalid_snapshot", false},
		{"no valid windows", 200, `{"model_remains":[{"model_name":"general","current_interval_total_count":500}]}`, "invalid_snapshot", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "fake-minimax-test-key"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+key ||
					r.Header.Get("Accept") != "application/json" || r.Header.Get("Cookie") != "" {
					t.Error("unexpected MiniMax request method or headers")
				}
				switch r.URL.Path {
				case "/v1/token_plan/remains":
					if tc.legacy {
						w.WriteHeader(http.StatusNotFound)
						return
					}
				case "/v1/api/openplatform/coding_plan/remains":
					if !tc.legacy {
						t.Error("unexpected legacy request")
					}
				default:
					t.Error("unexpected MiniMax path")
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			got, status := fetchMiniMaxUsage(t.Context(), srv.URL, key, quota.SubscriptionMaxAge)
			if status != tc.want || (got != nil) != (tc.want == "known") {
				t.Fatalf("status = %s, want %s; snapshot returned = %v", status, tc.want, got != nil)
			}
			if got == nil {
				return
			}
			if got.Provider != "minimax" || got.Source != "api" || len(got.Windows) != 3 || got.CapturedAt.Before(now) {
				t.Fatalf("unexpected subscription metadata: %+v", got)
			}
			for i, want := range []struct {
				id, period string
				left       float64
				reset      time.Time
			}{
				{"primary", "5h", .75, intervalEnd},
				{"secondary", "weekly", .50, weeklyEnd},
				{"tertiary", "", .20, time.Time{}},
			} {
				w := got.Windows[i]
				if w.ID != want.id || w.Period != want.period || w.Remaining == nil ||
					*w.Remaining < want.left-1e-9 || *w.Remaining > want.left+1e-9 || !w.ResetAt.Equal(want.reset) {
					t.Fatalf("window %d: %+v", i, w)
				}
			}
			b, err := json.Marshal(got)
			if err != nil || strings.Contains(string(b), key) || strings.Contains(string(b), "points_balance") {
				t.Fatal("snapshot retained non-usage data")
			}
		})
	}
}

func TestNativeMiniMaxKeySources(t *testing.T) {
	const sentinel = "test-minimax-key"
	t.Setenv(miniMaxKeyEnv, sentinel)
	if key, status := miniMaxAPIKey(""); key != sentinel || status != "" {
		t.Fatalf("environment key not loaded: %s", status)
	}
	path := filepath.Join(t.TempDir(), "key")
	if key, status := miniMaxAPIKey(path); key != "" || status != "collector_missing" {
		t.Fatalf("missing explicit key file did not stay missing: %s", status)
	}
	if err := os.WriteFile(path, []byte("file-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if key, status := miniMaxAPIKey(path); key != "file-key" || status != "" {
		t.Fatalf("file key not loaded: %s", status)
	}
}

func TestNativeMiniMaxServiceWindows(t *testing.T) {
	now := time.Date(2026, 3, 25, 3, 0, 0, 0, time.UTC)
	raw := `{"data":{"services":[
		{"service_type":"Image","window_type":"Today","time_range":"2026/03/25 00:00 - 2026/03/26 00:00","usage":"5","limit":"50","percent":"10"},
		{"service_type":"Text Generation","window_type":"5 hours","time_range":"10:00-15:00(UTC+8)","usage":2,"limit":10}
	]}}`
	got, status := parseMiniMaxUsage(strings.NewReader(raw), now, quota.SubscriptionMaxAge)
	if status != "known" || got == nil || len(got.Windows) != 2 {
		t.Fatalf("services missing: %+v %s", got, status)
	}
	for i, want := range []struct {
		id, period string
		left       float64
		reset      time.Time
	}{
		{"primary", "5h", .8, now.Add(4 * time.Hour)},
		{"secondary", "daily", .9, now.Add(13 * time.Hour)},
	} {
		w := got.Windows[i]
		if w.ID != want.id || w.Period != want.period || w.Remaining == nil || *w.Remaining != want.left || !w.ResetAt.Equal(want.reset) {
			t.Fatalf("unexpected service window %d: %+v", i, w)
		}
	}
}

func TestNativeMiniMaxCountdownUsesMilliseconds(t *testing.T) {
	now := time.Date(2026, 3, 25, 3, 0, 0, 0, time.UTC)
	raw := `{"model_remains":[{"model_name":"general",
		"current_interval_remaining_percent":"20","remains_time":240000,
		"current_weekly_remaining_percent":"50","weekly_remains_time":567459830
	}]}`
	got, status := parseMiniMaxUsage(strings.NewReader(raw), now, quota.SubscriptionMaxAge)
	if status != "known" || got == nil || len(got.Windows) != 2 {
		t.Fatalf("unexpected countdown snapshot: %+v %s", got, status)
	}
	for i, ms := range []time.Duration{240000, 567459830} {
		if reset := got.Windows[i].ResetAt; !reset.Equal(now.Add(ms * time.Millisecond)) {
			t.Fatalf("window %d reset = %s, want %s", i, reset, now.Add(ms*time.Millisecond))
		}
	}
}

func TestNativeMiniMaxMissingKeyFallsBackToCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("portable shell fixture")
	}
	t.Setenv(miniMaxKeyEnv, "")
	home, db, _ := newHome(t)
	ch := model.Channel{ID: "minimax", Runner: model.RunnerClaude, Health: model.HealthOK}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := quota.SaveMappingConfirmation(home, ch, "minimax", now); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`[{"provider":"minimax","source":"api","usage":{"updatedAt":%q,"primary":{"usedPercent":20,"windowMinutes":300}}}]`, now.Format(time.RFC3339))
	command := []string{"sh", "-c", "printf '%s' \"$1\"", "collector", payload}
	for _, enabled := range []bool{false, true} {
		spec := map[string]any{"command": command}
		if enabled {
			spec["native"] = map[string]any{"minimax": map[string]bool{"enabled": true}}
		}
		config, err := json.Marshal(map[string]any{"scheduled_jobs": map[string]any{"usage_import": spec}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "config.json"), config, 0600); err != nil {
			t.Fatal(err)
		}
		want := ""
		if enabled {
			want = "collector_missing"
		}
		report, err := RunNativeSchedule(t.Context(), home, UsageImportJob)
		if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" || report.Results[0].FallbackReason != want {
			t.Fatalf("unexpected report with native enabled=%v: %+v %v", enabled, report, err)
		}
	}
}
