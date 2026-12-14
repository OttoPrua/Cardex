package loop

import (
	"os"
	"testing"
)

// TestMain drops CARDEX_MANAGED_EXECUTOR before any test runs. Loop tests
// answer manual integration questions as an external management session; a
// parent executor may export the marker, and inheriting it rejects those
// answers. Tests that need the marker set it themselves.
func TestMain(m *testing.M) {
	os.Unsetenv("CARDEX_MANAGED_EXECUTOR")
	os.Exit(m.Run())
}
