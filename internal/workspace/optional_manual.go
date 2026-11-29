package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// CaptureOptionalManualPrimary records a durable local observation for the
// owner to land the exact accepted commit. It never edits Git state.
func (Git) CaptureOptionalManualPrimary(ctx context.Context, repo, integration, exact string, roots ...string) (ref, tip string, checkpoint OptionalManualCheckpoint, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, width, err := proveManualRepo(ctx, repo, integration, exact, roots)
	if err != nil {
		return "", "", "", optionalHold(err)
	}
	defer p.close()
	ref, tip, err = readManualRefs(ctx, p, repo, integration, exact, width)
	if err != nil {
		return "", "", "", optionalHold(err)
	}
	if err := manualAncestor(ctx, repo, tip, exact); err != nil {
		return "", "", "", optionalHold(err)
	}
	first, err := manualLog(p.admin, ref)
	c, valid := first.checkpoint(tip)
	if err != nil || !valid {
		return "", "", "", optionalHold(ErrOptionalRefProofAmbiguous)
	}
	nextRef, nextTip, err := readManualRefs(ctx, p, repo, integration, exact, width)
	if err != nil {
		return "", "", "", optionalHold(err)
	}
	second, err := manualLog(p.admin, ref)
	c2, valid := second.checkpoint(tip)
	if err != nil || !valid || c != c2 || !sameManualLog(first, second) || ref != nextRef || tip != nextTip {
		return "", "", "", optionalHold(ErrOptionalRefProofAmbiguous)
	}
	return ref, tip, c, nil
}

// VerifyOptionalManualLandingAfter observes an exact new local ref edge, not
// the identity of the person who executed it or cross-system atomicity.
func (Git) VerifyOptionalManualLandingAfter(ctx context.Context, repo, primary, integration, before, exact string, checkpoint OptionalManualCheckpoint, roots ...string) error {
	return verifyOptionalManualAdvance(ctx, repo, primary, integration, before, exact, exact, checkpoint, roots)
}

// VerifyOptionalManualPrimaryAdvanceAfter proves a new local fast-forward
// from the old handoff's anchor to a different strict ancestor of the still
// approved exact integration tip. It authorizes retirement, never completion.
func (Git) VerifyOptionalManualPrimaryAdvanceAfter(ctx context.Context, repo, primary, integration, before, next, exact string, checkpoint OptionalManualCheckpoint, roots ...string) error {
	if next == exact {
		return optionalHold(ErrOptionalRefProofAmbiguous)
	}
	return verifyOptionalManualAdvance(ctx, repo, primary, integration, before, next, exact, checkpoint, roots)
}

func verifyOptionalManualAdvance(ctx context.Context, repo, primary, integration, before, next, exact string, checkpoint OptionalManualCheckpoint, roots []string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	fence, ok := checkpoint.parse()
	if !ok || !manualPrimary(primary) {
		return optionalHold(ErrOptionalRefProofAmbiguous)
	}
	p, width, err := proveManualRepo(ctx, repo, integration, exact, roots)
	if err != nil {
		return optionalHold(err)
	}
	defer p.close()
	if !optionalOID(before, width) || !optionalOID(next, width) || before == next {
		return optionalHold(ErrOptionalRefProofAmbiguous)
	}
	matches := func() error {
		ref, tip, err := readManualRefs(ctx, p, repo, integration, exact, width)
		if err != nil {
			return err
		}
		if ref != primary || tip != next {
			return ErrOptionalCandidateChanged
		}
		return nil
	}
	if err := matches(); err != nil {
		return optionalHold(err)
	}
	if err := manualAncestor(ctx, repo, before, next); err != nil {
		return optionalHold(err)
	}
	if next != exact {
		if err := manualAncestor(ctx, repo, next, exact); err != nil {
			return optionalHold(err)
		}
	}
	first, err := manualLog(p.admin, primary)
	if err != nil || !first.landed(fence, before, next) {
		return optionalHold(ErrOptionalRefProofAmbiguous)
	}
	if err := matches(); err != nil {
		return optionalHold(err)
	}
	last, err := manualLog(p.admin, primary)
	if err != nil || !last.landed(fence, before, next) || !sameManualLog(first, last) {
		return optionalHold(ErrOptionalRefProofAmbiguous)
	}
	return nil
}

