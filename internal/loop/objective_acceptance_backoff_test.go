package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

type countRun struct {
	n    int
	pass bool
	err  error
}

func (c *countRun) run(ctx context.Context, repo, branch string, commands []string, scratch string) (bool, error) {
	c.n++
	if c.err != nil {
		return false, c.err
	}
	return c.pass, nil
}

func (f *fx) stepAcceptance(id string, now time.Time, run objectiveAcceptanceFunc, notes *[]Notice) error {
	f.t.Helper()
	f.t.Setenv("CARDEX_HOME", f.home)
	ctx := WithClock(f.ctx, now)
	if run != nil {
		ctx = WithObjectiveAcceptance(ctx, run)
	}
	if notes != nil {
		ctx = WithNotifier(ctx, recNote{got: notes})
	}
	return DevStep(ctx, id)
}

func finishedAcceptance(t *testing.T, mode model.ObjectiveMode) (*fx, string) {
	t.Helper()
	repo, _ := integrationRepo(t)
	f := newFx(t, mode)
	f.pointRepo(repo)
	f.card(model.Card{ID: "finished", Status: model.CardMerged})
	f.setCommands([]string{"false"})
	return f, repo
}

func enableAcceptanceBackoff(f *fx, seconds int) {
	f.t.Helper()
	f.writeConfig(fmt.Sprintf(`{"loop":{"objective_acceptance_backoff_seconds":%d}}`, seconds))
}

type backoffArm struct {
	f     *fx
	repo  string
	now   time.Time
	run   *countRun
	notes []Notice
}

func (a *backoffArm) step(at time.Time) {
	a.f.t.Helper()
	if err := a.f.stepAcceptance(a.f.obj.ID, at, a.run.run, &a.notes); err != nil {
		a.f.t.Fatal(err)
	}
}

func armBackoff(t *testing.T, seconds int) *backoffArm {
	t.Helper()
	f, repo := finishedAcceptance(t, model.ModeManual)
	enableAcceptanceBackoff(f, seconds)
	a := &backoffArm{
		f:    f,
		repo: repo,
		now:  time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC),
		run:  &countRun{},
	}
	a.step(a.now)
	if a.run.n != 1 {
		t.Fatalf("first acceptance runs %d", a.run.n)
	}
	return a
}

func assertAcceptanceStillOpen(t *testing.T, f *fx) {
	t.Helper()
	if got := f.objective().Status; got != model.ObjectiveActive {
		t.Fatalf("status %s", got)
	}
	if len(questionsKind(f, model.QuestionDone)) != 0 {
		t.Fatal("failure opened an owner decision")
	}
	if len(f.events("merged_local")) != 0 {
		t.Fatal("failure merged")
	}
	if len(f.events("retry_backoff")) != 0 {
		t.Fatalf("acceptance wrote %d transport retry_backoff events", len(f.events("retry_backoff")))
	}
}

func latestAcceptanceRecord(t *testing.T, f *fx) acceptanceBackoffRecord {
	t.Helper()
	var found acceptanceBackoffRecord
	var foundTS time.Time
	ok := false
	for _, event := range f.events(objectiveAcceptanceBackoffEvent) {
		var rec acceptanceBackoffRecord
		if json.Unmarshal(event.Data, &rec) != nil || !rec.usable() {
			continue
		}
		if ok && event.TS.Before(foundTS) {
			continue
		}
		found = rec
		foundTS = event.TS
		ok = true
	}
	if !ok {
		t.Fatal("no objective acceptance backoff")
	}
	return found
}

