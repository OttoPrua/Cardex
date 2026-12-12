package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestVerifyCLIUsesNewestRecordedEvidenceOnly(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openBriefDB(t, home)
	c := model.Card{ID: "synthetic", Kind: model.KindDev, Status: model.CardReviewing, Acceptance: []string{"  never execute this command  ", "another required command"}}
	if err := db.CreateCard(ctx, &c); err != nil {
		t.Fatal(err)
	}
	a := model.Attempt{ID: "attempt-1", Card: c.ID, Index: 1, StartedAt: time.Now().Add(-time.Hour), EndedAt: time.Now(), Outcome: model.OutcomePassed}
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	sum := harvest.Summary{AttemptID: a.ID, Match: true, Acceptance: []harvest.AcceptanceResult{{Command: "never execute this command", Exit: 0}, {Command: "another required command", Exit: 0}}}
	path := harvest.SummaryPath(home, a)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func() {
		t.Helper()
		raw, err := json.Marshal(sum)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	call := func() (int, verifyView, string) {
		t.Helper()
		code, out, errText := runMain(t, "--home", home, "verify", c.ID, "--json")
		var row verifyView
		if errText != "" {
			t.Fatal(errText)
		}
		if err := json.Unmarshal([]byte(out), &row); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "never execute") {
			t.Fatal("raw command leaked into verify output")
		}
		return code, row, out
	}
	journal := filepath.Join(home, "cardex.db-journal")
	if err := os.WriteFile(journal, []byte("synthetic rollback journal"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errText := runMain(t, "--home", home, "verify", c.ID, "--json"); code == 0 || out != "" ||
		!strings.Contains(errText, "rollback journal exists") {
		t.Fatalf("rollback journal ignored: code=%d out=%q err=%q", code, out, errText)
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	if code, row, out := call(); code != 0 || row.Result != "verified" {
		t.Fatalf("code=%d %s", code, out)
	} else {
		oldCode, oldOut, oldErr := runMain(t, "--home", home, "card", "show", c.ID, "--summary", "--json")
		if oldCode != 0 || oldErr != "" {
			t.Fatalf("card show baseline returned %d: %s", oldCode, oldErr)
		}
		t.Logf("one CLI call in both cases: summary display %d JSON bytes; verification %d JSON bytes", len(oldOut), len(out))
	}
	complete := sum.Acceptance
	sum.Acceptance = complete[:1]
	write()
	if code, row, out := call(); code == 0 || row.AcceptanceMissing != 1 || row.Result != "incomplete" {
		t.Fatalf("truncated acceptance verified: code=%d %s", code, out)
	}
	sum.Acceptance = []harvest.AcceptanceResult{complete[1], complete[0]}
	write()
	if code, row, out := call(); code == 0 || row.Result != "failed" {
		t.Fatalf("reordered acceptance verified: code=%d %s", code, out)
	}
	sum.Acceptance = complete
	sum.AttemptID = "another-attempt"
	write()
	if code, row, out := call(); code == 0 || row.Result != "failed" {
		t.Fatalf("code=%d %s", code, out)
	}
	sum.AttemptID = a.ID
	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(raw, []byte(`,"exit":0`), nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, row, out := call(); code == 0 || row.AcceptanceMissing != 1 || row.Result != "incomplete" {
		t.Fatalf("omitted exit code verified: code=%d %s", code, out)
	}
	sum.Acceptance[0].Exit = 1
	write()
	if code, row, out := call(); code == 0 || row.AcceptanceFailed != 1 {
		t.Fatalf("code=%d %s", code, out)
	}
	db = openBriefDB(t, home)
	newer := model.Attempt{ID: "attempt-2", Card: c.ID, Index: 2, StartedAt: time.Now()}
	if err := db.CreateAttempt(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "cardex.db-wal")); err != nil {
		t.Fatalf("synthetic live WAL missing: %v", err)
	}
	if code, out, errText := runMain(t, "--home", home, "verify", c.ID, "--json"); code == 0 || out != "" ||
		!strings.Contains(errText, "while database WAL exists") {
		t.Fatalf("live WAL tried to certify a stale checkpoint: code=%d out=%q err=%q", code, out, errText)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code, row, out := call(); code == 0 || row.Attempt != newer.ID || row.Result != "incomplete" {
		t.Fatalf("code=%d %s", code, out)
	}
}

func TestVerifyDoesNotCreateMissingHome(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "unused")
	code, _, _ := runMain(t, "--home", dir, "verify", "missing")
	if code == 0 {
		t.Fatal("a missing DB was verified")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("verify touched missing home: %v", err)
	}
}

func TestVerifyRequiresExplicitReviewFindings(t *testing.T) {
	home := t.TempDir()
	card := model.Card{ID: "synthetic", Kind: model.KindReview}
	attempt := model.Attempt{ID: "review-attempt", Card: card.ID, HeadCommit: "1111111111111111111111111111111111111111", EndedAt: time.Now(), Outcome: model.OutcomePassed}
	path := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []struct{ review, want string }{
		{`{"verdict":"pass"}`, "incomplete"},
		{`{"verdict":"pass","p0":[],"p1":null}`, "incomplete"},
		{`{"verdict":"pass","p0":[],"p1":[]}`, "verified"},
	} {
		data := `{"attempt_id":"review-attempt","head_commit":"1111111111111111111111111111111111111111","match":true,"review":` + ch.review + `}`
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := verifyAttempt(home, card, attempt); got.Result != ch.want {
			t.Fatalf("review %s got %+v, want %s", ch.review, got, ch.want)
		}
	}
}

func TestVerifyAcceptsHarvestedCleanReviewAtExactBase(t *testing.T) {
	ctx, home, repo := t.Context(), t.TempDir(), t.TempDir()
	initGit(t, repo, "main")
	base := gitRev(t, repo, "HEAD")
	gitCmd(t, repo, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(repo, ".cardex-result.md"), []byte("## 复核结论\npass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openBriefDB(t, home)
	card := model.Card{ID: "clean-review", Kind: model.KindReview, Status: model.CardDone}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	zero := 0
	a := model.Attempt{ID: "review-attempt", Card: card.ID, Worktree: repo, BaseCommit: base, EndedAt: time.Now(), Exit: &zero, Route: model.Route{Channel: "review-channel", Model: "review-model"}}
	result, err := harvest.Harvest(ctx, harvest.Input{Home: home, Card: card, Attempt: a})
	if err != nil || result.EvidenceErr != nil || result.Outcome != model.OutcomePassed {
		t.Fatalf("harvested review: %+v, %v", result, err)
	}
	a.Outcome = result.Outcome
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, out, diagnostic := runMain(t, "--home", home, "verify", card.ID, "--json")
	var v verifyView
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &v) != nil || v.Result != "verified" || v.Head != base {
		t.Fatalf("clean review was not verified at its exact base: %d %s %s", code, out, diagnostic)
	}
	ev := inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "verified" || ev.Verify.Head != base || ev.AttemptHead != base || ev.CandidateHead != "" {
		t.Fatalf("clean review projection: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
	if ev.ReviewState != store.VerdictStateCurrent && ev.ReviewVerdict != "" {
		t.Fatalf("unconfirmed review verdict published: %+v", ev)
	}
	path := harvest.SummaryPath(home, a)
	sum, err := harvest.LoadSummary(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*harvest.Summary)
	}{
		{"wrong-head", func(s *harvest.Summary) { s.HeadCommit = strings.Repeat("1", len(base)) }},
		{"wrong-base", func(s *harvest.Summary) { s.BaseCommit = strings.Repeat("1", len(base)) }},
		{"changed-files", func(s *harvest.Summary) { s.Files = []harvest.FileChange{{Path: "README"}} }},
		{"missing-files", func(s *harvest.Summary) { s.Files = nil }},
		{"missing-clean-check", func(s *harvest.Summary) { s.CleanReviewCheckout = nil }},
		{"wrong-attempt", func(s *harvest.Summary) { s.AttemptID = "different" }},
		{"wrong-source", func(s *harvest.Summary) { review := *s.Review; review.Source = "other-result.md"; s.Review = &review }},
	} {
		candidate := sum
		tc.mutate(&candidate)
		raw, err := json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, diagnostic := runMain(t, "--home", home, "verify", card.ID, "--json")
		var result verifyView
		if code == 0 || diagnostic != "" || json.Unmarshal([]byte(out), &result) != nil || result.Result != "failed" {
			t.Fatalf("%s passed: %d %s %s", tc.name, code, out, diagnostic)
		}
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(path), "result.md")); err != nil {
		t.Fatal(err)
	}
	if got := verifyAttempt(home, card, a); got.Result != "failed" {
		t.Fatalf("missing evidence verified: %+v", got)
	}
}

func TestVerifySeparatesHistoricalAndCurrent(t *testing.T) {
	ctx, home, repo := t.Context(), t.TempDir(), t.TempDir()
	initGit(t, repo, "main")
	base := gitRev(t, repo, "HEAD")
	gitCmd(t, repo, "checkout", "-b", "cardex/o/c/dev")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v1")
	head1 := gitRev(t, repo, "HEAD")

	wt := t.TempDir()
	gitCmd(t, repo, "worktree", "add", "--detach", wt, head1)
	if err := os.WriteFile(filepath.Join(wt, ".cardex-result.md"), []byte("## 复核结论\npass\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	db := openBriefDB(t, home)
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "Verify", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	dev := model.Card{ID: "dev", Objective: "o", Kind: model.KindDev, Status: model.CardMergeQueued}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	review := model.Card{ID: "rv-dev", Objective: "o", Kind: model.KindReview, Status: model.CardDone, Deps: []string{"dev"}}
	if err := db.CreateCard(ctx, &review); err != nil {
		t.Fatal(err)
	}
	zero := 0
	a := model.Attempt{ID: "review-attempt", Card: review.ID, Worktree: wt, BaseCommit: head1, EndedAt: time.Now(), Exit: &zero, Route: model.Route{Channel: "review-channel", Model: "review-model"}}
	result, err := harvest.Harvest(ctx, harvest.Input{Home: home, Card: review, Attempt: a})
	if err != nil || result.EvidenceErr != nil || result.Outcome != model.OutcomePassed {
		t.Fatalf("harvested review: %+v, %v", result, err)
	}
	a.Outcome = result.Outcome
	if err := db.CreateAttempt(ctx, &a); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"review_card_id":    review.ID,
		"review_attempt_id": a.ID,
		"verdict":           "pass",
		"verdict_coordinate": harvest.VerdictCoordinate{
			Status: harvest.VerdictBound,
			Base:   base,
			Head:   head1,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{ID: "ev-verdict", Entity: "card:" + dev.ID, Type: "review_verdict", TS: time.Now(), Data: raw}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Same head: verified + review_state=current.
	code, out, diag := runMain(t, "--home", home, "verify", review.ID, "--json")
	var v verifyView
	if code != 0 || diag != "" || json.Unmarshal([]byte(out), &v) != nil || v.Result != "verified" || v.ReviewState != "current" {
		t.Fatalf("expected verified + current: code=%d out=%s diag=%s", code, out, diag)
	}
	current := inspectEvidence(t, home, review.ID)
	if current.Verify.Result != "verified" || current.ReviewState != "current" || current.ReviewVerdict != "pass" ||
		current.AttemptHead == "" || current.AttemptHead != current.CandidateHead {
		t.Fatalf("current evidence projection: %+v", current)
	}
	assertEvidenceReceipt(t, home, review.ID, current)

	// Advance dev branch: historical review evidence is still verified (exit 0), but review_state=stale.
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v2")

	code, out, diag = runMain(t, "--home", home, "verify", review.ID, "--json")
	v = verifyView{}
	if code != 0 || diag != "" || json.Unmarshal([]byte(out), &v) != nil || v.Result != "verified" || v.ReviewState != "stale" {
		t.Fatalf("expected verified + stale (exit 0): code=%d out=%s diag=%s", code, out, diag)
	}
	code, text, diag := runMain(t, "--home", home, "verify", review.ID)
	if code != 0 || diag != "" || !strings.Contains(text, "verified") || !strings.Contains(text, "review_state\tstale") {
		t.Fatalf("text verify output missing review_state=stale: code=%d out=%q diag=%q", code, text, diag)
	}
	stale := inspectEvidence(t, home, review.ID)
	if stale.Verify.Result != "verified" || stale.ReviewState != "stale" || stale.ReviewVerdict != "" ||
		stale.AttemptHead == "" || stale.CandidateHead == "" || stale.AttemptHead == stale.CandidateHead ||
		!attentionHas(stale, attentionReviewStale) || !attentionHas(stale, attentionCandidateChanged) {
		t.Fatalf("stale evidence projection: %+v", stale)
	}
	assertEvidenceReceipt(t, home, review.ID, stale)
	devEvidence := inspectEvidence(t, home, dev.ID)
	if devEvidence.ReviewState != store.VerdictStateCurrent && devEvidence.ReviewVerdict != "" {
		t.Fatalf("dev card reused a review verdict: %+v", devEvidence)
	}
	assertEvidenceReceipt(t, home, dev.ID, devEvidence)
}

func TestVerifyRejectsUnknownOrPreviouslyDirtyCleanReview(t *testing.T) {
	for _, tc := range []struct {
		name, pre, command   string
		unknown, headMissing bool
	}{
		{name: "tracked-cleaned-by-acceptance", pre: "README", command: "git checkout -- README"},
		{name: "untracked-cleaned-by-acceptance", pre: "extra", command: "git clean -f -- extra"},
		{name: "postcheck-git-error", command: "echo not-a-git-index > .git/index", unknown: true},
		{name: "postcheck-cannot-resolve-head", command: "echo not-a-git-head > .git/HEAD", unknown: true, headMissing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, home, repo := t.Context(), t.TempDir(), t.TempDir()
			initGit(t, repo, "main")
			base := gitRev(t, repo, "HEAD")
			gitCmd(t, repo, "checkout", "--detach", base)
			for _, file := range []struct{ path, text string }{
				{".cardex-result.md", "## 复核结论\npass\n"},
				{tc.pre, "synthetic unverified change\n"},
			} {
				if file.path != "" {
					if err := os.WriteFile(filepath.Join(repo, file.path), []byte(file.text), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			card := model.Card{ID: "failed-review", Kind: model.KindReview, Acceptance: []string{tc.command}}
			zero := 0
			a := model.Attempt{ID: "review-attempt", Card: card.ID, Worktree: repo, BaseCommit: base, EndedAt: time.Now(), Exit: &zero}
			result, err := harvest.Harvest(ctx, harvest.Input{Home: home, Card: card, Attempt: a})
			if err != nil || result.EvidenceErr != nil || result.Outcome != model.OutcomePassed {
				t.Fatalf("harvest: %+v, %v", result, err)
			}
			a.Outcome = result.Outcome
			sum, err := harvest.LoadSummary(harvest.SummaryPath(home, a))
			if err != nil {
				t.Fatal(err)
			}
			wantHead := base
			if tc.headMissing {
				wantHead = ""
			}
			if len(sum.Files) != 0 || sum.HeadCommit != wantHead || len(sum.Acceptance) != 1 || sum.Acceptance[0].Exit != 0 {
				t.Fatalf("old summary distinguishes fixture unexpectedly: %+v", sum)
			}
			if tc.unknown != (sum.CleanReviewCheckout == nil) || (sum.CleanReviewCheckout != nil && *sum.CleanReviewCheckout) {
				t.Fatalf("invalid checkout was certified: %v", sum.CleanReviewCheckout)
			}
			if got := verifyAttempt(home, card, a); got.Result != "failed" {
				t.Fatalf("uncertified checkout verified: %+v", got)
			}
		})
	}
}

func TestInspectRecordedEvidenceUsesNewestAttempt(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	marker := filepath.Join(home, "acceptance-ran")
	command := "touch " + marker
	db := openBriefDB(t, home)
	card := model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardRunning, Acceptance: []string{command}}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	old := model.Attempt{
		ID: "attempt-old", Card: card.ID, Index: 1,
		StartedAt: time.Now().Add(-time.Hour), EndedAt: time.Now().Add(-time.Minute),
		Outcome: model.OutcomePassed, HeadCommit: "head-old",
	}
	if err := db.CreateAttempt(ctx, &old); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, old, matchingSummary(old, []harvest.AcceptanceResult{{Command: command, Exit: 0}}))
	newer := model.Attempt{ID: "attempt-new", Card: card.ID, Index: 2, StartedAt: time.Now()}
	if err := db.CreateAttempt(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(home, "cardex.db")
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ev := inspectEvidence(t, home, card.ID)
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("evidence inspection wrote the database")
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("inspection executed acceptance: %v", err)
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(dbPath + suffix); !os.IsNotExist(err) {
			t.Fatalf("inspection left %s: %v", suffix, err)
		}
	}
	if ev.Latest.ID != newer.ID || ev.Verify.Result == "verified" || ev.Verify.Result != "incomplete" ||
		ev.AttemptHead != "" || ev.AcceptanceState != acceptancePending || !attentionHas(ev, attentionLatestUnsettled) {
		t.Fatalf("running attempt reused historical success: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
	code, out, diagnostic := runMain(t, "--home", home, "verify", card.ID, "--json")
	var running verifyView
	if code == 0 || diagnostic != "" || json.Unmarshal([]byte(out), &running) != nil || running.Result != "incomplete" || strings.Contains(out, "head-old") {
		t.Fatalf("verify CLI treated history as current: code=%d out=%s diag=%s", code, out, diagnostic)
	}
	assertVerifyJSONKeys(t, out)

	db = openBriefDB(t, home)
	newer.EndedAt = time.Now()
	newer.Outcome = model.OutcomeTestsFailed
	if err := db.UpdateAttempt(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ev = inspectEvidence(t, home, card.ID)
	if ev.Latest.ID != newer.ID || ev.Latest.Outcome != model.OutcomeTestsFailed || ev.Verify.Result != "failed" ||
		ev.Verify.Attempt != newer.ID || ev.AcceptanceState != acceptanceFailed {
		t.Fatalf("latest failure was not the judgment: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("failure inspection executed acceptance: %v", err)
	}

	db = openBriefDB(t, home)
	newer.Outcome = model.OutcomeTimeout
	if err := db.UpdateAttempt(ctx, &newer); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result == "verified" || ev.Verify.Result != "failed" || ev.AcceptanceState != acceptanceTimeout || ev.Latest.ID != newer.ID {
		t.Fatalf("timeout was certified from history: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
}

func TestInspectRecordedEvidenceRejectsUnusableEvidence(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openBriefDB(t, home)
	card := model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing, Acceptance: []string{"one", "two"}}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{
		ID: "attempt-1", Card: card.ID, Index: 1,
		StartedAt: time.Now().Add(-time.Minute), EndedAt: time.Now(), Outcome: model.OutcomePassed,
	}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	summaryPath := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(summaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ev := inspectEvidence(t, home, card.ID)
	if ev.Verify.Result == "verified" || ev.AcceptanceState != acceptanceUnknown || !attentionHas(ev, attentionMissingSummary) {
		t.Fatalf("missing summary verified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
	if err := os.WriteFile(summaryPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result == "verified" || !attentionHas(ev, attentionMissingSummary) {
		t.Fatalf("corrupt summary verified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "one", Exit: 0}}))
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "incomplete" || ev.AcceptanceState != acceptanceIncomplete || !attentionHas(ev, attentionMissingExit) {
		t.Fatalf("missing command certified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	raw, err := json.Marshal(matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "one", Exit: 0}, {Command: "two", Exit: 0}}))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(summaryPath, bytes.Replace(raw, []byte(`,"exit":0`), nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "incomplete" || ev.AcceptanceState != acceptanceIncomplete || !attentionHas(ev, attentionMissingExit) {
		t.Fatalf("missing exit certified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "two", Exit: 0}, {Command: "one", Exit: 0}}))
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "failed" || ev.AcceptanceState != acceptanceFailed || !attentionHas(ev, attentionAcceptanceChanged) {
		t.Fatalf("reordered acceptance certified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	passed := matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "one", Exit: 0}, {Command: "two", Exit: 0}})
	passed.Acceptance[0].Baseline = &harvest.TestBaseline{New: []harvest.TestFailure{{Name: "TestBroken"}}}
	writeAttemptSummary(t, home, attempt, passed)
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "failed" || ev.AcceptanceState != acceptanceFailed || !attentionHas(ev, attentionAcceptanceFailed) {
		t.Fatalf("new baseline failure certified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	db = openBriefDB(t, home)
	card.Acceptance = []string{"changed"}
	if err := db.UpdateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "one", Exit: 0}}))
	ev = inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "failed" || !attentionHas(ev, attentionAcceptanceChanged) {
		t.Fatalf("changed acceptance reused the old result: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)

	bare := t.TempDir()
	db = openBriefDB(t, bare)
	plain := model.Card{ID: "plain", Kind: model.KindDev, Status: model.CardDone}
	if err := db.CreateCard(ctx, &plain); err != nil {
		t.Fatal(err)
	}
	settled := model.Attempt{ID: "plain-attempt", Card: plain.ID, EndedAt: time.Now(), Outcome: model.OutcomePassed}
	if err := db.CreateAttempt(ctx, &settled); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, bare, settled, matchingSummary(settled, nil))
	ev = inspectEvidence(t, bare, plain.ID)
	if ev.Verify.Result == "verified" || ev.Verify.Result != "incomplete" || ev.AcceptanceState != acceptanceNotDeclared {
		t.Fatalf("undeclared acceptance verified: %+v", ev)
	}
	assertEvidenceReceipt(t, bare, plain.ID, ev)
}

func TestInspectRecordedEvidenceKeepsPendingQuestionOffVerifiedJSON(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openBriefDB(t, home)
	card := model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing, Acceptance: []string{"go test ./pkg"}}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "attempt-1", Card: card.ID, EndedAt: time.Now(), Outcome: model.OutcomePassed}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "go test ./pkg", Exit: 0}}))
	question := model.Question{ID: "q-dev", Objective: "o", Scope: card.ID, ScopeKind: "card", Kind: model.QuestionCustom, Text: "which path"}
	if err := db.CreateQuestion(ctx, &question); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ev := inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "verified" || ev.PendingQuestionID != question.ID || !attentionHas(ev, attentionPendingQuestion) {
		t.Fatalf("pending question changed the verify judgment: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
	code, out, diagnostic := runMain(t, "--home", home, "verify", card.ID, "--json")
	var view verifyView
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &view) != nil || view.Result != "verified" || strings.Contains(out, "pending_question") {
		t.Fatalf("verify JSON changed for a pending question: code=%d out=%s diag=%s", code, out, diagnostic)
	}
	assertVerifyJSONKeys(t, out)
}

func TestInspectRecordedEvidenceBlocksLiveSnapshot(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db := openBriefDB(t, home)
	card := model.Card{ID: "dev", Kind: model.KindDev, Status: model.CardReviewing, Acceptance: []string{"recorded only"}}
	if err := db.CreateCard(ctx, &card); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "attempt-1", Card: card.ID, EndedAt: time.Now(), Outcome: model.OutcomePassed}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "recorded only", Exit: 0}}))
	if _, err := os.Stat(filepath.Join(home, "cardex.db-wal")); err != nil {
		t.Fatalf("live WAL missing: %v", err)
	}
	var live RecordedEvidence
	err := db.WithTx(ctx, func(ctx context.Context) error {
		var readErr error
		live, readErr = inspectRecordedEvidence(ctx, db, home, card.ID)
		return readErr
	})
	if err != nil {
		t.Fatal(err)
	}
	if live.Verify.Result == "verified" || live.AcceptanceState == acceptancePassed || !attentionHas(live, attentionSnapshotUnavailable) {
		t.Fatalf("live snapshot certified: %+v", live)
	}
	code, out, errText := runMain(t, "--home", home, "--json", "card", "show", card.ID, "--receipt", "--evidence")
	if code != 0 || strings.Contains(out, `"verify_result": "verified"`) || !strings.Contains(out, attentionSnapshotUnavailable) {
		t.Fatalf("live receipt certified: code=%d out=%s err=%s", code, out, errText)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ev := inspectEvidence(t, home, card.ID)
	if ev.Verify.Result != "verified" || ev.AcceptanceState != acceptancePassed {
		t.Fatalf("checkpointed evidence was not verified: %+v", ev)
	}
	assertEvidenceReceipt(t, home, card.ID, ev)
}

func TestInspectRecordedEvidenceResolvesRepairCandidate(t *testing.T) {
	ctx := context.Background()
	home, repo := t.TempDir(), t.TempDir()
	initGit(t, repo, "main")
	gitCmd(t, repo, "checkout", "-b", "cardex/o/c/root")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v1")
	tip1 := gitRev(t, repo, "HEAD")
	gitCmd(t, repo, "checkout", "-b", "cardex/o/c/fix", tip1)
	gitCmd(t, repo, "checkout", "cardex/o/c/root")

	db := openBriefDB(t, home)
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{ID: "o", Project: "p", Title: "Repair", Mode: model.ModeManual, FreezeMode: model.FreezeSafe, Status: model.ObjectiveActive}); err != nil {
		t.Fatal(err)
	}
	root := model.Card{ID: "root", Objective: "o", Kind: model.KindDev, Status: model.CardDone}
	if err := db.CreateCard(ctx, &root); err != nil {
		t.Fatal(err)
	}
	fix := model.Card{ID: "fix", Objective: "o", Kind: model.KindRepair, Status: model.CardReviewing, Deps: []string{"root"}, Acceptance: []string{"recorded only"}}
	if err := db.CreateCard(ctx, &fix); err != nil {
		t.Fatal(err)
	}
	attempt := model.Attempt{ID: "fix-attempt", Card: fix.ID, HeadCommit: tip1, EndedAt: time.Now(), Outcome: model.OutcomePassed}
	if err := db.CreateAttempt(ctx, &attempt); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, attempt, matchingSummary(attempt, []harvest.AcceptanceResult{{Command: "recorded only", Exit: 0}}))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	ev := inspectEvidence(t, home, fix.ID)
	if ev.Verify.Result != "verified" || ev.AttemptHead != tip1 || ev.CandidateHead != tip1 {
		t.Fatalf("repair candidate did not follow the root tip: %+v", ev)
	}
	assertEvidenceReceipt(t, home, fix.ID, ev)

	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v2")
	tip2 := gitRev(t, repo, "HEAD")
	if tip2 == tip1 {
		t.Fatal("root branch did not advance")
	}
	ev = inspectEvidence(t, home, fix.ID)
	code, out, diagnostic := runMain(t, "--home", home, "verify", fix.ID, "--json")
	var view verifyView
	if code != 0 || diagnostic != "" || json.Unmarshal([]byte(out), &view) != nil || view.Result != "verified" || view.Head != tip1 {
		t.Fatalf("verify changed after the candidate moved: code=%d out=%s diag=%s", code, out, diagnostic)
	}
	if ev.Verify.Result != "verified" || ev.AttemptHead != tip1 || ev.CandidateHead != tip2 || ev.ReviewVerdict != "" ||
		!attentionHas(ev, attentionCandidateChanged) {
		t.Fatalf("moved candidate was folded into the attempt: %+v", ev)
	}
	assertEvidenceReceipt(t, home, fix.ID, ev)
	assertVerifyJSONKeys(t, out)
}

func inspectEvidence(t *testing.T, home, id string) RecordedEvidence {
	t.Helper()
	var got RecordedEvidence
	var readErr error
	err := store.InspectClean(filepath.Join(home, "cardex.db"), func(db *store.Store) {
		readErr = db.WithTx(context.Background(), func(ctx context.Context) error {
			var err error
			got, err = inspectRecordedEvidence(ctx, db, home, id)
			return err
		})
	})
	if err != nil || readErr != nil {
		t.Fatalf("inspect %s: %v %v", id, err, readErr)
	}
	return got
}

func matchingSummary(attempt model.Attempt, acceptance []harvest.AcceptanceResult) harvest.Summary {
	return harvest.Summary{
		AttemptID: attempt.ID, Match: true,
		BaseCommit: attempt.BaseCommit, HeadCommit: attempt.HeadCommit,
		Channel: attempt.Route.Channel, Model: attempt.Route.Model,
		Acceptance: acceptance,
	}
}

func writeAttemptSummary(t *testing.T, home string, attempt model.Attempt, summary harvest.Summary) {
	t.Helper()
	path := harvest.SummaryPath(home, attempt)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertEvidenceReceipt(t *testing.T, home, id string, ev RecordedEvidence) {
	t.Helper()
	args := []string{"--home", home, "--json", "card", "show", id, "--receipt", "--evidence"}
	code, out, diag := runMain(t, args...)
	if code != 0 || diag != "" {
		t.Fatalf("evidence receipt %s: code=%d out=%s diag=%s", id, code, out, diag)
	}
	var got []evidenceReceipt
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("evidence receipt rows: %+v", got)
	}
	row := got[0]
	if row.Version != evidenceReceiptVersion || row.ID != id || row.VerifyResult != ev.Verify.Result ||
		row.AcceptanceState != ev.AcceptanceState || row.AcceptanceTotal != ev.Verify.AcceptanceCount ||
		row.AcceptanceFailed != ev.Verify.AcceptanceFailed || row.AcceptanceMissing != ev.Verify.AcceptanceMissing ||
		row.AttemptID != ev.Latest.ID || row.AttemptIndex != ev.Latest.Index || row.AttemptState != evidenceAttemptState(ev.Latest) || row.Outcome != ev.Latest.Outcome ||
		row.BaseCommit != ev.Latest.BaseCommit || row.AttemptHead != ev.AttemptHead || row.CandidateHead != ev.CandidateHead ||
		row.ReviewVerdict != ev.ReviewVerdict || row.ReviewState != ev.ReviewState || row.ReviewHead != ev.ReviewHead ||
		row.PendingQuestionID != ev.PendingQuestionID || row.Merged != (ev.Card.Status == model.CardMerged) ||
		row.VerifyResult == "verified" && ev.Verify.Result != "verified" {
		t.Fatalf("receipt %+v does not match evidence %+v", row, ev)
	}
	if !sameStrings(row.Attention, ev.Attention) {
		t.Fatalf("receipt attention %v, evidence %v", row.Attention, ev.Attention)
	}
	if ev.ReviewPhase == "skipped" {
		if row.ReviewPhase != "skipped" || row.ReviewRequired == nil || *row.ReviewRequired || row.ReviewVerdict != "" {
			t.Fatalf("skipped review was published as a verdict: %+v", row)
		}
	} else if row.ReviewPhase != "" || row.ReviewRequired != nil {
		t.Fatalf("review policy fields appeared without a skip: %+v", row)
	}
	_, vout, vdiag := runMain(t, "--home", home, "verify", id, "--json")
	var view verifyView
	if vdiag != "" || json.Unmarshal([]byte(vout), &view) != nil || view.Result != row.VerifyResult {
		t.Fatalf("verify and receipt diverged for %s: receipt %q verify %s diag %s", id, row.VerifyResult, vout, vdiag)
	}
}

func attentionHas(ev RecordedEvidence, code string) bool {
	for _, item := range ev.Attention {
		if item == code {
			return true
		}
	}
	return false
}

func assertVerifyJSONKeys(t *testing.T, out string) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"card": true, "status": true, "attempt": true, "outcome": true, "head": true,
		"result": true, "reason": true, "review_state": true,
		"acceptance_count": true, "acceptance_missing": true, "acceptance_failed": true,
	}
	for key := range raw {
		if !allowed[key] {
			t.Fatalf("verify JSON gained %s in %s", key, out)
		}
	}
}
