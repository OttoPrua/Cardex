package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestCardShowReceipt(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	path := filepath.Join(home, "cardex.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home}))
	must(db.CreateObjective(ctx, &model.Objective{
		ID: "o", Project: "p", Title: "Objective", Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}))
	for _, card := range []model.Card{
		{ID: "merged", Title: "Merged", Kind: model.KindDev, Status: model.CardMerged},
		{ID: "review", Title: "Review", Kind: model.KindReview, Status: model.CardDone, Deps: []string{"merged"}},
		{ID: "waiting", Title: "Waiting", Kind: model.KindDev, Status: model.CardNeedsInput},
	} {
		card.Objective = "o"
		must(db.CreateCard(ctx, &card))
	}
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	now := time.Now().UTC()
	for _, a := range []model.Attempt{
		{ID: "z-old", Card: "merged", Index: 0, Outcome: model.OutcomeTestsFailed},
		{ID: "a-final", Card: "merged", Index: 1, BaseCommit: base, HeadCommit: head,
			StartedAt: now.Add(-4 * time.Minute), EndedAt: now.Add(-3 * time.Minute), Outcome: model.OutcomePassed},
		{ID: "r-pass", Card: "review", BaseCommit: head,
			StartedAt: now.Add(-2 * time.Minute), EndedAt: now.Add(-time.Minute), Outcome: model.OutcomePassed},
	} {
		must(db.CreateAttempt(ctx, &a))
	}
	for _, q := range []model.Question{
		{ID: "answered", Answer: "yes"},
		{ID: "pending"},
	} {
		q.Objective, q.Scope, q.ScopeKind = "o", "waiting", "card"
		q.Kind, q.Text, q.Options = model.QuestionCustom, "Choose", []string{"yes"}
		must(db.CreateQuestion(ctx, &q))
	}
	coord := harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: base, Head: head}
	event, err := json.Marshal(map[string]any{
		"review_card_id": "review", "review_attempt_id": "r-pass", "verdict": "pass", "verdict_coordinate": coord,
	})
	must(err)
	must(db.AppendEvent(ctx, &model.Event{Entity: "card:merged", Type: "review_verdict", TS: now, Data: event}))
	must(db.Close())
	pack, err := json.Marshal(harvest.ShortEvidencePack{
		Version: harvest.ShortEvidenceVersion, Attempt: "a-final", Card: "merged", Kind: model.KindDev,
		Base: base, Head: head, Checks: []harvest.ShortCheck{}, Paths: []string{},
		Unverified: []harvest.UnverifiedItem{}, Verdict: coord,
	})
	must(err)
	writeShowFile(t, home, "a-final", harvest.ShortEvidenceName, string(pack))
	writeShowFile(t, home, "a-final", "result.md", "\uFEFF## 结论\r\n\r\n本卡完成\r\n不返回这行。\r\n")
	writeShowFile(t, home, "z-old", "result.md", "## 结论\n旧结果")
	run := func(wantCode int, args ...string) string {
		t.Helper()
		var out, errb bytes.Buffer
		if code := Main(append([]string{"--home", home, "card", "show"}, args...), &out, &errb); code != wantCode {
			t.Fatalf("code %d want %d; stdout %q stderr %q", code, wantCode, out.String(), errb.String())
		}
		return out.String()
	}
	t.Run("multi-card ordering and fields", func(t *testing.T) {
		out := run(0, "waiting", "merged", "--receipt", "--json")
		if off := run(0, "waiting", "merged", "--receipt", "--evidence=false", "--json"); off != out {
			t.Fatalf("--evidence=false changed the receipt\nplain %s\noff %s", out, off)
		}
		var raw []map[string]json.RawMessage
		must(json.Unmarshal([]byte(out), &raw))
		for _, row := range raw {
			if len(row) != 8 || row["id"] == nil || row["status"] == nil || row["outcome"] == nil ||
				row["review_verdict"] == nil || row["review_head"] == nil || row["merged"] == nil ||
				row["summary_first_line"] == nil || row["pending_question_id"] == nil {
				t.Fatalf("legacy receipt fields changed: %s", out)
			}
		}
		var got []cardReceipt
		must(json.Unmarshal([]byte(out), &got))
		want := []cardReceipt{
			{ID: "waiting", Status: model.CardNeedsInput, ReviewVerdict: "unknown", ReviewHead: "unknown", PendingQuestionID: "pending"},
			{ID: "merged", Status: model.CardMerged, Outcome: model.OutcomePassed, ReviewVerdict: "pass",
				ReviewHead: head, Merged: true, SummaryFirstLine: "本卡完成"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v; want %+v", got, want)
		}
	})
	t.Run("bound verdict reports head before merge", func(t *testing.T) {
		withDB(t, home, func(db *store.Store) {
			card, err := db.GetCard(ctx, "merged")
			must(err)
			card.Status = model.CardMergeQueued
			must(db.UpdateCard(ctx, &card))
		})
		t.Cleanup(func() {
			withDB(t, home, func(db *store.Store) {
				card, err := db.GetCard(ctx, "merged")
				must(err)
				card.Status = model.CardMerged
				must(db.UpdateCard(ctx, &card))
			})
		})
		var got []cardReceipt
		must(json.Unmarshal([]byte(run(0, "merged", "--receipt", "--json")), &got))
		if len(got) != 1 || got[0].Status != model.CardMergeQueued || got[0].Merged ||
			got[0].ReviewVerdict != "pass" || got[0].ReviewHead != head {
			t.Fatalf("receipt %+v", got)
		}
	})
	t.Run("damaged pack does not report a head", func(t *testing.T) {
		writeShowFile(t, home, "a-final", harvest.ShortEvidenceName, "{")
		var got []cardReceipt
		must(json.Unmarshal([]byte(run(0, "merged", "--receipt", "--json")), &got))
		if len(got) != 1 || got[0].ReviewVerdict != "pass" || got[0].ReviewHead != "unknown" {
			t.Fatalf("receipt %+v", got)
		}
	})
	t.Run("default and invalid modes", func(t *testing.T) {
		if got := run(0, "merged"); got != "merged\tMerged\n" {
			t.Fatalf("default output %q", got)
		}
		if out := run(2, "waiting", "merged", "--json"); out != "" {
			t.Fatalf("multiple cards without receipts: %q", out)
		}
		run(2, "merged", "--receipt")
		run(2, "merged", "--brief", "--receipt", "--json")
		if out := run(1, "merged", "missing", "--receipt", "--json"); out != "" {
			t.Fatalf("partial receipt %q", out)
		}
	})
	t.Run("no database write", func(t *testing.T) {
		before, err := os.ReadFile(path)
		must(err)
		run(0, "merged", "--receipt", "--json", "--origin", "file:receipt")
		after, err := os.ReadFile(path)
		must(err)
		if !bytes.Equal(before, after) {
			t.Fatal("receipt modified the database")
		}
		for _, sidecar := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(path + sidecar); !os.IsNotExist(err) {
				t.Fatalf("unexpected sidecar %s: %v", sidecar, err)
			}
		}
	})
	t.Run("does not create an absent home", func(t *testing.T) {
		absent := filepath.Join(home, "absent")
		var out, errb bytes.Buffer
		if code := Main([]string{"--home", absent, "card", "show", "merged", "--receipt", "--json"}, &out, &errb); code != 1 {
			t.Fatalf("code %d stdout %q stderr %q", code, out.String(), errb.String())
		}
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("receipt touched absent home: %v", err)
		}
	})
}

