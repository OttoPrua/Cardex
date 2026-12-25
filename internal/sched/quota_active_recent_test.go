package sched

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
)

func TestQuotaViewActiveRecentHistoricalEquivalence(t *testing.T) {
	home, db, _ := newHome(t)
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", filepath.Join(home, "go-build"))
	ctx := t.Context()
	now := time.Date(2026, 12, 26, 12, 0, 0, 123456789, time.UTC)
	channels := []model.Channel{
		{ID: "expired"},
		{ID: "active"},
		{ID: "retry"},
		{ID: "near-active"},
		{ID: "recent-expired"},
	}
	events := []model.Event{
		{ID: "expired-old", Entity: "channel:expired", Type: "quota_block", TS: now.Add(-40 * 24 * time.Hour), Data: []byte(`{"channel":"expired","reset":"2026-11-16T12:00:00Z"}`)},
		{ID: "active-older", Entity: "channel:active", Type: "quota_block", TS: now.Add(-30 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"active","reset":%q}`, now.Add(3*time.Hour).Format(time.RFC3339Nano)))},
		{ID: "active-newer", Entity: "channel:active", Type: "quota_block", TS: now.Add(-20 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"active","reset":%q}`, now.Add(2*time.Hour).Format(time.RFC3339Nano)))},
		{ID: "retry-active", Entity: "channel:retry", Type: "quota_block", TS: now.Add(-25 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"retry","retry_after":%q,"source":"unknown_reset"}`, now.Add(15*time.Minute).Format(time.RFC3339Nano)))},
		{ID: "near-active", Entity: "channel:near-active", Type: "quota_block", TS: now.Add(-24 * 24 * time.Hour), Data: []byte(fmt.Sprintf(`{"channel":"near-active","reset":%q}`, now.Add(time.Nanosecond).Format(time.RFC3339Nano)))},
		{ID: "expired-recent", Entity: "channel:recent-expired", Type: "quota_block", TS: now.Add(-time.Hour), Data: []byte(`{"channel":"recent-expired","reset":"2026-12-26T11:00:00Z"}`)},
	}
	for i := range events {
		if err := db.AppendEvent(ctx, &events[i]); err != nil {
			t.Fatal(err)
		}
	}
	all, err := db.ListEventsByTypes(ctx, "quota_block")
	if err != nil {
		t.Fatal(err)
	}
	full, err := quota.BuildLedger(ctx, quota.BuildInput{
		Channels: channels,
		Blocks:   loop.QuotaBlockObservations(all),
		Now:      now,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	got, err := r.quotaView(ctx, db, channels)
	if err != nil {
		t.Fatal(err)
	}
	for _, channel := range channels {
		wantEstimate, err := full.Remaining(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		gotEstimate, err := got.Remaining(ctx, channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotEstimate, wantEstimate) {
			t.Errorf("%s estimate=%+v want full-history %+v", channel.ID, gotEstimate, wantEstimate)
		}
	}
}
