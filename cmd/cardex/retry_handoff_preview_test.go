package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/sched"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	previewTargetBody   = "TARGET_TASK_BODY"
	previewPromptSecret = "NEXT_PROMPT_SECRET"
	previewResultProse  = "AUTHOR_PASS_PROSE"
	previewForeignTask  = "OTHER_OBJECTIVE_TASK"
	previewOldSecret    = "OLD_ATTEMPT_SECRET"
	previewHistorical   = "HISTORICAL_PASS_SENTINEL"
)

func TestRetryHandoffPreview(t *testing.T) {
	base, head := previewSHA('a'), previewSHA('b')
	t.Run("same input is byte identical", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{base: base, head: head, evidenceHead: head, evidence: true})
		first := previewCLI(t, home, "c1")
		second := previewCLI(t, home, "c1")
		if first != second {
			t.Fatalf("preview bytes differ\n%s\n%s", first, second)
		}
		want := previewDecision(t, home, base, head, head)
		var buf bytes.Buffer
		if writeJSON(&buf, want) != 0 {
			t.Fatal("encode")
		}
		if first != buf.String() {
			t.Fatalf("preview\n%s\nwant\n%s", first, buf.String())
		}
		if !strings.Contains(first, `"eligible": true`) || !strings.Contains(first, `"reason": "same_verified_candidate"`) || !strings.Contains(first, `"source_attempt": "a17"`) {
			t.Fatalf("decision %s", first)
		}
		assertPreviewQuiet(t, first)
	})

	t.Run("candidate changed", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{base: base, head: head, evidenceHead: previewSHA('c'), evidence: true, evidenceNote: previewHistorical})
		out := previewCLI(t, home, "c1")
		assertRejectedPreview(t, out, sched.RetryReasonCandidateChanged)
	})

	t.Run("source card mismatch", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{
			base: base, head: head, evidenceHead: head, evidence: true,
			branch: "cardex/o1/c/c-other",
		})
		out := previewCLI(t, home, "c1")
		assertRejectedPreview(t, out, sched.RetryReasonSourceCardMismatch)
	})

	t.Run("no evidence", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{base: base, head: head, evidence: false})
		out := previewCLI(t, home, "c1")
		assertRejectedPreview(t, out, sched.RetryReasonEvidenceMissing)
	})

	t.Run("unconfirmed candidate hides historical pass", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{
			base: base, head: "not-a-commit", evidenceHead: head, evidence: true, evidenceNote: previewHistorical,
		})
		out := previewCLI(t, home, "c1")
		assertRejectedPreview(t, out, sched.RetryReasonCandidateUnverified)
	})

	t.Run("flag off keeps card show", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{base: base, head: head, evidenceHead: head, evidence: true})
		firstCode, first, firstErr := runMain(t, "--home", home, "--json", "card", "show", "c1")
		secondCode, second, secondErr := runMain(t, "--home", home, "--json", "card", "show", "c1")
		if firstCode != 0 || secondCode != 0 || firstErr != "" || secondErr != "" {
			t.Fatalf("show %d %d %q %q", firstCode, secondCode, firstErr, secondErr)
		}
		if first != second {
			t.Fatalf("card show changed\n%s\n%s", first, second)
		}
		if strings.Contains(first, `"eligible"`) || strings.Contains(first, "same_verified_candidate") || strings.Contains(first, previewPromptSecret) {
			t.Fatalf("show picked up the preview\n%s", first)
		}
		var payload showPayload
		if err := json.Unmarshal([]byte(first), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.ID != "c1" || payload.Title != "retry preview" {
			t.Fatalf("card %+v", payload)
		}
		var saw bool
		for _, attempt := range payload.Attempts {
			if attempt.ID == "a17" {
				saw = true
				found := false
				for _, ref := range attempt.Evidence {
					if ref == "attempts/a17/result.md" {
						found = true
					}
				}
				if !found {
					t.Fatalf("evidence %v", attempt.Evidence)
				}
			}
		}
		if !saw {
			t.Fatalf("attempts %+v", payload.Attempts)
		}
	})

	t.Run("preview writes nothing", func(t *testing.T) {
		home := seedRetryPreview(t, previewSeed{base: base, head: head, evidenceHead: head, evidence: true})
		before := checkpointPreviewDB(t, home)
		t.Setenv("CARDEX_ORIGIN", "session:preview")
		first := previewCLI(t, home, "c1")
		mid := snapshotHomeFiles(t, home)
		second := previewCLI(t, home, "c1")
		after := snapshotHomeFiles(t, home)
		if first != second {
			t.Fatal("preview bytes differ")
		}
		if !mapsEqual(before, mid) || !mapsEqual(before, after) {
			t.Fatal("preview wrote a file")
		}
		assertPreviewQuiet(t, first)
	})
}

