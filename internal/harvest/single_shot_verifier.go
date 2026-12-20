package harvest

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/proc"
)

const candidateDirEnv = "CARDEX_CANDIDATE_DIR"

func runSingleShotAcceptance(ctx context.Context, in Input, env, commands []string) (acceptState, string, []byte, []commandRun, error) {
	var zero acceptState
	base := in.Attempt.BaseCommit
	if !IsCommitID(base) || in.SingleShotVerifierRepo == "" {
		return zero, "", nil, nil, errors.New("single-shot verifier requires the trusted repository and an exact attempt base")
	}
	candidate, err := filepath.EvalSymlinks(in.Attempt.Worktree)
	if err != nil {
		return zero, "", nil, nil, err
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return zero, "", nil, nil, err
	}
	repo, err := filepath.EvalSymlinks(in.SingleShotVerifierRepo)
	if err != nil {
		return zero, "", nil, nil, err
	}
	repo, err = filepath.Abs(repo)
	if err != nil {
		return zero, "", nil, nil, err
	}
	if pathInside(candidate, repo) {
		return zero, "", nil, nil, errors.New("single-shot verifier source cannot be inside the candidate")
	}

	temp, err := os.MkdirTemp("", "cardex-spike-verify-")
	if err != nil {
		return zero, "", nil, nil, err
	}
	defer os.RemoveAll(temp)
	physicalTemp, err := filepath.EvalSymlinks(temp)
	if err != nil || pathInside(candidate, physicalTemp) {
		return zero, "", nil, nil, errors.New("single-shot verifier scratch must be separate from the candidate")
	}
	snapshot := filepath.Join(temp, "baseline")
	scratch := filepath.Join(temp, "scratch")
	if err := os.Mkdir(snapshot, 0o700); err != nil {
		return zero, "", nil, nil, err
	}
	if err := os.MkdirAll(filepath.Join(scratch, "tmp"), 0o700); err != nil {
		return zero, "", nil, nil, err
	}
	if err := os.Mkdir(filepath.Join(scratch, "gocache"), 0o700); err != nil {
		return zero, "", nil, nil, err
	}
	if err := exportSingleShotBase(ctx, repo, base, snapshot); err != nil {
		return zero, "", nil, nil, fmt.Errorf("prepare single-shot verifier base %s: %w", base, err)
	}
	env = singleShotVerifierEnv(env, candidate)
	env = append(env, candidateDirEnv+"="+candidate, "TMPDIR="+filepath.Join(scratch, "tmp"),
		"GOTMPDIR="+filepath.Join(scratch, "tmp"), "GOCACHE="+filepath.Join(scratch, "gocache"))
	acc, out, log, runs, err := runAcceptance(ctx, snapshot, commands, env)
	if err == nil {
		log = append([]byte("verifier_base="+base+"\n"), log...)
	}
	return acc, out, log, runs, err
}

func pathInside(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func singleShotVerifierEnv(env []string, candidate string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range proc.GitObjectScopeEnv(env) {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(key) {
		case candidateDirEnv, "TMPDIR", "TMP", "TEMP", "GOTMPDIR", "GOCACHE", "PWD", "OLDPWD", "CDPATH", "ENV", "BASH_ENV":
			continue
		case "PATH":
			paths := make([]string, 0)
			for _, entry := range filepath.SplitList(value) {
				if !filepath.IsAbs(entry) {
					continue
				}
				if physical, err := filepath.EvalSymlinks(entry); err == nil && !pathInside(candidate, physical) {
					paths = append(paths, entry)
				}
			}
			kv = "PATH=" + strings.Join(paths, string(os.PathListSeparator))
		}
		out = append(out, kv)
	}
	return out
}

// Export from the trusted project, not the candidate's Git configuration.
// Archive reads the pinned tree without mutable checkout filters or hooks.
func exportSingleShotBase(ctx context.Context, repo, base, dst string) error {
	cmd := proc.Git(proc.WithExactGitObjects(ctx), nil, "-C", repo, "archive", "--format=tar", base)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	unpackErr := unpackSingleShotBase(dst, tar.NewReader(stdout))
	if unpackErr == nil {
		_, unpackErr = io.Copy(io.Discard, stdout) // accept command completion only after draining padding
	} else {
		_ = stdout.Close() // stop the archive producer through its owned output pipe
	}
	return errors.Join(unpackErr, cmd.Wait())
}

func unpackSingleShotBase(dst string, tr *tar.Reader) error {
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Localize(strings.TrimSuffix(header.Name, "/"))
		if err != nil || rel == "." || !filepath.IsLocal(rel) {
			return errors.New("non-local path in verifier snapshot")
		}
		p := filepath.Join(dst, rel)
		switch header.Typeflag {
		case tar.TypeXGlobalHeader:
			continue // Git records the source commit in the archive header.
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600|os.FileMode(header.Mode)&0o100)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			if err := errors.Join(copyErr, f.Close()); err != nil {
				return err
			}
		default:
			// Relative verifier lookups must not escape through a link or
			// read from the candidate, even if Git contains a symlink.
			return errors.New("non-regular entry in verifier snapshot")
		}
	}
}
