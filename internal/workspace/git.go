package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	slashpath "path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/proc"
)

// Git implements Manager with git worktrees. The zero value is ready to use.
type Git struct{}

var _ Manager = Git{}

// Create runs git worktree add -b for a new card, or checks out the existing
// card branch for a continuation. The new card starts at its StartPoint
// (card add --base) or else the integration branch HEAD; a continuation starts at the card branch HEAD.
func (Git) Create(ctx context.Context, req CreateRequest) (Worktree, error) {
	if strings.TrimSpace(req.CardID) == "" || strings.TrimSpace(req.AttemptID) == "" ||
		strings.TrimSpace(req.ObjectiveID) == "" || strings.TrimSpace(req.RepoPath) == "" ||
		strings.TrimSpace(req.WorktreeRoot) == "" {
		return Worktree{}, fmt.Errorf("workspace: incomplete create request")
	}
	branch := fmt.Sprintf("cardex/%s/c/%s", req.ObjectiveID, req.CardID)
	if req.Strict {
		if err := (Git{}).CheckStrictContinuation(ctx, req); err != nil {
			return Worktree{}, err
		}
	}
	path := filepath.Join(req.WorktreeRoot, req.CardID+"-"+req.AttemptID)
	ctx = WithGitEvidence(ctx, req.CardID, req.AttemptID, path)
	preserved := req.Continue && !req.Detach && !req.Strict && req.PreservePriorCheckout
	if req.Continue && !req.Detach && req.NoUnprovedDetach {
		return Worktree{}, retainedRetryBlocked(ctx)
	}
	if preserved {
		if err := (Git{}).CheckBoundRetainedRetry(ctx, req.RepoPath, branch, req.RetainedRetryBase, req.RetainedRetryRepo); err != nil {
			return Worktree{}, err
		}
	}
	if err := os.MkdirAll(req.WorktreeRoot, 0o755); err != nil {
		return Worktree{}, err
	}
	if req.Detach {
		// A read-only review of a card that left no branch: no branch is made.
		start := strings.TrimSpace(req.StartPoint)
		if start == "" {
			start = strings.TrimSpace(req.IntegrationBranch)
		}
		if start == "" {
			return Worktree{}, fmt.Errorf("workspace: detached worktree needs a start point")
		}
		if _, err := runGit(ctx, req.RepoPath, "worktree", "add", "--detach", path, start); err != nil {
			return Worktree{}, err
		}
		branch = ""
	} else if req.Continue {
		// The previous attempt's worktree still has this branch until merge.
		// Detach it in place so the new worktree can check the branch out.
		if req.Strict {
			if err := req.StrictOwner.held(ctx, req.RepoPath, req.AttemptID); err != nil {
				return Worktree{}, err
			}
			path, err := strictCheckedOutPath(ctx, req.RepoPath, branch, req.ClosedCheckouts)
			if err != nil {
				return Worktree{}, err
			}
			if path != "" {
				if _, err := runGit(ctx, path, "checkout", "--detach"); err != nil {
					return Worktree{}, err
				}
			}
		} else if !req.PreservePriorCheckout {
			if err := detachCardBranch(ctx, req.RepoPath, branch); err != nil {
				return Worktree{}, err
			}
		}
		// A retained checkout may keep the branch checked out. Git refuses
		// the new checkout without changing that earlier checkout.
		if _, err := runGit(ctx, req.RepoPath, "worktree", "add", path, branch); err != nil {
			if preserved && (worktreeAddOccupied(err) || (Git{}).CheckBoundRetainedRetry(ctx, req.RepoPath, branch, req.RetainedRetryBase, req.RetainedRetryRepo) != nil) {
				return Worktree{}, retainedRetryBlocked(ctx)
			}
			return Worktree{}, err
		}
	} else {
		if strings.TrimSpace(req.IntegrationBranch) == "" {
			return Worktree{}, fmt.Errorf("workspace: integration branch required")
		}
		start := req.IntegrationBranch
		if sp := strings.TrimSpace(req.StartPoint); sp != "" {
			// An explicit base that does not resolve fails the launch instead of
			// quietly starting at the integration branch.
			if _, err := runGit(ctx, req.RepoPath, "rev-parse", "--verify", "--quiet", sp+"^{commit}"); err != nil {
				return Worktree{}, err
			}
			start = sp
		}
		if _, err := runGit(ctx, req.RepoPath, "worktree", "add", "-b", branch, path, start); err != nil {
			return Worktree{}, err
		}
	}
	base, err := runGit(ctx, path, "rev-parse", "HEAD")
	if err != nil {
		return Worktree{}, err
	}
	if preserved && (base != req.RetainedRetryBase ||
		(Git{}).RetainedCheckoutTip(ctx, req.RepoPath, branch, path, req.RetainedRetryRepo) != base) {
		// Leave an unverified checkout as-is. In particular, do not
		// write result exclusions through an unrelated Git directory.
		return Worktree{}, retainedRetryBlocked(ctx)
	}
	if err := excludeResultFile(ctx, path); err != nil {
		return Worktree{}, err
	}
	return Worktree{Path: path, Branch: branch, BaseCommit: strings.TrimSpace(base)}, nil
}

// detachCardBranch frees the card branch when a previous attempt's worktree
// still has it checked out. The worktree directory and its commits stay.
func detachCardBranch(ctx context.Context, repo, branch string) error {
	raw, err := runGit(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	want := "refs/heads/" + branch
	var path, checked string
	release := func() error {
		if path == "" || checked != want {
			path, checked = "", ""
			return nil
		}
		if _, err := runGit(ctx, path, "checkout", "--detach"); err != nil {
			return err
		}
		path, checked = "", ""
		return nil
	}
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			if err := release(); err != nil {
				return err
			}
			continue
		}
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch key {
		case "worktree":
			path = val
		case "branch":
			checked = val
		}
	}
	return release()
}

