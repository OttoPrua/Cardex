package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCursorQuotaHostLaunchKeepsImmutableAccountAcrossReconfiguration(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	card := model.Card{ID: "card", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	const modelName = "grok-4.7-high"
	old := model.Channel{ID: "cursor-fixture", Runner: model.RunnerCursor, SourceGroup: "group-a", Health: model.HealthOK, Models: []string{modelName}}
	if err := db.CreateChannel(ctx, &old); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "admitted", Card: card.ID, PID: os.Getpid(),
		Route:       model.Route{Channel: old.ID, Model: modelName},
		RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{Runner: model.RunnerCursor, CursorQuotaAccount: quota.CursorAccountKey(old)}}}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	if err := recordCursorLaunch(ctx, db, a, old, now); err != nil {
		t.Fatal(err)
	}
	if err := recordCursorLaunch(ctx, db, a, old, now.Add(time.Second)); !errors.Is(err, errCursorAdmissionLost) {
		t.Fatalf("attempt was admitted twice: %v", err)
	}
	// Only the DB selection changes, not the configured account captured by
	// that attempt. This fixture never runs an executor.
	current := old
	current.SourceGroup = "group-b"
	if err := db.UpdateChannel(ctx, &current); err != nil {
		t.Fatal(err)
	}
	if account, err := quota.CursorLaunchAccount(ctx, db, a); err != nil || account != quota.CursorAccountKey(old) {
		t.Fatalf("execution evidence was re-attributed to current account: %q %v", account, err)
	}
	a.ID, a.Index = "stale-reservation", 1
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	for _, observed := range []model.Channel{old, current} {
		if err := recordCursorLaunch(ctx, db, a, observed, now.Add(time.Minute)); !errors.Is(err, errCursorAccountChanged) {
			t.Fatalf("stale reservation allowed host admission: %v", err)
		}
	}
	if account, err := quota.CursorLaunchAccount(ctx, db, a); err != nil || account != "" {
		t.Fatalf("unstarted attempt produced quota attribution: %q %v", account, err)
	}
}

func TestCursorQuotaHostAdmissionDefersAfterJustCommittedHold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		classifier bool
	}{{"ordinary", false}, {"classifier", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "cardex.db")
			db, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			card := model.Card{ID: "card", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
			if tc.classifier {
				card.Status = model.CardDone
			}
			if err := db.CreateCard(ctx, &card); err != nil {
				t.Fatal(err)
			}
			const name = "grok-4.7-high"
			ch := model.Channel{ID: "cursor-fixture", Runner: model.RunnerCursor, SourceGroup: "group-a", Health: model.HealthOK, Models: []string{name}}
			if err := db.CreateChannel(ctx, &ch); err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
			a := model.Attempt{ID: "prepared", Card: card.ID, PID: os.Getpid(), StartedAt: now,
				Route: model.Route{Channel: ch.ID, Model: name}, RouteReason: model.RouteReason{Dispatch: &model.RouteDispatch{
					Runner: model.RunnerCursor, CursorQuotaAccount: quota.CursorAccountKey(ch),
				}}}
			if err := db.CreateAttempt(ctx, &a); err != nil {
				t.Fatal(err)
			}
			if tc.classifier {
				e := model.Event{Entity: "attempt:" + a.ID, Type: model.EventClassifierAttempt, Data: []byte(`{}`)}
				if err := db.AppendEvent(ctx, &e); err != nil {
					t.Fatal(err)
				}
			}
			// A separate writer commits after reservation and before host admission;
			// this fixture never starts a process, provider, or credential flow.
			independent, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer independent.Close()
			hold, _ := quota.ObserveCursorReset(ch, name, "quota exhausted; reset at 2026-12-17T12:00:00Z")
			raw, err := json.Marshal(hold)
			if err != nil {
				t.Fatal(err)
			}
			if err := independent.WithWriteTx(ctx, func(tx context.Context) error {
				return independent.AppendEvent(tx, &model.Event{Entity: "channel:" + ch.ID, TS: now.Add(time.Minute), Type: quota.ResetHoldEvent, Data: raw})
			}); err != nil {
				t.Fatal(err)
			}
			if err := recordCursorLaunch(ctx, db, a, ch, now.Add(2*time.Minute)); !errors.Is(err, ErrCursorQuotaDeferred) {
				t.Fatalf("ordinary result or allowance despite committed hold: %v", err)
			}
			stored, err := db.GetAttempt(ctx, a.ID)
			if err != nil || stored.PID != 0 || !stored.StartedAt.IsZero() || stored.EndedAt.IsZero() == tc.classifier ||
				stored.Outcome != "" || stored.Exit != nil || stored.ErrorClass != "" || stored.Usage.Tokens != 0 {
				t.Fatalf("deferral fabricated a run, failure or usage: %+v err=%v", stored, err)
			}
			if account, err := quota.CursorLaunchAccount(ctx, db, a); err != nil || account != "" {
				t.Fatalf("deferral left false launch attribution: %q err=%v", account, err)
			}
			if deferred, err := quota.CursorQuotaDeferred(ctx, db, a.ID); err != nil || !deferred {
				t.Fatalf("deferral is not durable: %v err=%v", deferred, err)
			}
			got, err := db.GetCard(ctx, card.ID)
			if err != nil || got.Tier != card.Tier {
				t.Fatalf("deferral rewrote card tier: %+v err=%v", got, err)
			}
			if tc.classifier {
				if got.Status != model.CardDone {
					t.Fatalf("classifier side card became ready: %+v", got)
				}
				return
			}
			if got.Status != model.CardReady || got.WaitReason != hold.WaitText() {
				t.Fatalf("ordinary deferral is not an honest reusable wait: %+v", got)
			}
			stored.PID, stored.StartedAt = os.Getpid(), hold.Reset
			if err := db.UpdateAttempt(ctx, &stored); err != nil {
				t.Fatal(err)
			}
			if err := recordCursorLaunch(ctx, db, stored, ch, hold.Reset); err != nil {
				t.Fatalf("same attempt did not resume after trusted exact expiry: %v", err)
			}
			if account, err := quota.CursorLaunchAccount(ctx, db, stored); err != nil || account != quota.CursorAccountKey(ch) {
				t.Fatalf("resumed attempt lacks actual admission receipt: %q err=%v", account, err)
			}
		})
	}
}

