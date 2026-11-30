package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// ErrRetainedCheckoutBlocked means the old branch cannot yet be retried
// without guessing at its identity or disturbing an existing checkout.
var ErrRetainedCheckoutBlocked = errors.New("workspace: retained branch checkout blocks a safe retry")

// RetainedRepositoryID identifies a local common Git directory without
// saving its path. It distinguishes clones even at the same configured path.
func (Git) RetainedRepositoryID(ctx context.Context, repo string) string {
	common, err := optionalGitOutput(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	common = filepath.FromSlash(common)
	if err != nil || !filepath.IsAbs(common) {
		return ""
	}
	f, err := os.Open(common)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		return ""
	}
	id, ok := manualFileID(f)
	if !ok {
		return ""
	}
	current, err := os.Stat(common)
	if err != nil || !os.SameFile(info, current) {
		return ""
	}
	return id
}

// RetainedCheckoutTip proves that this exact named checkout is registered
// at the scheduler's candidate path, not just another checkout of its ref.
func (g Git) RetainedCheckoutTip(ctx context.Context, repo, branch, path, repository string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return g.preparedRetainedTip(ctx, repo, branch, path, repository, false)
}

// VerifyPreparedRetainedRetry verifies the actual checkout and recorded mode
// without writing Git. The native ownership transaction bounds the local
// probe so an unavailable filesystem cannot indefinitely hold its writer.
func (g Git) VerifyPreparedRetainedRetry(ctx context.Context, repo, path string, receipt model.RetainedCheckoutReceipt) bool {
	if !receipt.Retry || (!optionalOID(receipt.Tip, 40) && !optionalOID(receipt.Tip, 64)) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return g.preparedRetainedTip(ctx, repo, receipt.Branch, path, receipt.Repository, receipt.Detached) == receipt.Tip
}

