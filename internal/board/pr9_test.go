package board

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR9BoardReadTailAndNosniff(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "C1", Status: model.CardRunning}); err != nil {
		t.Fatal(err)
	}
	attemptID := "a_tail_1"
	dir := filepath.Join(home, "attempts", attemptID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("X"), logTailBytes+2048)
	copy(data[len(data)-4:], []byte("TAIL"))
	if err := os.WriteFile(filepath.Join(dir, "output.log"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: attemptID, Card: "c1", Index: 1}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/attempts/"+attemptID+"/output.log", nil)
	rec := httptest.NewRecorder()
	HandlerWithStore(home, db).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if rec.Body.Len() != logTailBytes {
		t.Fatalf("len(body) = %d, want %d", rec.Body.Len(), logTailBytes)
	}
	if !strings.HasSuffix(rec.Body.String(), "TAIL") {
		t.Fatalf("tail did not preserve end of log")
	}
}

func TestPR9BoardInternalErrorSanitized(t *testing.T) {
	secretPath := string(os.PathSeparator) + "Users" + string(os.PathSeparator) + "secret"
	sensitive := errors.New("sqlite error: open " + secretPath + "/home/cardex.db: permission denied")

	recAPI := httptest.NewRecorder()
	internalError(recAPI, httptest.NewRequest(http.MethodGet, "/api/current", nil), "current_load", sensitive)
	if recAPI.Code != http.StatusInternalServerError {
		t.Fatalf("API status = %d", recAPI.Code)
	}
	if strings.Contains(recAPI.Body.String(), secretPath) || strings.Contains(recAPI.Body.String(), "sqlite") {
		t.Fatalf("API error leaked internal details: %q", recAPI.Body.String())
	}
	if !strings.Contains(recAPI.Body.String(), `"internal_error"`) {
		t.Fatalf("API error missing internal_error code: %q", recAPI.Body.String())
	}

	recHTML := httptest.NewRecorder()
	internalError(recHTML, httptest.NewRequest(http.MethodGet, "/", nil), "current_load", sensitive)
	if recHTML.Code != http.StatusInternalServerError {
		t.Fatalf("HTML status = %d", recHTML.Code)
	}
	if strings.Contains(recHTML.Body.String(), secretPath) || strings.Contains(recHTML.Body.String(), "sqlite") {
		t.Fatalf("HTML error leaked internal details: %q", recHTML.Body.String())
	}
}

func TestPR9BoardWriteJSONBuffer(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, map[string]any{"bad": make(chan int)})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "chan int") {
		t.Fatalf("writeJSON leaked marshal error: %q", rec.Body.String())
	}
}

func TestPR9BoardHTMLEscaping(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	payload := `<script>alert("xss")</script>`
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "Obj " + payload, Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{
		ID:         "c1",
		Objective:  "o1",
		Kind:       model.KindDev,
		Title:      "Card " + payload,
		WaitReason: "Wait " + payload,
		Model:      "model-" + payload,
		Status:     model.CardWaiting,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateQuestion(ctx, &model.Question{
		ID:        "q1",
		Objective: "o1",
		Kind:      model.QuestionBudget,
		ScopeKind: "card",
		Scope:     "c1",
		Text:      "Question " + payload,
	}); err != nil {
		t.Fatal(err)
	}

	h := HandlerWithStore(home, db)
	for _, path := range []string{"/", "/cards/c1"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), payload) {
			t.Fatalf("%s rendered unescaped payload", path)
		}
	}
}

func TestPR9BoardChannelsOccupiedSemantics(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.CreateChannel(ctx, &model.Channel{ID: "ch1", Runner: model.RunnerFake, Health: model.HealthOK, Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "C1", Status: model.CardRunning}); err != nil {
		t.Fatal(err)
	}
	exit0 := 0
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a_open", Card: "c1", Index: 1, Route: model.Route{Channel: "ch1"}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateAttempt(ctx, &model.Attempt{ID: "a_exited_no_end", Card: "c1", Index: 2, Route: model.Route{Channel: "ch1"}, Exit: &exit0}); err != nil {
		t.Fatal(err)
	}

	view, err := loadChannels(ctx, db, home)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Channels) != 1 || view.Channels[0].Occupied != 1 {
		t.Fatalf("Occupied = %+v, want 1", view.Channels)
	}
}

func BenchmarkPR9BoardChannels(b *testing.B) {
	ctx := context.Background()
	home := b.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := db.CreateChannel(ctx, &model.Channel{ID: "ch1", Runner: model.RunnerFake, Health: model.HealthOK, Concurrency: 4}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o1", Project: "p1", Title: "O1", Mode: model.ModeAuto, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		b.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o1", Kind: model.KindDev, Title: "C1", Status: model.CardDone}); err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC().Add(-48 * time.Hour)
	exit0 := 0
	for i := 0; i < 10000; i++ {
		if err := db.CreateAttempt(ctx, &model.Attempt{
			ID:        fmt.Sprintf("a_b_%05d", i),
			Card:      "c1",
			Index:     i + 1,
			Route:     model.Route{Channel: "ch1", Model: "m1"},
			StartedAt: now,
			EndedAt:   now.Add(time.Minute),
			Exit:      &exit0,
			Outcome:   model.OutcomePassed,
		}); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := loadChannels(ctx, db, home); err != nil {
			b.Fatalf("loadChannels: %v", err)
		}
	}
}