func manualPrimary(ref string) bool { return ref == "refs/heads/main" || ref == "refs/heads/master" }

// ObserveOptionalAcceptanceRef uses the same source, checkout, and
// primary-precedence lock boundary as manual capture/final verification.
// A busy repository is never equivalent to an absent or changed ref.
func ObserveOptionalAcceptanceRef(ctx context.Context, repo, integration string, roots ...string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	p, width, err := proveOptionalSourceRepo(ctx, repo, integration, roots)
	if err != nil {
		return "", false, err
	}
	defer p.close()
	if !p.acceptanceConfig(ctx, repo) {
		return "", false, ErrOptionalRefProofAmbiguous
	}
	observation, err := readOptionalSourceRefs(ctx, p, repo, integration, width)
	if err != nil {
		return "", false, err
	}
	if !p.acceptanceConfig(ctx, repo) {
		return "", false, ErrOptionalRefProofAmbiguous
	}
	return observation.integration, observation.present, nil
}

func proveManualRepo(ctx context.Context, repo, integration, exact string, roots []string) (*optionalRepoProof, int, error) {
	p, width, err := proveOptionalSourceRepo(ctx, repo, integration, roots)
	if err != nil {
		return nil, 0, err
	}
	if !optionalOID(exact, width) {
		p.close()
		return nil, 0, ErrOptionalRefProofAmbiguous
	}
	return p, width, nil
}

func proveOptionalSourceRepo(ctx context.Context, repo, integration string, roots []string) (*optionalRepoProof, int, error) {
	if !strings.HasPrefix(integration, "refs/heads/") || manualPrimary(integration) || strings.ContainsAny(integration, " \t\r\n\x00") {
		return nil, 0, ErrOptionalRefProofAmbiguous
	}
	p, err := proveOptionalRepo(ctx, repo, roots)
	if err != nil {
		return nil, 0, err
	}
	keep := false
	defer func() {
		if !keep {
			p.close()
		}
	}()
	if _, err := optionalGitOutput(ctx, repo, "check-ref-format", integration); err != nil {
		return nil, 0, ErrOptionalRefProofAmbiguous
	}
	for _, args := range [][]string{{"--absolute-git-dir"}, {"--path-format=absolute", "--git-common-dir"}} {
		got, err := optionalGitOutput(ctx, repo, append([]string{"rev-parse"}, args...)...)
		if err != nil || filepath.Clean(filepath.FromSlash(got)) != filepath.Join(repo, ".git") {
			return nil, 0, ErrOptionalRefProofAmbiguous
		}
	}
	width, err := optionalObjectWidth(ctx, repo)
	if err != nil {
		return nil, 0, ErrOptionalRefProofAmbiguous
	}
	keep = true
	return p, width, nil
}

func readManualRefs(ctx context.Context, p *optionalRepoProof, repo, integration, exact string, width int) (string, string, error) {
	observed, err := readOptionalSourceRefs(ctx, p, repo, integration, width)
	if err != nil {
		return "", "", err
	}
	if !observed.present || observed.integration != exact {
		return "", "", ErrOptionalIntegrationChanged
	}
	return observed.primary, observed.tip, nil
}

type optionalSourceRefs struct {
	primary, tip, integration string
	present                   bool
}

