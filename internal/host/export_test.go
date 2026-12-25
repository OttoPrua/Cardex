package host

import (
	"context"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/runner"
)

// SetResultPersistTimeoutForTest replaces the post-execution step bound for
// this process. The production default stays 30s unless a test calls this.
func SetResultPersistTimeoutForTest(d time.Duration) func() {
	prev := resultPersistTimeout
	resultPersistTimeout = d
	return func() { resultPersistTimeout = prev }
}

func SetCancelPollForTest(d time.Duration) func() {
	old := cancelPoll
	cancelPoll = d
	return func() { cancelPoll = old }
}

func SetCompatibleRelayForTest(start func(context.Context, []byte, ...string) (*runner.CompatibleRelay, error)) func() {
	old := syntheticCompatibleRelay
	syntheticCompatibleRelay = start
	return func() { syntheticCompatibleRelay = old }
}

func SetStrictComparisonRelayForTest(start func(context.Context, []byte, ...string) (*runner.CompatibleRelay, error)) func() {
	old := syntheticStrictComparisonRelay
	syntheticStrictComparisonRelay = start
	return func() { syntheticStrictComparisonRelay = old }
}

// RetainExecutorJobForTest keeps a Windows executor's Job open across host exit.
// It is only available on Windows.
var RetainExecutorJobForTest func(t *testing.T, attemptDir string, pid int)