func TestCardShowEvidenceReceipt(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	dbPath := filepath.Join(home, "cardex.db")
	marker := filepath.Join(home, "acceptance-ran")
	command := "touch " + marker
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: home}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o", Project: "p", Title: "Evidence", Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}); err != nil {
		t.Fatal(err)
	}
	dev := model.Card{ID: "dev", Objective: "o", Title: "Dev", Kind: model.KindDev, Status: model.CardReviewing, Acceptance: []string{command}}
	plain := model.Card{ID: "plain", Objective: "o", Title: "Plain", Kind: model.KindDev, Status: model.CardDone}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &plain); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := model.Attempt{
		ID: "attempt-old", Card: dev.ID, Index: 0,
		StartedAt: now.Add(-2 * time.Hour), EndedAt: now.Add(-time.Hour), Outcome: model.OutcomePassed,
	}
	if err := db.CreateAttempt(ctx, &old); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, old, matchingSummary(old, []harvest.AcceptanceResult{{Command: command, Exit: 0}}))
	writeShowFile(t, home, old.ID, "result.md", "## 结论\n旧结果不该当成当前结果\n")
	running := model.Attempt{ID: "attempt-new", Card: dev.ID, Index: 1, StartedAt: now}
	if err := db.CreateAttempt(ctx, &running); err != nil {
		t.Fatal(err)
	}
	skip := model.Card{ID: "held", Objective: "o", Title: "Held", Kind: model.KindDev, Status: model.CardDone}
	if err := db.CreateCard(ctx, &skip); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{"card": "held", "reason": "disabled"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{
		ID: "skip-held", Entity: "card:held", Type: "review_skipped", TS: now, Data: raw,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	load := func(wantCode int, ids ...string) (string, []evidenceReceipt) {
		t.Helper()
		args := append([]string{"--home", home, "--json", "card", "show"}, ids...)
		args = append(args, "--receipt", "--evidence")
		code, out, errb := runMain(t, args...)
		if code != wantCode {
			t.Fatalf("code %d want %d; stdout %q stderr %q", code, wantCode, out, errb)
		}
		if wantCode != 0 {
			return out, nil
		}
		var got []evidenceReceipt
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		return out, got
	}
	out, got := load(0, "plain", "dev")
	if len(got) != 2 || got[0].ID != "plain" || got[1].ID != "dev" {
		t.Fatalf("order %+v", got)
	}
	var rawRows []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &rawRows); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"version", "id", "status", "attempt_id", "attempt_index", "attempt_state", "outcome",
		"base_commit", "attempt_head", "candidate_head", "acceptance_state", "acceptance_total",
		"acceptance_failed", "acceptance_missing", "verify_result", "review_verdict", "review_head",
		"review_state", "merged", "pending_question_id", "attention", "summary_first_line",
	} {
		if _, ok := rawRows[1][key]; !ok {
			t.Fatalf("evidence receipt missing %s in %s", key, out)
		}
	}
	runningRow := got[1]
	if runningRow.AttemptID != running.ID || runningRow.AttemptState != "unsettled" || runningRow.Outcome != "" ||
		runningRow.VerifyResult == "verified" || runningRow.VerifyResult != "incomplete" ||
		runningRow.SummaryFirstLine != "" || runningRow.AcceptanceState != acceptancePending ||
		!receiptHas(runningRow, attentionLatestUnsettled) {
		t.Fatalf("running attempt reused historical success: %+v", runningRow)
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("evidence receipt executed acceptance: %v", err)
	}
	_, held := load(0, "held")
	if len(held) != 1 || held[0].ReviewPhase != "skipped" || held[0].ReviewRequired == nil || *held[0].ReviewRequired ||
		held[0].ReviewVerdict != "" || held[0].ReviewState == "unknown" || held[0].VerifyResult == "verified" {
		t.Fatalf("skip was published as a review conclusion: %+v", held)
	}

	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	load(0, "dev", "--origin", "file:evidence")
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("evidence receipt modified the database")
	}
	if partial, _ := load(1, "dev", "missing"); partial != "" {
		t.Fatalf("partial evidence receipt %q", partial)
	}
	if code, out, _ := runMain(t, "--home", home, "card", "show", "dev", "--evidence"); code != 2 || out != "" {
		t.Fatalf("evidence without receipt: code=%d out=%q", code, out)
	}
	if code, out, _ := runMain(t, "--home", home, "card", "show", "dev", "--receipt", "--evidence"); code != 2 || out != "" {
		t.Fatalf("evidence without json: code=%d out=%q", code, out)
	}
	absent := filepath.Join(home, "absent")
	if code, out, _ := runMain(t, "--home", absent, "--json", "card", "show", "dev", "--receipt", "--evidence"); code != 1 || out != "" {
		t.Fatalf("absent home code=%d out=%q", code, out)
	}
	if _, err := os.Stat(absent); !os.IsNotExist(err) {
		t.Fatalf("evidence receipt touched absent home: %v", err)
	}
}

