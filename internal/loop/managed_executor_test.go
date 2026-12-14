package loop

import (
	"fmt"
	"os"
	"testing"
)

// TestMain drops CARDEX_MANAGED_EXECUTOR before any test runs. Loop tests
// answer manual integration questions as an external management session; a
// parent executor may export the marker, and inheriting it rejects those
// answers (question.Answer treats the marker as "not the management
// session"). Tests that need the marker set it themselves.
//
// After the package finishes, template directories created under TMPDIR are
// deleted. A failure to delete one, or a new cardex-loop-db-* / cardex-loop-git-*
// directory that is still there, fails the package.
func TestMain(m *testing.M) {
	os.Unsetenv("CARDEX_MANAGED_EXECUTOR")
	before, err := loopScratchNames()
	if err != nil {
		fmt.Fprintf(os.Stderr, "loop fixtures: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := finishLoopFixtures(before); err != nil {
		fmt.Fprintf(os.Stderr, "loop fixtures: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
