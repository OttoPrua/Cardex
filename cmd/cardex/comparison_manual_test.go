package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestAPI2ManualManagementImmediateRetirement(t *testing.T) {
	for _, mode := range []string{"cli-withdrawal", "store-answer-aba", "store-parent-delete", "project-root-aba", "settled-display", "cli-verified-confirmation",
		"store-options-aba", "equivalent-choice-set", "store-parent-wording-aba"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			home := t.TempDir()
			db := openBriefDB(t, home)
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Errorf("close fixture store: %v", err)
				}
			})
			repo, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			gitCmd(t, repo, "init", "-b", "main")
			gitCmd(t, repo, "config", "maintenance.auto", "false") // control idle state in this temporary fixture
			commit := func(name string, args ...string) {
				t.Helper()
				gitCmd(t, repo, append([]string{"-c", "user.name=CardeX Fixture", "-c", "user.email=fixture@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", name}, args...)...)
			}
			commit("synthetic baseline", "--allow-empty")
			base := gitRev(t, repo, "main")
			gitCmd(t, repo, "switch", "-c", "integration")
			if err := os.WriteFile(filepath.Join(repo, "marker"), []byte("fixture\n"), 0600); err != nil {
				t.Fatal(err)
			}
			gitCmd(t, repo, "add", "marker")
			commit("synthetic exact")
			gitCmd(t, repo, "switch", "--detach", "main")
			p := model.Project{ID: "fixture-project", RepoPath: repo}
			o := model.Objective{ID: "fixture-objective", Project: p.ID, IntegrationBranch: "integration", Mode: model.ModeAuto, Status: model.ObjectiveActive, FreezeMode: model.FreezeSafe}
			o.Acceptance.Commands = []string{"test -f marker"}
			node := model.DesignNode{ID: "fixture-node", Objective: o.ID, Layer: model.LayerDetail, Status: model.NodeFrozen}
			c := model.Card{ID: "fixture-compare", Objective: o.ID, Kind: model.KindResearch, Status: model.CardReady,
				Title: "fixture comparison", Body: "synthetic question", Channel: "fixture-channel", Model: "fixture-model",
				Requires: []string{model.RequireStrictComparison}}
			for _, err := range []error{db.CreateProject(ctx, &p), db.CreateObjective(ctx, &o), db.CreateNode(ctx, &node), db.CreateCard(ctx, &c)} {
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := db.WithWriteTx(ctx, func(tx context.Context) error { return db.MarkCompatibleCardHeld(tx, c) }); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CARDEX_HOME", home)
			tick := func() {
				t.Helper()
				if err := loop.DevStep(ctx, o.ID); err != nil {
					t.Fatal(err)
				}
			}
			find := func(kind model.QuestionKind) model.Question {
				t.Helper()
				rows, err := db.ListQuestions(ctx, o.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, q := range rows {
					if q.Kind == kind && q.Answer == "" {
						return q
					}
				}
				t.Fatalf("missing pending %s", kind)
				return model.Question{}
			}
			tick()
			parent := find(model.QuestionDone)
			mustHome(t, home, "question", "answer", parent.ID, "approve")
			tick()
			tick()
			manual := find(model.QuestionManualIntegration)
			verifyStatus := func(want string) {
				t.Helper()
				var shown model.Question
				raw := mustHome(t, home, "--json", "question", "show", manual.ID)
				if err := json.Unmarshal([]byte(raw), &shown); err != nil || shown.Answer != want {
					t.Fatalf("stale status %q: %v", shown.Answer, err)
				}
				plain := mustHome(t, home, "question", "list", "--objective", o.ID)
				if !strings.Contains(plain, manual.ID+"\t"+want) || strings.Contains(plain, manual.ID+"\tManual integration required") {
					t.Fatal("plain list exposed an inactive instruction")
				}
			}
			switch mode {
			case "cli-withdrawal":
				mustHome(t, home, "question", "answer", parent.ID, "reject")
				verifyStatus(model.OptionalManualRetired)
				mustHome(t, home, "question", "answer", parent.ID, "approve")
			case "store-answer-aba":
				parent.Answer = "reject"
				if err := db.UpdateQuestion(ctx, &parent); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired)
				parent.Answer = "approve"
				if err := db.UpdateQuestion(ctx, &parent); err != nil {
					t.Fatal(err)
				}
			case "store-options-aba":
				approved, err := db.GetQuestion(ctx, parent.ID)
				if err != nil || approved.Answer != "approve" {
					t.Fatalf("fixture approval missing: %q %v", approved.Answer, err)
				}
				changed := approved
				changed.Options = []string{"reject"}
				if err := db.UpdateQuestion(ctx, &changed); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired) // immediate committed native read
				if err := db.UpdateQuestion(ctx, &approved); err != nil {
					t.Fatal(err)
				}
			case "store-parent-wording-aba":
				approved, err := db.GetQuestion(ctx, parent.ID)
				if err != nil || approved.Answer != "approve" {
					t.Fatalf("fixture approval missing: %q %v", approved.Answer, err)
				}
				reworded := approved
				reworded.Text = "Objective acceptance passed at exact integration commit " + gitRev(t, repo, "integration") +
					"; approve this commit for a local primary fast-forward."
				if reworded.Text == approved.Text {
					t.Fatal("fixture did not change original human-only wording")
				}
				if err := db.UpdateQuestion(ctx, &reworded); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired)
				if err := db.UpdateQuestion(ctx, &approved); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired)
				gitCmd(t, repo, "switch", "main")
				gitCmd(t, repo, "merge", "--ff-only", "integration")
				if code, _, _ := runMain(t, "--home", home, "question", "answer", manual.ID, "confirm"); code != 1 {
					t.Fatal("restored original wording revived the earlier approval despite successful local landing")
				}
				tick()
				if current, err := db.GetObjective(ctx, o.ID); err != nil || current.Status != model.ObjectiveDoneCandidate {
					t.Fatalf("stale authority completed objective: %s %v", current.Status, err)
				}
				return
			case "equivalent-choice-set":
				approved, err := db.GetQuestion(ctx, parent.ID)
				if err != nil || approved.Answer != "approve" {
					t.Fatalf("fixture approval missing: %q %v", approved.Answer, err)
				}
				approved.Options = []string{"reject", "approve", "approve"}
				if err := db.UpdateQuestion(ctx, &approved); err != nil {
					t.Fatal(err)
				}
				if q, err := db.GetQuestion(ctx, manual.ID); err != nil || q.Answer != "" {
					t.Fatalf("choice ordering or duplication revoked unchanged authority: %q %v", q.Answer, err)
				}
				gitCmd(t, repo, "switch", "main")
				gitCmd(t, repo, "merge", "--ff-only", "integration")
				mustHome(t, home, "question", "answer", manual.ID, "confirm")
				tick()
				current, err := db.GetObjective(ctx, o.ID)
				if err != nil || current.Status != model.ObjectiveDone {
					t.Fatalf("equivalent available options blocked completion: %s %v", current.Status, err)
				}
				return
			case "store-parent-delete":
				saved, err := db.GetQuestion(ctx, parent.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.DeleteQuestion(ctx, parent.ID); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired)
				if err := db.CreateQuestion(ctx, &saved); err != nil {
					t.Fatal(err)
				}
			case "project-root-aba":
				p.WorktreeRoot = filepath.Join(home, "changed-root")
				if err := db.UpdateProject(ctx, &p); err != nil {
					t.Fatal(err)
				}
				verifyStatus(model.OptionalManualRetired)
				p.WorktreeRoot = ""
				if err := db.UpdateProject(ctx, &p); err != nil {
					t.Fatal(err)
				}
			case "settled-display":
				mustHome(t, home, "question", "answer", manual.ID, "reject")
				verifyStatus("reject")
				got, err := db.GetQuestion(ctx, manual.ID)
				if err != nil || got.Text != manual.Text {
					t.Fatal("display rewrote history")
				}
				return
			case "cli-verified-confirmation":
				for _, text := range []string{base, gitRev(t, repo, "integration"), "Fast-forward only", "Stop and recheck if the current primary differs"} {
					if !strings.Contains(manual.Text, text) {
						t.Fatalf("manual handoff lacked exact actionable context %q", text)
					}
				}
				code, _, stderr := runMain(t, "--home", home, "question", "answer", manual.ID, "confirm")
				q, err := db.GetQuestion(ctx, manual.ID)
				if code != 1 || err != nil || q.Answer != "" || !strings.Contains(stderr, "exact local integration is not currently verified") ||
					gitRev(t, repo, "main") != base {
					t.Fatalf("premature native confirmation was not read-only: %d %q %v %s", code, q.Answer, err, stderr)
				}
				gitCmd(t, repo, "switch", "main")
				gitCmd(t, repo, "merge", "--ff-only", "integration")
				tick()
				current, err := db.GetObjective(ctx, o.ID)
				if err != nil || current.Status != model.ObjectiveDoneCandidate {
					t.Fatalf("local landing without native confirmation completed: %s %v", current.Status, err)
				}
				mustHome(t, home, "question", "answer", manual.ID, "confirm")
				verifyStatus("confirm")
				tick()
				current, err = db.GetObjective(ctx, o.ID)
				if err != nil || current.Status != model.ObjectiveDone || gitRev(t, repo, "main") != gitRev(t, repo, "integration") {
					t.Fatalf("valid post-landing CLI confirmation did not complete: %s %v", current.Status, err)
				}
				return
			}
			verifyStatus(model.OptionalManualRetired)
			code, _, _ := runMain(t, "--home", home, "question", "answer", manual.ID, "confirm")
			current, err := db.GetObjective(ctx, o.ID)
			if code != 1 || err != nil || current.Status != model.ObjectiveDoneCandidate || gitRev(t, repo, "main") != base {
				t.Fatalf("withdrawal/rebind before any tick was not fail-closed: %d %v", code, err)
			}
		})
	}
}
