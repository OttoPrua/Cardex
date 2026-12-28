package sched

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func progressCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func progressRead[T any](t *testing.T, path string) T {
	t.Helper()
	b, err := os.ReadFile(path)
	progressCheck(t, err)
	var v T
	progressCheck(t, json.Unmarshal(b, &v))
	return v
}

func progressObj(id string, status model.ObjectiveStatus) *model.Objective {
	return &model.Objective{ID: id, Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: status}
}

func TestProgressLedgerExternal(t *testing.T) {
	ctx := t.Context()
	home, db, _ := newHome(t)
	other, err := store.Open(filepath.Join(home, "cardex.db"))
	progressCheck(t, err)
	t.Cleanup(func() { _ = other.Close() })
	dir := filepath.Join(home, "progress")
	index := filepath.Join(dir, "index.json")
	file := filepath.Join(dir, "o.json")
	var l progressLedger
	t.Cleanup(l.close)
	syncNow := func() { t.Helper(); progressCheck(t, l.syncProgressLedger(ctx, db, home)) }
	syncNow()
	syncNow()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created empty directory", err)
	}
	o := progressObj("o", model.ObjectiveActive)
	progressCheck(t, other.CreateObjective(ctx, o))
	syncNow()
	if idx := progressRead[progressIndex](t, index); len(idx.Objectives) != 1 || idx.Objectives[0].Active != 0 {
		t.Fatal(idx)
	}
	progressCheck(t, other.CreateCard(ctx, &model.Card{ID: "a", Objective: "o", Kind: model.KindDev, Status: model.CardRunning, Tier: model.TierT1}))
	progressCheck(t, other.CreateAttempt(ctx, &model.Attempt{ID: "run", Card: "a", Route: model.Route{Channel: "test", Model: "m"}}))
	syncNow()
	if doc := progressRead[progressDocument](t, file); len(doc.Active) != 1 || doc.Active[0].Tier != "T1" || doc.Active[0].Model != "m" || doc.Active[0].Channel != "test" {
		t.Fatal(doc)
	}
	text := strings.Repeat("中文界", 100)
	q := &model.Question{ID: "q", Objective: "o", Scope: "b", ScopeKind: "card", Kind: model.QuestionBudget, Text: text, Options: []string{"yes"}}
	progressCheck(t, other.CreateQuestion(ctx, q))
	progressCheck(t, other.CreateCard(ctx, &model.Card{ID: "b", Objective: "o", Kind: model.KindDev, Status: model.CardNeedsInput, WaitReason: text, WaitQuestionID: "q"}))
	for i, excerpt := range []string{"old", text} {
		progressCheck(t, other.CreateAttempt(ctx, &model.Attempt{ID: fmt.Sprint("err", i), Card: "b", Index: i, Outcome: model.OutcomeTimeout, ErrorClass: model.ErrorTimeout, ErrorExcerpt: excerpt}))
	}
	for i := range 12 {
		progressCheck(t, other.CreateCard(ctx, &model.Card{ID: fmt.Sprintf("r%02d", i), Objective: "o", Kind: model.KindReview, Status: model.CardDone}))
	}
	syncNow()
	doc := progressRead[progressDocument](t, file)
	if doc.Version != 1 || len(doc.Blocked) != 1 || len(doc.Questions) != 1 || !doc.Questions[0].OwnerOnly || doc.Blocked[0].Question != "q" || doc.Blocked[0].Class != "timeout" || doc.Counts["done"] != 12 || len(doc.Recent) != 10 || len(doc.Active) != 1 {
		t.Fatalf("%+v", doc)
	}
	for _, s := range []string{doc.Questions[0].Text, doc.Blocked[0].Wait, doc.Blocked[0].Excerpt} {
		if !utf8.ValidString(s) || s != strings.Repeat("中文界", 80) {
			t.Fatalf("bad truncation %q", s)
		}
	}
	e := progressRead[progressIndex](t, index).Objectives[0]
	if e.Active != 1 || e.Blocked != 1 || e.Pending != 1 {
		t.Fatal(e)
	}
	before := map[string]os.FileInfo{}
	for _, path := range []string{index, file} {
		info, err := os.Stat(path)
		progressCheck(t, err)
		before[path] = info
	}
	syncNow()
	progressCheck(t, other.CreateObjective(ctx, progressObj("unrelated", model.ObjectiveDone)))
	syncNow()
	for path, old := range before {
		info, err := os.Stat(path)
		progressCheck(t, err)
		if !os.SameFile(old, info) || old.ModTime() != info.ModTime() {
			t.Fatal("rewrote", path)
		}
	}
	q.Answer = "yes"
	progressCheck(t, other.UpdateQuestion(ctx, q))
	syncNow()
	if progressRead[progressIndex](t, index).Objectives[0].Pending != 0 {
		t.Fatal("answered question still pending")
	}
	o.Status = model.ObjectivePaused
	progressCheck(t, other.UpdateObjective(ctx, o))
	syncNow()
	if progressRead[progressDocument](t, file).Objective.Status != "paused" || progressRead[progressIndex](t, index).Objectives[0].Status != "paused" {
		t.Fatal("missed pause")
	}
}

