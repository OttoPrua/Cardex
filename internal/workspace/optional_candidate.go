package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/proc"
)

var (
	ErrOptionalCandidateHeld      = errors.New("optional completion held")
	ErrOptionalIntegrationChanged = errors.New("approved integration ref no longer matches")
	ErrOptionalRefProofAmbiguous  = errors.New("local Git ref proof could not be verified")
	ErrOptionalCandidateDiverged  = errors.New("candidate cannot fast-forward the approved primary")
	ErrOptionalCandidateChanged   = errors.New("primary branch tip changed")
	ErrOptionalRepositoryBusy     = errors.New("project checkout has an operation in progress")
	errOptionalProof              = ErrOptionalRefProofAmbiguous
)

func optionalHold(reason error) error {
	return fmt.Errorf("%w: %w", ErrOptionalCandidateHeld, reason)
}

func optionalOID(s string, length int) bool {
	return len(s) == length && strings.Trim(s, "0123456789abcdef") == ""
}

func optionalAdminStates(ctx context.Context, root *os.Root, repo, worktreeRoot string) (map[string]bool, error) {
	// Keep the linked-ref checks within the same bounded read-only proof
	// even when entered independently from acceptance qualification.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	paths := map[string]bool{repo: true}
	if err := optionalAdminIdle(root); err != nil {
		return nil, err
	}
	if !optionalCheckoutUnlocked(root) {
		return nil, ErrOptionalRepositoryBusy
	}
	width, err := optionalObjectWidth(ctx, repo)
	if err != nil {
		return nil, errOptionalProof
	}
	if err := optionalCheckoutState(ctx, root, root, repo, filepath.Join(repo, ".git"), repo, width); err != nil {
		return nil, err
	}
	if _, err := root.Lstat("worktrees"); errors.Is(err, os.ErrNotExist) {
		return paths, nil
	}
	admins, _, err := openOptionalChild(root, "worktrees")
	if err != nil {
		return nil, errOptionalProof
	}
	defer admins.Close()
	dir, err := admins.Open(".")
	if err != nil {
		return nil, errOptionalProof
	}
	const maxWorktrees = 4096
	entries, err := dir.ReadDir(maxWorktrees + 1)
	_ = dir.Close()
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > maxWorktrees {
		return nil, errOptionalProof
	}
	for _, entry := range entries {
		linked, err := optionalLinkedState(ctx, root, admins, repo, entry.Name(), worktreeRoot, width)
		if err != nil {
			return nil, err
		}
		if paths[linked] {
			return nil, errOptionalProof
		}
		paths[linked] = true
	}
	return paths, nil
}

func optionalLinkedState(ctx context.Context, shared, admins *os.Root, repo, name, worktreeRoot string, width int) (string, error) {
	child, _, err := openOptionalChild(admins, name)
	if err != nil {
		return "", errOptionalProof
	}
	defer child.Close()
	if err := optionalAdminIdle(child); err != nil {
		return "", err
	}
	if !optionalCheckoutUnlocked(child) {
		return "", ErrOptionalRepositoryBusy
	}
	pointer, e1 := optionalFileBytes(child, "gitdir")
	common, e2 := optionalFileBytes(child, "commondir")
	want := filepath.Join(repo, ".git", "worktrees", name)
	if e1 != nil || e2 != nil || optionalWorktreeConfig(ctx, child, repo, want) != nil {
		return "", errOptionalProof
	}
	gitdir := filepath.FromSlash(strings.TrimSuffix(string(pointer), "\n"))
	linked := filepath.Dir(gitdir)
	rel, relErr := filepath.Rel(repo, linked)
	allowedRoot := relErr == nil && rel != "." && filepath.IsLocal(rel)
	if worktreeRoot != "" {
		allowedRoot = filepath.Dir(linked) == worktreeRoot
	}
	if !allowedRoot || filepath.Base(gitdir) != ".git" ||
		!filepath.IsAbs(gitdir) || gitdir != filepath.Clean(gitdir) ||
		filepath.FromSlash(strings.TrimSpace(string(common))) != filepath.Join("..", "..") {
		return "", errOptionalProof
	}
	linkedRoot, _, err := openOptionalAbsoluteDir(linked)
	if err != nil {
		return "", errOptionalProof
	}
	defer linkedRoot.Close()
	back, err := optionalFileBytes(linkedRoot, ".git")
	target, hasPointer := strings.CutPrefix(strings.TrimSuffix(string(back), "\n"), "gitdir: ")
	if err != nil || !hasPointer || filepath.FromSlash(target) != want {
		return "", errOptionalProof
	}
	if err := optionalCheckoutState(ctx, shared, child, repo, want, linked, width); err != nil {
		return "", err
	}
	return linked, nil
}

