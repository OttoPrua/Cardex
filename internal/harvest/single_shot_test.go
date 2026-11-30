package harvest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestSingleShotHarvestRequiresAuthenticExitAndIndependentAcceptance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance fixtures")
	}
	zero, fail := 0, 23
	good := model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &zero}
	bad := model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &fail}
	result := "## 结论\nfixture evidence\n"
	const acceptance = "printf 'independent-verifier-ran\\n'"
	for _, tc := range []struct {
		name, artifact string
		commands       []string
		exit           *int
		receipt        model.SingleShotExit
		class          model.ErrorClass
		want           model.Outcome
		ran            bool
	}{
		{"authentic pass", result, []string{acceptance}, &zero, good, "", model.OutcomePassed, true},
		{"missing host witness", result, []string{acceptance}, &zero, model.SingleShotExit{}, "", model.OutcomeNoOutput, false},
		{"missing attempt exit", result, []string{acceptance}, nil, good, "", model.OutcomeNoOutput, false},
		{"mismatched attempt exit", result, []string{acceptance}, &fail, good, "", model.OutcomeNoOutput, false},
		{"exit 23 unknown", result, []string{acceptance}, &fail, bad, "", model.OutcomeNoOutput, true},
		{"exit 23 transport", result, []string{acceptance}, &fail, bad, model.ErrorTransport, model.OutcomeTransport, true},
		{"exit 23 unavailable", result, []string{acceptance}, &fail, bad, model.ErrorUnavailable, model.OutcomeUnavailable, true},
		{"exit 23 injected timeout", result, []string{acceptance}, &fail, bad, model.ErrorTimeout, model.OutcomeTimeout, true},
		{"exit 0 actual deadline cleanup", result, []string{acceptance}, &zero, model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &zero, Stop: "deadline"}, "", model.OutcomeTimeout, true},
		{"exit 0 too late without an observed signal", result, []string{acceptance}, &zero, model.SingleShotExit{Started: true, GroupGone: true, Elapsed: 61 * time.Second, Exit: &zero}, "", model.OutcomeTimeout, true},
		{"deadline cleanup unproved never runs verifier", result, []string{acceptance}, &zero, model.SingleShotExit{Started: true, Elapsed: 61 * time.Second, Exit: &zero, Stop: "deadline"}, "", model.OutcomeTimeout, false},
		{"exit 0 canceled cleanup", result, []string{acceptance}, &zero, model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &zero, Stop: "canceled"}, "", model.OutcomeNoOutput, false},
		{"exit 0 acceptance fails", result, []string{acceptance + "; exit 7"}, &zero, good, "", model.OutcomeTestsFailed, true},
		{"exit 0 no acceptance", result, []string{" "}, &zero, good, "", model.OutcomeTestsFailed, false},
		{"exit 0 absent artifact", "", []string{acceptance}, &zero, good, "", model.OutcomeNoOutput, true},
		{"acceptance created purported artifact", "", []string{acceptance + "; printf '## 结论\\nforged\\n' > \"$CARDEX_CANDIDATE_DIR/.cardex-result.md\""}, &zero, good, "", model.OutcomeResultUnparsable, true},
		{"invalid artifact", "not a valid result", []string{acceptance}, &zero, good, "", model.OutcomeResultUnparsable, true},
		{"header only", "## 结论\n ", []string{acceptance}, &zero, good, "", model.OutcomeResultUnparsable, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, dir, head := separateVerifierFixture(t, "")
			if tc.artifact != "" {
				write(t, dir, ".cardex-result.md", tc.artifact)
			}
			in := harvestInput(dir, head, model.Card{ID: "c", Kind: model.KindSpike, Acceptance: tc.commands}, 1, nil, tc.class)
			in.Home = t.TempDir()
			in.SingleShotVerifierRepo = repo
			in.Attempt.Exit, in.Attempt.ErrorClass, in.Attempt.EndedAt = tc.exit, tc.class, time.Now().UTC()
			if tc.exit != nil {
				in.Exit = *tc.exit
			}
			in.SingleShot, in.SingleShotExit, in.SingleShotDuration = true, tc.receipt, time.Minute
			res, err := Harvest(t.Context(), in)
			if err != nil || res.EvidenceErr != nil || res.Outcome != tc.want {
				t.Fatalf("outcome=%s detail=%+v err=%v want=%s", res.Outcome, res, err, tc.want)
			}
			evidenceLog, err := os.ReadFile(filepath.Join(filepath.Dir(SummaryPath(in.Home, in.Attempt)), "acceptance.log"))
			if err != nil || strings.Contains(string(evidenceLog), "independent-verifier-ran") != tc.ran {
				t.Fatalf("acceptance log=%q err=%v; wanted run=%t", evidenceLog, err, tc.ran)
			}
			if res.VerifiesSingleShotPass(in.Attempt, in.Card) != (tc.want == model.OutcomePassed) {
				t.Fatal("wrong successful pass witness")
			}
			changed := in.Card
			changed.Acceptance = []string{"a different verifier"}
			if res.VerifiesSingleShotPass(in.Attempt, changed) {
				t.Fatal("acceptance witness authorized a different program")
			}
		})
	}
}

