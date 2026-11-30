package host

import (
	"bytes"

	"github.com/OttoPrua/Cardex/internal/runner"
)

// Cursor print has its own bounded stdout receipt snapshot. The ordinary log
// still combines stdout/stderr, but that combined log is never budget evidence.
func cursorPrintBudgetEvidence(r runner.Runner) bool {
	switch v := r.(type) {
	case runner.Cursor:
		return !v.GoalMode
	case *runner.Cursor:
		return v != nil && !v.GoalMode
	default:
		return false
	}
}

const budgetStdoutMax = 4 << 20

// One copy goroutine owns all writes. The host reads only after waiting for
// the copy to finish. Overflow discards the snapshot rather than cherry-picks
// a potentially conflicting terminal result.
type budgetStdoutCapture struct {
	buf      bytes.Buffer
	overflow bool
	cleanEOF bool
}

func (b *budgetStdoutCapture) Write(p []byte) (int, error) {
	n := len(p)
	if !b.overflow {
		if n > budgetStdoutMax-b.buf.Len() {
			b.overflow = true
			b.buf = bytes.Buffer{}
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return n, nil
}