func readOptionalSourceRefs(ctx context.Context, p *optionalRepoProof, repo, integration string, width int) (optionalSourceRefs, error) {
	read := func() (optionalSourceRefs, error) {
		if err := optionalSourceIdle(ctx, p, repo, integration); err != nil {
			return optionalSourceRefs{}, err
		}
		ref, tip, err := selectOptionalPrimary(ctx, p.admin, repo, width)
		if err != nil {
			return optionalSourceRefs{}, err
		}
		got, present, err := directManualRef(ctx, repo, integration, width)
		if !optionalCheckedOutBranchUnlocked(p.admin, integration) ||
			!optionalCheckedOutBranchUnlocked(p.admin, "refs/heads/main") ||
			!optionalCheckedOutBranchUnlocked(p.admin, ref) {
			return optionalSourceRefs{}, ErrOptionalRepositoryBusy
		}
		return optionalSourceRefs{primary: ref, tip: tip, integration: got, present: present}, err
	}
	first, err := read()
	if err != nil {
		return optionalSourceRefs{}, err
	}
	last, err := read()
	if err != nil {
		return optionalSourceRefs{}, err
	}
	if first != last {
		// The next stable observation can classify a real change; do not
		// permanently revoke approval from a moving or busy snapshot.
		return optionalSourceRefs{}, ErrOptionalRefProofAmbiguous
	}
	return first, nil
}

func selectOptionalPrimary(ctx context.Context, admin *os.Root, repo string, width int) (string, string, error) {
	for _, ref := range []string{"refs/heads/main", "refs/heads/master"} {
		// A main lock can be creating main, even when it is absent. A
		// master lock matters only on this fallback or on an actively
		// checked-out master already checked by optionalAdminStates.
		if !optionalCheckedOutBranchUnlocked(admin, ref) {
			return "", "", ErrOptionalRepositoryBusy
		}
		tip, present, err := directManualRef(ctx, repo, ref, width)
		if err != nil {
			return "", "", err
		}
		if present {
			return ref, tip, nil
		}
	}
	return "", "", ErrOptionalRefProofAmbiguous
}

func directManualRef(ctx context.Context, repo, ref string, width int) (string, bool, error) {
	if _, err := optionalGitOutput(ctx, repo, "show-ref", "--exists", ref); err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 2 {
			return "", false, nil
		}
		return "", false, ErrOptionalRefProofAmbiguous
	}
	_, err := optionalGitOutput(ctx, repo, "symbolic-ref", "--no-recurse", "--quiet", ref)
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 1 {
		return "", false, ErrOptionalRefProofAmbiguous
	}
	oid, err := optionalGitOutput(ctx, repo, "show-ref", "--verify", "--hash", ref)
	if err != nil || !optionalOID(oid, width) {
		return "", false, ErrOptionalRefProofAmbiguous
	}
	kind, err := optionalGitOutput(ctx, repo, "cat-file", "-t", oid)
	if err != nil || kind != "commit" {
		return "", false, ErrOptionalRefProofAmbiguous
	}
	return oid, true, nil
}

func manualAncestor(ctx context.Context, repo, before, exact string) error {
	kind, err := optionalGitOutput(ctx, repo, "cat-file", "-t", before)
	if err != nil || kind != "commit" {
		return ErrOptionalRefProofAmbiguous
	}
	shallowBefore, beforeErr := optionalGitOutput(ctx, repo, "rev-parse", "--is-shallow-repository")
	if _, err := optionalGitOutput(ctx, repo, "merge-base", "--is-ancestor", before, exact); err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 1 {
			shallowAfter, afterErr := optionalGitOutput(ctx, repo, "rev-parse", "--is-shallow-repository")
			if beforeErr == nil && afterErr == nil && shallowBefore == "false" && shallowAfter == "false" {
				return ErrOptionalCandidateDiverged
			}
		}
		return ErrOptionalRefProofAmbiguous
	}
	return nil
}

func optionalSourceIdle(ctx context.Context, p *optionalRepoProof, repo, integration string) error {
	if !p.safe(ctx, repo) {
		return ErrOptionalRefProofAmbiguous
	}
	unlocked := func() bool {
		for _, name := range []string{"packed-refs.lock", "config.lock", "shallow.lock"} {
			if _, err := p.admin.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				return false
			}
		}
		return optionalCheckedOutBranchUnlocked(p.admin, integration)
	}
	if !unlocked() {
		return ErrOptionalRepositoryBusy
	}
	if _, err := optionalAdminStates(ctx, p.admin, repo, p.worktreeRoot); err != nil {
		return err
	}
	if !unlocked() {
		return ErrOptionalRepositoryBusy
	}
	return nil
}
