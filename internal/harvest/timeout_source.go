package harvest

import (
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	// TimeoutSourceExecutor is the runner class recorded before harvest.
	// Harvest does not scan executor output for the word timeout.
	TimeoutSourceExecutor = "executor"
	// TimeoutSourceAcceptance is the host acceptance context deadline.
	// A command that exits on its own is not this source.
	TimeoutSourceAcceptance = "acceptance"
	// TimeoutSourceBoth means the executor class was timeout and the host
	// acceptance context also reached its deadline.
	TimeoutSourceBoth = "executor,acceptance"
	// TimeoutSourceUnknown is a timeout outcome harvest could not attribute.
	// It is not the value of an older result that omitted the field.
	TimeoutSourceUnknown = "unknown"

	acceptanceDeadlineStop = "acceptance_deadline"
)

// recordedTimeoutSource names what harvest itself observed.
// An executor class that did not decide a timeout, and did not coincide with
// an acceptance deadline, stays unrecorded so a passing candidate is unchanged.
// An older result has no field; callers keep the current retry decision.
func recordedTimeoutSource(executorClass, acceptanceDeadline bool, outcome model.Outcome) string {
	recordExecutor := executorClass && (acceptanceDeadline || outcome == model.OutcomeTimeout)
	source := timeoutSourceLabel(recordExecutor, acceptanceDeadline)
	if source == "" && outcome == model.OutcomeTimeout {
		return TimeoutSourceUnknown
	}
	return source
}

func timeoutSourceLabel(executor, acceptance bool) string {
	switch {
	case executor && acceptance:
		return TimeoutSourceBoth
	case executor:
		return TimeoutSourceExecutor
	case acceptance:
		return TimeoutSourceAcceptance
	default:
		return ""
	}
}

func evidenceLine(exit, events int, truncated, changes bool, acceptance, result string, class model.ErrorClass, timeoutSource string) string {
	line := fmt.Sprintf("exit=%d events=%d truncated=%t changes=%t acceptance=%s result=%s class=%s",
		exit, events, truncated, changes, acceptance, result, class)
	if timeoutSource == "" {
		return line
	}
	return line + " timeout_source=" + timeoutSource
}

// TimeoutSourceFromEvidence reads timeout_source from a harvest evidence line.
// ok is false when the field is absent, including older evidence that only
// says acceptance=timeout or class=timeout. Callers then keep the current
// retry decision.
func TimeoutSourceFromEvidence(evidence string) (string, bool) {
	const key = "timeout_source="
	i := strings.Index(evidence, key)
	if i < 0 {
		return "", false
	}
	rest := evidence[i+len(key):]
	if sp := strings.IndexAny(rest, " \t\n"); sp >= 0 {
		rest = rest[:sp]
	}
	switch rest {
	case TimeoutSourceExecutor, TimeoutSourceAcceptance, TimeoutSourceBoth, TimeoutSourceUnknown:
		return rest, true
	default:
		if rest == "" {
			return "", false
		}
		return TimeoutSourceUnknown, true
	}
}