func TestObjectiveAcceptanceBackoff(t *testing.T) {
	t.Run("unset config runs acceptance on every tick", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		run := &countRun{}
		var notes []Notice
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 3; i++ {
			if err := f.stepAcceptance(f.obj.ID, now.Add(time.Duration(i)*time.Second), run.run, &notes); err != nil {
				t.Fatal(err)
			}
		}
		if run.n != 3 || len(f.events(objectiveAcceptanceBackoffEvent)) != 0 || countNotices(notes, objectiveAcceptanceBackoffEvent) != 0 {
			t.Fatalf("runs %d events %d notices %d", run.n, len(f.events(objectiveAcceptanceBackoffEvent)), countNotices(notes, objectiveAcceptanceBackoffEvent))
		}
		assertAcceptanceStillOpen(t, f)
	})

	t.Run("explicit zero runs acceptance on every tick", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 0)
		run := &countRun{}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 3; i++ {
			if err := f.stepAcceptance(f.obj.ID, now.Add(time.Duration(i)*time.Second), run.run, nil); err != nil {
				t.Fatal(err)
			}
		}
		if run.n != 3 || len(f.events(objectiveAcceptanceBackoffEvent)) != 0 {
			t.Fatalf("runs %d events %d", run.n, len(f.events(objectiveAcceptanceBackoffEvent)))
		}
		assertAcceptanceStillOpen(t, f)
	})

	t.Run("one hundred ticks inside the window run acceptance once", func(t *testing.T) {
		a := armBackoff(t, 600)
		until := a.now.Add(600 * time.Second).Format(time.RFC3339Nano)
		rec := latestAcceptanceRecord(t, a.f)
		if rec.FailureCount != 1 || rec.FailureClass != acceptanceFailureTest || rec.RetryAfter != until || rec.Cleared {
			t.Fatalf("record %+v", rec)
		}
		if rec.IntegrationOID != gitSHA(t, a.repo, "integration") {
			t.Fatalf("oid %s", rec.IntegrationOID)
		}
		if countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 || !strings.Contains(a.notes[0].Text, until) {
			t.Fatalf("notices %+v", a.notes)
		}
		for i := 1; i < 100; i++ {
			a.step(a.now.Add(time.Duration(i) * time.Second))
		}
		if a.run.n != 1 || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 {
			t.Fatalf("runs %d notices %d", a.run.n, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
		if got := len(a.f.events(objectiveAcceptanceBackoffEvent)); got != 1 {
			t.Fatalf("backoff events %d", got)
		}
		assertAcceptanceStillOpen(t, a.f)
	})

	t.Run("real acceptance runs once inside the window", func(t *testing.T) {
		f, repo := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		marker := filepath.Join(f.home, "accept-runs")
		f.setCommands([]string{fmt.Sprintf("printf x >> '%s'; exit 1", marker)})
		var notes []Notice
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, nil, &notes); err != nil {
			t.Fatal(err)
		}
		if err := f.stepAcceptance(f.obj.ID, now.Add(time.Second), nil, &notes); err != nil {
			t.Fatal(err)
		}
		body, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "x" {
			t.Fatalf("acceptance output %q", body)
		}
		until := now.Add(600 * time.Second).Format(time.RFC3339Nano)
		rec := latestAcceptanceRecord(t, f)
		if rec.FailureCount != 1 || rec.RetryAfter != until || rec.IntegrationOID != gitSHA(t, repo, "integration") {
			t.Fatalf("record %+v", rec)
		}
		if countNotices(notes, objectiveAcceptanceBackoffEvent) != 1 || !strings.Contains(notes[0].Text, until) {
			t.Fatalf("notices %+v", notes)
		}
		assertAcceptanceStillOpen(t, f)
	})

	t.Run("later failures keep the first notice and grow the window", func(t *testing.T) {
		a := armBackoff(t, 100)
		a.step(a.now.Add(99 * time.Second))
		if a.run.n != 1 {
			t.Fatalf("early rerun %d", a.run.n)
		}
		a.step(a.now.Add(100 * time.Second))
		rec := latestAcceptanceRecord(t, a.f)
		second := a.now.Add(400 * time.Second).Format(time.RFC3339Nano)
		if a.run.n != 2 || rec.FailureCount != 2 || rec.RetryAfter != second || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 {
			t.Fatalf("runs %d record %+v notices %d", a.run.n, rec, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
		a.step(a.now.Add(399 * time.Second))
		if a.run.n != 2 {
			t.Fatalf("second window rerun %d", a.run.n)
		}
		a.step(a.now.Add(400 * time.Second))
		rec = latestAcceptanceRecord(t, a.f)
		third := a.now.Add(1000 * time.Second).Format(time.RFC3339Nano)
		if a.run.n != 3 || rec.FailureCount != 3 || rec.RetryAfter != third || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 {
			t.Fatalf("runs %d record %+v notices %d", a.run.n, rec, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
		assertAcceptanceStillOpen(t, a.f)
		if len(a.f.events("retry_backoff")) != 0 {
			t.Fatal("failure count shared the transport counter")
		}
	})

	t.Run("integration sha change runs immediately", func(t *testing.T) {
		a := armBackoff(t, 600)
		before := gitSHA(t, a.repo, "integration")
		a.step(a.now.Add(time.Second))
		if a.run.n != 1 {
			t.Fatalf("held run %d", a.run.n)
		}
		gitRun(t, a.repo, "checkout", "integration")
		gitRun(t, a.repo, "commit", "--allow-empty", "-m", "move candidate")
		gitRun(t, a.repo, "checkout", "main")
		after := gitSHA(t, a.repo, "integration")
		if after == before {
			t.Fatal("integration sha stayed put")
		}
		a.step(a.now.Add(2 * time.Second))
		rec := latestAcceptanceRecord(t, a.f)
		if a.run.n != 2 || rec.IntegrationOID != after || rec.FailureCount != 1 || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 2 {
			t.Fatalf("runs %d record %+v notices %d", a.run.n, rec, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
		assertAcceptanceStillOpen(t, a.f)
	})

	t.Run("acceptance command change runs immediately", func(t *testing.T) {
		a := armBackoff(t, 600)
		a.f.setCommands([]string{"exit 1"})
		a.step(a.now.Add(time.Second))
		rec := latestAcceptanceRecord(t, a.f)
		if a.run.n != 2 || rec.FailureCount != 1 || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 2 {
			t.Fatalf("runs %d record %+v notices %d", a.run.n, rec, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
	})

	t.Run("checklist change runs immediately", func(t *testing.T) {
		a := armBackoff(t, 600)
		obj := a.f.objective()
		obj.Acceptance.Checklist = []string{"see the log"}
		if err := a.f.db.UpdateObjective(a.f.ctx, &obj); err != nil {
			t.Fatal(err)
		}
		a.step(a.now.Add(time.Second))
		if a.run.n != 2 || latestAcceptanceRecord(t, a.f).FailureCount != 1 {
			t.Fatalf("runs %d record %+v", a.run.n, latestAcceptanceRecord(t, a.f))
		}
	})

	t.Run("scratch root change runs immediately", func(t *testing.T) {
		a := armBackoff(t, 600)
		project, err := a.f.db.GetProject(a.f.ctx, a.f.obj.Project)
		if err != nil {
			t.Fatal(err)
		}
		project.ScratchDir = t.TempDir()
		if err := a.f.db.UpdateProject(a.f.ctx, &project); err != nil {
			t.Fatal(err)
		}
		a.step(a.now.Add(time.Second))
		if a.run.n != 2 || latestAcceptanceRecord(t, a.f).FailureCount != 1 {
			t.Fatalf("runs %d record %+v", a.run.n, latestAcceptanceRecord(t, a.f))
		}
	})

	t.Run("restart keeps the hold", func(t *testing.T) {
		a := armBackoff(t, 600)
		fresh, err := store.Open(filepath.Join(a.f.home, "cardex.db"))
		if err != nil {
			t.Fatal(err)
		}
		events, err := fresh.ListEvents(a.f.ctx, "objective:"+a.f.obj.ID)
		if closeErr := fresh.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, event := range events {
			if event.Type == objectiveAcceptanceBackoffEvent {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("stored backoff events %d", n)
		}
		a.step(a.now.Add(time.Second))
		if a.run.n != 1 || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 {
			t.Fatalf("runs %d notices %d", a.run.n, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
	})

	t.Run("success clears the hold and waits for the owner", func(t *testing.T) {
		a := armBackoff(t, 600)
		a.step(a.now.Add(time.Second))
		if a.run.n != 1 {
			t.Fatalf("held run %d", a.run.n)
		}
		a.run.pass = true
		a.step(a.now.Add(600 * time.Second))
		if a.run.n != 2 {
			t.Fatalf("success run %d", a.run.n)
		}
		if got := a.f.objective().Status; got != model.ObjectiveDoneCandidate {
			t.Fatalf("status %s", got)
		}
		qs := questionsKind(a.f, model.QuestionDone)
		if len(qs) != 1 || qs[0].Answer != "" || !strings.Contains(qs[0].Text, "approve to merge the integration branch locally") {
			t.Fatalf("questions %+v", qs)
		}
		if len(a.f.events("merged_local")) != 0 || a.f.objective().Status == model.ObjectiveDone {
			t.Fatal("success merged without the owner")
		}
		if !latestAcceptanceRecord(t, a.f).Cleared {
			t.Fatalf("record %+v", latestAcceptanceRecord(t, a.f))
		}
		if countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 1 {
			t.Fatalf("notices %+v", a.notes)
		}
		qs[0].Answer = "reject"
		if err := a.f.db.UpdateQuestion(a.f.ctx, &qs[0]); err != nil {
			t.Fatal(err)
		}
		obj := a.f.objective()
		obj.Status = model.ObjectiveActive
		if err := a.f.db.UpdateObjective(a.f.ctx, &obj); err != nil {
			t.Fatal(err)
		}
		a.run.pass = false
		a.step(a.now.Add(600 * time.Second))
		rec := latestAcceptanceRecord(t, a.f)
		if a.run.n != 3 || rec.Cleared || rec.FailureCount != 1 || countNotices(a.notes, objectiveAcceptanceBackoffEvent) != 2 {
			t.Fatalf("runs %d record %+v notices %d", a.run.n, rec, countNotices(a.notes, objectiveAcceptanceBackoffEvent))
		}
		if got := a.f.objective().Status; got != model.ObjectiveActive || len(a.f.events("merged_local")) != 0 {
			t.Fatalf("status %s", got)
		}
		a.step(a.now.Add(601 * time.Second))
		if a.run.n != 3 {
			t.Fatalf("new hold rerun %d", a.run.n)
		}
	})

	t.Run("another objective still completes", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		addFinishedObjective(f, "obj-b", "true")
		runs := map[string]int{}
		fn := func(ctx context.Context, repo, branch string, commands []string, scratch string) (bool, error) {
			key := strings.Join(commands, "\n")
			runs[key]++
			return key == "true", nil
		}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, fn, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.stepAcceptance(f.obj.ID, now.Add(time.Second), fn, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.stepAcceptance("obj-b", now.Add(time.Second), fn, nil); err != nil {
			t.Fatal(err)
		}
		if runs["false"] != 1 || runs["true"] != 1 {
			t.Fatalf("runs %+v", runs)
		}
		assertAcceptanceStillOpen(t, f)
		other, err := f.db.GetObjective(f.ctx, "obj-b")
		if err != nil {
			t.Fatal(err)
		}
		if other.Status != model.ObjectiveDoneCandidate {
			t.Fatalf("other status %s", other.Status)
		}
		qs, err := f.db.ListQuestions(f.ctx, "obj-b")
		if err != nil {
			t.Fatal(err)
		}
		if len(qs) != 1 || qs[0].Kind != model.QuestionDone || qs[0].Answer != "" {
			t.Fatalf("other questions %+v", qs)
		}
	})

	t.Run("auto objective uses the same hold", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeAuto)
		enableAcceptanceBackoff(f, 600)
		run := &countRun{}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, run.run, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.stepAcceptance(f.obj.ID, now.Add(time.Second), run.run, nil); err != nil {
			t.Fatal(err)
		}
		if run.n != 1 {
			t.Fatalf("runs %d", run.n)
		}
		assertAcceptanceStillOpen(t, f)
	})

	t.Run("runner error does not record a hold", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		run := &countRun{err: errors.New("scratch unavailable")}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, run.run, nil); err == nil {
			t.Fatal("runner error was hidden")
		}
		if err := f.stepAcceptance(f.obj.ID, now.Add(time.Second), run.run, nil); err == nil {
			t.Fatal("second runner error was hidden")
		}
		if run.n != 2 || len(f.events(objectiveAcceptanceBackoffEvent)) != 0 {
			t.Fatalf("runs %d events %d", run.n, len(f.events(objectiveAcceptanceBackoffEvent)))
		}
		assertAcceptanceStillOpen(t, f)
	})

	t.Run("incomplete backoff event does not block", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		if err := f.db.AppendEvent(f.ctx, &model.Event{
			Entity: "objective:" + f.obj.ID,
			Type:   objectiveAcceptanceBackoffEvent,
			Data:   []byte(`{"legacy":true}`),
			TS:     time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
		run := &countRun{}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, run.run, nil); err != nil {
			t.Fatal(err)
		}
		if err := f.stepAcceptance(f.obj.ID, now.Add(time.Second), run.run, nil); err != nil {
			t.Fatal(err)
		}
		if run.n != 1 {
			t.Fatalf("runs %d", run.n)
		}
		rec := latestAcceptanceRecord(t, f)
		if rec.FailureCount != 1 || rec.IntegrationOID == "" {
			t.Fatalf("record %+v", rec)
		}
	})

	t.Run("empty acceptance still completes without a hold", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		f.setCommands(nil)
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, nil, nil); err != nil {
			t.Fatal(err)
		}
		if f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(objectiveAcceptanceBackoffEvent)) != 0 {
			t.Fatalf("status %s events %d", f.objective().Status, len(f.events(objectiveAcceptanceBackoffEvent)))
		}
		qs := questionsKind(f, model.QuestionDone)
		if len(qs) != 1 || qs[0].Answer != "" || len(f.events("merged_local")) != 0 {
			t.Fatalf("questions %+v", qs)
		}
	})

	t.Run("passing acceptance still waits for the owner", func(t *testing.T) {
		f, _ := finishedAcceptance(t, model.ModeManual)
		enableAcceptanceBackoff(f, 600)
		run := &countRun{pass: true}
		now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
		if err := f.stepAcceptance(f.obj.ID, now, run.run, nil); err != nil {
			t.Fatal(err)
		}
		if run.n != 1 || f.objective().Status != model.ObjectiveDoneCandidate || len(f.events(objectiveAcceptanceBackoffEvent)) != 0 {
			t.Fatalf("runs %d status %s events %d", run.n, f.objective().Status, len(f.events(objectiveAcceptanceBackoffEvent)))
		}
		qs := questionsKind(f, model.QuestionDone)
		if len(qs) != 1 || qs[0].Answer != "" {
			t.Fatalf("questions %+v", qs)
		}
		if len(f.events("merged_local")) != 0 {
			t.Fatal("pass merged without the owner")
		}
	})
}

func addFinishedObjective(f *fx, id, command string) {
	f.t.Helper()
	obj := &model.Objective{
		ID: id, Project: f.obj.Project, Title: id,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive,
		Origin: "file:" + id, IntegrationBranch: f.obj.IntegrationBranch,
		Budget:     model.Budget{SoftTokens: 1000, HardTokens: 5000},
		Acceptance: model.Acceptance{Commands: []string{command}},
	}
	if err := f.db.CreateObjective(f.ctx, obj); err != nil {
		f.t.Fatal(err)
	}
	node := &model.DesignNode{ID: id + "-node", Objective: id, Layer: model.LayerDetail, Status: model.NodeFrozen}
	if err := f.db.CreateNode(f.ctx, node); err != nil {
		f.t.Fatal(err)
	}
	card := model.Card{
		ID: id + "-card", Objective: id, Node: node.ID, Kind: model.KindDev,
		Title: id, Tier: model.DefaultTier(model.KindDev), Status: model.CardMerged,
		Budget: model.Budget{SoftTokens: 1, HardTokens: 1},
	}
	if err := f.db.CreateCard(f.ctx, &card); err != nil {
		f.t.Fatal(err)
	}
}

func TestObjectiveAcceptanceBackoffConfig(t *testing.T) {
	if got := DefaultConfig().ObjectiveAcceptanceBackoff; got != 0 {
		t.Fatalf("default %s", got)
	}
	if got := DefaultConfig().RetryBackoff; got != 30*time.Second {
		t.Fatalf("transport default %s", got)
	}
	home := t.TempDir()
	if got := LoadConfig(home).ObjectiveAcceptanceBackoff; got != 0 {
		t.Fatalf("missing file %s", got)
	}
	write := func(body string) Config {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(home)
	}
	if cfg := write(`{}`); cfg.ObjectiveAcceptanceBackoff != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("empty %+v", cfg)
	}
	if cfg := write(`{"loop":{}}`); cfg.ObjectiveAcceptanceBackoff != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("empty loop %+v", cfg)
	}
	if cfg := write(`{"loop":{"objective_acceptance_backoff_seconds":0}}`); cfg.ObjectiveAcceptanceBackoff != 0 || len(cfg.Warnings) != 0 {
		t.Fatalf("zero %+v", cfg)
	}
	cfg := write(`{"loop":{"retry_backoff_seconds":15,"objective_acceptance_backoff_seconds":300}}`)
	if cfg.ObjectiveAcceptanceBackoff != 300*time.Second || cfg.RetryBackoff != 15*time.Second || len(cfg.Warnings) != 0 {
		t.Fatalf("both %+v", cfg)
	}
	if cfg := write(`{"loop":{"objective_acceptance_backoff_seconds":-5}}`); cfg.ObjectiveAcceptanceBackoff != 0 {
		t.Fatalf("negative %s", cfg.ObjectiveAcceptanceBackoff)
	}
	empty := acceptanceContractDigest(model.Acceptance{})
	filled := acceptanceContractDigest(model.Acceptance{Commands: []string{}, Checklist: []string{}})
	if empty != filled || !strings.HasPrefix(empty, "sha256:") {
		t.Fatalf("digest %s %s", empty, filled)
	}
}
