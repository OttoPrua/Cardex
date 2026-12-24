package board

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR8HandlerWithStoreTwoHomesIsolation(t *testing.T) {
	envHome := t.TempDir()
	homeA := t.TempDir()
	homeB := t.TempDir()
	t.Setenv("CARDEX_HOME", envHome)

	dbA, err := store.Open(filepath.Join(homeA, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbA.Close() })
	dbB, err := store.Open(filepath.Join(homeB, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dbB.Close() })

	ctx := context.Background()
	for _, item := range []struct {
		db   *store.Store
		id   string
		name string
	}{
		{dbA, "c-home-a", "OnlyInA"},
		{dbB, "c-home-b", "OnlyInB"},
	} {
		if err := item.db.CreateProject(ctx, &model.Project{ID: "p-" + item.id, RepoPath: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		if err := item.db.CreateObjective(ctx, &model.Objective{ID: "o-" + item.id, Project: "p-" + item.id, Title: item.name, Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
			t.Fatal(err)
		}
		if err := item.db.CreateCard(ctx, &model.Card{ID: item.id, Objective: "o-" + item.id, Kind: model.KindDev, Title: item.name, Status: model.CardReady, Tier: model.TierT2}); err != nil {
			t.Fatal(err)
		}
	}

	hA := HandlerWithStore(homeA, dbA)
	hB := HandlerWithStore(homeB, dbB)

	var wg sync.WaitGroup
	errs := make(chan string, 40)
	for i := 0; i < 10; i++ {
		wg.Add(4)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			hA.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cards/c-home-a", nil))
			if rec.Code != http.StatusOK {
				errs <- "A missing own card"
				return
			}
			var c struct{ Title string }
			if json.Unmarshal(rec.Body.Bytes(), &c) != nil || c.Title != "OnlyInA" {
				errs <- "A wrong card title"
			}
		}()
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			hA.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cards/c-home-b", nil))
			if rec.Code != http.StatusNotFound {
				errs <- "A leaked B card"
			}
		}()
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			hB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cards/c-home-b", nil))
			if rec.Code != http.StatusOK {
				errs <- "B missing own card"
				return
			}
			var c struct{ Title string }
			if json.Unmarshal(rec.Body.Bytes(), &c) != nil || c.Title != "OnlyInB" {
				errs <- "B wrong card title"
			}
		}()
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			hB.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/cards/c-home-a", nil))
			if rec.Code != http.StatusNotFound {
				errs <- "B leaked A card"
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}
