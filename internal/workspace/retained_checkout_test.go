package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestRetainedRetryRequiresExactFreeRef(t *testing.T) {
	repo := initRepo(t)
	root := t.TempDir()
	req := CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "main",
		ObjectiveID: "o", CardID: "c", AttemptID: "first"}
	g := Git{}
	first, err := g.Create(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.RetainedRetryRepo = g.RetainedRepositoryID(t.Context(), repo)
	if req.RetainedRetryRepo == "" || g.RetainedCheckoutTip(t.Context(), repo, first.Branch, first.Path, req.RetainedRetryRepo) != first.BaseCommit {
		t.Fatal("created checkout did not provide stable local repository evidence")
	}
	req.AttemptID, req.Continue, req.PreservePriorCheckout, req.RetainedRetryBase = "second", true, true, first.BaseCommit
	if _, err := g.Create(t.Context(), req); !errors.Is(err, ErrRetainedCheckoutBlocked) {
		t.Fatalf("occupied ref was not held: %v", err)
	}
	gitRun(t, first.Path, "checkout", "--detach", first.BaseCommit)
	req.RetainedRetryBase = strings.Repeat("0", len(first.BaseCommit))
	if _, err := g.Create(t.Context(), req); !errors.Is(err, ErrRetainedCheckoutBlocked) {
		t.Fatalf("a free ref with a different tip was not held: %v", err)
	}
	req.RetainedRetryBase = first.BaseCommit
	second, err := g.Create(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if second.Path != filepath.Join(root, "c-second") || second.Branch != first.Branch || second.BaseCommit != first.BaseCommit {
		t.Fatalf("retry changed the branch or tip: %+v after %+v", second, first)
	}
	receipt := model.RetainedCheckoutReceipt{Repository: req.RetainedRetryRepo, Branch: second.Branch,
		Tip: second.BaseCommit, Retry: true}
	if !g.VerifyPreparedRetainedRetry(t.Context(), repo, second.Path, receipt) {
		t.Fatal("named prepared checkout did not verify")
	}
	gitRun(t, second.Path, "checkout", "--detach", second.BaseCommit) // The normal read-only preparation.
	receipt.Detached = true
	if !g.VerifyPreparedRetainedRetry(t.Context(), repo, second.Path, receipt) {
		t.Fatal("intentional read-only detached preparation did not verify")
	}
	receipt.Detached = false
	if g.VerifyPreparedRetainedRetry(t.Context(), repo, second.Path, receipt) {
		t.Fatal("read-only checkout was not distinguished from a named retry")
	}
}

// These are ordinary directories, independent of Git's registry. A
// platform's alternate worktree-root spelling is not a checkout leaf.
func TestRetainedCheckoutCanonicalizesParentButNotLeaf(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	candidate := filepath.Join(parent, "checkout")
	if err := os.MkdirAll(candidate, 0700); err != nil {
		t.Fatal(err)
	}
	physicalParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(physicalParent, filepath.Base(candidate))
	canonical, original, ok := retainedCheckoutPath(candidate)
	if !ok || canonical != want {
		t.Fatalf("normal checkout directory did not resolve: %q %t", canonical, ok)
	}
	alias := filepath.Join(root, "alternate-parent")
	if err := os.Symlink(parent, alias); err != nil {
		t.Skipf("directory symlinks unsupported: %v", err)
	}
	got, info, ok := retainedCheckoutPath(filepath.Join(alias, filepath.Base(candidate)))
	if !ok || got != canonical || !os.SameFile(info, original) {
		t.Fatalf("alternate parent spelling changed checkout identity: %q %t", got, ok)
	}
	leaf := filepath.Join(root, "alternate-leaf")
	if err := os.Symlink(candidate, leaf); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := retainedCheckoutPath(leaf); ok {
		t.Fatal("a symbolic leaf was accepted as a checkout directory")
	}
}
