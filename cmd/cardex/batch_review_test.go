package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/proc"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestObjectiveReviewBatchManual(t *testing.T) {
	home, repo := t.TempDir(), t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv(proc.ManagedExecutorEnv, "0")
	initGit(t, repo, "main")
	base := gitRev(t, repo, "main")
	gitCmd(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "integration")
	head := gitRev(t, repo, "main")
	mustHome(t, home, "project", "add", "--id", "p", "--repo", repo)
	mustHome(t, home, "objective", "add", "--id", "batch", "--project", "p", "--title", "batch", "--review", "batch", "--integration-branch", "main")
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	for _, c := range []model.Card{{ID: "dev", Kind: model.KindDev, Status: model.CardMerged}, {ID: "pending", Kind: model.KindDev, Status: model.CardReady}} {
		c.Objective = "batch"
		if err := db.CreateCard(ctx, &c); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(map[string]string{"expected_old_sha": base, "proposed_sha": head})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AppendEvent(ctx, &model.Event{Entity: "card:dev", Type: "merge_success", Data: raw}); err != nil {
		t.Fatal(err)
	}
	obj, err := db.GetObjective(ctx, "batch")
	if err != nil {
		t.Fatal(err)
	}
	obj.IntegrationBranch = "missing"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		code, out, msg := callCLI(t, []string{"--home", home, "objective", "review-batch", "batch"})
		if code == 0 || out != "" || !strings.Contains(msg, "refs/heads/missing") {
			t.Fatalf("missing integration: exit %d out %q error %q", code, out, msg)
		}
	}
	qs, err := db.ListQuestions(ctx, obj.ID)
	if err != nil || len(qs) != 1 || qs[0].Scope != obj.ID || !strings.Contains(qs[0].Text, "refs/heads/missing") {
		t.Fatalf("blocked trigger questions %+v %v", qs, err)
	}
	notice, err := os.ReadFile(filepath.Join(home, "notifications", qs[0].ID+".json"))
	if err != nil || !strings.Contains(string(notice), qs[0].Text) {
		t.Fatalf("missing question notice %q %v", notice, err)
	}
	gitCmd(t, repo, "branch", "missing", base)
	if out := strings.TrimSpace(mustHome(t, home, "objective", "review-batch", "batch")); out != "no batch review queued" {
		t.Fatalf("empty range: %q", out)
	}
	obj.IntegrationBranch = "main"
	if err := db.UpdateObjective(ctx, &obj); err != nil {
		t.Fatal(err)
	}
	first := strings.TrimSpace(mustHome(t, home, "objective", "review-batch", "batch"))
	var got struct {
		Review string `json:"review_card"`
	}
	if err := json.Unmarshal([]byte(mustHome(t, home, "--json", "objective", "review-batch", "batch")), &got); err != nil {
		t.Fatal(err)
	}
	events, err := db.ListEventsByTypes(ctx, model.EventBatchReviewBind)
	if err != nil || len(events) != 1 || first == "" || first != got.Review || events[0].Entity != "card:"+first {
		t.Fatalf("first %q second %q events %+v err %v", first, got.Review, events, err)
	}
}

func TestCardImportRejectsBatchReview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	t.Setenv("GOCACHE", t.TempDir())
	t.Setenv(proc.ManagedExecutorEnv, "0")
	mustHome(t, home, "project", "add", "--id", "p", "--repo", t.TempDir())
	mustHome(t, home, "objective", "add", "--id", "o", "--project", "p", "--title", "test", "--review", "batch")
	file := filepath.Join(t.TempDir(), "cards.json")
	if err := os.WriteFile(file, []byte(`{"version":1,"cards":[{"id":"d","kind":"dev","title":"d","body":"do","review":"batch"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, _, msg := callCLI(t, []string{"--home", home, "card", "import", "--file", file, "--objective", "o", "--apply"})
	if code == 0 || !strings.Contains(msg, "review") {
		t.Fatalf("batch card import %d %q", code, msg)
	}
}