func TestProgressLedgerLifecycle(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	dir := filepath.Join(home, "progress")
	index := filepath.Join(dir, "index.json")
	var l progressLedger
	t.Cleanup(func() { l.close() })
	syncNow := func() { t.Helper(); progressCheck(t, l.syncProgressLedger(ctx, db, home)) }
	for _, s := range []model.ObjectiveStatus{model.ObjectiveDone, model.ObjectiveCanceled} {
		progressCheck(t, db.CreateObjective(ctx, progressObj("old-"+string(s), s)))
	}
	syncNow()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("backfilled historical objectives")
	}
	for i, status := range []model.ObjectiveStatus{model.ObjectivePaused, model.ObjectiveDone, model.ObjectiveCanceled} {
		o := progressObj(fmt.Sprint("obj", i), model.ObjectiveActive)
		progressCheck(t, db.CreateObjective(ctx, o))
		syncNow()
		o.Status = status
		progressCheck(t, db.UpdateObjective(ctx, o))
		syncNow()
		path := filepath.Join(dir, o.ID+".json")
		doc := progressRead[progressDocument](t, path)
		if doc.Objective.Status != string(status) {
			t.Fatal(doc)
		}
		o.Title = "changed"
		progressCheck(t, db.UpdateObjective(ctx, o))
		syncNow()
		if progressRead[progressDocument](t, path).Generated != doc.Generated {
			t.Fatal("refreshed final snapshot")
		}
		l.close()
		l = progressLedger{}
		progressCheck(t, db.DeleteObjective(ctx, o.ID))
		syncNow()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("orphan", err)
		}
		if len(progressRead[progressIndex](t, index).Objectives) != 0 {
			t.Fatal("orphan index")
		}
	}
}

func TestProgressLedgerDoneCandidate(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	o := progressObj("candidate", model.ObjectiveDoneCandidate)
	progressCheck(t, db.CreateObjective(ctx, o))
	q := &model.Question{ID: "confirm", Objective: o.ID, Scope: o.ID, ScopeKind: "objective", Kind: model.QuestionDone, Text: "Done?", Options: []string{"yes"}}
	progressCheck(t, db.CreateQuestion(ctx, q))
	var l progressLedger
	t.Cleanup(l.close)
	dir := filepath.Join(home, "progress")
	for _, status := range []model.ObjectiveStatus{model.ObjectiveDoneCandidate, model.ObjectiveDone} {
		pending := 1
		if status == model.ObjectiveDone {
			q.Answer = "yes"
			progressCheck(t, db.UpdateQuestion(ctx, q))
			o.Status = status
			progressCheck(t, db.UpdateObjective(ctx, o))
			pending = 0
		}
		progressCheck(t, l.syncProgressLedger(ctx, db, home))
		idx := progressRead[progressIndex](t, filepath.Join(dir, "index.json"))
		if len(idx.Objectives) != 1 || idx.Objectives[0].Status != string(status) || idx.Objectives[0].Pending != pending {
			t.Fatal(idx)
		}
		doc := progressRead[progressDocument](t, filepath.Join(dir, idx.Objectives[0].File))
		if doc.Objective.ID != o.ID || doc.Objective.Status != string(status) || len(doc.Questions) != pending || (pending == 1 && doc.Questions[0].ID != q.ID) {
			t.Fatal(doc)
		}
	}
}

func TestProgressLedgerRestartStaleIndex(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	progressCheck(t, db.CreateObjective(ctx, progressObj("o", model.ObjectiveActive)))
	var l progressLedger
	t.Cleanup(func() { l.close() })
	progressCheck(t, l.syncProgressLedger(ctx, db, home))
	index := filepath.Join(home, "progress", "index.json")
	want := progressRead[progressIndex](t, index).Objectives[0]
	l.close()
	// Simulate interruption between replacing the document and the index.
	stale := progressEntry{ID: want.ID, File: want.File, Project: "old", Status: "paused", Active: 2, Blocked: 3, Pending: 4, Updated: "old"}
	data, err := json.Marshal(progressIndex{1, "old", []progressEntry{stale}})
	progressCheck(t, err)
	progressCheck(t, atomicProgress(index, data))
	l = progressLedger{}
	progressCheck(t, l.syncProgressLedger(ctx, db, home))
	if got := progressRead[progressIndex](t, index).Objectives; len(got) != 1 || got[0] != want {
		t.Fatalf("recovered %+v, want %+v", got, want)
	}
}

