package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

func TestQuestionPendingAndBatchAnswer(t *testing.T) {
	home := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", t.TempDir())
	for _, id := range []string{"o1", "o2"} {
		mustHome(t, home, "objective", "add", "--id", id, "--project", "p1", "--title", id)
	}
	withDB(t, home, func(db *store.Store) {
		for _, row := range []struct{ id, obj, answer string }{
			{"q-a", "o1", ""}, {"q-b", "o1", ""}, {"q-old", "o1", "approve"}, {"q-other", "o2", ""},
		} {
			q := model.Question{ID: row.id, Objective: row.obj, Kind: model.QuestionCustom, Text: row.id,
				Options: []string{"approve", "reject"}, Answer: row.answer}
			if err := db.CreateQuestion(context.Background(), &q); err != nil {
				t.Fatal(err)
			}
		}
	})
	check := func(out string, want []string) {
		t.Helper()
		var got []model.Question
		if err := json.Unmarshal([]byte(out), &got); err != nil || got == nil || len(got) != len(want) {
			t.Fatalf("wanted %v, got %s (%v)", want, out, err)
		}
		for i := range want {
			if got[i].ID != want[i] {
				t.Fatalf("wanted %v, got %s", want, out)
			}
		}
	}
	check(mustHome(t, home, "question", "list", "--objective", "o1", "--json"), []string{"q-a", "q-b", "q-old"})
	check(mustHome(t, home, "question", "list", "--objective", "o1", "--pending", "--json"), []string{"q-a", "q-b"})
	file := filepath.Join(t.TempDir(), "answers.json")
	batch := func(body string) (int, string, string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return callCLI(t, []string{"--home", home, "question", "answer", "--file", file, "--json"})
	}
	code, _, stderr := batch(`[{"id":"q-a","option":"approve"},{"id":"q-a","option":"reject"}]`)
	if code != 1 || !strings.Contains(stderr, "repeats question") {
		t.Fatalf("duplicate: %d %s", code, stderr)
	}
	check(mustHome(t, home, "question", "list", "--objective", "o1", "--pending", "--json"), []string{"q-a", "q-b"})
	code, out, stderr := batch(`[{"id":"q-b","option":"approve"},{"id":"q-a","option":"invalid"},{"id":"q-other","option":"reject"}]`)
	if code != 1 || !strings.Contains(stderr, "1 saved") || !strings.Contains(stderr, "not one of the stored choices") {
		t.Fatalf("invalid option: %d %s %s", code, out, stderr)
	}
	check(out, []string{"q-b"})
	check(mustHome(t, home, "question", "list", "--objective", "o1", "--pending", "--json"), []string{"q-a"})
	code, out, stderr = batch(`[{"id":"q-other","option":"reject"},{"id":"q-a","option":"approve"}]`)
	if code != 0 {
		t.Fatalf("batch: %d %s %s", code, out, stderr)
	}
	check(out, []string{"q-other", "q-a"})
	check(mustHome(t, home, "question", "list", "--objective", "o1", "--pending", "--json"), nil)
	check(mustHome(t, home, "question", "list", "--objective", "o2", "--pending", "--json"), nil)
}

func TestQuestionAnswerPreservesLiteralFileOption(t *testing.T) {
	const option = "--file=report.json"
	home, _ := seedQuestionRetry(t, func(f *questionRetryFixture) {
		f.q.Options = []string{option}
	})
	code, out, stderr := runMain(t, "--home", home, "question", "answer", retryQuestionID, option)
	if code != 0 || out != retryQuestionID+"\t"+option+"\n" || stderr != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, stderr)
	}
	var got model.Question
	if err := json.Unmarshal([]byte(mustHome(t, home, "question", "show", retryQuestionID, "--json")), &got); err != nil || got.Answer != option {
		t.Fatalf("stored answer=%q err=%v", got.Answer, err)
	}
}
