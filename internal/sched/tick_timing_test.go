package sched

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestTickTimingWindow(t *testing.T) {
	var h tickHistory
	if got := h.summary(); got != "" {
		t.Fatalf("empty window: %q", got)
	}
	for i := 1; i <= 256; i++ {
		h.add(tickTiming{tickTotal: time.Duration(i) * time.Millisecond, tickHarvest: time.Duration(256-i) * time.Millisecond})
		if i == 1 && !strings.HasPrefix(h.summary(), " total_p50_ms=1 total_p95_ms=1 ") {
			t.Fatal(h.summary())
		}
	}
	// The last 128 totals are 129..256. Harvest runs in reverse, 127..0.
	if h.count != 128 || !strings.HasPrefix(h.summary(), " total_p50_ms=192 total_p95_ms=250 harvest_p50_ms=63 harvest_p95_ms=121 ") {
		t.Fatalf("count=%d summary=%q", h.count, h.summary())
	}
}

func TestTickTimingCoarseClock(t *testing.T) {
	r := idleTickRunner(t, 0)
	start := time.Now()
	now, setNow := serveTestClock(t, r.Home, start)
	completed := 0
	r.Engine = func(context.Context, string) error {
		// Only one of ten completed ticks crosses a clock boundary.
		if completed == 0 {
			setNow(now().Add(15 * time.Millisecond))
		}
		return nil
	}
	var out strings.Builder
	err := serveTicks(WithLog(t.Context(), &out), r, now, func(context.Context) bool {
		completed++
		if completed == 9 {
			setNow(start.Add(serveHeartbeat))
		}
		return completed < 10
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), " heartbeat tick=10 total_p50_ms=0 total_p95_ms=15 harvest_p50_ms=0 harvest_p95_ms=0 design_p50_ms=0 design_p95_ms=15 ") {
		t.Fatalf("coarse clock heartbeat: %q", out.String())
	}
}

func TestTickTimingServeLogs(t *testing.T) {
	r := idleTickRunner(t, 0)
	now, setNow := serveTestClock(t, r.Home, time.Now())
	round := 0
	r.Engine = func(context.Context, string) error {
		round++
		if round == 1 {
			setNow(now().Add(5 * time.Second))
		} else {
			setNow(now().Add(4999 * time.Millisecond))
		}
		return nil
	}
	var out strings.Builder
	err := serveTicks(WithLog(t.Context(), &out), r, now, func(context.Context) bool {
		setNow(now().Add(time.Minute))
		return round < 2
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := readServeLog(r.Home)
	if err != nil {
		t.Fatal(err)
	}
	for _, log := range []string{out.String(), string(raw)} {
		if strings.Count(log, " slow_tick ") != 1 || !strings.Contains(log, " slow_tick tick=1 total_ms=5000 harvest_ms=0 design_ms=5000 dispatch_ms=0 merge_ms=0 notify_ms=0\n") {
			t.Fatalf("slow tick breakdown: %q", log)
		}
		if strings.Count(log, " heartbeat ") != 2 || !strings.Contains(log, " heartbeat tick=0\n") ||
			!strings.Contains(log, " heartbeat tick=2 total_p50_ms=4999 total_p95_ms=5000 harvest_p50_ms=0 harvest_p95_ms=0 design_p50_ms=4999 design_p95_ms=5000 dispatch_p50_ms=0 dispatch_p95_ms=0 merge_p50_ms=0 merge_p95_ms=0 notify_p50_ms=0 notify_p95_ms=0\n") {
			t.Fatalf("heartbeat: %q", log)
		}
	}
}

func idleTickRunner(t testing.TB, history int) *Runner {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"schedules":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.WithTx(t.Context(), func(ctx context.Context) error {
		obj := model.Objective{ID: "active", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}
		if err := db.CreateObjective(ctx, &obj); err != nil {
			return err
		}
		statuses := []model.ObjectiveStatus{model.ObjectivePaused, model.ObjectiveDone, model.ObjectiveCanceled}
		body := strings.Repeat("history ", 1024)
		for i := 0; i < history; i++ {
			obj.ID, obj.Status = fmt.Sprintf("old-%04d", i), statuses[i%len(statuses)]
			if err := db.CreateObjective(ctx, &obj); err != nil {
				return err
			}
			card := model.Card{ID: "c-" + obj.ID, Objective: obj.ID, Kind: model.KindDev, Status: model.CardDone, Body: body}
			if obj.Status == model.ObjectivePaused {
				card.Status = model.CardReady
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.bindStore(db)
	r.Engine = func(_ context.Context, id string) error {
		if id != "active" {
			t.Fatalf("advanced inactive objective %s", id)
		}
		return nil
	}
	return r
}

func TestStepIdleHistoryBounded(t *testing.T) {
	// Measure the whole bound-store path, including backoff and schedule checks.
	// A full card/objective scan allocates per row even with a single SQL call.
	measure := func(history int) float64 {
		r := idleTickRunner(t, history)
		calls := 0
		r.Engine = func(_ context.Context, id string) error {
			if id != "active" {
				t.Fatalf("unexpected objective %s", id)
			}
			calls++
			return nil
		}
		allocs := testing.AllocsPerRun(3, func() {
			if err := r.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
		if calls != 4 { // one warmup and three measured ticks
			t.Fatalf("active objective advanced %d times", calls)
		}
		return allocs
	}
	base, history := measure(0), measure(500)
	if history > 2*base {
		t.Fatalf("idle tick allocations grew from %.0f to %.0f for 500 inactive objectives", base, history)
	}
}

func TestStepDispatchKeepsStoppedObjectiveObligations(t *testing.T) {
	ctx := t.Context()
	r := idleTickRunner(t, 1)
	db := r.boundDB
	for _, c := range []model.Card{
		{ID: "occupant", Status: model.CardRunning},
		{ID: "harvest", Status: model.CardHarvesting},
		{ID: "prepared", Status: model.CardPaused, StrictDeps: true},
		{ID: "retry", Status: model.CardWaiting, WaitReason: "backoff:2000-01-01T00:00:00Z"},
	} {
		c.Objective, c.Kind = "old-0000", model.KindDev
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a", Card: "prepared"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.dispatch(ctx, db); err != nil {
		t.Fatal(err)
	}
	cards, err := db.ListDispatchCards(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cards) != 3 || cards[0].ID != "harvest" || cards[1].ID != "occupant" || cards[2].ID != "prepared" || !cards[2].StrictDeps {
		t.Fatalf("dispatch set: %+v", cards)
	}
	if retry, err := db.GetCard(ctx, "retry"); err != nil || retry.Status != model.CardReady {
		t.Fatalf("expired backoff: %s, %v", retry.Status, err)
	}
	if demand, err := db.ReadyChannels(ctx); err != nil || !demand[""] {
		t.Fatalf("stopped ready demand: %v, %v", demand, err)
	}
}

func BenchmarkIdleTickHistory(b *testing.B) {
	r := idleTickRunner(b, 500)
	b.ReportAllocs()
	for b.Loop() {
		if err := r.Tick(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}