// Commit runs git add -A and commits when anything other than the excluded
// result file changed. A clean tree returns an empty hash and a nil error.
func (Git) Commit(ctx context.Context, worktree, message string) (string, error) {
	if strings.TrimSpace(worktree) == "" {
		return "", fmt.Errorf("workspace: commit worktree required")
	}
	ctx = WithGitEvidence(ctx, "", "", worktree)
	if _, err := runGit(ctx, worktree, "add", "-A"); err != nil {
		return "", err
	}
	status, err := runGit(ctx, worktree, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(status) == "" {
		return "", nil
	}
	if strings.TrimSpace(message) == "" {
		message = "cardex: workspace commit"
	}
	if _, err := runGit(ctx, worktree,
		"-c", "user.name=cardex",
		"-c", "user.email=cardex@cardex.invalid",
		"-c", "commit.gpgsign=false",
		"commit", "-m", message,
	); err != nil {
		return "", err
	}
	head, err := runGit(ctx, worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(head), nil
}

// Diff reports the patch and changed paths between base and the worktree,
// including untracked files and excluding the result file.
func (Git) Diff(ctx context.Context, worktree, base string) (Diff, error) {
	if strings.TrimSpace(worktree) == "" || strings.TrimSpace(base) == "" {
		return Diff{}, fmt.Errorf("workspace: diff worktree and base required")
	}
	ctx = WithGitEvidence(ctx, "", "", worktree)
	names, err := runGit(ctx, worktree, "diff", "--name-only", "--relative", base)
	if err != nil {
		return Diff{}, err
	}
	untracked, err := runGit(ctx, worktree, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return Diff{}, err
	}
	patch, err := runGitRaw(ctx, worktree, "diff", "--no-ext-diff", base)
	if err != nil {
		return Diff{}, err
	}
	files := splitLines(names)
	extra := splitLines(untracked)
	var buf bytes.Buffer
	buf.Write(patch)
	for _, rel := range extra {
		rel = filepath.ToSlash(rel)
		if rel == "" || rel == ".cardex-result.md" {
			continue
		}
		files = append(files, rel)
		body, err := os.ReadFile(filepath.Join(worktree, filepath.FromSlash(rel)))
		if err != nil {
			return Diff{}, err
		}
		if buf.Len() > 0 && !bytes.HasSuffix(buf.Bytes(), []byte("\n")) {
			buf.WriteByte('\n')
		}
		fmt.Fprintf(&buf, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", rel, rel, rel)
		for _, line := range bytes.Split(body, []byte("\n")) {
			buf.WriteString("+")
			buf.Write(line)
			buf.WriteByte('\n')
		}
	}
	files = cleanPaths(files)
	return Diff{Patch: buf.String(), Files: files}, nil
}

// Remove deletes the worktree and leaves the card branch in place.
func (Git) Remove(ctx context.Context, worktree string) error {
	if strings.TrimSpace(worktree) == "" {
		return fmt.Errorf("workspace: remove worktree required")
	}
	abs, err := filepath.Abs(worktree)
	if err != nil {
		return err
	}
	if gitdir, stale := StaleGitdir(abs); stale {
		return &StaleWorktreeError{Path: abs, Gitdir: gitdir}
	}
	ctx = WithGitEvidence(ctx, "", "", abs)
	common, err := gitCommonDir(ctx, abs)
	if err != nil {
		return err
	}
	// Executors leave read-only trees behind (the Go module cache is 0444
	// files in 0555 directories). git worktree remove then deletes half the
	// tree, drops the admin directory, and fails, leaving an orphan. Make
	// this worktree's own files writable first.
	makeWritable(abs)
	args := []string{"--git-dir", common, "worktree", "remove", "--force", abs}
	cmd := proc.Git(ctx, nil, args...)
	out, err := cmd.CombinedOutput()
	return GitFailure(ctx, "", args, err, out)
}

// BlockPush turns on per-worktree config, points core.hooksPath at the
// Cardex reject-all hook, and sets every remote pushurl to an invalid
// address. Inherited pushurls stay in the effective list, and --no-verify
// skips the hook. A push that names a URL directly, including "." and a
// relative path, is rewritten by an empty pushInsteadOf. A longer inherited
// or process-level pushInsteadOf outranks that empty prefix, and a direct
// URL has no receivepack. push.followTags is not a boolean, so git push
// dies while reading config, before --push-option, -o, -c
// push.pushOption, --signed,
// --no-signed, --signed=if-asked, or --no-verify can replace a push
// default. A later -c push.followTags= value does not drop the worktree
// value; git still rejects it. Fetch and ls-remote do not read
// push.followTags. The newline push option and the reject-all hook stay;
// they are not this guarantee.
// The empty rewrite is ignored when a remote already has a pushurl.
// http(s), ftp, and ftps also ignore receivepack. Those pushes still die
// on the non-boolean push.followTags before transport. url.*.insteadOf is
// not set, because it would rewrite fetch and ls-remote to the blocked
// address. protocol.allow is left unset. Push-related keys in the main
// repository config are left alone.
func (Git) BlockPush(ctx context.Context, worktree string) error {
	if strings.TrimSpace(worktree) == "" {
		return fmt.Errorf("workspace: block push worktree required")
	}
	// extensions.worktreeConfig has to live in the common config; otherwise
	// git refuses --worktree. It is not a push URL and does not set hooksPath.
	ctx = WithGitEvidence(ctx, "", "", worktree)
	if _, err := runGit(ctx, worktree, "config", "extensions.worktreeConfig", "true"); err != nil {
		return err
	}
	dir, err := hookDir()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if _, err := runGit(ctx, worktree, "config", "--worktree", "core.hooksPath", abs); err != nil {
		return err
	}
	// An empty prefix matches every push URL, including "." and "nested/bare.git".
	// Fetch does not consult pushInsteadOf. A longer prefix wins; the
	// non-boolean push.followTags below still refuses that destination.
	if _, err := runGit(ctx, worktree, "config", "--worktree", "--add", "url."+blockedPushURL+"/.pushInsteadOf", ""); err != nil {
		return err
	}
	reject, err := proc.Tool("false")
	if err != nil {
		return fmt.Errorf("workspace: push reject command: %w", err)
	}
	// git push parses every push.followTags value with the boolean parser.
	// A non-boolean dies before command-line push options or signing flags
	// are applied, and a higher-priority -c push.followTags=false does not
	// skip the worktree value. That refusal covers an inherited or direct
	// http, https, ftp, or ftps push URL, including --no-verify, without
	// rewriting the address fetch and ls-remote use. Fetch and ls-remote
	// do not read push.followTags.
	if _, err := runGit(ctx, worktree, "config", "--worktree", "push.followTags", blockedPushFollowTags); err != nil {
		return err
	}
	// The newline push option still refuses a push that does not replace it.
	// --push-option and -o replace it, so it is not the guarantee above.
	if _, err := runGit(ctx, worktree, "config", "--worktree", "push.pushOption", blockedPushOption); err != nil {
		return err
	}
	// Worktree values override an inherited push.gpgSign=false. They do not
	// change the main repository config. gpg.format pins OpenPGP so an
	// inherited ssh signer is not used. Turning signing off skips this
	// path; the non-boolean push.followTags above still refuses the push.
	if _, err := runGit(ctx, worktree, "config", "--worktree", "push.gpgSign", "true"); err != nil {
		return err
	}
	if _, err := runGit(ctx, worktree, "config", "--worktree", "gpg.format", "openpgp"); err != nil {
		return err
	}
	if _, err := runGit(ctx, worktree, "config", "--worktree", "gpg.program", reject); err != nil {
		return err
	}
	raw, err := runGit(ctx, worktree, "remote")
	if err != nil {
		return err
	}
	for _, name := range splitLines(raw) {
		if _, err := runGit(ctx, worktree, "config", "--worktree", "remote."+name+".pushurl", blockedPushURL); err != nil {
			return err
		}
		// receivepack runs for local, git, and ssh pushes, including each
		// inherited pushurl, and --no-verify does not skip it. Fetch uses
		// upload-pack and is left alone.
		if _, err := runGit(ctx, worktree, "config", "--worktree", "remote."+name+".receivepack", reject); err != nil {
			return err
		}
	}
	return nil
}

const blockedPushURL = "invalid://cardex.blocked/push"

// blockedPushFollowTags is not a boolean. git push rejects it while
// reading config. Fetch and ls-remote do not consult this key.
const blockedPushFollowTags = "cardex-blocked"

// blockedPushOption contains a newline. git push rejects that only when
// the command does not replace it with --push-option or -o.
const blockedPushOption = "cardex-blocked\nrefuse"

func excludeResultFile(ctx context.Context, worktree string) error {
	gitDir, err := runGit(ctx, worktree, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	info := filepath.Join(strings.TrimSpace(gitDir), "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		return err
	}
	path := filepath.Join(info, "exclude")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if !bytes.Contains(existing, []byte(".cardex-result.md")) {
		if len(existing) > 0 && !bytes.HasSuffix(existing, []byte("\n")) {
			existing = append(existing, '\n')
		}
		existing = append(existing, []byte("/.cardex-result.md\n")...)
		if err := os.WriteFile(path, existing, 0o644); err != nil {
			return err
		}
	}
	// Linked worktrees share $GIT_COMMON_DIR/info. Git does not read
	// $GIT_DIR/info/exclude for them, so point this worktree's own
	// core.excludesFile at the file just written.
	ctx = WithGitEvidence(ctx, "", "", worktree)
	if _, err := runGit(ctx, worktree, "config", "extensions.worktreeConfig", "true"); err != nil {
		return err
	}
	if _, err := runGit(ctx, worktree, "config", "--worktree", "core.excludesFile", path); err != nil {
		return err
	}
	return nil
}

// StaleWorktreeError reports a worktree whose .git file points at an admin
// directory that no longer exists. git cannot remove it; it is left on disk
// for a person to inspect.
type StaleWorktreeError struct {
	Path   string
	Gitdir string
}

func (e *StaleWorktreeError) Error() string {
	return fmt.Sprintf("workspace: orphaned worktree %s (gitdir %s is gone)", e.Path, e.Gitdir)
}

// StaleGitdir reports whether dir is a linked worktree whose .git file names
// a gitdir that does not exist, and returns that gitdir.
func StaleGitdir(dir string) (string, bool) {
	body, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(body))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", false
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if gitdir == "" {
		return "", false
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	if _, err := os.Stat(gitdir); err == nil || !os.IsNotExist(err) {
		return gitdir, false
	}
	return gitdir, true
}

// makeWritable adds owner write permission to every directory and file under
// root. Errors are ignored; git reports anything it still cannot delete.
func makeWritable(root string) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		if mode := info.Mode().Perm(); mode&0o200 == 0 {
			_ = os.Chmod(path, mode|0o200)
		}
		return nil
	})
}

func gitCommonDir(ctx context.Context, worktree string) (string, error) {
	common, err := runGit(ctx, worktree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		common, err = runGit(ctx, worktree, "rev-parse", "--git-common-dir")
		if err != nil {
			return "", err
		}
		common = strings.TrimSpace(common)
		if !filepath.IsAbs(common) {
			common = filepath.Join(worktree, common)
		}
		return filepath.Clean(common), nil
	}
	return filepath.Clean(strings.TrimSpace(common)), nil
}

func cleanPaths(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range in {
		p = filepath.ToSlash(strings.TrimSpace(p))
		if p == "" || p == ".cardex-result.md" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func splitLines(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGitRaw(ctx, dir, args...)
	return strings.TrimSpace(string(out)), err
}

func runGitRaw(ctx context.Context, dir string, args ...string) ([]byte, error) {
	rawEnv := os.Environ()
	cmdArgs := args
	if proc.ExactGitObjects(ctx) {
		cmdArgs = append([]string{"--no-replace-objects"}, args...)
		rawEnv = proc.GitObjectScopeEnv(rawEnv)
	}
	cmd := proc.Git(ctx, append(rawEnv, "GIT_TERMINAL_PROMPT=0"), cmdArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		out := stderr.Bytes()
		if len(bytes.TrimSpace(out)) == 0 {
			out = stdout.Bytes()
		}
		return stdout.Bytes(), GitFailure(ctx, dir, args, err, out)
	}
	return stdout.Bytes(), nil
}

// CommitCandidate captures only product changes from the persisted attempt
// checkout. A detached review may return its exact base, but never publishes
// changes of its own. On a mismatch leave the index and author commits intact
// for inspection rather than repairing the candidate.
func (Git) CommitCandidate(ctx context.Context, repo, worktree, branch, base, message string, review bool) (string, error) {
	ctx = WithGitEvidence(ctx, "", "", worktree)
	if !optionalOID(base, 40) && !optionalOID(base, 64) {
		return "", fmt.Errorf("workspace: missing exact candidate base")
	}
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		if os.Getenv(key) != "" {
			return "", fmt.Errorf("workspace: alternate Git checkout or index is not supported")
		}
	}
	if branch == "" && !review {
		return "", fmt.Errorf("workspace: missing author branch")
	}
	path, pathInfo, ok := retainedCheckoutPath(worktree)
	if !ok || repo == "" {
		return "", fmt.Errorf("workspace: missing managed checkout")
	}
	admin, adminInfo := retainedLinkedAdmin(ctx, repo, path, pathInfo)
	if adminInfo == nil {
		return "", fmt.Errorf("workspace: checkout does not belong to the project")
	}
	lineEndingConfig := readSafeLineEndingConfig(ctx, path)
	commandWithCtx := func(cmdCtx context.Context, args ...string) *exec.Cmd {
		cmd := optionalGitWithConfig(cmdCtx, path, lineEndingConfig, args...)
		cmd.Env = append(cmd.Env, "GIT_GRAFT_FILE="+os.DevNull)
		return cmd
	}
	command := func(args ...string) *exec.Cmd {
		return commandWithCtx(ctx, args...)
	}
	gitWithStdin := func(stdin string, args ...string) (string, error) {
		cmd := command(args...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout bytes.Buffer
		var stderr limitedBuffer
		stderr.limit = maxCandidateStderrBytes
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", candidateGitFailure(ctx, path, args, err, stderr.Bytes(), stderr.truncated)
		}
		return stdout.String(), nil
	}
	git := func(args ...string) (string, error) {
		return gitWithStdin("", args...)
	}
	line := func(args ...string) string {
		raw, _ := git(args...)
		return strings.TrimSpace(raw)
	}
	ref := "refs/heads/" + branch
	if branch != "" {
		if _, err := git("check-ref-format", ref); err != nil {
			return "", err
		}
	}
	check := func(head string) error {
		current, currentInfo, ok := retainedCheckoutPath(worktree)
		if !ok || current != path || !os.SameFile(pathInfo, currentInfo) {
			return fmt.Errorf("workspace: candidate checkout changed")
		}
		dir, info := retainedLinkedAdmin(ctx, repo, path, pathInfo)
		if info == nil || dir != admin || !os.SameFile(adminInfo, info) {
			return fmt.Errorf("workspace: candidate Git directory changed")
		}
		index := filepath.Clean(filepath.FromSlash(line("rev-parse", "--path-format=absolute", "--git-path", "index")))
		parent, parentInfo, ok := retainedCheckoutPath(filepath.Dir(index))
		idx, err := os.Lstat(index)
		if !ok || parent != admin || !os.SameFile(parentInfo, adminInfo) ||
			err != nil || !idx.Mode().IsRegular() || filepath.Base(index) != "index" {
			return fmt.Errorf("workspace: candidate index is not the managed index")
		}
		binding, bindErr := optionalGitOutput(ctx, path, "symbolic-ref", "--quiet", "HEAD")
		if review {
			var exit *exec.ExitError
			if binding != "" || !errors.As(bindErr, &exit) || exit.ExitCode() != 1 || head != base {
				return fmt.Errorf("workspace: detached review is not at its exact base")
			}
		} else if bindErr != nil || binding != ref ||
			line("for-each-ref", "--format=%(refname)%00%(objectname)%00%(symref)", ref) != ref+"\x00"+head+"\x00" {
			return fmt.Errorf("workspace: candidate is not on the recorded branch")
		}
		if line("rev-parse", "--verify", "HEAD^{commit}") != head {
			return fmt.Errorf("workspace: candidate HEAD changed")
		}
		return nil
	}
	head := line("rev-parse", "--verify", "HEAD^{commit}")
	if !optionalOID(head, len(base)) {
		return "", fmt.Errorf("workspace: invalid candidate HEAD")
	}
	if err := check(head); err != nil {
		return "", err
	}
	if _, err := git("merge-base", "--is-ancestor", base, head); err != nil {
		return "", fmt.Errorf("workspace: candidate is not descended from its recorded base: %w", err)
	}
	// Only these two root paths are runtime receipts. Names are compared
	// without ASCII case distinctions so the check is consistent on Mac/Windows.
	receipt := func(name string) bool {
		return strings.EqualFold(name, ".cardex-result.md") || strings.EqualFold(name, ".cardex-strong-references.json")
	}
	hasReceipt := func(paths string) bool {
		for name := range strings.SplitSeq(paths, "\x00") {
			root, _, _ := strings.Cut(name, "/")
			if receipt(root) {
				return true
			}
		}
		return false
	}
	var (
		inheritedGitlinks       map[string]bool
		inheritedGitlinksLoaded bool
	)
	loadTreeGitlinks := func(object string) (map[string]bool, error) {
		raw, err := git("ls-tree", "-r", "-z", object)
		if err != nil {
			return nil, err
		}
		gitlinks := make(map[string]bool)
		for entry := range strings.SplitSeq(raw, "\x00") {
			if !strings.HasPrefix(entry, "160000 ") {
				continue
			}
			_, name, ok := strings.Cut(entry, "\t")
			if ok && name != "" {
				gitlinks[normalizeSubmodulePath(name)] = true
			}
		}
		return gitlinks, nil
	}
	// An undeclared gitlink path is only exempt as a pre-existing baseline
	// gitlink while it is still present as mode 160000 in both base and HEAD.
	// If an author commit deleted or replaced the baseline gitlink, a new
	// nested repo appearing at the same path must be refused.
	isInheritedGitlink := func(rel string) (bool, error) {
		if !inheritedGitlinksLoaded {
			baseGitlinks, err := loadTreeGitlinks(base)
			if err != nil {
				return false, err
			}
			if head == base || len(baseGitlinks) == 0 {
				inheritedGitlinks = baseGitlinks
			} else {
				headGitlinks, err := loadTreeGitlinks(head)
				if err != nil {
					return false, err
				}
				inheritedGitlinks = make(map[string]bool, len(baseGitlinks))
				for name := range baseGitlinks {
					if headGitlinks[name] {
						inheritedGitlinks[name] = true
					}
				}
			}
			inheritedGitlinksLoaded = true
		}
		return inheritedGitlinks[normalizeSubmodulePath(rel)], nil
	}
	newIndexDeclaredSubmodule := func() func(string) (bool, error) {
		var (
			submodules map[string]bool
			loaded     bool
		)
		return func(rel string) (bool, error) {
			if !loaded {
				var err error
				submodules, err = loadIndexDeclaredSubmodules(ctx, path, git, commandWithCtx)
				if err != nil {
					return false, err
				}
				loaded = true
			}
			return submodules[normalizeSubmodulePath(rel)], nil
		}
	}
	newWorktreeDeclaredSubmodule := func() func(string) (bool, error) {
		var (
			submodules map[string]bool
			loaded     bool
		)
		return func(rel string) (bool, error) {
			if !loaded {
				var err error
				submodules, err = loadDeclaredSubmodules(ctx, path)
				if err != nil {
					return false, err
				}
				loaded = true
			}
			return submodules[normalizeSubmodulePath(rel)], nil
		}
	}
	inspectIndex := func() ([]string, []string, error) {
		// Candidate capture must not finish an outstanding Git operation or
		// turn conflicts into staged product changes.
		for _, state := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge"} {
			if _, err := os.Lstat(filepath.Join(admin, state)); !os.IsNotExist(err) {
				return nil, nil, fmt.Errorf("workspace: candidate has an unfinished Git operation")
			}
		}
		unmerged, err := git("ls-files", "--unmerged", "-z")
		if err != nil {
			return nil, nil, err
		}
		if unmerged != "" {
			return nil, nil, fmt.Errorf("workspace: candidate index has unresolved entries")
		}
		staged, err := git("ls-files", "--stage", "-z")
		if err != nil {
			return nil, nil, err
		}
		var gitlinks []string
		var indexGitattributes []string
		for entry := range strings.SplitSeq(staged, "\x00") {
			if entry == "" {
				continue
			}
			header, name, ok := strings.Cut(entry, "\t")
			if !ok || name == "" {
				continue
			}
			root, _, _ := strings.Cut(name, "/")
			if receipt(root) {
				return nil, nil, fmt.Errorf("workspace: runtime receipt already tracked or staged in the candidate index")
			}
			fields := strings.Fields(header)
			if len(fields) == 0 {
				continue
			}
			mode := fields[0]
			if mode == "160000" {
				gitlinks = append(gitlinks, normalizeSubmodulePath(name))
			}
			if (name == ".gitattributes" || strings.HasSuffix(name, "/.gitattributes")) &&
				len(fields) >= 3 && fields[2] == "0" &&
				(mode == "100644" || mode == "100755") {
				indexGitattributes = append(indexGitattributes, mode+" "+fields[1]+"\t"+name)
			}
		}
		return gitlinks, indexGitattributes, nil
	}
	newAllowedGitlink := func(isDeclared func(string) (bool, error)) func(string) (bool, error) {
		return func(rel string) (bool, error) {
			declared, err := isDeclared(rel)
			if err != nil || declared {
				return declared, err
			}
			return isInheritedGitlink(rel)
		}
	}
	verifyStagedGitlinks := func(gitlinks []string, isAllowed func(string) (bool, error)) error {
		for _, rel := range gitlinks {
			allowed, err := isAllowed(rel)
			if err != nil {
				return err
			}
			if !allowed {
				return fmt.Errorf("workspace: candidate capture refused: kind=bare_gitlink: gitlink %q (mode 160000) is not declared in .gitmodules", redactRelPath(rel))
			}
		}
		return nil
	}
	checkTree := func(object string) error {
		paths, err := git("ls-tree", "--name-only", "-z", object)
		if err != nil {
			return err
		}
		if hasReceipt(paths) {
			return fmt.Errorf("workspace: runtime receipt already in a candidate tree")
		}
		return nil
	}
	stagedGitlinks, indexGitattributes, err := inspectIndex()
	if err != nil {
		return "", err
	}
	if err := checkTree(head); err != nil {
		return "", err
	}
	history, err := git("rev-list", head, "^"+base)
	if err != nil {
		return "", err
	}
	for _, commit := range strings.Fields(history) {
		if commit != head {
			if err := checkTree(commit); err != nil {
				return "", err
			}
		}
	}
	exclusions := []string{":(top,icase,exclude,literal).cardex-result.md", ":(top,icase,exclude,literal).cardex-strong-references.json"}
	if review {
		if err := verifyStagedGitlinks(stagedGitlinks, newAllowedGitlink(newIndexDeclaredSubmodule())); err != nil {
			return "", err
		}
		args := append([]string{"status", "--porcelain", "--untracked-files=all", "--", "."}, exclusions...)
		status, err := git(args...)
		if err != nil {
			return "", err
		}
		if status != "" {
			return "", fmt.Errorf("workspace: detached review contains product changes")
		}
		if err := check(head); err != nil {
			return "", err
		}
		// Keep the clean-review convention so harvest can establish its
		// own clean, exact checkout evidence before and after acceptance.
		return "", nil
	}
	// Enumerate changed tracked paths (including deletions) and nonignored
	// untracked paths. Pass names literally, NUL-delimited, in a single add.
	paths, err := git("ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	var stage strings.Builder
	var stageNames []string
	seen := make(map[string]bool)
	for name := range strings.SplitSeq(paths, "\x00") {
		root, _, _ := strings.Cut(name, "/")
		if name == "" || receipt(root) || seen[name] {
			continue
		}
		seen[name] = true
		stageNames = append(stageNames, name)
		stage.WriteString(name)
		stage.WriteByte(0)
	}
	// Determine the effective .gitmodules that will exist in the candidate
	// index after staging stageNames: only consult the worktree .gitmodules
	// when it is being staged/modified/deleted; otherwise consult the current
	// index entry so an ignored untracked .gitmodules cannot authorize capture.
	pendingDeclaredSubmodule := newIndexDeclaredSubmodule()
	if seen[".gitmodules"] {
		pendingDeclaredSubmodule = newWorktreeDeclaredSubmodule()
	}
	// Exclude staged gitlinks that staging stageNames will remove or replace
	// with a non-directory entry (for example, when an author stages a valid
	// submodule and .gitmodules and then deletes both from the worktree).
	// Post-stage inspection still verifies every gitlink left in the index.
	pendingStagedGitlinks := stagedGitlinks
	if len(stagedGitlinks) > 0 && len(stageNames) > 0 {
		deletedRaw, err := git("ls-files", "--deleted", "-z")
		if err != nil {
			return "", err
		}
		deleted := make(map[string]bool)
		for name := range strings.SplitSeq(deletedRaw, "\x00") {
			if norm := normalizeSubmodulePath(name); norm != "" {
				deleted[norm] = true
			}
		}
		stagedUpdate := make(map[string]bool, len(stageNames))
		for _, name := range stageNames {
			if norm := normalizeSubmodulePath(name); norm != "" {
				stagedUpdate[norm] = true
			}
		}
		pendingStagedGitlinks = make([]string, 0, len(stagedGitlinks))
		for _, rel := range stagedGitlinks {
			if stagedUpdate[rel] {
				if deleted[rel] {
					continue
				}
				if info, statErr := os.Lstat(filepath.Join(path, filepath.FromSlash(rel))); statErr == nil && !info.IsDir() {
					continue
				}
			}
			pendingStagedGitlinks = append(pendingStagedGitlinks, rel)
		}
	}
	pendingAllowedGitlink := newAllowedGitlink(pendingDeclaredSubmodule)
	if err := verifyStagedGitlinks(pendingStagedGitlinks, pendingAllowedGitlink); err != nil {
		return "", err
	}
	if len(stageNames) > 0 {
		if err := rejectUndeclaredNestedRepos(path, stageNames, pendingAllowedGitlink); err != nil {
			return "", err
		}
		if err := ensureCandidateCleanFilters(ctx, path, len(base), stageNames, indexGitattributes, gitWithStdin, command); err != nil {
			return "", err
		}
	}
	if stage.Len() > 0 {
		if _, err := gitWithStdin(stage.String(), "--literal-pathspecs", "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", err
		}
	}
	postStageGitlinks, _, err := inspectIndex()
	if err != nil {
		return "", err
	}
	if err := verifyStagedGitlinks(postStageGitlinks, newAllowedGitlink(newIndexDeclaredSubmodule())); err != nil {
		return "", err
	}
	rawTree, err := git("write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(rawTree)
	if !optionalOID(tree, len(base)) {
		return "", fmt.Errorf("workspace: invalid candidate tree")
	}
	if err := checkTree(tree); err != nil {
		return "", err
	}
	if err := check(head); err != nil {
		return "", err
	}
	headTree := line("rev-parse", "--verify", head+"^{tree}")
	if !optionalOID(headTree, len(base)) {
		return "", fmt.Errorf("workspace: invalid author tree")
	}
	candidate := head
	if tree != headTree {
		raw, err := git("-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false",
			"commit-tree", tree, "-p", head, "-m", message)
		if err != nil {
			return "", err
		}
		candidate = strings.TrimSpace(raw)
		if !optionalOID(candidate, len(base)) || line("rev-parse", "--verify", candidate+"^{tree}") != tree ||
			line("rev-parse", "--verify", candidate+"^") != head {
			return "", fmt.Errorf("workspace: captured commit does not match verified tree and parent")
		}
		if err := check(head); err != nil {
			return "", err
		}
		if _, err := git("update-ref", "--no-deref", ref, candidate, head); err != nil {
			return "", err
		}
	}
	if err := check(candidate); err != nil {
		return "", err
	}
	if line("rev-parse", "--verify", "HEAD^{tree}") != tree || line("write-tree") != tree {
		return "", fmt.Errorf("workspace: captured HEAD or index no longer matches the verified tree")
	}
	if candidate == base {
		return "", nil // no author or captured changes
	}
	return candidate, nil
}

const (
	maxCandidateStderrBytes = 4096
	maxRenderedStderrBytes  = 320
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if b.limit <= 0 {
		return origLen, nil
	}
	rem := b.limit - b.buf.Len()
	if rem <= 0 {
		b.truncated = true
		return origLen, nil
	}
	if len(p) > rem {
		b.truncated = true
		p = p[:rem]
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

func (b *limitedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func candidateGitCommandArgs(args []string) []string {
	for len(args) > 0 {
		if len(args) >= 2 && (args[0] == "-c" || args[0] == "-C" || args[0] == "--git-dir") {
			args = args[2:]
			continue
		}
		if args[0] == "--literal-pathspecs" || args[0] == "--no-replace-objects" || args[0] == "--no-optional-locks" {
			args = args[1:]
			continue
		}
		break
	}
	return args
}

func candidateGitFailure(ctx context.Context, path string, args []string, err error, stderr []byte, truncated bool) error {
	base := GitFailure(ctx, path, candidateGitCommandArgs(args), err, stderr)
	diag := redactBoundedStderr(stderr, truncated)
	if diag == "" {
		return base
	}
	return fmt.Errorf("%w (stderr=%q)", base, diag)
}

func redactBoundedStderr(raw []byte, truncated bool) string {
	if len(raw) == 0 {
		return ""
	}
	lower := strings.ToLower(string(raw))
	var diagnostic string
	switch {
	case strings.Contains(lower, "index.lock"):
		diagnostic = "index.lock"
	case strings.Contains(lower, "crlf would be replaced by lf"),
		strings.Contains(lower, "lf would be replaced by crlf"):
		diagnostic = "line-ending conversion refused (CRLF)"
	case strings.Contains(lower, "external filter"):
		diagnostic = "external filter failed"
	case strings.Contains(lower, "pathspec") && strings.Contains(lower, "did not match"):
		diagnostic = "pathspec did not match any files"
	default:
		diagnostic = "Git command failed"
	}
	if truncated {
		diagnostic += "..."
	}
	return diagnostic
}

func sanitizeSingleLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || r == ' ' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		if maxBytes <= 0 {
			return ""
		}
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n])
}

func normalizeSubmodulePath(p string) string {
	p = filepath.ToSlash(p)
	for strings.HasPrefix(p, "./") {
		p = strings.TrimPrefix(p, "./")
	}
	p = strings.TrimRight(p, "/")
	if p == "" || p == "." {
		return ""
	}
	p = slashpath.Clean(p)
	if p == "" || p == "." {
		return ""
	}
	return p
}

const maxGitmodulesBytes = 1 << 20

func loadDeclaredSubmodules(ctx context.Context, worktree string) (map[string]bool, error) {
	gmPath := filepath.Join(worktree, ".gitmodules")
	info, err := os.Lstat(gmPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	f, err := os.Open(gmPath)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxGitmodulesBytes+1))
	_ = f.Close()
	if readErr != nil || len(raw) > maxGitmodulesBytes {
		return nil, fmt.Errorf("workspace: .gitmodules could not be read safely")
	}
	return parseDeclaredSubmodules(ctx, worktree, raw)
}

func loadIndexDeclaredSubmodules(
	ctx context.Context,
	worktree string,
	git func(args ...string) (string, error),
	commandWithCtx func(cmdCtx context.Context, args ...string) *exec.Cmd,
) (map[string]bool, error) {
	entry, err := git("ls-files", "--stage", "-z", "--", ".gitmodules")
	if err != nil {
		return nil, err
	}
	if entry == "" {
		return nil, nil
	}
	regular := false
	for rec := range strings.SplitSeq(entry, "\x00") {
		if rec == "" {
			continue
		}
		header, name, ok := strings.Cut(rec, "\t")
		if !ok || name != ".gitmodules" {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) < 3 || fields[2] != "0" {
			continue
		}
		if fields[0] == "100644" || fields[0] == "100755" {
			regular = true
		}
		break
	}
	if !regular {
		return nil, nil
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := commandWithCtx(readCtx, "show", ":.gitmodules")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr limitedBuffer
	stderr.limit = maxCandidateStderrBytes
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(out, maxGitmodulesBytes+1))
	if readErr != nil || len(raw) > maxGitmodulesBytes {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("workspace: .gitmodules could not be read safely")
	}
	if err := cmd.Wait(); err != nil {
		return nil, candidateGitFailure(ctx, worktree, []string{"show", ":.gitmodules"}, err, stderr.Bytes(), stderr.truncated)
	}
	return parseDeclaredSubmodules(ctx, worktree, raw)
}

func parseDeclaredSubmodules(ctx context.Context, worktree string, raw []byte) (map[string]bool, error) {
	neutral := filepath.VolumeName(worktree) + string(filepath.Separator)
	cmd := optionalGit(ctx, neutral, "config", "--file", "-", "--no-includes", "--null", "--get-regexp", `^submodule\..*\.path$`)
	cmd.Stdin = bytes.NewReader(raw)
	var stdout bytes.Buffer
	var stderr limitedBuffer
	stderr.limit = maxCandidateStderrBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return nil, nil
		}
		return nil, candidateGitFailure(ctx, worktree, []string{"config"}, err, stderr.Bytes(), stderr.truncated)
	}
	declared := make(map[string]bool)
	for entry := range strings.SplitSeq(stdout.String(), "\x00") {
		if entry == "" {
			continue
		}
		_, val, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		if norm := normalizeSubmodulePath(val); norm != "" {
			declared[norm] = true
		}
	}
	return declared, nil
}

