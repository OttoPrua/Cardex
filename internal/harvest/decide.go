package harvest

import (
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

type resultState int

const (
	resultMissing resultState = iota
	resultValid
	resultUnparsable
)

type acceptState int

const (
	acceptOK acceptState = iota
	acceptFailed
	acceptTimeout
)

type facts struct {
	ProducesCode bool
	HasChanges   bool
	Acceptance   acceptState
	AcceptRan    bool // the card had acceptance commands and they ran
	Result       resultState
	Class        model.ErrorClass
	Exit         int
}

// Both initial harvest and resume decide from the same parsed evidence.
// A skipped suite affects the decision. A baseline only explains a failure.
func decideAcceptance(in Input, f facts, checks []AcceptanceResult, output string) (model.Outcome, acceptState, string) {
	var skipped []string
	hasNonzero := false
	for _, check := range checks {
		if check.Exit != 0 {
			hasNonzero = true
		}
		if check.AllSkipped() {
			skipped = append(skipped, fmt.Sprintf("%s passed=0 skipped=%d", check.Command, *check.Skipped))
		}
	}
	if len(skipped) > 0 && f.Acceptance == acceptOK {
		f.Acceptance = acceptFailed
	}
	outcome := decide(f)
	if in.SingleShot {
		outcome = decideSingleShot(in, f, len(checks))
	}
	if outcome != model.OutcomeTestsFailed {
		return outcome, f.Acceptance, output
	}
	var details []string
	identical := identicalFailures(checks)
	// A skipped suite must not hide a regression or an invalid command.
	if len(skipped) > 0 && (!hasNonzero || len(identical) > 0) {
		details = append(details, model.AcceptanceAllSkippedMarker+" "+strings.Join(skipped, "; "))
	}
	if len(identical) > 0 {
		details = append(details, model.BaselineEnvBlockedMarker+" "+strings.Join(identical, "; "))
	}
	if len(details) > 0 {
		output = textclip.TruncateHead(strings.Join(details, "\n"), 2000)
	} else {
		// Reserve the markers for harvest. A failed command can print them
		// literally (for example, a regression test of this very decision).
		if output == "" {
			output = tail(string(in.Output))
		}
		for _, check := range checks {
			if check.crash != "" && !strings.Contains(output, check.crash) {
				output = textclip.TruncateHead(check.crash+"\n"+output, 2000)
				break
			}
		}
		for _, marker := range []string{model.BaselineEnvBlockedMarker, model.AcceptanceAllSkippedMarker} {
			output = strings.ReplaceAll(output, marker, strings.TrimSuffix(marker, ":")+" :")
		}
	}
	return outcome, f.Acceptance, output
}

func identicalFailures(checks []AcceptanceResult) []string {
	var failures []string
	for _, check := range checks {
		if check.Exit == 0 {
			continue
		}
		b := check.Baseline
		if b == nil || b.Status != "compared" || b.Exit == nil || *b.Exit == 0 ||
			len(b.New) != 0 || len(b.Gone) != 0 || len(b.Still) == 0 {
			return nil
		}
		failures = append(failures, fmt.Sprintf("%s exit=%d baseline_exit=%d still=%s",
			check.Command, check.Exit, *b.Exit, strings.Join(b.Still, ", ")))
	}
	return failures
}

// decide applies design §5. Violation wins. An acceptance timeout is timeout.
// A present result file that still cannot be parsed is result_unparsable.
// Acceptance failure is tests_failed unless the runner class is one of the
// retry/block classes. An explicit budget_limited class is not passed, even
// when a code card has changes and a passing acceptance or a non-code card
// has a valid result file. Passed otherwise has those two shapes. No changes
// and no valid result is no_output unless that runner class applies.
func decide(f facts) model.Outcome {
	if f.Class == model.ErrorViolation {
		return model.OutcomeViolation
	}
	if f.Class == model.ErrorSubscriptionExhausted {
		return model.OutcomeSubscriptionExhausted
	}
	if f.Class == model.ErrorLaunchFailed {
		return model.OutcomeLaunchFailed
	}
	if f.Acceptance == acceptTimeout {
		return model.OutcomeTimeout
	}
	if f.Result == resultUnparsable {
		return model.OutcomeResultUnparsable
	}
	// An executor that crashed before changing anything never got to act, so
	// a failing acceptance says nothing about its work. Do not spend rework.
	if f.Acceptance == acceptFailed && f.ProducesCode && !f.HasChanges && f.Exit != 0 {
		if outcome, ok := runnerOutcome(f.Class); ok {
			return outcome
		}
		return model.OutcomeNoOutput
	}
	if f.Acceptance == acceptFailed {
		if outcome, ok := runnerOutcome(f.Class); ok {
			return outcome
		}
		return model.OutcomeTestsFailed
	}
	if f.Class == model.ErrorBudgetLimited {
		return model.OutcomeBudgetLimited
	}
	if f.ProducesCode && f.HasChanges && f.Acceptance == acceptOK {
		return model.OutcomePassed
	}
	if !f.ProducesCode && f.Result == resultValid {
		return model.OutcomePassed
	}
	// A read-only code-kind card (an inventory, a check, a report written
	// outside the repo) changes nothing. When it wrote a valid result file,
	// exited cleanly and its own acceptance commands passed, the work is done;
	// no_output would retry it on another channel forever. A lost or killed
	// executor leaves no result file and stays no_output.
	if f.ProducesCode && !f.HasChanges && f.AcceptRan && f.Acceptance == acceptOK && f.Result == resultValid && f.Exit == 0 && !runnerClass(f.Class) {
		return model.OutcomePassed
	}
	if !f.HasChanges && f.Result != resultValid {
		if outcome, ok := runnerOutcome(f.Class); ok {
			return outcome
		}
		return model.OutcomeNoOutput
	}
	if outcome, ok := runnerOutcome(f.Class); ok {
		return outcome
	}
	return model.OutcomeNoOutput
}

func runnerOutcome(class model.ErrorClass) (model.Outcome, bool) {
	switch class {
	case model.ErrorQuotaHit:
		return model.OutcomeQuotaHit, true
	case model.ErrorSubscriptionExhausted:
		return model.OutcomeSubscriptionExhausted, true
	case model.ErrorAuthFailed:
		return model.OutcomeAuthFailed, true
	case model.ErrorUnavailable:
		return model.OutcomeUnavailable, true
	case model.ErrorTransport:
		return model.OutcomeTransport, true
	case model.ErrorTimeout:
		return model.OutcomeTimeout, true
	case model.ErrorPermissionDenied:
		return model.OutcomePermissionDenied, true
	case model.ErrorRefusal:
		return model.OutcomeRefusal, true
	case model.ErrorBudgetLimited:
		return model.OutcomeBudgetLimited, true
	case model.ErrorViolation:
		return model.OutcomeViolation, true
	case model.ErrorLaunchFailed:
		return model.OutcomeLaunchFailed, true
	default:
		return "", false
	}
}

func producesCode(kind model.CardKind) bool {
	switch kind {
	case model.KindDesign, model.KindResearch, model.KindPlan, model.KindReview,
		model.KindReplan, model.KindNormalize, model.KindRanking, model.KindSpike:
		return false
	default:
		return true
	}
}
