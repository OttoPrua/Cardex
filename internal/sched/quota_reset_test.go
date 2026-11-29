package sched

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCursorQuotaHoldNoDispatchUntilExactRenewal(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "acct", Health: model.HealthOK,
		Models: []string{"grok-4.7-high", "grok-4.6-high"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	h, ok := quota.ObserveCursorReset(ch, "grok-4.7-high", "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	if !ok {
		t.Fatal("fixture quota evidence")
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Type: quota.ResetHoldEvent, Data: raw, Entity: "channel:c", TS: now.Add(-48 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	starts := 0
	r.Launch = func(context.Context, string, string) (int, error) {
		starts++
		return 0, errors.New("launch must not run in this test")
	}
	q, err := r.quotaView(ctx, db, []model.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "fixture", Kind: model.KindDev, Tier: model.TierT2, Channel: ch.ID, Model: h.Model}
	rows := []model.Positioning{
		{Model: h.Model, Tiers: []model.Tier{model.TierT2}},
		{Model: ch.Models[1], Tiers: []model.Tier{model.TierT2}},
	}
	rt, _, _, _, err := r.chooseLaunchRoute(ctx, db, card, model.Objective{}, []model.Channel{ch}, rows, nil, q, "")
	if !errors.Is(err, route.ErrQuotaResetHold) || rt.Channel != "" {
		t.Fatalf("exact pin incorrectly scheduled or dropped: %v %v", rt, err)
	}
	attempt := model.Attempt{ID: "prepared", Card: card.ID, Route: model.Route{Channel: ch.ID, Model: h.Model}}
	if started, err := r.startAttempt(ctx, db, &attempt, false); err != nil || started || starts != 0 {
		t.Fatalf("prepared host started=%t called=%d err=%v", started, starts, err)
	}
	card.Channel, card.Model = "", ""
	rt, _, _, _, err = r.chooseLaunchRoute(ctx, db, card, model.Objective{}, []model.Channel{ch}, rows, nil, q, "")
	if err != nil || rt.Model != ch.Models[1] {
		t.Fatalf("unrelated included route blocked: %v %v", rt, err)
	}
	events, err := db.ListEventsByType(ctx, quota.ResetHoldEvent, quota.ResetRenewalEvent)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	capacity := .3
	s := quota.Subscription{Provider: "cursor", Source: "web", CapturedAt: now, State: "known",
		Windows: []quota.SubscriptionWindow{{Name: h.Model, Remaining: &capacity, ResetAt: now.AddDate(0, 1, 0)}}}
	recordedAt := now.Add(time.Minute)
	renewed := quota.CursorResetRenewals(ch, s, events, recordedAt)
	if len(renewed) != 1 {
		t.Fatalf("fixture exact renewal: %+v", renewed)
	}
	if err := db.AppendEvent(ctx, &renewed[0]); err != nil {
		t.Fatal(err)
	}
	card.Channel, card.Model = ch.ID, h.Model
	for _, rolledBack := range []time.Time{s.CapturedAt.Add(-time.Second), recordedAt.Add(-time.Second)} {
		now = rolledBack
		q, err = r.quotaView(ctx, db, []model.Channel{ch})
		if err != nil {
			t.Fatal(err)
		}
		rt, _, _, _, err = r.chooseLaunchRoute(ctx, db, card, model.Objective{}, []model.Channel{ch}, rows, nil, q, "")
		if !errors.Is(err, route.ErrQuotaResetHold) || rt.Channel != "" {
			t.Fatalf("routing applied future renewal after clock rollback: route=%+v err=%v", rt, err)
		}
		if started, err := r.startAttempt(ctx, db, &attempt, false); err != nil || started || starts != 0 {
			t.Fatalf("prepared launch replayed future renewal: started=%v err=%v starts=%d", started, err, starts)
		}
	}
	now = recordedAt
	q, err = r.quotaView(ctx, db, []model.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}
	rt, _, _, _, err = r.chooseLaunchRoute(ctx, db, card, model.Objective{}, []model.Channel{ch}, rows, nil, q, "")
	if err != nil || rt.Channel != ch.ID || rt.Model != h.Model || starts != 0 {
		t.Fatalf("renewed selection=%+v, starts=%d, err=%v", rt, starts, err)
	}
}

func TestCursorQuotaPreparedAccountChangePrecedesCurrentQuotaView(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "b", Health: model.HealthOK, Models: []string{"grok-4.7-high"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	old := ch
	old.SourceGroup = "a"
	r := New(home)
	starts := 0
	r.Launch = func(context.Context, string, string) (int, error) {
		starts++
		return 0, errors.New("fixture launcher should not be used")
	}
	a := &model.Attempt{ID: "prepared", Route: model.Route{Channel: ch.ID, Model: ch.Models[0]},
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerCursor, CursorQuotaAccount: quota.CursorAccountKey(old)}}}
	if started, err := r.startAttempt(ctx, db, a, false); err == nil || !strings.Contains(err.Error(), "account changed") || started || starts != 0 {
		t.Fatalf("stale preparation started against current account: started=%v starts=%d err=%v", started, starts, err)
	}
}

func TestCursorQuotaPrestartHoldFreesOnlyExactUnownedReservationSlot(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const affected, sibling = "grok-4.7-high", "grok-4.6-high"
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, SourceGroup: "account", Health: model.HealthOK, Models: []string{affected, sibling}}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	hold, _ := quota.ObserveCursorReset(ch, affected, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	raw, err := json.Marshal(hold)
	if err != nil {
		t.Fatal(err)
	}
	view := quota.ScopedView{RemainingView: quota.New(), Holds: quota.CursorResetHolds([]model.Event{{TS: now, Type: quota.ResetHoldEvent, Data: raw}}, now)}
	for _, tc := range []struct {
		id, name, expected string
		pid                int
		at                 time.Time
		admitted           bool
		want               bool
	}{
		{"held_and_unstarted", affected, quota.CursorAccountKey(ch), 0, now, false, false},
		{"held_but_host_owned", affected, quota.CursorAccountKey(ch), 7, now, false, true},
		{"unrelated_reservation", sibling, quota.CursorAccountKey(ch), 0, now, false, true},
		{"stale_other_account_reservation", affected, "group:previous", 0, now, false, false},
		{"stale_other_account_but_owned", affected, "group:previous", 7, now, false, true},
		{"stale_other_account_admission_record", affected, "group:previous", 0, now, true, true},
		{"expired_exact", affected, quota.CursorAccountKey(ch), 0, hold.Reset, false, true},
	} {
		a := model.Attempt{ID: tc.id, PID: tc.pid, StartedAt: now, Route: model.Route{Channel: ch.ID, Model: tc.name},
			RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerCursor, CursorQuotaAccount: tc.expected}}}
		if tc.admitted {
			old := ch
			old.SourceGroup = "previous"
			e, ok := quota.CursorLaunchEvent(a, old, now)
			if !ok {
				t.Fatal("invalid fixture admission record")
			}
			if inserted, err := db.AppendEventOnce(ctx, e); err != nil || !inserted {
				t.Fatalf("fixture admission recorded=%v err=%v", inserted, err)
			}
		}
		if got, err := quotaReservationOccupies(ctx, db, a, []model.Channel{ch}, view, tc.at); err != nil || got != tc.want {
			t.Errorf("%s: slot occupied=%v want=%v err=%v", tc.id, got, tc.want, err)
		}
	}
}