func rejectUndeclaredNestedRepos(worktree string, stageNames []string, isAllowed func(string) (bool, error)) error {
	checkedDirs := make(map[string]bool)
	checkDir := func(rel string) error {
		rel = normalizeSubmodulePath(rel)
		if rel == "" || checkedDirs[rel] {
			return nil
		}
		checkedDirs[rel] = true
		dirInfo, err := os.Lstat(filepath.Join(worktree, filepath.FromSlash(rel)))
		if err != nil || !dirInfo.IsDir() {
			return nil
		}
		if _, err := os.Lstat(filepath.Join(worktree, filepath.FromSlash(rel), ".git")); err != nil {
			return nil
		}
		allowed, err := isAllowed(rel)
		if err != nil {
			return err
		}
		if !allowed {
			return fmt.Errorf("workspace: candidate capture refused: kind=nested_git_repo: untracked nested Git repository %q is not declared in .gitmodules", redactRelPath(rel))
		}
		return nil
	}
	for _, name := range stageNames {
		if strings.HasSuffix(name, "/") {
			trimmed := strings.TrimSuffix(name, "/")
			if err := checkDir(trimmed); err != nil {
				return err
			}
			for dir := slashpath.Dir(trimmed); dir != "" && dir != "."; dir = slashpath.Dir(dir) {
				if err := checkDir(dir); err != nil {
					return err
				}
			}
			continue
		}
		if name == ".git" {
			continue
		}
		if before, ok := strings.CutSuffix(name, "/.git"); ok {
			if err := checkDir(before); err != nil {
				return err
			}
		} else if idx := strings.Index(name, "/.git/"); idx > 0 {
			if err := checkDir(name[:idx]); err != nil {
				return err
			}
		} else {
			if err := checkDir(name); err != nil {
				return err
			}
		}
		for dir := slashpath.Dir(name); dir != "" && dir != "."; dir = slashpath.Dir(dir) {
			if err := checkDir(dir); err != nil {
				return err
			}
		}
	}
	return nil
}