func (g Git) preparedRetainedTip(ctx context.Context, repo, branch, path, repository string, detached bool) string {
	requested := path
	path, pathInfo, ok := retainedCheckoutPath(requested)
	if !ok || branch == "" || repository == "" || g.RetainedRepositoryID(ctx, path) != repository ||
		g.RetainedRepositoryID(ctx, repo) != repository {
		return ""
	}
	admin, adminInfo := retainedLinkedAdmin(ctx, repo, path, pathInfo)
	if adminInfo == nil {
		return ""
	}
	ref := "refs/heads/" + branch
	expectedMode := "branch " + ref
	if detached {
		expectedMode = "detached"
	}
	hasBinding := func() bool {
		binding, err := optionalGitOutput(ctx, path, "symbolic-ref", "--quiet", "HEAD")
		if !detached {
			return err == nil && binding == ref
		}
		var exit *exec.ExitError
		return binding == "" && errors.As(err, &exit) && exit.ExitCode() == 1
	}
	if !hasBinding() {
		return ""
	}
	tip, err := optionalGitOutput(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || (!optionalOID(tip, 40) && !optionalOID(tip, 64)) {
		return ""
	}
	registry, err := retainedWorktrees(ctx, repo)
	if err != nil {
		return ""
	}
	count := 0
	for _, record := range strings.Split(registry, "\x00\x00") {
		first, _, _ := strings.Cut(record, "\x00")
		registered, found := strings.CutPrefix(first, "worktree ")
		registered = filepath.FromSlash(registered)
		if !found || !filepath.IsAbs(registered) || filepath.Base(registered) != filepath.Base(path) {
			continue
		}
		candidate, info, ok := retainedCheckoutPath(registered)
		if !ok || candidate != path {
			continue
		}
		if !os.SameFile(pathInfo, info) ||
			!strings.Contains("\x00"+record+"\x00", "\x00"+expectedMode+"\x00") ||
			!strings.Contains("\x00"+record+"\x00", "\x00HEAD "+tip+"\x00") {
			return ""
		}
		count++
	}
	if count != 1 {
		return ""
	}
	refTip, err := optionalGitOutput(ctx, repo, "show-ref", "--verify", "--hash", ref)
	if err != nil || refTip != tip || !hasBinding() ||
		g.RetainedRepositoryID(ctx, path) != repository || g.RetainedRepositoryID(ctx, repo) != repository {
		return ""
	}
	head, err := optionalGitOutput(ctx, path, "rev-parse", "--verify", "HEAD^{commit}")
	finalPath, finalInfo, ok := retainedCheckoutPath(requested)
	if err != nil || head != tip || !ok || finalPath != path || !os.SameFile(pathInfo, finalInfo) {
		return ""
	}
	finalAdmin, finalAdminInfo := retainedLinkedAdmin(ctx, repo, path, finalInfo)
	if finalAdminInfo == nil || finalAdmin != admin || !os.SameFile(adminInfo, finalAdminInfo) {
		return ""
	}
	return tip
}

// Normalize the parent using the filesystem's spelling (for example,
// /var versus /private/var). The final component must itself be a
// directory, not a symlink, and must be the same object at both names.
func retainedCheckoutPath(path string) (string, os.FileInfo, bool) {
	if path == "" || !optionalLegalRootSpelling(path) {
		return "", nil, false
	}
	original, err := filepath.Abs(path)
	if err != nil || filepath.Dir(original) == original {
		return "", nil, false
	}
	info, err := os.Lstat(original)
	if err != nil || !info.IsDir() {
		return "", nil, false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(original))
	if err != nil {
		return "", nil, false
	}
	normalized := filepath.Join(parent, filepath.Base(original))
	current, err := os.Lstat(normalized)
	if err != nil || !current.IsDir() || !os.SameFile(info, current) {
		return "", nil, false
	}
	return normalized, current, true
}

func retainedLinkedAdmin(ctx context.Context, repo, path string, pathInfo os.FileInfo) (string, os.FileInfo) {
	return linkedAdmin(ctx, repo, path, pathInfo, false)
}

// The admin dir must be a real child of this repository's worktrees
// directory, with regular reciprocal links to this exact checkout. Only
// candidate capture allows Git's relative link format.
func linkedAdmin(ctx context.Context, repo, path string, pathInfo os.FileInfo, relativeLinks bool) (string, os.FileInfo) {
	topRaw, err := optionalGitOutput(ctx, path, "rev-parse", "--path-format=absolute", "--show-toplevel")
	topRaw = filepath.FromSlash(topRaw)
	if err != nil || !filepath.IsAbs(topRaw) {
		return "", nil
	}
	top, topInfo, ok := retainedCheckoutPath(topRaw)
	if !ok || top != path || !os.SameFile(pathInfo, topInfo) {
		return "", nil
	}
	commonRaw, err := optionalGitOutput(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	commonRaw = filepath.FromSlash(commonRaw)
	if err != nil || !filepath.IsAbs(commonRaw) {
		return "", nil
	}
	common, commonInfo, ok := retainedCheckoutPath(commonRaw)
	if !ok {
		return "", nil
	}
	adminRaw, err := optionalGitOutput(ctx, path, "rev-parse", "--absolute-git-dir")
	adminRaw = filepath.FromSlash(adminRaw)
	if err != nil || !filepath.IsAbs(adminRaw) {
		return "", nil
	}
	adminPath, adminInfo, ok := retainedCheckoutPath(adminRaw)
	if !ok || filepath.Dir(adminPath) != filepath.Join(common, "worktrees") {
		return "", nil
	}
	shared, sharedInfo, err := openOptionalAbsoluteDir(common)
	if err != nil {
		return "", nil
	}
	defer shared.Close()
	if !os.SameFile(commonInfo, sharedInfo) {
		return "", nil
	}
	admins, _, err := openOptionalChild(shared, "worktrees")
	if err != nil {
		return "", nil
	}
	defer admins.Close()
	admin, openedAdmin, err := openOptionalChild(admins, filepath.Base(adminPath))
	if err != nil {
		return "", nil
	}
	defer admin.Close()
	if !os.SameFile(adminInfo, openedAdmin) {
		return "", nil
	}
	checkout, openedCheckout, err := openOptionalAbsoluteDir(path)
	if err != nil {
		return "", nil
	}
	defer checkout.Close()
	if !os.SameFile(pathInfo, openedCheckout) {
		return "", nil
	}
	back, err := optionalFileBytes(admin, "gitdir")
	if err != nil {
		return "", nil
	}
	var forwardBase, backBase string
	if relativeLinks {
		forwardBase, backBase = path, adminPath
	}
	dotGit := retainedGitPointer(back, "", backBase)
	if filepath.Base(dotGit) != ".git" {
		return "", nil
	}
	backPath, backInfo, ok := retainedCheckoutPath(filepath.Dir(dotGit))
	if !ok || backPath != path || !os.SameFile(pathInfo, backInfo) {
		return "", nil
	}
	forward, err := optionalFileBytes(checkout, ".git")
	if err != nil {
		return "", nil
	}
	target, targetInfo, ok := retainedCheckoutPath(retainedGitPointer(forward, "gitdir: ", forwardBase))
	if !ok || target != adminPath || !os.SameFile(adminInfo, targetInfo) {
		return "", nil
	}
	return adminPath, adminInfo
}

func retainedGitPointer(raw []byte, prefix, relativeTo string) string {
	value, ok := strings.CutPrefix(strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), prefix)
	if !ok || value == "" || strings.ContainsAny(value, "\x00\n\r") {
		return ""
	}
	path := filepath.FromSlash(value)
	if filepath.IsAbs(path) {
		if !optionalLegalRootSpelling(path) {
			return ""
		}
		return path
	}
	if relativeTo == "" || filepath.VolumeName(path) != "" || strings.HasPrefix(path, string(filepath.Separator)) ||
		!candidatePathIsCanonical(path) {
		return ""
	}
	return filepath.Join(relativeTo, path)
}

// Git's canonical relative link may start with parent steps, but it does
// not cancel a named component. Prove the written path before resolving it:
// a nonexistent component followed by ".." is not a path to the target.
func candidatePathIsCanonical(path string) bool {
	return filepath.ToSlash(path) == filepath.ToSlash(filepath.Clean(path))
}

func retainedWorktrees(ctx context.Context, repo string) (string, error) {
	registry, err := optionalGitOutput(ctx, repo, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.HasPrefix(registry, "worktree ") || !strings.HasSuffix(registry, "\x00\x00") {
		return "", retainedRetryBlocked(ctx)
	}
	return registry, nil
}

// CheckBoundRetainedRetry adds repository identity to the exact free-ref
// proof, including a second identity observation after reading the registry.
func (g Git) CheckBoundRetainedRetry(ctx context.Context, repo, branch, base, repository string) error {
	if repository == "" || g.RetainedRepositoryID(ctx, repo) != repository {
		return retainedRetryBlocked(ctx)
	}
	if err := g.CheckRetainedRetry(ctx, repo, branch, base); err != nil {
		return err
	}
	if g.RetainedRepositoryID(ctx, repo) != repository {
		return retainedRetryBlocked(ctx)
	}
	return nil
}

// CheckRetainedRetry proves only that the exact failed-attempt ref still
// names its original tip and is presently free. Git's non-forced worktree
// add remains the final exclusion check against a later checkout.
func (Git) CheckRetainedRetry(ctx context.Context, repo, branch, base string) error {
	ref := "refs/heads/" + branch
	unchanged := func() bool {
		tip, err := optionalGitOutput(ctx, repo, "show-ref", "--verify", "--hash", ref)
		return err == nil && tip == base
	}
	if branch == "" || (!optionalOID(base, 40) && !optionalOID(base, 64)) || !unchanged() {
		return retainedRetryBlocked(ctx)
	}
	registry, err := retainedWorktrees(ctx, repo)
	if err != nil {
		return err
	}
	for _, field := range strings.Split(registry, "\x00") {
		if field == "branch "+ref {
			return retainedRetryBlocked(ctx)
		}
	}
	if !unchanged() {
		return retainedRetryBlocked(ctx)
	}
	return nil
}

func retainedRetryBlocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrRetainedCheckoutBlocked
}

func worktreeAddOccupied(err error) bool {
	var failure *gitError
	return errors.As(err, &failure) && failure.kind == "checkout_occupied"
}
