package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func optionalFixtureCommit(t *testing.T, repo, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(strings.TrimSpace(content)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", "--", name)
	gitRun(t, repo, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture")
}

func optionalMainRepo(t *testing.T) string {
	t.Helper()
	path, err := filepath.EvalSymlinks(initRepo(t))
	if err != nil {
		t.Fatal(err)
	}
	// These fixture assertions need an idle repo except for their explicit
	// lock controls; native Git may background maintenance after a merge.
	gitRun(t, path, "config", "maintenance.auto", "false")
	return path
}

func TestOptionalCandidateAcceptanceRepoRejectsCheckoutFilters(t *testing.T) {
	repo := optionalMainRepo(t)
	if !VerifyOptionalAcceptanceRepository(t.Context(), repo) {
		t.Fatal("plain repo was not qualified")
	}
	for _, key := range []string{"filter.example.smudge", "core.attributesfile", "core.sparseCheckout"} {
		t.Run(key, func(t *testing.T) {
			gitRun(t, repo, "config", key, "synthetic-untrusted-value")
			defer gitRun(t, repo, "config", "--unset", key)
			if VerifyOptionalAcceptanceRepository(t.Context(), repo) {
				t.Fatal("unproved checkout substitution was qualified")
			}
		})
	}
}