type previewSeed struct {
	base         string
	head         string
	evidenceHead string
	evidence     bool
	evidenceNote string
	branch       string
}

func seedRetryPreview(t *testing.T, opts previewSeed) string {
	t.Helper()
	home := t.TempDir()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.CreateProject(ctx, &model.Project{ID: "p1", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o1", Project: "p1", Title: "preview", Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o-other", Project: "p1", Title: "other", Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}); err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "c1", Objective: "o1", Title: "retry preview", Kind: model.KindDev, Tier: model.TierT2,
		Status: model.CardReady, Body: previewTargetBody, Base: opts.base,
		Acceptance: []string{"go test ./internal/sched", "go test ./internal/harvest"},
	}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	foreign := model.Card{
		ID: "c-other", Objective: "o-other", Title: "other target", Kind: model.KindDev, Tier: model.TierT2,
		Status: model.CardReady, Body: previewForeignTask,
	}
	if err := db.CreateCard(ctx, &foreign); err != nil {
		t.Fatal(err)
	}
	branch := opts.branch
	if branch == "" {
		branch = "cardex/o1/c/c1"
	}
	older := model.Attempt{
		ID: "a0", Card: "c1", Index: 0, Branch: "cardex/o1/c/c1",
		BaseCommit: opts.base, HeadCommit: previewSHA('d'),
		Outcome: model.OutcomeQuotaHit, EndedAt: time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC),
		PromptPath: "attempts/a0/prompt.txt",
	}
	if err := db.CreateAttempt(ctx, &older); err != nil {
		t.Fatal(err)
	}
	latest := model.Attempt{
		ID: "a17", Card: "c1", Index: 1, Branch: branch,
		BaseCommit: opts.base, HeadCommit: opts.head,
		Outcome: model.OutcomeQuotaHit, EndedAt: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC),
		PromptPath: "attempts/a17/prompt.txt",
	}
	if err := db.CreateAttempt(ctx, &latest); err != nil {
		t.Fatal(err)
	}
	other := model.Attempt{
		ID: "a-foreign", Card: "c-other", Index: 9, Branch: "cardex/o-other/c/c-other",
		BaseCommit: opts.base, HeadCommit: opts.head,
		Outcome: model.OutcomeQuotaHit, EndedAt: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
		PromptPath: "attempts/a-foreign/prompt.txt",
	}
	if err := db.CreateAttempt(ctx, &other); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	writePreviewFile(t, home, "a0", "prompt.txt", previewOldSecret)
	writePreviewFile(t, home, "a0", harvest.ShortEvidenceName, string(previewShortPack(t, "a0", "c1", opts.base, previewSHA('d'), "")))
	writePreviewFile(t, home, "a17", "prompt.txt", previewPromptSecret)
	writePreviewFile(t, home, "a17", "result.md", previewResultProse+"\nalready passed")
	if opts.evidence {
		writePreviewFile(t, home, "a17", harvest.ShortEvidenceName, string(previewShortPack(t, "a17", "c1", opts.base, opts.evidenceHead, opts.evidenceNote)))
	}
	writePreviewFile(t, home, "a-foreign", "prompt.txt", previewForeignTask)
	writePreviewFile(t, home, "a-foreign", harvest.ShortEvidenceName, string(previewShortPack(t, "a-foreign", "c-other", opts.base, opts.head, previewForeignTask)))
	return home
}