func TestCursorQuotaResumeReacquiresCommittedCapacityAfterSiblingFinishes(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const affected, sibling = "grok-4.7-high", "grok-4.6-high"
	ch := model.Channel{ID: "c", Runner: model.RunnerCursor, Health: model.HealthOK, Concurrency: 1, Models: []string{affected, sibling}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	hold, _ := quota.ObserveCursorReset(ch, affected, "quota exhausted; reset at 2026-12-17T12:00:00Z")
	raw, err := json.Marshal(hold)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "channel:" + ch.ID, TS: now, Type: quota.ResetHoldEvent, Data: raw}); err != nil {
		t.Fatal(err)
	}
	prepared := func(id, name string) model.Attempt {
		t.Helper()
		card := model.Card{ID: id, Kind: model.KindDev, Tier: model.TierT2, Status: model.CardRunning}
		if err := db.CreateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		a := model.Attempt{ID: "attempt-" + id, Card: card.ID, PID: os.Getpid(), StartedAt: now,
			Route: model.Route{Channel: ch.ID, Model: name}, RouteReason: model.RouteReason{
				Dispatch: &model.RouteDispatch{Runner: model.RunnerCursor, CursorQuotaAccount: quota.CursorAccountKey(ch)},
			}}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := prepared("held", affected)
	if err := recordCursorLaunch(ctx, db, a, ch, now); !errors.Is(err, ErrCursorQuotaDeferred) {
		t.Fatalf("fixture did not loan held capacity: %v", err)
	}
	b := prepared("sibling", sibling)
	if err := recordCursorLaunch(ctx, db, b, ch, now); err != nil {
		t.Fatalf("unrelated sibling could not borrow capacity: %v", err)
	}
	reclaim := func(at time.Time) model.Attempt {
		t.Helper()
		fresh, err := db.GetAttempt(ctx, a.ID)
		if err != nil || fresh.PID != 0 || fresh.Exit != nil || !fresh.EndedAt.IsZero() || fresh.Outcome != "" || fresh.Usage.Tokens != 0 {
			t.Fatalf("deferral consumed the prepared attempt: %+v err=%v", fresh, err)
		}
		card, err := db.GetCard(ctx, a.Card)
		if err != nil || card.Status != model.CardReady {
			t.Fatalf("held card no longer safely resumable: %+v err=%v", card, err)
		}
		card.Status = model.CardRunning
		if err := db.UpdateCard(ctx, &card); err != nil {
			t.Fatal(err)
		}
		fresh.PID, fresh.StartedAt = os.Getpid(), at
		if err := db.UpdateAttempt(ctx, &fresh); err != nil {
			t.Fatal(err)
		}
		return fresh
	}
	expiry := hold.Reset
	staleCap := ch
	staleCap.Concurrency = 2 // the writer must use committed cap=1
	if err := recordCursorLaunch(ctx, db, reclaim(expiry), staleCap, expiry); !errors.Is(err, quota.ErrCursorCapacityDeferred) {
		t.Fatalf("expired quota admitted above committed capacity: %v", err)
	}
	if account, err := quota.CursorLaunchAccount(ctx, db, a); err != nil || account != "" {
		t.Fatalf("capacity wait forged a receipt: %q %v", account, err)
	}
	code := 0
	b.Exit, b.EndedAt = &code, expiry.Add(time.Minute)
	if err := db.UpdateAttempt(ctx, &b); err != nil {
		t.Fatal(err)
	}
	peer := prepared("still-provisional", sibling) // positive PID but no admission
	if err := recordCursorLaunch(ctx, db, reclaim(b.EndedAt), ch, b.EndedAt); err != nil {
		t.Fatalf("resumed slot could not compete after actual sibling finished: %v", err)
	}
	if err := recordCursorLaunch(ctx, db, peer, ch, b.EndedAt); !errors.Is(err, quota.ErrCursorCapacityDeferred) {
		t.Fatalf("new admission raced past the resumed owner: %v", err)
	}
}

