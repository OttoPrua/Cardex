package sched

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func openSecondStore(t *testing.T, home string) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedPR2ClassifyCard(t *testing.T) (string, *store.Store, model.Card, model.Objective) {
	t.Helper()
	home, db, repo := newHome(t)
	_, oid := seedRepo(t, db, repo, "true")
	seedRoutes(t, db)
	addClassifierChannel(t, db)
	card := model.Card{
		ID:        "c-pr2",
		Objective: oid,
		Kind:      model.KindDev,
		Title:     "pr2",
		Body:      "initial body",
		Status:    model.CardReady,
		Claims:    []model.Claim{{ID: "cl-1", Path: "file.go"}},
	}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(t.Context(), oid)
	if err != nil {
		t.Fatal(err)
	}
	return home, db, mustCard(t, db, card.ID), obj
}

func runClassifyWithBarrier(t *testing.T, mutate func(ctx context.Context, db2 *store.Store, cardID, objID string)) (*store.Store, model.Card, error) {
	t.Helper()
	home, db, card, obj := seedPR2ClassifyCard(t)
	db2 := openSecondStore(t, home)
	entered := make(chan struct{})
	release := make(chan struct{})
	r := New(home)
	r.Classify = func(context.Context, string, string) (string, error) {
		close(entered)
		<-release
		return `{"tier":"T2"}`, nil
	}
	var got model.Card
	var err error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		got, _, err = r.classifyBeforeRoute(t.Context(), db, card)
	}()
	<-entered
	mutate(t.Context(), db2, card.ID, obj.ID)
	close(release)
	wg.Wait()
	return db, got, err
}

func TestPR2ClassifyCancelWins(t *testing.T) {
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, cardID, _ string) {
		c := mustCard(t, db2, cardID)
		c.Status = model.CardCanceled
		if err := db2.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStrictAdmissionChanged) {
		t.Fatalf("expected errStrictAdmissionChanged, got %v", err)
	}
	got := mustCard(t, db, "c-pr2")
	if got.Status != model.CardCanceled || got.Tier != model.TierNone {
		t.Fatalf("cancel overwritten: %+v", got)
	}
}

func TestPR2ClassifyPauseWins(t *testing.T) {
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, cardID, _ string) {
		c := mustCard(t, db2, cardID)
		c.Status = model.CardPaused
		if err := db2.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStrictAdmissionChanged) {
		t.Fatalf("expected errStrictAdmissionChanged, got %v", err)
	}
	got := mustCard(t, db, "c-pr2")
	if got.Status != model.CardPaused || got.Tier != model.TierNone {
		t.Fatalf("pause overwritten: %+v", got)
	}
}

func TestPR2ClassifyManualTierWins(t *testing.T) {
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, cardID, _ string) {
		c := mustCard(t, db2, cardID)
		c.Tier = model.TierT3
		if err := db2.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStrictAdmissionChanged) {
		t.Fatalf("expected errStrictAdmissionChanged, got %v", err)
	}
	got := mustCard(t, db, "c-pr2")
	if got.Tier != model.TierT3 {
		t.Fatalf("manual tier overwritten: %+v", got)
	}
}

func TestPR2ClassifyDefinitionChanged(t *testing.T) {
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, cardID, _ string) {
		c := mustCard(t, db2, cardID)
		c.Body = "operator edited body"
		if err := db2.UpdateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStrictAdmissionChanged) {
		t.Fatalf("expected errStrictAdmissionChanged, got %v", err)
	}
	got := mustCard(t, db, "c-pr2")
	if got.Body != "operator edited body" || got.Tier != model.TierNone {
		t.Fatalf("body edit overwritten: %+v", got)
	}
}

func TestPR2ClassifyObjectiveStopped(t *testing.T) {
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, _, objID string) {
		obj, err := db2.GetObjective(ctx, objID)
		if err != nil {
			t.Fatal(err)
		}
		obj.Status = model.ObjectivePaused
		if err := db2.UpdateObjective(ctx, &obj); err != nil {
			t.Fatal(err)
		}
	})
	if !errors.Is(err, errStrictAdmissionChanged) {
		t.Fatalf("expected errStrictAdmissionChanged, got %v", err)
	}
	got := mustCard(t, db, "c-pr2")
	if got.Tier != model.TierNone {
		t.Fatalf("tier written after objective paused: %+v", got)
	}
}

