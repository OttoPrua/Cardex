package prompteval

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

// reviewObs is what production harvest says about one result file.
// RawToken keeps the check-mode word "missing"; harvest stores that word as rework.
type reviewObs struct {
	Outcome    model.Outcome
	RawToken   string
	Verdict    string
	P0         []harvest.ReviewIssue
	P1         []harvest.ReviewIssue
	P2         []harvest.ReviewIssue
	Tests      []string
	Unparsable bool
}

func observeReview(body string) (reviewObs, error) {
	dir, err := os.MkdirTemp("", "prompt-eval-harvest")
	if err != nil {
		return reviewObs{}, err
	}
	defer os.RemoveAll(dir)
	home := filepath.Join(dir, "home")
	work := filepath.Join(dir, "work")
	attemptDir := filepath.Join(home, "attempts", "evalr")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		return reviewObs{}, err
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return reviewObs{}, err
	}
	if err := os.WriteFile(filepath.Join(attemptDir, "prompt.txt"), []byte("prompt-eval\n"), 0o600); err != nil {
		return reviewObs{}, err
	}
	if err := gitIn(work, "init", "-b", "main"); err != nil {
		return reviewObs{}, err
	}
	if err := gitIn(work, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "base"); err != nil {
		return reviewObs{}, err
	}
	head, err := gitOut(work, "rev-parse", "HEAD")
	if err != nil {
		return reviewObs{}, err
	}
	if err := os.WriteFile(filepath.Join(work, ".cardex-result.md"), []byte(body), 0o600); err != nil {
		return reviewObs{}, err
	}
	attempt := model.Attempt{
		ID:         "evalr",
		Card:       "rv",
		Worktree:   work,
		BaseCommit: head,
		PromptPath: filepath.Join(attemptDir, "prompt.txt"),
	}
	res, err := harvest.Harvest(context.Background(), harvest.Input{
		Attempt: attempt,
		Card:    model.Card{ID: "rv", Kind: model.KindReview},
		Home:    home,
	})
	if err != nil {
		return reviewObs{}, err
	}
	sum, err := harvest.LoadSummary(harvest.SummaryPath(home, attempt))
	if err != nil {
		return reviewObs{}, err
	}
	obs := reviewObs{Outcome: res.Outcome, RawToken: rawReviewToken(body), Unparsable: res.Outcome == model.OutcomeResultUnparsable}
	if sum.Review != nil {
		obs.Verdict = sum.Review.Verdict
		obs.P0 = sum.Review.P0
		obs.P1 = sum.Review.P1
		obs.P2 = sum.Review.P2
		obs.Tests = sum.Review.Tests
	}
	return obs, nil
}

func rawReviewToken(body string) string {
	text := strings.ReplaceAll(strings.TrimPrefix(body, "\uFEFF"), "\r\n", "\n")
	in := false
	for _, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			title := strings.ReplaceAll(strings.TrimSpace(strings.TrimLeft(trim, "#")), " ", "")
			if title == "复核结论" {
				in = true
				continue
			}
			if in {
				break
			}
			continue
		}
		if !in || trim == "" {
			continue
		}
		fields := strings.Fields(trim)
		if len(fields) == 0 {
			continue
		}
		return strings.Trim(strings.ToLower(fields[0]), "`*_.,;:()[]\"'")
	}
	return ""
}

func gitIn(dir string, args ...string) error {
	_, err := gitOut(dir, args...)
	return err
}

func gitOut(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitEnv(dir string) []string {
	keep := []string{"PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "TEMP", "TMP"}
	env := make([]string, 0, len(keep)+4)
	for _, key := range keep {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	env = append(env,
		"HOME="+dir,
		"USERPROFILE="+dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=cardex",
		"GIT_AUTHOR_EMAIL=cardex@cardex.invalid",
		"GIT_COMMITTER_NAME=cardex",
		"GIT_COMMITTER_EMAIL=cardex@cardex.invalid",
	)
	return env
}