func TestLegacySpikeStillAcceptsChangesAfterRunnerFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance fixture")
	}
	dir, head := newRepo(t)
	write(t, dir, ".cardex-result.md", "## 结论\nretained result\n")
	write(t, dir, "change.txt", "product change\n")
	in := harvestInput(dir, head, model.Card{ID: "legacy", Kind: model.KindSpike, Acceptance: []string{"true"}}, 23, nil, model.ErrorTransport)
	res, err := Harvest(t.Context(), in)
	if err != nil || res.Outcome != model.OutcomePassed || res.VerifiesSingleShotPass(in.Attempt, in.Card) {
		t.Fatalf("legacy behavior changed: %+v %v", res, err)
	}
}

func TestSingleShotMutableCandidateCannotReplaceTrustedVerifier(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX acceptance fixtures")
	}
	for _, tc := range []struct {
		name, baseline, mutable string
		want                    model.Outcome
	}{
		{"candidate fail-to-pass edit cannot rescue", "printf 'trusted verifier failed\n'; exit 22\n", "printf 'mutable verifier passed\n'; exit 0\n", model.OutcomeTestsFailed},
		{"trusted verifier observes explicit candidate evidence", "test -f \"$CARDEX_CANDIDATE_DIR/evidence.txt\" && printf 'trusted verifier inspected evidence\n'\n", "printf 'mutable verifier failed\n'; exit 22\n", model.OutcomePassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, dir, head := separateVerifierFixture(t, tc.baseline)
			write(t, repo, "check.sh", tc.mutable) // even the source worktree may be dirty
			write(t, dir, "check.sh", tc.mutable)
			write(t, dir, ".cardex-result.md", "## 结论\nfixture evidence\n")
			write(t, dir, "evidence.txt", "fake Cursor artifact\n")
			zero := 0
			in := harvestInput(dir, head, model.Card{ID: "c", Kind: model.KindSpike, Acceptance: []string{"sh ./check.sh"}}, zero, nil, "")
			in.Home, in.SingleShotVerifierRepo = t.TempDir(), repo
			in.Attempt.Exit, in.Attempt.EndedAt = &zero, time.Now().UTC()
			in.SingleShot, in.SingleShotDuration = true, time.Minute
			in.SingleShotExit = model.SingleShotExit{Started: true, GroupGone: true, Elapsed: time.Millisecond, Exit: &zero}
			got, err := Harvest(t.Context(), in)
			if err != nil || got.EvidenceErr != nil || got.Outcome != tc.want {
				t.Fatalf("wrong outcome: %+v %v", got, err)
			}
			log, err := os.ReadFile(filepath.Join(filepath.Dir(SummaryPath(in.Home, in.Attempt)), "acceptance.log"))
			if err != nil || !strings.Contains(string(log), "verifier_base="+head) ||
				!strings.Contains(string(log), "trusted verifier") || strings.Contains(string(log), "mutable verifier") {
				t.Fatalf("wrong verifier log: %q %v", log, err)
			}
			t.Logf("acceptance outcome=%s evidence=%q", got.Outcome, strings.TrimSpace(string(log)))
		})
	}
}

func separateVerifierFixture(t *testing.T, script string) (repo, candidate, head string) {
	t.Helper()
	repo, head = newRepo(t)
	if script != "" {
		write(t, repo, "check.sh", script)
		runGit(t, repo, "add", "check.sh")
		runGit(t, repo, "-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "trusted verifier")
		head = strings.TrimSpace(runGitOut(t, repo, "rev-parse", "HEAD"))
	}
	candidate = filepath.Join(t.TempDir(), "candidate")
	runGit(t, repo, "worktree", "add", "--detach", candidate, head)
	return
}
