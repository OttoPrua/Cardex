package prompt

import (
	"context"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRebasePromptInjectsExactConflictFiles(t *testing.T) {
	ctx := context.Background()
	body := "conflict_files:\n- internal/merge/queue.go\n- a.txt\n\nfile: internal/merge/queue.go\n<<<<<<< ours\nsecret hunk\n=======\nother\n>>>>>>> theirs\n"
	out := mustBuild(t, ctx, Input{
		Card: model.Card{
			Kind: model.KindRebase, Title: "rebase", Body: body, ReworkNote: body,
		},
		Objective: model.Objective{ID: "obj"},
		Context:   "CTX\n",
	})
	for _, want := range []string{"internal/merge/queue.go", "a.txt", "冲突文件", "合并冲突", "## 结论"} {
		if !strings.Contains(out, want) {
			t.Fatalf("rebase prompt missing %q\n%s", want, out)
		}
	}
	for _, leak := range []string{"<<<<<<<", "=======", ">>>>>>>", "secret hunk", "{{conflict_files}}", "{{", "}}"} {
		if strings.Contains(out, leak) {
			t.Fatalf("rebase prompt leaked %q\n%s", leak, out)
		}
	}
}

func TestRebasePromptUsesExplicitConflictFiles(t *testing.T) {
	out := mustBuild(t, context.Background(), Input{
		Card:          model.Card{Kind: model.KindRebase, Title: "rebase", Body: "manual rebase"},
		ConflictFiles: []string{"pkg/conflict.go", "pkg/conflict.go", " other.txt "},
		Objective:     model.Objective{ID: "obj"},
		Context:       "CTX\n",
	})
	if !strings.Contains(out, "- pkg/conflict.go\n") || !strings.Contains(out, "- other.txt\n") {
		t.Fatalf("explicit conflict files missing\n%s", out)
	}
	if strings.Count(out, "pkg/conflict.go") != 1 {
		t.Fatalf("duplicate conflict path was not bounded\n%s", out)
	}
}

func TestRebasePromptLegacyEmptyConflictList(t *testing.T) {
	out := mustBuild(t, context.Background(), Input{
		Card:      model.Card{Kind: model.KindRebase, Title: "rebase", Body: "manual rebase without recorded files"},
		Objective: model.Objective{ID: "obj"},
		Context:   "CTX\n",
	})
	if strings.Contains(out, "{{") || strings.Contains(out, "}}") || strings.Contains(out, "conflict_files:") {
		t.Fatalf("legacy rebase prompt has broken placeholders\n%s", out)
	}
	if !strings.Contains(out, "冲突文件列表未记录") || !strings.Contains(out, "合并冲突") {
		t.Fatalf("legacy rebase prompt missing fallback\n%s", out)
	}
	preface, err := Preface(model.KindRebase)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preface, "{{") || strings.Contains(preface, "}}") {
		t.Fatalf("legacy preface has broken placeholders\n%s", preface)
	}
	if !strings.HasPrefix(out, preface) {
		t.Fatalf("legacy rebase prompt does not start with rendered preface\n%s", out)
	}
}

func TestConflictFilesFromCardParsesLegacyFileLines(t *testing.T) {
	card := model.Card{
		Kind: model.KindRebase,
		Body: "file: a.txt\n<<<<<<<\nfile: dir/b.go\n",
	}
	got := ConflictFilesFromCard(card)
	if len(got) != 2 || got[0] != "a.txt" || got[1] != "dir/b.go" {
		t.Fatalf("legacy parse %v", got)
	}
	empty := ConflictFilesFromCard(model.Card{Kind: model.KindRebase, Body: "manual"})
	if len(empty) != 0 {
		t.Fatalf("manual card files %v", empty)
	}
}
