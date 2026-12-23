package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestPR3AttemptLogSyncOnlyOnClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	log, err := openAttemptLog(path)
	if err != nil {
		t.Fatal(err)
	}
	chunk := []byte("line\n")
	for i := 0; i < 10000; i++ {
		n, err := log.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("write %d: n=%d err=%v", i, n, err)
		}
	}
	if err := log.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	// Idempotent second Close must succeed without touching a closed file.
	if err := log.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(10000*len(chunk)) {
		t.Fatalf("size=%d want=%d", info.Size(), 10000*len(chunk))
	}
}

func TestPR3AttemptLogShortWrite(t *testing.T) {
	// Closing a log whose underlying file was closed externally triggers an error on Close.
	path := filepath.Join(t.TempDir(), "output.log")
	log, err := openAttemptLog(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = log.f.Close()
	if _, err := log.Write([]byte("abc")); err != nil {
		t.Fatalf("Write should not fail inline: %v", err)
	}
	if err := log.Close(); err == nil {
		t.Fatal("expected Close to report the write/sync error")
	}
	if !errors.Is(io.ErrShortWrite, io.ErrShortWrite) {
		t.Fatal("unreachable")
	}
}

func TestPR3AttemptLogConcurrentClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	log, err := openAttemptLog(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, _ = log.Write([]byte("x"))
				_ = log.Bytes()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
		_ = log.Close()
		_ = log.Close()
	}()
	wg.Wait()
	_ = log.Close()
}

func TestPR3HostStartFailureClassification(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	seedHostFixture(t, ctx, db, home)
	att := model.Attempt{ID: "a1", Card: "c1", Index: 0, StartedAt: time.Now().UTC()}
	if err := db.CreateAttempt(ctx, &att); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("executable file not found")
	gotErr := failStart(ctx, db, &att, cause)
	if !errors.Is(gotErr, cause) {
		t.Fatalf("gotErr=%v want=%v", gotErr, cause)
	}
	got, err := db.GetAttempt(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ErrorClass != model.ErrorLaunchFailed || got.Outcome != "" {
		t.Fatalf("attempt=%+v", got)
	}
	events, err := db.ListEvents(ctx, "attempt:a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "host_finish" {
		t.Fatalf("events=%+v", events)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["started"] != false || payload["error_class"] != string(model.ErrorLaunchFailed) || payload["stage"] != "executor_start" {
		t.Fatalf("payload=%+v", payload)
	}
}

func TestPR3StartedButGroupPersistenceFailed(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	seedHostFixture(t, ctx, db, home)
	att := model.Attempt{ID: "a2", Card: "c1", Index: 0, StartedAt: time.Now().UTC()}
	if err := db.CreateAttempt(ctx, &att); err != nil {
		t.Fatal(err)
	}
	_ = failStartWithState(ctx, db, &att, errors.New("pgid write failed"), true, "persist_executor_group")
	events, err := db.ListEvents(ctx, "attempt:a2")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("events=%+v", events)
	}
	var payload map[string]any
	if err := json.Unmarshal(events[0].Data, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["started"] != true || payload["stage"] != "persist_executor_group" || payload["error_class"] != string(model.ErrorLaunchFailed) {
		t.Fatalf("payload=%+v", payload)
	}
}

func seedHostFixture(t *testing.T, ctx context.Context, db *store.Store, home string) {
	t.Helper()
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "t", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateNode(ctx, &model.DesignNode{ID: "n", Objective: "o", Layer: model.LayerDetail, Status: model.NodeFrozen}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &model.Card{ID: "c1", Objective: "o", Node: "n", Kind: model.KindDev, Status: model.CardRunning}); err != nil {
		t.Fatal(err)
	}
}
