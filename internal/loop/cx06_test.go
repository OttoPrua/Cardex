package loop

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestPR4HistoricalQuotaBlockReplayScope(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour).Format(time.RFC3339Nano)
	events := []model.Event{
		{Entity: "channel:legacy", Type: "quota_block", TS: now, Data: []byte(`{"channel":"legacy","reset":"` + reset + `"}`)},
		{Entity: "channel:scoped", Type: "quota_block", TS: now, Data: []byte(`{"channel":"scoped","scope":"model:pool-a","reset":"` + reset + `"}`)},
	}
	observations := QuotaBlockObservations(events)
	ledger, err := quota.BuildLedger(t.Context(), quota.BuildInput{
		Channels: []model.Channel{{ID: "legacy"}, {ID: "scoped"}},
		Blocks:   observations,
		Now:      now,
	})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := ledger.Remaining(t.Context(), "legacy")
	if err != nil || !legacy.Blocked {
		t.Fatalf("historical unscoped block = %+v, %v", legacy, err)
	}
	scoped, err := ledger.Remaining(t.Context(), "scoped")
	if err != nil || scoped.Blocked {
		t.Fatalf("model-scoped event became a channel block = %+v, %v", scoped, err)
	}
	if len(observations) != 2 || observations[0].Scope != "" || observations[1].Scope != "model:pool-a" {
		t.Fatalf("replay scopes = %+v", observations)
	}
}

func TestPR4DevApplyScopesRelativeReset(t *testing.T) {
	for _, tc := range []struct {
		name      string
		models    []string
		wantScope string
	}{
		{name: "sub-pool stays out of channel ledger", models: []string{"pool-a", "pool-b"}},
		{name: "single-model channel", models: []string{"pool-a"}, wantScope: "*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFx(t, model.ModeManual)
			t.Setenv("GOCACHE", filepath.Join(f.home, "go-build"))
			ch := f.channel("shared", "family", tc.models...)
			card := f.card(model.Card{ID: "dev", Channel: ch.ID, Base: "main"})
			attempt := f.attempt(card, 0, model.OutcomeQuotaHit, ch.ID, "usage limit reached; Resets in 3h58m17s")
			attempt.Route.Model = tc.models[0]
			if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
				t.Fatal(err)
			}
			f.step()
			events := f.events("quota_block")
			if tc.wantScope == "" {
				if len(events) != 0 {
					t.Fatalf("sub-pool wrote channel events: %+v", events)
				}
				return
			}
			if len(events) != 1 {
				t.Fatalf("quota_block events = %+v", events)
			}
			var payload struct {
				Scope      string `json:"scope"`
				Reset      string `json:"reset"`
				ObservedAt string `json:"observed_at"`
			}
			if err := json.Unmarshal(events[0].Data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Scope != tc.wantScope {
				t.Fatalf("quota_block scope = %q, want %q", payload.Scope, tc.wantScope)
			}
			reset, err := time.Parse(time.RFC3339Nano, payload.Reset)
			if err != nil {
				t.Fatal(err)
			}
			want := attempt.EndedAt.Add(3*time.Hour + 58*time.Minute + 17*time.Second)
			if !reset.Equal(want) {
				t.Fatalf("reset = %v, want attempt end + duration = %v", reset, want)
			}
			observed, err := time.Parse(time.RFC3339Nano, payload.ObservedAt)
			if err != nil || !observed.Equal(attempt.EndedAt) {
				t.Fatalf("observed_at = %v, %v; want %v", observed, err, attempt.EndedAt)
			}
		})
	}
}
