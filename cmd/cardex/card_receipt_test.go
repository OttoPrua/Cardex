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
		var got []cardReceipt
		must(json.Unmarshal([]byte(run(0, "waiting", "merged", "--receipt", "--json")), &got))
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