func ensureCandidateCleanFilters(
	ctx context.Context,
	worktree string,
	oidLen int,
	stageNames []string,
	indexGitattributes []string,
	gitWithStdin func(stdin string, args ...string) (string, error),
	command func(args ...string) *exec.Cmd,
) error {
	var checkInput strings.Builder
	for _, name := range stageNames {
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		info, err := os.Lstat(filepath.Join(worktree, filepath.FromSlash(name)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil && !info.Mode().IsRegular() {
			continue
		}
		checkInput.WriteString(name)
		checkInput.WriteByte(0)
	}
	if checkInput.Len() == 0 {
		return nil
	}
	inputStr := checkInput.String()
	isolatedOut, err := gitWithStdin(inputStr, "--literal-pathspecs", "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	verified := make(map[string]bool)
	isolatedConcrete := make(map[string]string)
	if err := checkAttrFilterOutput(
		ctx, worktree, oidLen, isolatedOut, indexGitattributes,
		gitWithStdin, command, command, verified, isolatedConcrete, nil,
	); err != nil {
		return err
	}

	effectiveAttrFile, effectiveConfigured := readEffectiveAttributesFile(ctx, worktree)
	if !effectiveConfigured || effectiveAttrFile == "" {
		return nil
	}
	isolatedAttrFile, isolatedConfigured := readIsolatedAttributesFile(command)
	if isolatedConfigured && isolatedAttrFile == effectiveAttrFile {
		return nil
	}
	attrCommand := func(args ...string) *exec.Cmd {
		full := make([]string, 0, 2+len(args))
		full = append(full, "-c", "core.attributesFile="+effectiveAttrFile)
		full = append(full, args...)
		return command(full...)
	}
	attrGitWithStdin := func(stdin string, args ...string) (string, error) {
		full := make([]string, 0, 2+len(args))
		full = append(full, "-c", "core.attributesFile="+effectiveAttrFile)
		full = append(full, args...)
		return gitWithStdin(stdin, full...)
	}
	effectiveOut, err := attrGitWithStdin(inputStr, "--literal-pathspecs", "check-attr", "-z", "--stdin", "filter")
	if err != nil {
		return err
	}
	return checkAttrFilterOutput(
		ctx, worktree, oidLen, effectiveOut, indexGitattributes,
		attrGitWithStdin, attrCommand, command, verified, nil, isolatedConcrete,
	)
}

func readIsolatedAttributesFile(command func(args ...string) *exec.Cmd) (string, bool) {
	cmd := command("config", "--type=path", "--null", "--get", "core.attributesFile")
	var stdout bytes.Buffer
	var stderr limitedBuffer
	stderr.limit = maxCandidateStderrBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", false
	}
	val := strings.TrimSuffix(stdout.String(), "\x00")
	if strings.ContainsRune(val, 0) {
		return "", false
	}
	return val, true
}

func checkAttrFilterOutput(
	ctx context.Context,
	worktree string,
	oidLen int,
	checkAttrOut string,
	indexGitattributes []string,
	attrGitWithStdin func(stdin string, args ...string) (string, error),
	attrCommand func(args ...string) *exec.Cmd,
	configCommand func(args ...string) *exec.Cmd,
	verified map[string]bool,
	recordConcrete map[string]string,
	requireConcrete map[string]string,
) error {
	fields := strings.Split(checkAttrOut, "\x00")
	ambiguous := make(map[string]map[string]bool)
	for i := 0; i+2 < len(fields); i += 3 {
		filePath := fields[i]
		attr := fields[i+1]
		filterName := fields[i+2]
		if attr != "filter" {
			continue
		}
		switch filterName {
		case "set", "unset", "unspecified":
			if ambiguous[filterName] == nil {
				ambiguous[filterName] = make(map[string]bool)
			}
			ambiguous[filterName][filePath] = true
			continue
		}
		if recordConcrete != nil {
			recordConcrete[filePath] = filterName
		}
		if requireConcrete != nil && requireConcrete[filePath] != filterName {
			return fmt.Errorf("workspace: candidate capture refused: kind=missing_filter filter=%q: required Git clean filter is not configured in isolated capture config", redactFilterName(filterName))
		}
		if verified[filterName] {
			continue
		}
		if !isolatedCleanFilterConfigured(configCommand, filterName) {
			return fmt.Errorf("workspace: candidate capture refused: kind=missing_filter filter=%q: required Git clean filter is not configured in isolated capture config", redactFilterName(filterName))
		}
		verified[filterName] = true
	}
	var unresolved []string
	var configuredAmbiguous []string
	probeSet := make(map[string]bool)
	var probePaths []string
	for _, name := range []string{"set", "unset", "unspecified"} {
		paths := ambiguous[name]
		if len(paths) == 0 {
			continue
		}
		configured := verified[name] || isolatedCleanFilterConfigured(configCommand, name)
		if configured {
			verified[name] = true
			if requireConcrete == nil {
				continue
			}
			configuredAmbiguous = append(configuredAmbiguous, name)
		} else {
			unresolved = append(unresolved, name)
		}
		for p := range paths {
			if !probeSet[p] {
				probeSet[p] = true
				probePaths = append(probePaths, p)
			}
		}
	}
	if len(unresolved) > 0 {
		if err := rejectUnconfiguredLiteralStateFilters(ctx, worktree, oidLen, unresolved, ambiguous, probePaths, indexGitattributes, attrGitWithStdin, attrCommand); err != nil {
			return err
		}
	}
	if len(configuredAmbiguous) > 0 {
		matchedByFilter, err := findLiteralStateFilterMatches(ctx, worktree, oidLen, configuredAmbiguous, ambiguous, probePaths, indexGitattributes, attrGitWithStdin, attrCommand)
		if err != nil {
			return err
		}
		if len(matchedByFilter) == 0 {
			return nil
		}
		var verifyNames []string
		verifyAmbiguous := make(map[string]map[string]bool)
		verifyProbeSet := make(map[string]bool)
		var verifyProbePaths []string
		for _, filterName := range configuredAmbiguous {
			matched := matchedByFilter[filterName]
			if len(matched) == 0 {
				continue
			}
			verifyNames = append(verifyNames, filterName)
			verifyAmbiguous[filterName] = matched
			for p := range matched {
				if !verifyProbeSet[p] {
					verifyProbeSet[p] = true
					verifyProbePaths = append(verifyProbePaths, p)
				}
			}
		}
		isolatedMatched, err := findLiteralStateFilterMatches(ctx, worktree, oidLen, verifyNames, verifyAmbiguous, verifyProbePaths, indexGitattributes, attrGitWithStdin, configCommand)
		if err != nil {
			return err
		}
		for _, filterName := range verifyNames {
			isoSet := isolatedMatched[filterName]
			for p := range verifyAmbiguous[filterName] {
				if !isoSet[p] {
					return fmt.Errorf("workspace: candidate capture refused: kind=missing_filter filter=%q: required Git clean filter is not configured in isolated capture config", redactFilterName(filterName))
				}
			}
		}
	}
	return nil
}

// rejectUnconfiguredLiteralStateFilters disambiguates git check-attr's
// overloaded "set", "unset", and "unspecified" outputs by querying Git's own
// :(attr:filter=<name>) matcher against an isolated temporary index seeded
// with the real index's .gitattributes entries plus the candidate regular
// files. Preserving index .gitattributes entries keeps attribute fallback
// consistent with git add (for example when .gitattributes is skip-worktree
// and absent from the worktree) without mutating the worktree index or
// executing any filters.
func rejectUnconfiguredLiteralStateFilters(
	ctx context.Context,
	worktree string,
	oidLen int,
	unresolved []string,
	ambiguous map[string]map[string]bool,
	probePaths []string,
	indexGitattributes []string,
	gitWithStdin func(stdin string, args ...string) (string, error),
	command func(args ...string) *exec.Cmd,
) error {
	matchedByFilter, err := findLiteralStateFilterMatches(ctx, worktree, oidLen, unresolved, ambiguous, probePaths, indexGitattributes, gitWithStdin, command)
	if err != nil {
		return err
	}
	for _, filterName := range unresolved {
		if len(matchedByFilter[filterName]) > 0 {
			return fmt.Errorf("workspace: candidate capture refused: kind=missing_filter filter=%q: required Git clean filter is not configured in isolated capture config", redactFilterName(filterName))
		}
	}
	return nil
}

func findLiteralStateFilterMatches(
	ctx context.Context,
	worktree string,
	oidLen int,
	filterNames []string,
	ambiguous map[string]map[string]bool,
	probePaths []string,
	indexGitattributes []string,
	gitWithStdin func(stdin string, args ...string) (string, error),
	command func(args ...string) *exec.Cmd,
) (map[string]map[string]bool, error) {
	emptyOID := ""
	switch oidLen {
	case 40:
		emptyOID = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	case 64:
		emptyOID = "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"
	default:
		raw, err := gitWithStdin("", "hash-object", "-t", "blob", "--stdin")
		if err != nil {
			return nil, err
		}
		emptyOID = strings.TrimSpace(raw)
	}
	tmpDir, err := os.MkdirTemp("", "cardex-filter-index-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	tmpIndex := filepath.Join(tmpDir, "index")

	runWithIndex := func(stdin string, args ...string) (string, error) {
		cmd := command(args...)
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+tmpIndex)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var stdout bytes.Buffer
		var stderr limitedBuffer
		stderr.limit = maxCandidateStderrBytes
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", candidateGitFailure(ctx, worktree, args, err, stderr.Bytes(), stderr.truncated)
		}
		return stdout.String(), nil
	}

	var indexInput strings.Builder
	seeded := make(map[string]bool, len(indexGitattributes))
	for _, rec := range indexGitattributes {
		indexInput.WriteString(rec)
		indexInput.WriteByte(0)
		if _, name, ok := strings.Cut(rec, "\t"); ok {
			seeded[name] = true
		}
	}
	for _, p := range probePaths {
		if seeded[p] {
			continue
		}
		indexInput.WriteString("100644 ")
		indexInput.WriteString(emptyOID)
		indexInput.WriteByte('\t')
		indexInput.WriteString(p)
		indexInput.WriteByte(0)
	}
	if _, err := runWithIndex(indexInput.String(), "-c", "core.splitIndex=false", "update-index", "-z", "--index-info"); err != nil {
		return nil, err
	}
	matches := make(map[string]map[string]bool)
	for _, filterName := range filterNames {
		matchedOut, err := runWithIndex("", "-c", "core.splitIndex=false", "ls-files", "--cached", "-z", "--", ":(attr:filter="+filterName+")")
		if err != nil {
			return nil, err
		}
		candidates := ambiguous[filterName]
		for matched := range strings.SplitSeq(matchedOut, "\x00") {
			if matched != "" && candidates[matched] {
				if matches[filterName] == nil {
					matches[filterName] = make(map[string]bool)
				}
				matches[filterName][matched] = true
			}
		}
	}
	return matches, nil
}

func isolatedCleanFilterConfigured(command func(args ...string) *exec.Cmd, filterName string) bool {
	if strings.ContainsAny(filterName, "\x00\r\n") {
		return false
	}
	for _, kind := range []string{"clean", "process"} {
		cmd := command("config", "--get", "--", "filter."+filterName+"."+kind)
		var stdout bytes.Buffer
		var stderr limitedBuffer
		stderr.limit = maxCandidateStderrBytes
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil && strings.TrimSpace(stdout.String()) != "" {
			return true
		}
	}
	return false
}

func redactFilterName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return "<redacted>"
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return "<redacted>"
	}
	return name
}

func redactRelPath(p string) string {
	cleaned := sanitizeSingleLine(p)
	if cleaned == "" {
		return "<redacted>"
	}
	if len(cleaned) > 128 {
		return truncateUTF8(cleaned, 125) + "..."
	}
	return cleaned
}
