package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestReviewVerdictCoordinateUsesShortPack(t *testing.T) {
	const (
		authorLog  = "AUTHOR-SESSION-LOG-9f3a"
		authorTalk = "AUTHOR-DIALOGUE-9f3a"
		oldVerdict = "OLD-CONCLUSION-9f3a"
	)
	type fixture struct {
		f        *fx
		dev      model.Attempt
		base     string
		head     string
		packPath string
	}
	setup := func(t *testing.T) fixture {
		t.Helper()
		f := newFx(t, model.ModeManual)
		ch := f.channel("ch-fake", "fake-family")
		if ch.Runner != model.RunnerFake {
			t.Fatalf("runner %s", ch.Runner)
		}
		repo, base, head := loopTwoCommits(t)
		dev := f.card(model.Card{ID: "dev", Status: model.CardReviewing, Channel: ch.ID})
		attempt := f.attempt(dev, 0, model.OutcomePassed, ch.ID, "")
		attempt.Worktree = repo
		attempt.BaseCommit = base
		attempt.HeadCommit = head
		attempt.Route.Model = "fake"
		attempt.PromptPath = filepath.Join(f.home, "attempts", attempt.ID, "prompt.txt")
		if err := f.db.UpdateAttempt(f.ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		if err := f.db.AppendEvent(f.ctx, &model.Event{Entity: "attempt:" + attempt.ID, Type: "dev_disposed", Data: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
		evidenceDir := roots.AttemptDir(f.home, attempt.ID, attempt.PromptPath)
		if err := os.MkdirAll(evidenceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(attempt.PromptPath, []byte(authorTalk), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := harvest.Harvest(context.Background(), harvest.Input{
			Attempt: attempt, Card: dev, Home: f.home, Repo: repo, Runner: "fake",
			Output: []byte(authorLog + "\n"), Exit: 0,
		})
		if err != nil || res.EvidenceErr != nil || res.Outcome != model.OutcomePassed {
			t.Fatalf("harvest: %+v %v", res, err)
		}
		return fixture{f, attempt, base, head, filepath.Join(evidenceDir, harvest.ShortEvidenceName)}
	}
	absorb := func(t *testing.T, fx fixture) (harvest.VerdictCoordinate, []byte) {
		t.Helper()
		dir := writeResult(t, "## 复核结论\npass\ncurrent review\n")
		review := fx.f.card(model.Card{
			ID: "rev", Kind: model.KindReview, Tier: model.TierT3,
			Status: model.CardHarvesting, Deps: []string{"dev"}, Channel: fx.dev.Route.Channel,
		})
		attempt := fx.f.attempt(review, 0, model.OutcomePassed, fx.dev.Route.Channel, "")
		attempt.Worktree = dir
		attempt.BaseCommit = fx.head
		if err := fx.f.db.UpdateAttempt(fx.f.ctx, &attempt); err != nil {
			t.Fatal(err)
		}
		fx.f.step()
		events := fx.f.events("review_verdict")
		if len(events) != 1 || events[0].Entity != "card:dev" {
			t.Fatalf("verdicts %+v", events)
		}
		var data struct {
			Verdict    string                    `json:"verdict"`
			Coordinate harvest.VerdictCoordinate `json:"verdict_coordinate"`
		}
		if err := json.Unmarshal(events[0].Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Verdict != "pass" {
			t.Fatalf("verdict %q", data.Verdict)
		}
		return data.Coordinate, events[0].Data
	}

	t.Run("bound", func(t *testing.T) {
		fx := setup(t)
		pack, err := harvest.LoadShortEvidence(fx.f.home, fx.dev)
		if err != nil {
			t.Fatal(err)
		}
		if pack.Version != harvest.ShortEvidenceVersion || pack.Base != fx.base || pack.Head != fx.head {
			t.Fatalf("pack %+v", pack)
		}
		if !loopUnverified(pack, "author_session", "not_copied") {
			t.Fatalf("unverified %+v", pack.Unverified)
		}
		body, err := os.ReadFile(fx.packPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(body), authorLog) || strings.Contains(string(body), authorTalk) {
			t.Fatalf("pack copied the author session:\n%s", body)
		}
		coord, raw := absorb(t, fx)
		if coord.Status != harvest.VerdictBound || coord.Base != fx.base || coord.Head != fx.head {
			t.Fatalf("coordinate %+v", coord)
		}
		if strings.Contains(string(raw), authorLog) || strings.Contains(string(raw), authorTalk) {
			t.Fatalf("verdict event copied the author session: %s", raw)
		}
	})

	t.Run("damaged", func(t *testing.T) {
		fx := setup(t)
		damaged := []byte(`{"version":1,"conclusion":"` + oldVerdict + `","author_log":"` + authorLog + `"}`)
		if err := os.WriteFile(fx.packPath, damaged, 0o644); err != nil {
			t.Fatal(err)
		}
		coord, raw := absorb(t, fx)
		if coord.Status != harvest.VerdictUnknown || coord.Base != "" || coord.Head != "" || len(coord.Points) != 0 {
			t.Fatalf("coordinate %+v", coord)
		}
		if strings.Contains(string(raw), oldVerdict) || strings.Contains(string(raw), authorLog) {
			t.Fatalf("verdict reused a damaged pack: %s", raw)
		}
	})

	t.Run("missing", func(t *testing.T) {
		fx := setup(t)
		if err := os.Remove(fx.packPath); err != nil {
			t.Fatal(err)
		}
		coord, raw := absorb(t, fx)
		if coord.Status != harvest.VerdictUnknown || coord.Base != "" || coord.Head != "" {
			t.Fatalf("coordinate %+v", coord)
		}
		if strings.Contains(string(raw), fx.base) || strings.Contains(string(raw), fx.head) || strings.Contains(string(raw), authorLog) {
			t.Fatalf("missing pack guessed a coordinate: %s", raw)
		}
	})
}

func loopTwoCommits(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nfunc Foo() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "a.go")
	gitRun(t, dir, "commit", "-m", "init")
	base = gitSHA(t, dir, "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package a\n\nfunc B() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "b.go")
	gitRun(t, dir, "commit", "-m", "change")
	head = gitSHA(t, dir, "HEAD")
	return dir, base, head
}

func loopUnverified(pack harvest.ShortEvidencePack, item, reason string) bool {
	for _, row := range pack.Unverified {
		if row.Item == item && row.Reason == reason {
			return true
		}
	}
	return false
}
