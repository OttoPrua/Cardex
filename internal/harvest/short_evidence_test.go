package harvest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestShortEvidencePackIsolatedHome(t *testing.T) {
	const (
		authorLog  = "AUTHOR-SESSION-LOG-9f3a"
		authorTalk = "AUTHOR-DIALOGUE-9f3a"
		oldVerdict = "OLD-CONCLUSION-9f3a"
	)
	dir, base, head := twoCommits(t)
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	card := model.Card{ID: "c", Kind: model.KindDev, Acceptance: []string{"true"}}
	attempt := model.Attempt{
		ID: "att", Card: card.ID, Worktree: dir, BaseCommit: base, HeadCommit: head,
		Route:      model.Route{Channel: "fake", Model: "fake"},
		PromptPath: filepath.Join(home, "attempts", "att", "prompt.txt"),
	}
	evidenceDir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evidenceDir, "prompt.txt"), []byte(authorTalk), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Harvest(context.Background(), Input{
		Attempt: attempt, Card: card, Home: home, Repo: dir, Runner: "fake",
		Output: []byte(authorLog + "\n"), Exit: 0,
	})
	if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
		t.Fatalf("harvest: %+v %v", res, err)
	}
	pack, err := LoadShortEvidence(home, attempt)
	if err != nil {
		t.Fatal(err)
	}
	if pack.Version != ShortEvidenceVersion || pack.Base != base || pack.Head != head ||
		pack.Verdict.Status != VerdictBound || pack.Verdict.Base != base || pack.Verdict.Head != head {
		t.Fatalf("pack not bound to the candidate: %+v", pack)
	}
	if len(pack.Checks) != 1 || pack.Checks[0].Command != "true" || pack.Checks[0].Exit != 0 {
		t.Fatalf("checks %+v", pack.Checks)
	}
	if !unverifiedItem(pack, "author_session", "not_copied") || !unverifiedItem(pack, "acceptance_output", "exit_only") || !unverifiedItem(pack, "result_body", "not_copied") {
		t.Fatalf("unverified not listed apart from the binding: %+v", pack.Unverified)
	}
	raw, err := os.ReadFile(filepath.Join(evidenceDir, ShortEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{authorLog, authorTalk, "prompt.txt"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("short pack copied %q:\n%s", secret, raw)
		}
	}

	t.Run("damaged pack does not reuse the old conclusion", func(t *testing.T) {
		other := strings.Repeat("ab", 20)
		damaged := []byte(`{"version":1,"attempt":"att","card":"c","kind":"dev","base":"` + base + `","head":"` + other + `","checks":[],"paths":[],"unverified":[{"item":"author_session","reason":"not_copied"}],"verdict":{"status":"bound","base":"` + base + `","head":"` + other + `"},"conclusion":"` + oldVerdict + `","author_log":"` + authorLog + `"}`)
		if err := os.WriteFile(filepath.Join(evidenceDir, ShortEvidenceName), damaged, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadShortEvidence(home, attempt); err == nil {
			t.Fatal("damaged pack loaded")
		}
		if _, ok := ProjectShortEvidence(damaged, base, head); ok {
			t.Fatal("damaged pack projected onto the candidate")
		}
		encoded, err := json.Marshal(UnknownVerdict())
		if err != nil {
			t.Fatal(err)
		}
		if UnknownVerdict().Status != VerdictUnknown || UnknownVerdict().Base != "" || UnknownVerdict().Head != "" || strings.Contains(string(encoded), oldVerdict) || strings.Contains(string(encoded), authorLog) || strings.Contains(string(UnknownShortEvidenceJSON()), oldVerdict) {
			t.Fatalf("unknown coordinate reused a conclusion: %s", encoded)
		}
	})

	t.Run("missing pack is unknown", func(t *testing.T) {
		if err := os.Remove(filepath.Join(evidenceDir, ShortEvidenceName)); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadShortEvidence(home, attempt); !os.IsNotExist(err) {
			t.Fatalf("missing pack err %v", err)
		}
		if UnknownVerdict().Status != VerdictUnknown {
			t.Fatal("missing pack did not stay unknown")
		}
	})
}

func TestShortEvidenceReviewPointsOmitProse(t *testing.T) {
	const prose = "OLD-FINDING-PROSE-9f3a"
	dir, head := newRepo(t)
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	if err := os.WriteFile(filepath.Join(dir, ".cardex-result.md"), []byte("## 复核结论\nrework\n- P1 internal/harvest/short_evidence.go:12 "+prose+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	card := model.Card{ID: "rv", Kind: model.KindReview}
	attempt := model.Attempt{ID: "att-rv", Card: card.ID, Worktree: dir, BaseCommit: head, HeadCommit: head}
	res, err := Harvest(context.Background(), Input{
		Attempt: attempt, Card: card, Home: home, Repo: dir, Runner: "fake",
		Output: []byte("AUTHOR-SESSION-LOG-9f3a\n"),
	})
	if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
		t.Fatalf("review harvest: %+v %v", res, err)
	}
	pack, err := LoadShortEvidence(home, attempt)
	if err != nil {
		t.Fatal(err)
	}
	if pack.Base != head || pack.Head != head || len(pack.Verdict.Points) != 1 {
		t.Fatalf("coordinate %+v", pack.Verdict)
	}
	point := pack.Verdict.Points[0]
	if point.Priority != "P1" || point.Path != "internal/harvest/short_evidence.go" || point.Line != 12 {
		t.Fatalf("point %+v", point)
	}
	raw, err := os.ReadFile(filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), ShortEvidenceName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), prose) || strings.Contains(string(raw), "AUTHOR-SESSION-LOG-9f3a") {
		t.Fatalf("pack copied prose or the author log:\n%s", raw)
	}
}