func TestPR2ClassifyDoesNotHoldWriter(t *testing.T) {
	var wrote atomic.Bool
	db, _, err := runClassifyWithBarrier(t, func(ctx context.Context, db2 *store.Store, cardID, _ string) {
		// While classifier is still blocked on its barrier, a separate writer
		// must succeed immediately without hitting a SQLite writer lock.
		other := model.Card{ID: "c-other", Objective: mustCard(t, db2, cardID).Objective, Kind: model.KindDev, Status: model.CardReady}
		if err := db2.CreateCard(ctx, &other); err != nil {
			t.Fatalf("writer blocked during classify: %v", err)
		}
		wrote.Store(true)
	})
	if err != nil {
		t.Fatalf("classify failed unexpectedly: %v", err)
	}
	if !wrote.Load() {
		t.Fatal("independent write did not complete while classifier blocked")
	}
	got := mustCard(t, db, "c-pr2")
	if got.Tier != model.TierT2 {
		t.Fatalf("expected tier T2, got %+v", got)
	}
}

func TestPR2StrictDepsStillUsesDefaultTier(t *testing.T) {
	home, db, observed, _ := seedStrictAdmission(t)
	r := New(home)
	r.Classify = func(context.Context, string, string) (string, error) {
		t.Fatal("strict deps card reached external classifier")
		return "", nil
	}
	got, tier, err := r.classifyBeforeRoute(t.Context(), db, observed)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tier != model.DefaultTier(observed.Kind) || got.Tier != tier {
		t.Fatalf("expected default tier %s, got tier=%s card=%+v", model.DefaultTier(observed.Kind), tier, got)
	}
}

func TestPR2SyntheticBudgetWithoutTier(t *testing.T) {
	ctx := t.Context()
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	ch := model.Channel{
		ID:          "fake-budget",
		Runner:      model.RunnerFake,
		Health:      model.HealthOK,
		Concurrency: 1,
		Models:      []string{"fake-model"},
		Tier:        model.TierT2,
	}
	if err := db.CreateChannel(ctx, &ch); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfigureStrictAttemptBudget(ctx, objID, model.StrictAttemptBudget{AttemptTokens: 6, ObjectiveTokens: 8}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID:        "strict-synth",
		Objective: objID,
		Title:     "Synthetic",
		Kind:      model.KindDev,
		Status:    model.CardReady,
		Channel:   ch.ID,
		Model:     "fake-model",
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	r.Classify = func(context.Context, string, string) (string, error) {
		t.Fatal("strict budget card must not invoke side classifier")
		return "", nil
	}
	got, tier, err := r.classifyBeforeRoute(ctx, db, mustCard(t, db, card.ID))
	if err != nil {
		t.Fatalf("synthetic strict budget classifyBeforeRoute spun/failed: %v", err)
	}
	wantTier := model.DefaultTier(card.Kind)
	if tier != wantTier || got.Tier != wantTier {
		t.Fatalf("got tier=%s card.Tier=%s want %s", tier, got.Tier, wantTier)
	}
	stored := mustCard(t, db, card.ID)
	if stored.StrictDeps {
		t.Fatal("StrictDeps must remain false for synthetic strict budget card")
	}
	if stored.Tier != wantTier {
		t.Fatalf("stored tier=%s want %s", stored.Tier, wantTier)
	}
}

func TestPR2ReleaseBackoffCancelWins(t *testing.T) {
	home, db, repo := newHome(t)
	_, oid := seedRepo(t, db, repo, "true")
	reason := "backoff:" + time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	card := model.Card{ID: "c-bo-cancel", Objective: oid, Kind: model.KindDev, Status: model.CardCanceled, WaitReason: reason}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	if err := releaseDueBackoff(t.Context(), db, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_ = home
	got := mustCard(t, db, card.ID)
	if got.Status != model.CardCanceled {
		t.Fatalf("canceled card was released: %+v", got)
	}
}

func TestPR2ConcurrentBackoffReleasesOnce(t *testing.T) {
	home, db, repo := newHome(t)
	_, oid := seedRepo(t, db, repo, "true")
	db2 := openSecondStore(t, home)
	reason := "backoff:" + time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	card := model.Card{ID: "c-bo-race", Objective: oid, Kind: model.KindDev, Status: model.CardWaiting, WaitReason: reason}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	for _, s := range []*store.Store{db, db2} {
		wg.Add(1)
		go func(st *store.Store) {
			defer wg.Done()
			<-start
			changed, err := st.ReleaseCardBackoff(t.Context(), card.ID, reason)
			if err != nil {
				t.Errorf("ReleaseCardBackoff error: %v", err)
				return
			}
			if changed {
				wins.Add(1)
			}
		}(s)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winning release, got %d", wins.Load())
	}
}