func TestProgressLedgerFilenames(t *testing.T) {
	home, db, _ := newHome(t)
	ids := []string{"../escape", "foo/bar", `a\b`, "obj:1", "CON", "nul.txt", "COM9", "LpT1.txt", "PRN", "aux", "index", "safe-1.2", "SAFE-1.2", strings.Repeat("x", 129)}
	for _, id := range ids {
		progressCheck(t, db.CreateObjective(t.Context(), progressObj(id, model.ObjectiveActive)))
	}
	var l progressLedger
	t.Cleanup(l.close)
	progressCheck(t, l.syncProgressLedger(t.Context(), db, home))
	dir := filepath.Join(home, "progress")
	idx := progressRead[progressIndex](t, filepath.Join(dir, "index.json"))
	if len(idx.Objectives) != len(ids) {
		t.Fatal(idx)
	}
	seen := map[string]bool{"index.json": true}
	for _, e := range idx.Objectives {
		name := strings.ToLower(e.File)
		if seen[name] || filepath.Base(name) != name || strings.ContainsAny(name, `\/:*?<>|`) || strings.Contains(name, "..") || progressDevice.MatchString(name) {
			t.Fatal(e)
		}
		seen[name] = true
		if e.File != progressFilename(e.ID) && e.File != progressEncoded(e.ID) {
			t.Fatal(e)
		}
		if progressRead[progressDocument](t, filepath.Join(dir, e.File)).Objective.ID != e.ID {
			t.Fatal(e)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "escape.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("escaped")
	}
}

func TestProgressLedgerDeletedDirectory(t *testing.T) {
	home, db, _ := newHome(t)
	ctx := t.Context()
	dir := filepath.Join(home, "progress")
	var l progressLedger
	t.Cleanup(l.close)
	syncNow := func() { t.Helper(); progressCheck(t, l.syncProgressLedger(ctx, db, home)) }
	progressCheck(t, db.CreateObjective(ctx, progressObj("o", model.ObjectiveActive)))
	syncNow()
	progressCheck(t, os.RemoveAll(dir))
	syncNow() // No database change to trigger a rebuild.
	entries := progressRead[progressIndex](t, filepath.Join(dir, "index.json")).Objectives
	if len(entries) != 1 || entries[0].ID != "o" || progressRead[progressDocument](t, filepath.Join(dir, entries[0].File)).Objective.ID != "o" {
		t.Fatal("missing rebuilt objective", entries)
	}
	progressCheck(t, os.RemoveAll(dir))
	progressCheck(t, db.DeleteObjective(ctx, "o"))
	syncNow()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recreated empty directory", err)
	}
}

func TestProgressLedgerAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "read.json")
	progressCheck(t, atomicProgress(path, []byte("{}")))
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	done := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 40 {
			if ctx.Err() != nil {
				return
			}
			if err := atomicProgress(path, []byte(fmt.Sprintf(`{"n":%d,"data":"%s"}`, i, strings.Repeat("x", 32768)))); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	reads := 0
	for {
		b, err := os.ReadFile(path)
		// MoveFileEx can briefly deny a concurrent open on Windows.
		const (
			accessDenied     = syscall.Errno(5)
			sharingViolation = syscall.Errno(32)
		)
		if err == nil {
			if !json.Valid(b) {
				t.Fatal("partial JSON")
			}
			reads++
		} else if runtime.GOOS != "windows" || (!errors.Is(err, sharingViolation) && !errors.Is(err, accessDenied)) {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			progressCheck(t, err)
			if reads == 0 {
				t.Fatal("no successful reads during replacement")
			}
			return
		default:
		}
	}
}

func TestProgressLedgerServeRetry(t *testing.T) {
	home, db, _ := newHome(t)
	writeEmptySchedules(t, home)
	dir := filepath.Join(home, "progress")
	progressCheck(t, os.WriteFile(dir, []byte("occupied"), 0600))
	progressCheck(t, db.CreateObjective(t.Context(), progressObj("retry", model.ObjectiveActive)))
	runner := New(home)
	runner.bindStore(db)
	rounds := 0
	base := time.Now()
	now, setNow := serveTestClock(t, home, base)
	err := serveTicks(t.Context(), runner, now, func(context.Context) bool {
		rounds++
		switch rounds {
		case 1:
			setNow(base.Add(tickErrorWindow - time.Nanosecond))
			return true
		case 2:
			setNow(base.Add(tickErrorWindow))
			return true
		case 3:
			progressCheck(t, os.Rename(dir, dir+".saved"))
			return true
		}
		return false
	}, io.Discard)
	progressCheck(t, err)
	logs, err := readServeLog(home)
	progressCheck(t, err)
	if rounds != 4 || strings.Count(string(logs), "progress_ledger=") != 2 || strings.Contains(string(logs), home) || strings.Contains(string(logs), "state=degraded") {
		t.Fatalf("ticks %d, log %s", rounds, logs)
	}
	if progressRead[progressDocument](t, filepath.Join(dir, "retry.json")).Objective.ID != "retry" {
		t.Fatal("missing retry")
	}
}