func TestCursorQuotaOrdinaryAndClassifierCompletionsPersistQueueAtomically(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	card := model.Card{ID: "side", Kind: model.KindDev, Tier: model.TierT2, Status: model.CardDone}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	const name = "grok-4.7-high"
	const ordinaryModel = "grok-4.6-high"
	ch := model.Channel{ID: "classifier", Runner: model.RunnerCursor, Health: model.HealthOK, Models: []string{name, ordinaryModel}}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	code := 1
	for i, tc := range []struct {
		id                 string
		classifier, launch bool
		class              model.ErrorClass
		want               int
	}{
		{"completed", true, true, model.ErrorQuotaHit, 1},
		{"unadmitted", true, false, model.ErrorQuotaHit, 1},
		{"nonquota", true, true, model.ErrorTransport, 1},
		{"ordinary", false, true, model.ErrorQuotaHit, 2},
	} {
		a := model.Attempt{ID: tc.id, Card: card.ID, Index: i, PID: os.Getpid(), StartedAt: now,
			Route: model.Route{Channel: ch.ID, Model: name}}
		if tc.id == "ordinary" {
			a.Route.Model = ordinaryModel
		}
		if err := db.CreateAttempt(ctx, &a); err != nil {
			t.Fatal(err)
		}
		if tc.classifier {
			e := model.Event{Entity: "attempt:" + a.ID, Type: model.EventClassifierAttempt, Data: []byte(`{}`)}
			if err := db.AppendEvent(ctx, &e); err != nil {
				t.Fatal(err)
			}
		}
		if tc.launch {
			e, ok := quota.CursorLaunchEvent(a, ch, now)
			if !ok {
				t.Fatal("fixture needs simulated admission")
			}
			if inserted, err := db.AppendEventOnce(ctx, e); err != nil || !inserted {
				t.Fatalf("fixture admission inserted=%v err=%v", inserted, err)
			}
		}
		a.Exit, a.EndedAt, a.ErrorClass = &code, now.Add(time.Minute), tc.class
		const diagnostic = "quota exhausted; reset at 2026-12-17T12:00:00Z"
		if tc.id == "completed" {
			revert := errors.New("synthetic failure before commit")
			err := db.WithWriteTx(ctx, func(tx context.Context) error {
				if err := persistCursorQuotaFinish(tx, db, &a, diagnostic); err != nil {
					return err
				}
				return revert
			})
			if !errors.Is(err, revert) {
				t.Fatal(err)
			}
			items, err := quota.CursorQuotaCompletionQueue(ctx, db)
			got, getErr := db.GetAttempt(ctx, a.ID)
			if err != nil || getErr != nil || len(items) != 0 || got.Exit != nil || !got.EndedAt.IsZero() {
				t.Fatalf("completed row or work escaped rolled back writer: %+v items=%d err=%v %v", got, len(items), err, getErr)
			}
		}
		if err := persistCursorQuotaFinish(ctx, db, &a, diagnostic); err != nil {
			t.Fatal(err)
		}
		if items, err := quota.CursorQuotaCompletionQueue(ctx, db); err != nil || len(items) != tc.want {
			t.Fatalf("unexpected work after %s: %d err=%v", tc.id, len(items), err)
		}
	}
	// Before the loop harvests or drains the ordinary completion, the final
	// host writer must not admit its affected model. The other classifier
	// hold above is a different model and cannot make this test pass.
	next := model.Attempt{ID: "next-host", Card: card.ID, Index: 4, PID: os.Getpid(), StartedAt: now.Add(2 * time.Minute),
		Route: model.Route{Channel: ch.ID, Model: ordinaryModel}}
	if err := db.CreateAttempt(ctx, &next); err != nil {
		t.Fatal(err)
	}
	if err := recordCursorLaunch(ctx, db, next, ch, next.StartedAt); !errors.Is(err, ErrCursorQuotaDeferred) {
		t.Fatalf("unharvested ordinary completion failed to block next host: %v", err)
	}
}