func previewShortPack(t *testing.T, attempt, card, base, head, note string) []byte {
	t.Helper()
	pack := harvest.ShortEvidencePack{
		Version: harvest.ShortEvidenceVersion, Attempt: attempt, Card: card, Kind: model.KindDev,
		Base: base, Head: head,
		Checks:     []harvest.ShortCheck{{Command: "go test ./internal/sched", Exit: 0}},
		Paths:      []string{"internal/sched/retry_handoff.go"},
		Unverified: []harvest.UnverifiedItem{{Item: "integration_acceptance", Reason: "not_run"}},
		Verdict:    harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: base, Head: head},
	}
	body, err := json.Marshal(pack)
	if err != nil {
		t.Fatal(err)
	}
	if note == "" {
		return body
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(note)
	if err != nil {
		t.Fatal(err)
	}
	doc["note"] = encoded
	body, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func previewDecision(t *testing.T, home, base, head, evidenceHead string) sched.HandoffDecision {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "attempts", "a17", harvest.ShortEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	_, decision := sched.BuildRetryHandoff(sched.RetryHandoffInput{
		Target: sched.RetryTarget{
			Card: "c1", Objective: "o1", Kind: model.KindDev,
			Acceptance: []string{"go test ./internal/sched", "go test ./internal/harvest"},
			Base:       base, Candidate: head,
		},
		Source: sched.RetrySource{
			Attempt: "a17", Card: "c1", Objective: "o1",
			Outcome: model.OutcomeQuotaHit, Base: base, Head: head,
		},
		ShortEvidence: raw,
	})
	if evidenceHead != head && decision.Eligible {
		t.Fatal("expected the builder to reject a moved candidate")
	}
	return decision
}

func previewCLI(t *testing.T, home, id string) string {
	t.Helper()
	code, out, errText := runMain(t, "--home", home, "--json", "card", "show", id, "--retry-handoff-preview")
	if code != 0 || errText != "" {
		t.Fatalf("preview %d %s", code, errText)
	}
	return out
}

func assertRejectedPreview(t *testing.T, out, reason string) {
	t.Helper()
	var decision sched.HandoffDecision
	if err := json.Unmarshal([]byte(out), &decision); err != nil {
		t.Fatal(err)
	}
	if decision.Eligible || decision.Handoff != nil || decision.Bytes != 0 || decision.Reason != reason {
		t.Fatalf("decision %+v want %s\n%s", decision, reason, out)
	}
	if strings.Contains(out, `"handoff"`) || strings.Contains(out, `"passed"`) || strings.Contains(out, previewHistorical) || strings.Contains(out, previewForeignTask) || strings.Contains(out, previewPromptSecret) || strings.Contains(out, previewResultProse) || strings.Contains(out, previewTargetBody) || strings.Contains(out, previewOldSecret) {
		t.Fatalf("rejected preview leaked material\n%s", out)
	}
}

func assertPreviewQuiet(t *testing.T, out string) {
	t.Helper()
	for _, secret := range []string{previewTargetBody, previewPromptSecret, previewResultProse, previewForeignTask, previewOldSecret, previewHistorical} {
		if strings.Contains(out, secret) {
			t.Fatalf("preview contains %s\n%s", secret, out)
		}
	}
}

func previewSHA(b byte) string { return strings.Repeat(string(b), 40) }

func writePreviewFile(t *testing.T, home, id, name, body string) {
	t.Helper()
	dir := filepath.Join(home, "attempts", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func checkpointPreviewDB(t *testing.T, home string) map[string][]byte {
	t.Helper()
	path := filepath.Join(home, "cardex.db")
	raw, err := sql.Open("sqlite", importFixtureURI(path, "_pragma=busy_timeout(5000)"))
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	if _, err := raw.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return snapshotHomeFiles(t, home)
}

func snapshotHomeFiles(t *testing.T, home string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel+"/"] = nil
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = body
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mapsEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for key, av := range a {
		bv, ok := b[key]
		if !ok || !bytes.Equal(av, bv) {
			return false
		}
	}
	return true
}
