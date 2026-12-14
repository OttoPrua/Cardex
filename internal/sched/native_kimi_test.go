package sched

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestNativeKimiHTTP(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	weekly, session, monthly := now.Add(24*time.Hour), now.Add(time.Hour), now.Add(20*24*time.Hour)
	const key = "synthetic-kimi-key"
	valid := fmt.Sprintf(`{"usage":{"limit":"100","used":75,"resetTime":%q},
		"limits":[{"window":{"duration":5,"timeUnit":"TIME_UNIT_HOUR"},
			"detail":{"limit":50,"remaining":"25","reset_at":%q}}],
		"usages":{"limit_7d":{"used_ratio":0.6,"reset_time":%q},
			"limit_month_total":{"used_ratio":0.35,"reset_time":%q},"limit_month_code":{"used_ratio":0.18}},
		"user":{"private":"%s"}}`, weekly.Format(time.RFC3339), session.Format(time.RFC3339), weekly.Format(time.RFC3339),
		monthly.Format(time.RFC3339), key)
	for _, tc := range []struct {
		name       string
		code       int
		body, want string
	}{
		{"success", 200, valid, "known"},
		{"unauthorized", 401, key, "collector_unauthorized"},
		{"rate_limited", 429, key, "collector_rate_limited"},
		{"invalid_JSON", 200, "{", "invalid_snapshot"},
		{"no_usable_window", 200, `{"usage":{"limit":100},"usages":{"limit_month_code":{"used_ratio":0.8}}}`, "invalid_snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/coding/v1/usages" ||
					r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Accept") != "application/json" ||
					r.Header.Get("Cookie") != "" {
					t.Error("unexpected Kimi usage request")
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			got, status := fetchKimiUsage(t.Context(), srv.URL, key, quota.SubscriptionMaxAge)
			if status != tc.want || (got != nil) != (tc.want == "known") {
				t.Fatalf("status = %s, want %s; snapshot returned = %v", status, tc.want, got != nil)
			}
			if got == nil {
				return
			}
			if got.Provider != "kimi" || got.Source != kimiAPISource || len(got.Windows) != 3 || got.CapturedAt.Before(now) {
				t.Fatal("unexpected Kimi subscription metadata")
			}
			for i, want := range []struct {
				id, period string
				left       float64
				reset      time.Time
			}{
				{"primary", "weekly", .25, weekly},
				{"secondary", "5h", .50, session},
				{"kimi-monthly", "monthly", .65, monthly},
			} {
				w := got.Windows[i]
				if w.ID != want.id || w.Period != want.period || w.Remaining == nil ||
					math.Abs(*w.Remaining-want.left) > 1e-9 || !w.ResetAt.Equal(want.reset) {
					t.Fatalf("window %d: %+v", i, w)
				}
			}
			encoded, err := json.Marshal(got)
			if err != nil || strings.Contains(string(encoded), key) || strings.Contains(string(encoded), "limit_month_code") {
				t.Fatal("snapshot retained credential or non-window data")
			}
		})
	}
}

func TestNativeKimiMappingAndMissingKeyFallback(t *testing.T) {
	t.Setenv(kimiKeyEnv, "")
	home, db, _ := newHome(t)
	ch := model.Channel{ID: "kimi", Runner: model.RunnerKimi, Health: model.HealthOK}
	if err := db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
	if loop.LoadConfig(home).ScheduledJobs.NativeKimi.Enabled {
		t.Fatal("native Kimi enabled by default")
	}
	now := time.Now().UTC()
	file := filepath.Join(home, "external.json")
	raw := fmt.Sprintf(`[{"provider":"kimi","source":"Kimi Code CLI","usage":{"updatedAt":%q,"primary":{"usedPercent":20,"windowMinutes":10080}}}]`,
		now.Format(time.RFC3339Nano))
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(home, "missing.key")
	config := fmt.Sprintf(`{"scheduled_jobs":{"usage_import":{"file":%q,"native":{"kimi":{"enabled":true,"region":"global","api_key_file":%q}}}}}`, file, keyFile)
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := loop.LoadConfig(home).ScheduledJobs
	if cfg.UsageImportInvalid || !cfg.NativeKimi.Enabled || cfg.NativeKimi.Region != "global" || cfg.NativeKimi.APIKeyFile != keyFile {
		t.Fatal("native Kimi config not loaded")
	}
	report, err := RunNativeSchedule(t.Context(), home, UsageImportJob)
	if err != nil || len(report.Results) != 0 {
		t.Fatalf("unconfirmed mapping was considered: %+v %v", report, err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, "kimi", now); err != nil {
		t.Fatal(err)
	}
	report, err = RunNativeSchedule(t.Context(), home, UsageImportJob)
	if err != nil || len(report.Results) != 1 || report.Results[0].Status != "known" ||
		report.Results[0].FallbackReason != "collector_missing" {
		t.Fatalf("unexpected Kimi fallback report: %+v %v", report, err)
	}
	snapshot, err := quota.ReadSubscriptionWithAge(home, "", ch.ID, now, quota.SubscriptionMaxAge)
	if err != nil || snapshot == nil || snapshot.Source != "Kimi Code CLI" {
		t.Fatalf("external fallback snapshot not saved: %v", err)
	}
}
