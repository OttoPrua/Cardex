package sched

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestRetryHandoffInject(t *testing.T) {
	t.Run("empty config", func(t *testing.T) {
		w := newInjectWorld(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base || strings.Contains(got, "cardex-retry-handoff") {
			t.Fatal("empty config changed the prompt")
		}
		if n := len(eventsOfType(t, w.db, "attempt:"+target.ID, retryHandoffAppliedEvent)) + len(eventsOfType(t, w.db, "attempt:"+target.ID, retryHandoffSkippedEvent)); n != 0 {
			t.Fatalf("empty config wrote %d handoff events", n)
		}
	})

	t.Run("invalid config", func(t *testing.T) {
		w := newInjectWorld(t)
		w.writeConfig(t, `{"loop":{"transport_retries":4,"retry_handoff":true}}`)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base {
			t.Fatal("invalid config changed the prompt")
		}
		cfg := loop.LoadConfig(w.home)
		if cfg.TransportRetries != 4 || len(cfg.RetryHandoff.Directions) != 0 {
			t.Fatalf("invalid config %+v retries %d", cfg.RetryHandoff, cfg.TransportRetries)
		}
		if text := strings.Join(cfg.Warnings, "\n"); !strings.Contains(text, "retry_handoff invalid") {
			t.Fatalf("warnings %s", text)
		}
		w.assertRoute(t, target)
	})

	t.Run("direction is not symmetric", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.toID, w.fromID, w.head, false)
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base || strings.Contains(got, "cardex-retry-handoff") {
			t.Fatal("reverse direction injected a summary")
		}
		if n := len(eventsOfType(t, w.db, "attempt:"+target.ID, retryHandoffAppliedEvent)); n != 0 {
			t.Fatalf("reverse direction recorded %d applied events", n)
		}
	})

	t.Run("same candidate", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, source, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		got := w.render(t, card, target)
		w.assertApplied(t, got, source, target)
		w.assertRoute(t, target)
	})

	t.Run("repair same candidate", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, source, target := w.pair(t, model.KindRepair, w.fromID, w.toID, w.head, false)
		got := w.render(t, card, target)
		w.assertApplied(t, got, source, target)
	})

	t.Run("candidate changed", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.base, false)
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base {
			t.Fatal("changed candidate changed the prompt")
		}
		w.assertSkipped(t, target.ID, RetryReasonCandidateChanged)
	})

	t.Run("damaged evidence", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, true)
		got := w.render(t, card, target)
		if got != w.baseline(t, card, target) || strings.Contains(got, "DAMAGED_EVIDENCE_SENTINEL") {
			t.Fatal("damaged evidence left the old prompt")
		}
		w.assertSkipped(t, target.ID, RetryReasonEvidenceDamaged)
	})

	t.Run("acceptance contract", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		card.Acceptance = []string{"echo contract-changed"}
		if err := w.db.UpdateCard(t.Context(), &card); err != nil {
			t.Fatal(err)
		}
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base {
			t.Fatal("contract mismatch changed the prompt")
		}
		w.assertSkipped(t, target.ID, retryInjectContract)
	})

	t.Run("stage handoff", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		plan := model.Card{ID: "c-plan", Objective: w.obj, Kind: model.KindPlan, Title: "plan", Body: "PLAN_TASK", Status: model.CardReady, Tier: model.TierT2}
		if err := w.db.CreateCard(t.Context(), &plan); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.repo, ".cardex-result.md"), []byte("## 结论\nplan ready\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		stageFixtureAttempt(t, w.db, w.home, w.repo, plan, "a-plan", w.head, w.head, model.OutcomePassed, 0)
		stageEvent(t, w.db, "card:"+card.ID, loop.StageParentEvent, stageLink{Card: plan.ID, Attempt: "a-plan"})
		got := w.render(t, card, target)
		if !strings.Contains(got, "cardex-stage-handoff") || strings.Contains(got, "cardex-retry-handoff") {
			t.Fatalf("stage handoff did not replace retry injection\n%s", got)
		}
		w.assertSkipped(t, target.ID, retryInjectStage)
	})

	t.Run("review", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindReview, w.fromID, w.toID, w.head, false)
		got := w.render(t, card, target)
		if strings.Contains(got, "cardex-retry-handoff") || strings.Contains(got, "AUTHOR_REDISPATCH_SENTINEL") {
			t.Fatal("review received a redispatch summary")
		}
		w.assertSkipped(t, target.ID, retryInjectReview)
	})

	t.Run("canceled card", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, source, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		stored, err := w.db.GetCard(t.Context(), card.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored.Status = model.CardCanceled
		if err := w.db.UpdateCard(t.Context(), &stored); err != nil {
			t.Fatal(err)
		}
		stale := card
		stale.Status = model.CardReady
		evidence, err := os.ReadFile(filepath.Join(w.home, "attempts", source.ID, harvest.ShortEvidenceName))
		if err != nil {
			t.Fatal(err)
		}
		_, decision := BuildRetryHandoff(RetryHandoffInput{
			Target:        RetryTarget{Card: card.ID, Objective: card.Objective, Kind: card.Kind, Acceptance: append([]string(nil), card.Acceptance...), Base: source.BaseCommit, Candidate: target.BaseCommit},
			Source:        RetrySource{Attempt: source.ID, Card: card.ID, Objective: card.Objective, Outcome: source.Outcome, Base: source.BaseCommit, Head: source.HeadCommit},
			ShortEvidence: evidence,
		})
		if !decision.Eligible {
			t.Fatalf("preview-style decision was not eligible: %+v", decision)
		}
		if got := w.render(t, stale, target); strings.Contains(got, "cardex-retry-handoff") || got != w.baseline(t, stale, target) {
			t.Fatal("canceled card was injected")
		}
		w.assertSkipped(t, target.ID, retryInjectCanceled)
	})

	t.Run("archived card", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		stored, err := w.db.GetCard(t.Context(), card.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored.Legacy.SourcePath = "archive/c-dev.json"
		if err := w.db.UpdateCard(t.Context(), &stored); err != nil {
			t.Fatal(err)
		}
		if got := w.render(t, card, target); strings.Contains(got, "cardex-retry-handoff") || got != w.baseline(t, card, target) {
			t.Fatal("archived card was injected")
		}
		w.assertSkipped(t, target.ID, retryInjectArchived)
	})

	t.Run("restart does not stack", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, source, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		first := w.render(t, card, target)
		second := w.render(t, card, target)
		if first != second || strings.Count(second, "<!-- cardex-retry-handoff -->") != 1 {
			t.Fatalf("restart stacked the summary\n%s", second)
		}
		if !strings.Contains(second, source.ID) {
			t.Fatal("restart dropped the summary")
		}
		if n := len(eventsOfType(t, w.db, "attempt:"+target.ID, retryHandoffAppliedEvent)); n != 1 {
			t.Fatalf("applied events %d", n)
		}
	})

	t.Run("api evidence path", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		target.RouteReason.Dispatch = &model.RouteDispatch{CompatibleBindingID: "api-binding"}
		if got, base := w.render(t, card, target), w.baseline(t, card, target); got != base || strings.Contains(got, "cardex-retry-handoff") {
			t.Fatal("api evidence path injected a summary")
		}
		w.assertSkipped(t, target.ID, retryInjectAPI)
	})

	t.Run("resume capability unknown", func(t *testing.T) {
		w := newInjectWorld(t)
		w.allow(t)
		card, _, target := w.pair(t, model.KindDev, w.fromID, w.toID, w.head, false)
		if err := os.MkdirAll(filepath.Dir(target.PromptPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target.PromptPath, []byte("previous prompt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := w.render(t, card, target)
		if strings.Contains(got, "cardex-retry-handoff") || got != w.baseline(t, card, target) {
			t.Fatal("unknown resume injected a summary")
		}
		w.assertSkipped(t, target.ID, retryInjectResume)
	})
}

type injectWorld struct {
	home, repo, obj      string
	db                   *store.Store
	base, head           string
	fromID, toID         string
	fromRunner, toRunner model.RunnerName
}

func newInjectWorld(t *testing.T) *injectWorld {
	t.Helper()
	home, db, repo := newHome(t)
	_, obj := seedRepo(t, db, repo, "true")
	base := rev(t, repo, "HEAD")
	git(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "commit", "--allow-empty", "-m", "candidate")
	head := rev(t, repo, "HEAD")
	w := &injectWorld{
		home: home, repo: repo, obj: obj, db: db, base: base, head: head,
		fromID: "ch-from", toID: "ch-to",
		fromRunner: model.RunnerClaude, toRunner: model.RunnerCodex,
	}
	w.channel(t, w.fromID, w.fromRunner)
	w.channel(t, w.toID, w.toRunner)
	return w
}

func (w *injectWorld) channel(t *testing.T, id string, name model.RunnerName) {
	t.Helper()
	ch := model.Channel{ID: id, Runner: name, Health: model.HealthOK, Tier: model.TierT2, Concurrency: 1}
	if err := w.db.CreateChannel(t.Context(), &ch); err != nil {
		t.Fatal(err)
	}
}

func (w *injectWorld) allow(t *testing.T) {
	t.Helper()
	w.writeConfig(t, `{"loop":{"transport_retries":4,"retry_handoff":{"directions":[{"from":"`+string(w.fromRunner)+`","to":"`+string(w.toRunner)+`"}]}}}`)
}

func (w *injectWorld) writeConfig(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.home, "config.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (w *injectWorld) pair(t *testing.T, kind model.CardKind, sourceChannel, targetChannel, start string, damaged bool) (model.Card, model.Attempt, model.Attempt) {
	t.Helper()
	card := model.Card{
		ID: "c-dev", Objective: w.obj, Kind: kind, Title: "retry task", Body: "RETRY_TASK_BODY",
		Status: model.CardReady, Tier: model.TierT2,
		Acceptance: []string{"go test ./internal/sched", "go test ./internal/harvest"},
	}
	if err := w.db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	branch := "cardex/" + card.Objective + "/c/" + card.ID
	source := model.Attempt{
		ID: "a-src", Card: card.ID, Index: 0, Route: model.Route{Channel: sourceChannel},
		Branch: branch, BaseCommit: w.base, HeadCommit: w.head, Outcome: model.OutcomeQuotaHit,
		EndedAt:    time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
		PromptPath: filepath.Join(w.home, "attempts", "a-src", "prompt.txt"),
	}
	target := model.Attempt{
		ID: "a-dst", Card: card.ID, Index: 1, Route: model.Route{Channel: targetChannel},
		Branch: branch, BaseCommit: start,
		PromptPath: filepath.Join(w.home, "attempts", "a-dst", "prompt.txt"),
	}
	if err := w.db.CreateAttempt(t.Context(), &source); err != nil {
		t.Fatal(err)
	}
	if err := w.db.CreateAttempt(t.Context(), &target); err != nil {
		t.Fatal(err)
	}
	w.writeEvidence(t, source, card, damaged)
	stored, err := w.db.GetAttempt(t.Context(), target.ID)
	if err != nil {
		t.Fatal(err)
	}
	return card, source, stored
}

func (w *injectWorld) writeEvidence(t *testing.T, source model.Attempt, card model.Card, damaged bool) {
	t.Helper()
	dir := filepath.Join(w.home, "attempts", source.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var body []byte
	if damaged {
		body = []byte(`{"version":1,"note":"DAMAGED_EVIDENCE_SENTINEL"`)
	} else {
		pack := harvest.ShortEvidencePack{
			Version: harvest.ShortEvidenceVersion, Attempt: source.ID, Card: card.ID, Kind: card.Kind,
			Base: w.base, Head: w.head,
			Checks:     []harvest.ShortCheck{{Command: "go test ./internal/sched", Exit: 0}},
			Paths:      []string{"internal/sched/retry_handoff.go"},
			Unverified: []harvest.UnverifiedItem{{Item: "integration_acceptance", Reason: "not_run"}},
			Verdict:    harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: w.base, Head: w.head},
		}
		var err error
		body, err = json.Marshal(pack)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, harvest.ShortEvidenceName), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "prompt.txt"), []byte("AUTHOR_REDISPATCH_SENTINEL"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (w *injectWorld) render(t *testing.T, card model.Card, attempt model.Attempt) string {
	t.Helper()
	obj, err := w.db.GetObjective(t.Context(), card.Objective)
	if err != nil {
		t.Fatal(err)
	}
	project, err := w.db.GetProject(t.Context(), obj.Project)
	if err != nil {
		t.Fatal(err)
	}
	if err := New(w.home).writePrompt(t.Context(), w.db, card, obj, project, &attempt); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(attempt.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func (w *injectWorld) baseline(t *testing.T, card model.Card, attempt model.Attempt) string {
	t.Helper()
	path := filepath.Join(w.home, "config.json")
	saved, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err == nil {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		defer os.WriteFile(path, saved, 0o644)
	}
	shadow := attempt
	shadow.ID = "a-base"
	shadow.PromptPath = filepath.Join(w.home, "attempts", "a-base", "prompt.txt")
	return w.render(t, card, shadow)
}

func (w *injectWorld) assertApplied(t *testing.T, prompt string, source, target model.Attempt) {
	t.Helper()
	if strings.Count(prompt, "<!-- cardex-retry-handoff -->") != 1 || strings.Contains(prompt, "AUTHOR_REDISPATCH_SENTINEL") {
		t.Fatalf("prompt\n%s", prompt)
	}
	if !strings.Contains(prompt, source.ID) || !strings.Contains(prompt, target.Card) {
		t.Fatalf("summary missing coordinates\n%s", prompt)
	}
	events := eventsOfType(t, w.db, "attempt:"+target.ID, retryHandoffAppliedEvent)
	if len(events) != 1 {
		t.Fatalf("applied events %+v", events)
	}
	var got struct {
		SourceAttempt string `json:"source_attempt"`
		TargetAttempt string `json:"target_attempt"`
		Bytes         int    `json:"bytes"`
		Version       int    `json:"version"`
	}
	if err := json.Unmarshal(events[0].Data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SourceAttempt != source.ID || got.TargetAttempt != target.ID || got.Version != RetryHandoffVersion || got.Bytes <= 0 || got.Bytes > RetryHandoffMaxBytes {
		t.Fatalf("event %+v", got)
	}
	if strings.Contains(string(events[0].Data), "AUTHOR_REDISPATCH_SENTINEL") || strings.Contains(string(events[0].Data), "verified_paths") {
		t.Fatalf("event kept a context copy: %s", events[0].Data)
	}
}

func (w *injectWorld) assertSkipped(t *testing.T, attemptID, reason string) {
	t.Helper()
	events := eventsOfType(t, w.db, "attempt:"+attemptID, retryHandoffSkippedEvent)
	if len(events) != 1 || string(events[0].Data) != `{"reason":"`+reason+`"}` {
		t.Fatalf("skip events %+v want %s", events, reason)
	}
	if len(eventsOfType(t, w.db, "attempt:"+attemptID, retryHandoffAppliedEvent)) != 0 {
		t.Fatal("skip also applied")
	}
}

func (w *injectWorld) assertRoute(t *testing.T, before model.Attempt) {
	t.Helper()
	got, err := w.db.GetAttempt(t.Context(), before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Route != before.Route || !reflect.DeepEqual(got.RouteReason, before.RouteReason) {
		t.Fatalf("route changed\n%+v\n%+v", got.Route, before.Route)
	}
	cfg := loop.LoadConfig(w.home)
	if cfg.TransportRetries != 4 || cfg.ReworkLimit != loop.DefaultConfig().ReworkLimit {
		t.Fatalf("loop limits changed: retries %d rework %d", cfg.TransportRetries, cfg.ReworkLimit)
	}
	if !reflect.DeepEqual(cfg.Budgets, loop.DefaultConfig().Budgets) {
		t.Fatal("budgets changed")
	}
}