func TestCursorQuotaOrdinaryResumeWaitsForCommittedSiblingSlot(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const heldName, otherName = "grok-4.7-high", "grok-4.6-high"
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, Health: model.HealthOK, Concurrency: 1, Models: []string{heldName, otherName}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	heldCard := model.Card{ID: "held", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardReady}
	otherCard := model.Card{ID: "sibling", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	for _, card := range []*model.Card{&heldCard, &otherCard} {
		if err := db.CreateCard(ctx, card); err != nil {
			t.Fatal(err)
		}
	}
	a := model.Attempt{ID: "prepared", Card: heldCard.ID, Route: model.Route{Channel: ch.ID, Model: heldName}}
	b := model.Attempt{ID: "owner", Card: otherCard.ID, PID: 7, Route: model.Route{Channel: ch.ID, Model: otherName}}
	for _, attempt := range []*model.Attempt{&a, &b} {
		if err := db.CreateAttempt(ctx, attempt); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	e, ok := quota.CursorLaunchEvent(b, ch, now)
	if !ok {
		t.Fatal("fixture needs actual admitted owner")
	}
	if _, err := db.AppendEventOnce(ctx, e); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	initiated := 0
	r.Launch = func(context.Context, string, string) (int, error) { initiated++; return 0, errors.New("not expected") }
	// The quota has expired/no longer projects a hold. The in-memory map
	// can be stale/empty, but committed ownership must stop ordinary resume.
	if got, err := r.launchCard(ctx, db, heldCard, model.Objective{}, []model.Channel{ch}, nil, map[string]int{}, quota.New()); !errors.Is(err, quota.ErrCursorCapacityDeferred) || got != "" || initiated != 0 {
		t.Fatalf("ordinary resume ignored committed slot: channel=%q err=%v launched=%d", got, err, initiated)
	}
	if fresh, err := db.GetAttempt(ctx, a.ID); err != nil || fresh.PID != 0 || fresh.Exit != nil || fresh.Outcome != "" || !fresh.EndedAt.IsZero() {
		t.Fatalf("typed wait changed the unstarted attempt: %+v err=%v", fresh, err)
	}
}

func TestCursorQuotaClassifierDeferralDoesNotPersistFallbackTier(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ch := model.Channel{ID: classifierChannelID, Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{"grok-4.7-high"}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "unassigned", Kind: model.KindDev, Tier: model.TierNone, Status: model.CardReady}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	calls := 0
	r.Classify = func(context.Context, string, string) (string, error) {
		calls++
		return "", route.ErrQuotaResetHold
	}
	if got, tier, err := r.classifyBeforeRoute(ctx, db, card); !errors.Is(err, route.ErrQuotaResetHold) || tier != "" || got.Tier != card.Tier || calls != 1 {
		t.Fatalf("known classifier wait entered default/fallback routing: %+v tier=%q err=%v calls=%d", got, tier, err, calls)
	}
	if got, err := db.GetCard(ctx, card.ID); err != nil || got.Tier != card.Tier || got.ReworkCount != 0 || got.WaitQuestionID != "" {
		t.Fatalf("known classifier wait changed the card: %+v err=%v", got, err)
	}
	r.Classify = func(context.Context, string, string) (string, error) { return "", quota.ErrCursorCapacityDeferred }
	if got, tier, err := r.classifyBeforeRoute(ctx, db, card); !errors.Is(err, quota.ErrCursorCapacityDeferred) || tier != "" || got.Tier != card.Tier {
		t.Fatalf("known classifier capacity wait entered default routing: %+v tier=%q err=%v", got, tier, err)
	}
	// Synthetic later successful classification proves eligibility resumes
	// without having locked in the default or used a provider in the test.
	r.Classify = func(context.Context, string, string) (string, error) { return "TIER: T1\nREASON: fixture", nil }
	if got, tier, err := r.classifyBeforeRoute(ctx, db, card); err != nil || got.Tier != model.TierT1 || tier != model.TierT1 {
		t.Fatalf("valid pre-route classification after wait: %+v tier=%q err=%v", got, tier, err)
	}
}

func TestCursorQuotaRecoveredClassifierWaitRequiresApplicableScope(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		class            model.ErrorClass
		want             bool
	}{
		{"first_applicable_hit", "quota exhausted; reset at 2026-12-17T12:00:00Z", model.ErrorQuotaHit, true},
		{"unrelated_pool", "Other Models pool exhausted", model.ErrorQuotaHit, false},
		{"unscoped", "", model.ErrorQuotaHit, false},
		{"transport", "", model.ErrorTransport, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db, err := store.Open(filepath.Join(home, "cardex.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			card := model.Card{ID: "side", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardDone}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			const name = "grok-4.7-high"
			ch := model.Channel{ID: classifierChannelID, Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{name}}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			code := 1
			a := model.Attempt{ID: "classified", Card: card.ID, PID: 7, StartedAt: now.Add(-time.Minute), EndedAt: now, Exit: &code,
				ErrorClass: tc.class, Route: model.Route{Channel: ch.ID, Model: name}}
			if err := db.CreateAttempt(ctx, &a); err != nil {
				t.Fatal(err)
			}
			if err := db.AppendEvent(ctx, &model.Event{Entity: "attempt:" + a.ID, Type: model.EventClassifierAttempt, Data: []byte(`{}`)}); err != nil {
				t.Fatal(err)
			}
			e, ok := quota.CursorLaunchEvent(a, ch, a.StartedAt)
			if !ok {
				t.Fatal("missing fixture launch receipt")
			}
			if _, err := db.AppendEventOnce(ctx, e); err != nil {
				t.Fatal(err)
			}
			if e, ok := quota.CursorQuotaCompletionEvent(a, quota.CursorAccountKey(ch), tc.diagnostic); ok {
				if _, err := db.AppendEventOnce(ctx, e); err != nil {
					t.Fatal(err)
				}
			}
			r := New(home)
			r.Now = func() time.Time { return now.Add(time.Minute) }
			if held, err := r.recoverClassifierCursorHold(ctx, db, a); err != nil || held != tc.want {
				t.Fatalf("only a proven applicable first hit may enter typed wait: held=%v err=%v", held, err)
			}
		})
	}
}

func TestCursorQuotaDoesNotMakeManualOnlyAutomaticOrLowerReviewFloor(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	const included, manual, lower = "grok-4.7-high", "gemini-manual-only", "grok-4.6-high"
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{included, manual, lower}}
	h, _ := quota.ObserveCursorReset(ch, included, "Your usage limits will reset when your monthly cycle ends on 12/17/2026.")
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	holds := quota.CursorResetHolds([]model.Event{{TS: now, Type: quota.ResetHoldEvent, Data: raw}}, now)
	req := route.Request{
		Card:     model.Card{Kind: model.KindReview, Tier: model.TierT2},
		Channels: []model.Channel{ch}, Quota: quota.ScopedView{RemainingView: quota.New(), Holds: holds}, Now: now,
		Positioning: []model.Positioning{
			{Model: included, Tiers: []model.Tier{model.TierT2}},
			{Model: manual}, // T0/manual-only positioning has no automatic tier.
			{Model: lower, Tiers: []model.Tier{model.TierT3}},
		},
	}
	if rt, _, err := selectHeldReviewRoute(ctx, req); !errors.Is(err, route.ErrQuotaResetHold) || rt.Model != "" {
		t.Fatalf("held review broadened its eligibility: route=%+v err=%v", rt, err)
	}
	req.Card.Kind, req.Card.Channel, req.Card.Model = model.KindDev, ch.ID, manual
	if rt, _, err := route.Select(ctx, req); err != nil || rt.Channel != ch.ID || rt.Model != manual {
		t.Fatalf("unaffected explicitly pinned manual-only route disappeared: route=%+v err=%v", rt, err)
	}
}

func TestCursorQuotaOnlyNormalizedEvidenceOverridesExecutorExcerpt(t *testing.T) {
	ctx, _, db, _, obj := dispositionHome(t)
	card := devCard(obj, "excerpt-fixture")
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Dispose: func(context.Context, *model.Card, harvest.Result) error { return nil }}
	const executor = "executor diagnostic"
	const harvested = "harvest diagnostic"
	for i, tc := range []struct {
		id     string
		marker bool
		before string
		want   string
	}{
		{"ordinary", false, executor, executor},
		{"ordinary-empty", false, "", harvested},
		{"cursor-trusted", true, executor, harvested},
	} {
		attempt := model.Attempt{ID: tc.id, Card: card.ID, Index: i, ErrorExcerpt: tc.before}
		if err := db.CreateAttempt(ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		res := harvest.Result{Outcome: model.OutcomeQuotaHit, Excerpt: harvested, CursorQuotaEvidence: tc.marker}
		if err := r.deliver(ctx, db, &card, &attempt, res); err != nil {
			t.Fatal(err)
		}
		got, err := db.GetAttempt(ctx, attempt.ID)
		if err != nil || got.ErrorExcerpt != tc.want {
			t.Fatalf("%s stored excerpt=%q want=%q err=%v", tc.id, got.ErrorExcerpt, tc.want, err)
		}
	}
}

func TestCursorQuotaQualifiedResetNeverStartsAfterClaimedInstant(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const name = "grok-4.7-high"
	ch := model.Channel{ID: "cursor-synthetic", Runner: model.RunnerCursor, Models: []string{name}, Health: model.HealthOK}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	h, ok := quota.ObserveCursorReset(ch, name, "quota exhausted; quota will not reset at 2026-12-17T12:00:00Z")
	if !ok || !h.Unresolved {
		t.Fatal("fixture should preserve unverified hold")
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	if err := db.AppendEvent(ctx, &model.Event{Type: quota.ResetHoldEvent, TS: now.Add(-24 * time.Hour), Data: raw}); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Now = func() time.Time { return now }
	starts := 0
	r.Launch = func(context.Context, string, string) (int, error) {
		starts++
		return 0, errors.New("unexpected fixture start")
	}
	a := model.Attempt{ID: "prepared", Route: model.Route{Channel: ch.ID, Model: name}}
	if started, err := r.startAttempt(ctx, db, &a, false); started || err != nil || starts != 0 {
		t.Fatalf("qualified reset began a prepared attempt: started=%v err=%v calls=%d", started, err, starts)
	}
}
