package harvest

import (
	"os"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// singleShotPass is an in-memory witness created only after this harvester
// verified the persisted process exit and ran and preserved its own acceptance.
// Merely giving disposition a generic passed outcome cannot make it succeed.
type singleShotPass struct {
	attempt, card          string
	worktree, base, prompt string
	route                  model.Route
	ended                  time.Time
	acceptance             []string
}

// VerifiesSingleShotPass checks that successful evidence came from this
// exact freshly harvested attempt, not an old callback or synthetic outcome.
func (r Result) VerifiesSingleShotPass(a model.Attempt, card model.Card) bool {
	p := r.singleShotPass
	return r.Outcome == model.OutcomePassed && r.EvidenceErr == nil && p != nil &&
		p.attempt == a.ID && p.card == a.Card && p.route == a.Route && p.ended.Equal(a.EndedAt) &&
		p.worktree == a.Worktree && p.base == a.BaseCommit && p.prompt == a.PromptPath &&
		slices.Equal(p.acceptance, card.Acceptance)
}

func singleShotProcessEnded(in Input) bool {
	receipt, a := in.SingleShotExit, in.Attempt
	return in.Card.Kind == model.KindSpike && in.Card.ID == a.Card &&
		receipt.Started && receipt.GroupGone && a.Worktree != "" && !a.EndedAt.IsZero() && receipt.Exit != nil && a.Exit != nil &&
		*receipt.Exit == *a.Exit && *a.Exit == in.Exit
}

func decideSingleShot(in Input, f facts, completed int) model.Outcome {
	receipt := in.SingleShotExit
	switch receipt.Stop {
	case "canceled":
		return model.OutcomeNoOutput
	case "deadline":
		return model.OutcomeTimeout
	case "start_failed":
		return model.OutcomeLaunchFailed
	}
	if outcome, ok := runnerOutcome(f.Class); ok {
		return outcome
	}
	if !singleShotProcessEnded(in) || receipt.Stop != "" || f.Exit != 0 || f.Class != model.ErrorNone || in.Attempt.ErrorClass != model.ErrorNone {
		return model.OutcomeNoOutput
	}
	if in.SingleShotDuration <= 0 || receipt.Elapsed <= 0 || receipt.Elapsed > in.SingleShotDuration {
		return model.OutcomeTimeout
	}
	if f.Acceptance == acceptTimeout {
		return model.OutcomeTimeout
	}
	count := 0
	for _, c := range in.Card.Acceptance {
		if strings.TrimSpace(c) != "" {
			count++
		}
	}
	if f.Acceptance != acceptOK || count == 0 || !f.AcceptRan || completed != count {
		return model.OutcomeTestsFailed
	}
	switch f.Result {
	case resultValid:
		return model.OutcomePassed
	case resultUnparsable:
		return model.OutcomeResultUnparsable
	default:
		return model.OutcomeNoOutput
	}
}

// A spike template requires a usable conclusion, not just any recognized
// heading or an empty conclusion supplied to the generic tolerant parser.
func hasSingleShotConclusion(raw string) bool {
	text := strings.ReplaceAll(strings.TrimPrefix(raw, "\uFEFF"), "\r\n", "\n")
	for _, sec := range splitSections(text) {
		if sec.name == "结论" && strings.TrimSpace(sec.body) != "" {
			return true
		}
	}
	return false
}

func readSingleShotResult(path string) (string, resultState, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", resultMissing, nil
	}
	if err != nil {
		return "", resultMissing, err
	}
	if !info.Mode().IsRegular() {
		return "", resultUnparsable, nil
	}
	return readResult(path)
}
