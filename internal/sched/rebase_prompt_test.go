package sched

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestWritePromptInjectsRebaseConflictFiles(t *testing.T) {
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(t.Context(), objID)
	if err != nil {
		t.Fatal(err)
	}
	body := "conflict_files:\n- a.txt\n- dir/b.go\n\nfile: a.txt\n<<<<<<< ours\nhunk\n=======\nother\n>>>>>>> theirs\n"
	card := model.Card{
		ID: "rb-c1", Objective: obj.ID, Kind: model.KindRebase, Title: "rebase c1",
		Body: body, ReworkNote: body, Tier: model.TierT2, Status: model.CardReady,
	}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	attempt := model.Attempt{
		ID: "a-rb-c1", Card: card.ID, Worktree: repo, BaseCommit: rev(t, repo, "HEAD"),
		PromptPath: filepath.Join(home, "attempts", "a-rb-c1", "prompt.txt"),
	}
	if err := r.writePrompt(t.Context(), db, card, obj, model.Project{RepoPath: repo}, &attempt); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(attempt.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(text)
	for _, want := range []string{"- a.txt", "- dir/b.go", "冲突文件", "合并冲突"} {
		if !strings.Contains(out, want) {
			t.Fatalf("rebase prompt missing %q\n%s", want, out)
		}
	}
	for _, leak := range []string{"<<<<<<<", "=======", ">>>>>>>", "{{conflict_files}}"} {
		if strings.Contains(out, leak) {
			t.Fatalf("rebase prompt leaked %q\n%s", leak, out)
		}
	}
}

func TestWritePromptLegacyRebaseWithoutConflictFiles(t *testing.T) {
	home, db, repo := newHome(t)
	_, objID := seedRepo(t, db, repo, "true")
	obj, err := db.GetObjective(t.Context(), objID)
	if err != nil {
		t.Fatal(err)
	}
	card := model.Card{
		ID: "rb-legacy", Objective: obj.ID, Kind: model.KindRebase, Title: "manual rebase",
		Body: "manual rebase card", Tier: model.TierT2, Status: model.CardReady,
	}
	if err := db.CreateCard(t.Context(), &card); err != nil {
		t.Fatal(err)
	}
	r := New(home)
	attempt := model.Attempt{
		ID: "a-rb-legacy", Card: card.ID, Worktree: repo, BaseCommit: rev(t, repo, "HEAD"),
		PromptPath: filepath.Join(home, "attempts", "a-rb-legacy", "prompt.txt"),
	}
	if err := r.writePrompt(t.Context(), db, card, obj, model.Project{RepoPath: repo}, &attempt); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(attempt.PromptPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(text)
	if strings.Contains(out, "{{") || strings.Contains(out, "}}") {
		t.Fatalf("legacy rebase prompt has broken placeholders\n%s", out)
	}
	if !strings.Contains(out, "冲突文件列表未记录") {
		t.Fatalf("legacy rebase prompt missing fallback\n%s", out)
	}
}