func optionalCheckoutState(ctx context.Context, shared, admin *os.Root, repo, gitDir, worktree string, width int) error {
	branch, head := optionalHeadResolved(ctx, admin, repo, width)
	if head == nil {
		return errOptionalProof
	}
	if !optionalCheckedOutBranchUnlocked(shared, branch) {
		return ErrOptionalRepositoryBusy
	}
	if !optionalIndexClear(ctx, admin, repo, gitDir, worktree) {
		return errOptionalProof
	}
	if after, err := optionalFileBytes(admin, "HEAD"); err != nil || !bytes.Equal(head, after) {
		return errOptionalProof
	}
	if !optionalCheckedOutBranchUnlocked(shared, branch) {
		return ErrOptionalRepositoryBusy
	}
	return nil
}

func optionalCheckedOutBranchUnlocked(shared *os.Root, branch string) bool {
	if branch == "" { // a verified detached checkout has no branch lock
		return true
	}
	for _, path := range []string{branch + ".lock", "logs/" + branch + ".lock"} {
		if _, err := shared.Lstat(filepath.FromSlash(path)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// Git reads the worktree's own bounded index without optional locks, hooks,
// filters or recursion into submodules. Missing indexes are normal before a
// clone's first checkout; an unsupported or concurrently changing index is
// not evidence of conflict-free checkout state.
func optionalIndexClear(ctx context.Context, admin *os.Root, repo, gitDir, worktree string) bool {
	observe := func() (os.FileInfo, bool) {
		if _, err := admin.Lstat("index.lock"); !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		info, err := admin.Lstat("index")
		if errors.Is(err, os.ErrNotExist) {
			return nil, true
		}
		return info, err == nil && info.Mode().IsRegular()
	}
	before, ok := observe()
	if !ok {
		return false
	}
	unmerged, err := optionalGitOutput(ctx, repo, "--git-dir="+gitDir, "--work-tree="+worktree, "ls-files", "--unmerged", "-z", "--")
	if err != nil || unmerged != "" {
		return false
	}
	after, ok := observe()
	if !ok || before == nil || after == nil {
		return ok && before == nil && after == nil
	}
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func optionalObjectWidth(ctx context.Context, repo string) (int, error) {
	format, err := optionalGitOutput(ctx, repo, "rev-parse", "--show-object-format=storage")
	if err == nil {
		switch format {
		case "sha1":
			return 40, nil
		case "sha256":
			return 64, nil
		}
	}
	return 0, errOptionalProof
}

// Verify a native branch or detached HEAD in each registered checkout. A
// human may have the primary checked out: this proves readability only and
// does not reserve or mutate a ref. Query the already qualified main repo's
// shared refs and objects, not the linked checkout's Git/config discovery.
func optionalHeadResolved(ctx context.Context, admin *os.Root, repo string, width int) (string, []byte) {
	before, err := optionalFileBytes(admin, "HEAD")
	if err != nil {
		return "", nil
	}
	line, terminated := strings.CutSuffix(string(before), "\n")
	if !terminated || strings.ContainsAny(line, "\r\n\x00") {
		return "", nil
	}
	var branch string
	if ref, symbolic := strings.CutPrefix(line, "ref: "); symbolic {
		if !strings.HasPrefix(ref, "refs/heads/") || strings.ContainsAny(ref, " \t") {
			return "", nil
		}
		if _, err := optionalGitOutput(ctx, repo, "check-ref-format", ref); err != nil {
			return "", nil
		}
		if _, present, err := directManualRef(ctx, repo, ref, width); err != nil || !present {
			return "", nil
		}
		branch = ref
	} else {
		if !optionalOID(line, width) {
			return "", nil
		}
		kind, err := optionalGitOutput(ctx, repo, "cat-file", "-t", line)
		if err != nil || kind != "commit" {
			return "", nil
		}
	}
	return branch, before
}

func optionalAdminIdle(root *os.Root) error {
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_START", "BISECT_LOG"} {
		if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return ErrOptionalRepositoryBusy
		}
	}
	return nil
}

func optionalCheckoutUnlocked(root *os.Root) bool {
	for _, name := range []string{"HEAD.lock", "index.lock", "ORIG_HEAD.lock", "config.worktree.lock", "gitdir.lock", "commondir.lock"} {
		if _, err := root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func optionalGit(ctx context.Context, repo string, args ...string) *exec.Cmd {
	return optionalGitWithConfig(ctx, repo, nil, args...)
}

func optionalGitWithConfig(ctx context.Context, repo string, configArgs []string, args ...string) *exec.Cmd {
	fullArgs := make([]string, 0, 9+len(configArgs)+len(args))
	fullArgs = append(fullArgs, "-C", repo, "--no-replace-objects", "--no-optional-locks",
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never")
	fullArgs = append(fullArgs, configArgs...)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = []string{"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "LC_ALL=C"}
	for _, k := range []string{"PATH", "SystemRoot", "WINDIR"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	return cmd
}

func normalGitConfigEnv() []string {
	rawEnv := os.Environ()
	env := make([]string, 0, len(rawEnv)+5)
	for _, entry := range rawEnv {
		key, _, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "GIT_CONFIG") {
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"GIT_GRAFT_FILE="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=",
		"LC_ALL=C",
	)
}

// readSafeLineEndingConfig reads only the effective allowlisted line-ending
// settings (core.autocrlf, core.eol, core.safecrlf) from the repository's
// normal Git configuration environment so isolated candidate capture matches
// checkout line-ending behavior without importing hooks, aliases, filters, or
// credential helpers.
func readSafeLineEndingConfig(ctx context.Context, repo string) []string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := proc.Git(ctx, normalGitConfigEnv(),
		"-C", repo, "--no-replace-objects", "--no-optional-locks",
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never",
		"config", "--null", "--get-regexp", `^(core\.autocrlf|core\.eol|core\.safecrlf)$`,
	)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil
	}
	if err := cmd.Start(); err != nil {
		return nil
	}
	const limit = 64 << 10
	raw, readErr := io.ReadAll(io.LimitReader(out, limit+1))
	if readErr != nil || len(raw) > limit {
		cancel()
		_ = cmd.Wait()
		return nil
	}
	if err := cmd.Wait(); err != nil {
		return nil
	}
	effective := make(map[string]string, 3)
	for entry := range strings.SplitSeq(string(raw), "\x00") {
		if entry == "" {
			continue
		}
		key, val, hasVal := strings.Cut(entry, "\n")
		key = strings.ToLower(strings.TrimSpace(key))
		if canon, ok := validateSafeLineEndingValue(key, val, hasVal); ok {
			effective[key] = canon
		} else {
			delete(effective, key)
		}
	}
	var configArgs []string
	for _, key := range []string{"core.autocrlf", "core.eol", "core.safecrlf"} {
		if val, ok := effective[key]; ok {
			configArgs = append(configArgs, "-c", key+"="+val)
		}
	}
	return configArgs
}

// readEffectiveAttributesFile resolves the effective user/global attributes
// file from the repository's normal Git configuration environment (including
// core.attributesFile with ~ expansion, or Git's default XDG/HOME fallback
// when core.attributesFile is unset) so pre-stage filter checks detect filter
// attributes configured outside isolated capture while keeping staging commands
// config-isolated.
func readEffectiveAttributesFile(ctx context.Context, repo string) (string, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := proc.Git(ctx, normalGitConfigEnv(),
		"-C", repo, "--no-replace-objects", "--no-optional-locks",
		"-c", "core.hooksPath="+os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never",
		"config", "--type=path", "--null", "--get", "core.attributesFile",
	)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", false
	}
	if err := cmd.Start(); err != nil {
		return "", false
	}
	const limit = 64 << 10
	raw, readErr := io.ReadAll(io.LimitReader(out, limit+1))
	if readErr != nil || len(raw) > limit {
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	waitErr := cmd.Wait()
	if waitErr == nil {
		val := strings.TrimSuffix(string(raw), "\x00")
		if strings.ContainsRune(val, 0) {
			return "", false
		}
		return val, true
	}
	var exit *exec.ExitError
	if !errors.As(waitErr, &exit) || exit.ExitCode() != 1 {
		return "", false
	}
	return defaultUserAttributesFile()
}

func defaultUserAttributesFile() (string, bool) {
	var candidate string
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		candidate = filepath.Join(xdg, "git", "attributes")
	} else if home := os.Getenv("HOME"); home != "" {
		candidate = filepath.Join(home, ".config", "git", "attributes")
	} else if userProfile := os.Getenv("USERPROFILE"); userProfile != "" {
		candidate = filepath.Join(userProfile, ".config", "git", "attributes")
	}
	if candidate == "" {
		return "", false
	}
	if _, err := os.Stat(candidate); err != nil {
		return "", false
	}
	return candidate, true
}

func validateSafeLineEndingValue(key, raw string, hasVal bool) (string, bool) {
	parseBool := func(s string) (string, bool) {
		switch strings.ToLower(s) {
		case "true", "yes", "on":
			return "true", true
		case "", "false", "no", "off":
			return "false", true
		}
		return parseGitBoolInt(s)
	}
	switch key {
	case "core.autocrlf":
		if !hasVal {
			return "true", true
		}
		if strings.EqualFold(raw, "input") {
			return "input", true
		}
		return parseBool(raw)
	case "core.eol":
		if !hasVal {
			return "", false
		}
		val := strings.ToLower(raw)
		switch val {
		case "lf", "crlf", "native":
			return val, true
		default:
			return "", false
		}
	case "core.safecrlf":
		if !hasVal {
			return "true", true
		}
		if strings.EqualFold(raw, "warn") {
			return "warn", true
		}
		return parseBool(raw)
	default:
		return "", false
	}
}

// parseGitBoolInt matches Git's git_parse_int / git_parse_signed semantics for
// boolean config values: optional leading ASCII whitespace, optional sign,
// decimal / octal (0...) / hex (0x...), optional k/m/g unit suffix, within
// signed 32-bit int bounds.
func parseGitBoolInt(s string) (string, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\v' || s[i] == '\f' || s[i] == '\r') {
		i++
	}
	if i >= len(s) {
		return "", false
	}
	negative := false
	switch s[i] {
	case '-':
		negative = true
		i++
	case '+':
		i++
	}
	if i >= len(s) {
		return "", false
	}
	base := uint64(10)
	if s[i] == '0' {
		if i+2 < len(s) && (s[i+1] == 'x' || s[i+1] == 'X') && isASCIIHexDigit(s[i+2]) {
			base = 16
			i += 2
		} else {
			base = 8
		}
	}
	maxAbs := uint64(math.MaxInt32)
	if negative {
		maxAbs = uint64(1) << 31
	}
	var val uint64
	digits := 0
	for i < len(s) {
		d, ok := asciiDigitValue(s[i], base)
		if !ok {
			break
		}
		digits++
		if val > (maxAbs-d)/base {
			return "", false
		}
		val = val*base + d
		i++
	}
	if digits == 0 {
		return "", false
	}
	var factor uint64
	switch s[i:] {
	case "":
		factor = 1
	case "k", "K":
		factor = 1 << 10
	case "m", "M":
		factor = 1 << 20
	case "g", "G":
		factor = 1 << 30
	default:
		return "", false
	}
	if val > maxAbs/factor {
		return "", false
	}
	val *= factor
	return strconv.FormatBool(val != 0), true
}

func isASCIIHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func asciiDigitValue(c byte, base uint64) (uint64, bool) {
	var d uint64
	switch {
	case c >= '0' && c <= '9':
		d = uint64(c - '0')
	case c >= 'a' && c <= 'f':
		d = uint64(c-'a') + 10
	case c >= 'A' && c <= 'F':
		d = uint64(c-'A') + 10
	default:
		return 0, false
	}
	if d >= base {
		return 0, false
	}
	return d, true
}

func optionalGitOutput(ctx context.Context, repo string, args ...string) (string, error) {
	// Inputs are local metadata only. Bound worktree list output and kill
	// the invocation if it exceeds the limit instead of draining forever.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := optionalGit(ctx, repo, args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(out, limit+1))
	if err != nil || len(b) > limit {
		cancel()
		_ = cmd.Wait()
		return "", errOptionalProof
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(b)), nil
}