func TestCardShowEvidenceReceiptCandidate(t *testing.T) {
	ctx := context.Background()
	home, repo := t.TempDir(), t.TempDir()
	initGit(t, repo, "main")
	base := gitRev(t, repo, "HEAD")
	gitCmd(t, repo, "checkout", "-b", "cardex/o/c/dev")
	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v1")
	head1 := gitRev(t, repo, "HEAD")

	db := openBriefDB(t, home)
	if err := db.CreateProject(ctx, &model.Project{ID: "p", RepoPath: repo}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateObjective(ctx, &model.Objective{
		ID: "o", Project: "p", Title: "Candidate", Status: model.ObjectiveActive,
		Mode: model.ModeManual, FreezeMode: model.FreezeSafe,
	}); err != nil {
		t.Fatal(err)
	}
	dev := model.Card{ID: "dev", Objective: "o", Kind: model.KindDev, Status: model.CardMergeQueued, Acceptance: []string{"recorded only"}}
	review := model.Card{ID: "rv", Objective: "o", Kind: model.KindReview, Status: model.CardDone, Deps: []string{"dev"}}
	if err := db.CreateCard(ctx, &dev); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateCard(ctx, &review); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	author := model.Attempt{
		ID: "author-1", Card: dev.ID, Index: 0, BaseCommit: base, HeadCommit: head1,
		StartedAt: baseTime.Add(-5 * time.Second), EndedAt: baseTime.Add(-4 * time.Second), Outcome: model.OutcomePassed,
	}
	if err := db.CreateAttempt(ctx, &author); err != nil {
		t.Fatal(err)
	}
	writeAttemptSummary(t, home, author, matchingSummary(author, []harvest.AcceptanceResult{{Command: "recorded only", Exit: 0}}))
	reviewAttempt := model.Attempt{
		ID: "rev-1", Card: review.ID, Index: 0, BaseCommit: head1, Outcome: model.OutcomePassed,
		StartedAt: baseTime.Add(time.Second), EndedAt: baseTime.Add(2 * time.Second),
	}
	if err := db.CreateAttempt(ctx, &reviewAttempt); err != nil {
		t.Fatal(err)
	}
	appendReceiptEvent := func(id, entity, kind string, ts time.Time, data any) {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AppendEvent(ctx, &model.Event{ID: id, Entity: entity, Type: kind, TS: ts, Data: raw}); err != nil {
			t.Fatal(err)
		}
	}
	appendReceiptEvent("plan-rv", "card:dev", "review_planned", baseTime, map[string]string{
		"card": "dev", "review": "rv", "mode": "review", "tier": "T3", "reason": "synthetic risk",
	})
	appendReceiptEvent("pin-rev-1", "attempt:rev-1", model.ReviewSubjectEvent, baseTime.Add(time.Second), model.PinnedReviewSubject{Subject: "dev"})
	appendReceiptEvent("v1", "card:dev", "review_verdict", baseTime.Add(4*time.Second), map[string]any{
		"review_card_id": "rv", "review_attempt_id": "rev-1", "verdict": "pass",
		"verdict_coordinate": harvest.VerdictCoordinate{Status: harvest.VerdictBound, Base: base, Head: head1},
	})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	load := func() evidenceReceipt {
		t.Helper()
		code, out, errb := runMain(t, "--home", home, "--json", "card", "show", "dev", "--receipt", "--evidence")
		if code != 0 || errb != "" {
			t.Fatalf("receipt code=%d out=%s err=%s", code, out, errb)
		}
		var got []evidenceReceipt
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("rows %+v", got)
		}
		return got[0]
	}
	current := load()
	if current.VerifyResult != "verified" || current.ReviewVerdict != "pass" || current.ReviewState != store.VerdictStateCurrent ||
		current.AttemptHead != head1 || current.CandidateHead != head1 || current.Outcome != model.OutcomePassed {
		t.Fatalf("current candidate was not verified: %+v", current)
	}

	if err := os.WriteFile(filepath.Join(repo, "work.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "add", "work.txt")
	gitCmd(t, repo, "commit", "-m", "v2")
	head2 := gitRev(t, repo, "HEAD")
	moved := load()
	if moved.VerifyResult != "verified" || moved.ReviewVerdict != "" || moved.ReviewState != store.VerdictStateStale ||
		moved.AttemptHead != head1 || moved.CandidateHead != head2 ||
		!receiptHas(moved, attentionCandidateChanged) || !receiptHas(moved, attentionReviewStale) {
		t.Fatalf("moved candidate reused the old review: %+v", moved)
	}

	db = openBriefDB(t, home)
	stored, err := db.GetCard(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	stored.Status = model.CardMerged
	if err := db.UpdateCard(ctx, &stored); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	gitCmd(t, repo, "checkout", "main")
	gitCmd(t, repo, "branch", "-D", "cardex/o/c/dev")
	gone := load()
	if gone.Merged != true || gone.VerifyResult != "verified" || gone.AttemptHead != head1 || gone.CandidateHead != "" ||
		gone.ReviewVerdict != "" || gone.ReviewState == store.VerdictStateCurrent ||
		!receiptHas(gone, attentionCandidateUnresolved) {
		t.Fatalf("deleted branch reused a candidate or a review conclusion: %+v", gone)
	}

	db = openBriefDB(t, home)
	appendReceiptEvent("skip-dev", "card:dev", "review_skipped", baseTime.Add(10*time.Second), map[string]string{"card": "dev", "reason": "disabled"})
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	skipped := load()
	if skipped.ReviewPhase != "skipped" || skipped.ReviewRequired == nil || *skipped.ReviewRequired ||
		skipped.ReviewVerdict != "" || skipped.VerifyResult != "verified" {
		t.Fatalf("explicit skip reused the old pass: %+v", skipped)
	}
}

func receiptHas(row evidenceReceipt, code string) bool {
	for _, item := range row.Attention {
		if item == code {
			return true
		}
	}
	return false
}

func TestCardShowReceiptTemplateSummary(t *testing.T) {
	for _, test := range []struct {
		name         string
		kind         model.CardKind
		result, want string
	}{
		{"research", model.KindResearch, "## 事实\n\n### Q1\n结论：找到了定义\n证据：a.go:1", "结论：找到了定义"},
		{"backlog", model.KindBacklog, "## backlog\n\n整理导入说明\n第二行", "整理导入说明"},
		{"uppercase backlog", model.KindBacklog, "## BACKLOG\n\n整理导入说明", "整理导入说明"},
		{"tab backlog", model.KindBacklog, "##\tBacklog\n\n整理导入说明", "整理导入说明"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			writeShowFile(t, home, "a", "result.md", test.result)
			if got := receiptSummaryLine(home, model.Attempt{ID: "a"}, test.kind); got != test.want {
				t.Fatalf("summary %q, want %q", got, test.want)
			}
		})
	}
}
