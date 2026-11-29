package workspace

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOptionalManualUsesCheckedOutLinkedBranchLockBoundary(t *testing.T) {
	for _, mode := range []string{"checked out ref lock", "checked out reflog lock", "unrelated inactive branch lock"} {
		t.Run(mode, func(t *testing.T) {
			ctx, repo, g := t.Context(), optionalMainRepo(t), Git{}
			before := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "switch", "-c", "integration")
			optionalFixtureCommit(t, repo, "candidate.txt", "candidate")
			exact := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "switch", "main")
			physical, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(physical, "worktrees")
			w, err := g.Create(ctx, CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration", CardID: "c", AttemptID: "a", ObjectiveID: "o"})
			if err != nil {
				t.Fatal(err)
			}
			branch := gitOut(t, w.Path, "symbolic-ref", "HEAD")
			rel := branch
			want := ErrOptionalRepositoryBusy
			switch mode {
			case "checked out reflog lock":
				rel = "logs/" + branch
			case "unrelated inactive branch lock":
				gitRun(t, repo, "branch", "inactive-fixture", before)
				rel, want = "refs/heads/inactive-fixture", nil
			}
			lock := filepath.Join(repo, ".git", filepath.FromSlash(rel+".lock"))
			hold := func() {
				t.Helper()
				if err := os.WriteFile(lock, []byte("fixture lock"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			release := func() {
				t.Helper()
				b, err := os.ReadFile(lock)
				if err != nil || string(b) != "fixture lock" {
					t.Fatal("operation changed another Git client's lock")
				}
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
			}
			capture := func() (string, string, OptionalManualCheckpoint, error) {
				return g.CaptureOptionalManualPrimary(ctx, repo, "refs/heads/integration", exact, root)
			}
			hold()
			if _, _, _, err := capture(); !errors.Is(err, want) {
				t.Errorf("capture did not apply the exact checked-out branch lock boundary: %v, want %v", err, want)
			}
			release()
			ref, got, checkpoint, err := capture()
			if err != nil || got != before || !checkpoint.Valid() {
				t.Fatalf("lock release did not preserve baseline proof: %v", err)
			}
			gitRun(t, repo, "merge", "--ff-only", "integration")
			verify := func() error {
				return g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, root)
			}
			hold()
			if err := verify(); !errors.Is(err, want) {
				t.Errorf("final proof ignored the exact checked-out branch lock boundary: %v, want %v", err, want)
			}
			release()
			if err := verify(); err != nil {
				t.Fatalf("lock release did not restore uninterrupted exact proof: %v", err)
			}
		})
	}
}

func TestOptionalManualPrimaryLockPrecedence(t *testing.T) {
	for _, mode := range []string{"existing main ignores inactive master lock", "checked out master lock", "selected master lock", "main creation lock blocks fallback"} {
		t.Run(mode, func(t *testing.T) {
			ctx, repo, g := t.Context(), optionalMainRepo(t), Git{}
			before := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "switch", "-c", "integration")
			optionalFixtureCommit(t, repo, "candidate.txt", "candidate")
			exact := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "switch", "main")
			reference, lockName := "refs/heads/main", "master"
			want := ErrOptionalRepositoryBusy
			var roots []string
			switch mode {
			case "existing main ignores inactive master lock":
				gitRun(t, repo, "branch", "master", before)
				want = nil
			case "checked out master lock":
				gitRun(t, repo, "branch", "master", before)
				physical, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				root := filepath.Join(physical, "worktrees")
				w, err := g.Create(ctx, CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration", CardID: "c", AttemptID: "a", ObjectiveID: "o"})
				if err != nil {
					t.Fatal(err)
				}
				gitRun(t, w.Path, "switch", "master")
				roots = []string{root}
			case "selected master lock", "main creation lock blocks fallback":
				gitRun(t, repo, "branch", "-m", "master")
				reference = "refs/heads/master"
				if mode == "main creation lock blocks fallback" {
					lockName = "main"
				}
			}
			lock := filepath.Join(repo, ".git", "refs", "heads", lockName+".lock")
			hold := func() {
				t.Helper()
				if err := os.WriteFile(lock, []byte("primary precedence lock fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			release := func() {
				t.Helper()
				b, err := os.ReadFile(lock)
				if err != nil || string(b) != "primary precedence lock fixture" {
					t.Fatal("proof changed another client's lock")
				}
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
			}
			capture := func() (string, string, OptionalManualCheckpoint, error) {
				return g.CaptureOptionalManualPrimary(ctx, repo, "refs/heads/integration", exact, roots...)
			}
			hold()
			if _, _, _, err := capture(); !errors.Is(err, want) {
				t.Errorf("incorrect primary lock precedence at source capture: %v, want %v", err, want)
			}
			release()
			ref, got, checkpoint, err := capture()
			if err != nil || got != before || ref != reference || !checkpoint.Valid() {
				t.Fatalf("unlocked precedence lost exact proof: %s %v", ref, err)
			}
			gitRun(t, repo, "merge", "--ff-only", "integration")
			verify := func() error {
				return g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, roots...)
			}
			hold()
			if err := verify(); !errors.Is(err, want) {
				t.Errorf("incorrect primary lock precedence at final proof: %v, want %v", err, want)
			}
			release()
			if err := verify(); err != nil {
				t.Fatalf("temporary lock did not preserve exact final proof: %v", err)
			}
		})
	}
}

func TestOptionalManualRejectsCheckoutIndexConflictWithoutOperationMarker(t *testing.T) {
	for _, mode := range []string{"main stages", "linked stages", "main unreadable", "linked unreadable"} {
		t.Run(mode, func(t *testing.T) {
			ctx, repo, g := t.Context(), optionalMainRepo(t), Git{}
			before := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "checkout", "-b", "integration")
			optionalFixtureCommit(t, repo, "candidate.txt", "candidate")
			exact := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "switch", "main")
			checkout := repo
			var roots []string
			if strings.HasPrefix(mode, "linked") {
				physical, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				root := filepath.Join(physical, "worktrees")
				w, err := g.Create(ctx, CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration", CardID: "c", AttemptID: "a", ObjectiveID: "o"})
				if err != nil {
					t.Fatal(err)
				}
				checkout, roots = w.Path, []string{root}
			}
			admin := gitOut(t, checkout, "rev-parse", "--absolute-git-dir")
			index := filepath.Join(admin, "index")
			readIndex := func() []byte {
				t.Helper()
				b, err := os.ReadFile(index)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			writeIndex := func(b []byte) {
				t.Helper()
				if err := os.WriteFile(index, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			fixtureIssue := func() []byte {
				t.Helper()
				if strings.HasSuffix(mode, "unreadable") {
					writeIndex([]byte("not a Git index\n"))
				} else {
					blob := gitOut(t, checkout, "rev-parse", "HEAD:README")
					cmd := exec.CommandContext(ctx, "git", "update-index", "--index-info")
					cmd.Dir = checkout
					cmd.Stdin = strings.NewReader(fmt.Sprintf("0 %s\tREADME\n100644 %s 1\tREADME\n100644 %s 2\tREADME\n", strings.Repeat("0", len(blob)), blob, blob))
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("construct native index stage fixture: %s %v", out, err)
					}
					if gitOut(t, checkout, "ls-files", "--unmerged") == "" {
						t.Fatal("fixture lacks native unmerged stage")
					}
				}
				if _, err := os.Lstat(filepath.Join(admin, "MERGE_HEAD")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("fixture unexpectedly has a conventional operation marker")
				}
				return readIndex()
			}
			qualify := func() bool { return VerifyOptionalAcceptanceRepository(ctx, repo, roots...) }
			capture := func() (string, string, OptionalManualCheckpoint, error) {
				return g.CaptureOptionalManualPrimary(ctx, repo, "refs/heads/integration", exact, roots...)
			}
			original := readIndex()
			problem := fixtureIssue()
			if qualify() {
				t.Error("qualification accepted unverified index state before handoff")
			}
			if _, _, _, err := capture(); !errors.Is(err, ErrOptionalRefProofAmbiguous) {
				t.Errorf("handoff accepted unverified index state: %v", err)
			}
			if string(readIndex()) != string(problem) {
				t.Fatal("qualification changed the fixture index")
			}
			writeIndex(original)
			if err := os.WriteFile(filepath.Join(checkout, "README"), []byte("ordinary synthetic dirty file\n"), 0600); err != nil {
				t.Fatal(err)
			}
			ref, tip, checkpoint, err := capture()
			if err != nil || tip != before || !checkpoint.Valid() || !qualify() {
				t.Fatalf("ordinary dirty but conflict-free checkout was not allowed: %v", err)
			}
			gitRun(t, checkout, "restore", "--", "README")
			gitRun(t, repo, "merge", "--ff-only", "refs/heads/integration")
			original = readIndex()
			problem = fixtureIssue()
			verify := func() error {
				return g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, roots...)
			}
			if err := verify(); !errors.Is(err, ErrOptionalRefProofAmbiguous) {
				t.Errorf("finalization accepted unverified index state: %v", err)
			}
			if string(readIndex()) != string(problem) {
				t.Fatal("finalization changed the fixture index")
			}
			writeIndex(original)
			if err := verify(); err != nil {
				t.Fatalf("clearing the index issue did not restore exact read-only proof: %v", err)
			}
		})
	}
}

func TestOptionalManualLinkedHeadMustBeReadableCommit(t *testing.T) {
	for _, mode := range []string{"valid CardeX branch", "valid detached", "primary checked out in linked",
		"malformed HEAD", "multiline HEAD", "dangling branch", "dangling detached", "detached noncommit"} {
		t.Run(mode, func(t *testing.T) {
			ctx, repo, g := t.Context(), optionalMainRepo(t), Git{}
			before := gitOut(t, repo, "rev-parse", "HEAD")
			gitRun(t, repo, "checkout", "-b", "integration")
			optionalFixtureCommit(t, repo, "candidate.txt", "candidate")
			exact := gitOut(t, repo, "rev-parse", "HEAD")
			physical, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(physical, "worktrees")
			w, err := g.Create(ctx, CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration", CardID: "c", AttemptID: "a", ObjectiveID: "o"})
			if err != nil {
				t.Fatal(err)
			}
			admin := gitOut(t, w.Path, "rev-parse", "--absolute-git-dir")
			head := filepath.Join(admin, "HEAD")
			primaryPath := repo
			var invalid string
			switch mode {
			case "valid detached":
				gitRun(t, w.Path, "switch", "--detach", before)
			case "primary checked out in linked":
				gitRun(t, w.Path, "switch", "main")
				primaryPath = w.Path
			case "malformed HEAD":
				invalid = "not a native Git HEAD\n"
			case "multiline HEAD":
				invalid = "ref: refs/heads/integration\nnot a second record\n"
			case "dangling branch":
				invalid = "ref: refs/heads/missing-head-fixture\n"
			case "dangling detached":
				invalid = strings.Repeat("d", len(exact)) + "\n"
			case "detached noncommit":
				invalid = gitOut(t, repo, "rev-parse", "refs/heads/integration:candidate.txt") + "\n"
			}
			if primaryPath == repo {
				gitRun(t, repo, "switch", "main")
			}
			capture := func() (string, string, OptionalManualCheckpoint, error) {
				return g.CaptureOptionalManualPrimary(ctx, repo, "refs/heads/integration", exact, root)
			}
			replaceHead := func(raw []byte) {
				t.Helper()
				if err := os.WriteFile(head, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if invalid != "" {
				saved, err := os.ReadFile(head)
				if err != nil {
					t.Fatal(err)
				}
				replaceHead([]byte(invalid))
				if VerifyOptionalAcceptanceRepository(ctx, repo, root) {
					t.Error("qualification accepted unresolved linked HEAD")
				}
				if _, _, _, err := capture(); !errors.Is(err, ErrOptionalRefProofAmbiguous) {
					t.Errorf("handoff capture accepted unresolved linked HEAD: %v", err)
				}
				replaceHead(saved)
			}
			ref, tip, checkpoint, err := capture()
			if err != nil || tip != before || !checkpoint.Valid() || !VerifyOptionalAcceptanceRepository(ctx, repo, root) {
				t.Fatalf("native readable checkout could not provide proof: %v", err)
			}
			gitRun(t, primaryPath, "merge", "--ff-only", "refs/heads/integration")
			var want error
			if invalid != "" {
				replaceHead([]byte(invalid))
				want = ErrOptionalRefProofAmbiguous
			}
			if err := g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, root); !errors.Is(err, want) {
				t.Errorf("verification result for current linked HEAD: %v, want %v", err, want)
			}
			if invalid != "" {
				got, err := os.ReadFile(head)
				if err != nil || string(got) != invalid {
					t.Fatal("read-only observation changed linked HEAD")
				}
			}
		})
	}
}

func TestOptionalManualCheckpointFreshLocalLanding(t *testing.T) {
	for _, mode := range []string{"exact", "configured trailing root", "default trailing root", "preexisting wrong edge", "replaced same bytes", "trimmed", "reset and reland", "missing", "primary lock", "integration drift", "new main after master", "linked operation", "root link"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			repo := optionalMainRepo(t)
			g := Git{}
			before := gitOut(t, repo, "rev-parse", "HEAD")
			if mode == "new main after master" {
				gitRun(t, repo, "branch", "-m", "master")
			}
			gitRun(t, repo, "checkout", "-b", "integration")
			optionalFixtureCommit(t, repo, "candidate.txt", "candidate")
			exact := gitOut(t, repo, "rev-parse", "HEAD")
			branch := "main"
			if mode == "new main after master" {
				branch = "master"
			}
			gitRun(t, repo, "checkout", branch)
			log := filepath.Join(repo, ".git", "logs", "refs", "heads", branch)
			var roots []string
			if mode == "configured trailing root" || mode == "default trailing root" || mode == "linked operation" {
				physical, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				root := filepath.Join(physical, "configured")
				if mode == "default trailing root" {
					root = filepath.Join(physical, "home", "worktrees")
				}
				w, err := g.Create(ctx, CreateRequest{RepoPath: repo, WorktreeRoot: root, IntegrationBranch: "integration", CardID: "c", AttemptID: "a", ObjectiveID: "o"})
				if err != nil {
					t.Fatal(err)
				}
				if err := g.BlockPush(ctx, w.Path); err != nil {
					t.Fatal(err)
				}
				roots = []string{root + string(filepath.Separator)}
				if mode == "linked operation" {
					admin := gitOut(t, w.Path, "rev-parse", "--absolute-git-dir")
					if err := os.WriteFile(filepath.Join(admin, "BISECT_START"), []byte("fixture"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if mode == "root link" {
				alias := filepath.Join(t.TempDir(), "symlink")
				if err := os.Symlink(repo, alias); err != nil {
					t.Skip("symlink unavailable")
				}
				if _, _, _, err := g.CaptureOptionalManualPrimary(ctx, alias, "refs/heads/integration", exact); !errors.Is(err, ErrOptionalRefProofAmbiguous) {
					t.Fatalf("unproved root got %v", err)
				}
				return
			}
			if mode == "preexisting wrong edge" {
				raw := before + " " + exact + " Fixture <fixture@invalid> 1700000000 +0000\tstale fixture\n"
				if err := os.WriteFile(log, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "missing" {
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
			}
			ref, got, checkpoint, err := g.CaptureOptionalManualPrimary(ctx, repo, "refs/heads/integration", exact, roots...)
			switch mode {
			case "preexisting wrong edge", "missing":
				if !errors.Is(err, ErrOptionalRefProofAmbiguous) {
					t.Fatalf("invalid baseline got %v", err)
				}
				return
			case "linked operation":
				if !errors.Is(err, ErrOptionalRepositoryBusy) {
					t.Fatalf("active linked operation got %v", err)
				}
				return
			}
			if err != nil || got != before || ref != "refs/heads/"+branch || !checkpoint.Valid() {
				t.Fatalf("read-only capture failed: %s %v", ref, err)
			}
			if err := g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, roots...); !errors.Is(err, ErrOptionalCandidateHeld) {
				t.Fatalf("proof accepted before exact manual edge: %v", err)
			}
			gitRun(t, repo, "merge", "--ff-only", "integration")
			want := ErrOptionalRefProofAmbiguous
			switch mode {
			case "exact", "configured trailing root", "default trailing root":
				want = nil
			case "replaced same bytes":
				raw, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(log, log+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(log, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			case "trimmed":
				raw := before + " " + exact + " Fixture <fixture@invalid> 1700000000 +0000\ttruncated fixture\n"
				if err := os.WriteFile(log, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			case "reset and reland":
				gitRun(t, repo, "reset", "--hard", before)
				gitRun(t, repo, "merge", "--ff-only", "integration")
			case "primary lock":
				if err := os.WriteFile(filepath.Join(repo, ".git", "refs", "heads", "main.lock"), []byte("foreign lock"), 0o600); err != nil {
					t.Fatal(err)
				}
				want = ErrOptionalRepositoryBusy
			case "integration drift":
				gitRun(t, repo, "update-ref", "refs/heads/integration", before, exact)
				want = ErrOptionalIntegrationChanged
			case "new main after master":
				gitRun(t, repo, "branch", "main", exact)
				want = ErrOptionalCandidateChanged
			}
			fixtureLog, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			err = g.VerifyOptionalManualLandingAfter(ctx, repo, ref, "refs/heads/integration", before, exact, checkpoint, roots...)
			if !errors.Is(err, want) {
				t.Fatalf("landing outcome %v, want %v", err, want)
			}
			later, err := os.ReadFile(log)
			if err != nil || string(later) != string(fixtureLog) || gitOut(t, repo, "rev-parse", "HEAD") != exact {
				t.Fatal("read-only validation altered Git state")
			}
		})
	}
}
