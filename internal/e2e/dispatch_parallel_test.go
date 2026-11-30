package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const parallelDispatchHeading = "## Dispatching parallel work"

// TestManagementSessionParallelDispatch keeps the shipped skill telling a
// management session to add a whole batch of independent cards at once.
func TestManagementSessionParallelDispatch(t *testing.T) {
	root := e2eModuleRoot(t)
	body, err := os.ReadFile(filepath.Join(root, "skills", "cardex-dispatch", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	i := strings.Index(text, parallelDispatchHeading)
	if i < 0 {
		t.Fatalf("SKILL.md has no %q section", parallelDispatchHeading)
	}
	section := text[i+len(parallelDispatchHeading):]
	if j := strings.Index(section, "\n## "); j >= 0 {
		section = section[:j]
	}
	for _, phrase := range []string{
		"Add every card of the batch in one go",
		"`--dep`",
		"`--claim`",
		"`objective resume` once",
		"`cardex blockers`",
	} {
		if !strings.Contains(section, phrase) {
			t.Errorf("parallel dispatch section lacks %q", phrase)
		}
	}
}