func TestShortEvidenceDirtyReharvestDropsOldConclusion(t *testing.T) {
	const oldVerdict = "OLD-CONCLUSION-9f3a"
	dir, base, head := twoCommits(t)
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	card := model.Card{ID: "c", Kind: model.KindDev}
	attempt := model.Attempt{ID: "att", Card: card.ID, Worktree: dir, BaseCommit: base, HeadCommit: head}
	res, err := Harvest(context.Background(), Input{Attempt: attempt, Card: card, Home: home, Repo: dir, Runner: "fake"})
	if err != nil || res.Outcome != model.OutcomePassed {
		t.Fatalf("first harvest: %+v %v", res, err)
	}
	evidenceDir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if err := os.WriteFile(filepath.Join(evidenceDir, ShortEvidenceName), []byte(oldVerdict), 0o644); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "b.go", "package a\n\nfunc B() {}\n\nfunc Dirty() {}\n")
	res, err = Harvest(context.Background(), Input{Attempt: attempt, Card: card, Home: home, Repo: dir, Runner: "fake"})
	if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
		t.Fatalf("dirty reharvest: %+v %v", res, err)
	}
	if _, err := LoadShortEvidence(home, attempt); err == nil {
		t.Fatal("dirty reharvest kept a bound pack")
	}
	entries, err := os.ReadDir(evidenceDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		body, err := os.ReadFile(filepath.Join(evidenceDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), oldVerdict) {
			t.Fatalf("old conclusion survived in %s", entry.Name())
		}
	}
}

func twoCommits(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir, base = newRepo(t)
	write(t, dir, "b.go", "package a\n\nfunc B() {}\n")
	runGit(t, dir, "add", "b.go")
	runGit(t, dir, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "change")
	head = strings.TrimSpace(runGitOut(t, dir, "rev-parse", "HEAD"))
	if base == head || !IsCommitID(base) || !IsCommitID(head) {
		t.Fatalf("commits base %s head %s", base, head)
	}
	return dir, base, head
}

func unverifiedItem(pack ShortEvidencePack, item, reason string) bool {
	for _, row := range pack.Unverified {
		if row.Item == item && row.Reason == reason {
			return true
		}
	}
	return false
}
