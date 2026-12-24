package strongevidence

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func makeBareFixture(t *testing.T, files map[string][]byte, symlinks map[string]string) (work, bare, commit string) {
	t.Helper()
	root := t.TempDir()
	work = filepath.Join(root, "work")
	bare = filepath.Join(root, "repo.git")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, work, "init", "-b", "main")
	for rel, body := range files {
		full := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, body, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, target := range symlinks {
		full := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, full); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "fixture")
	commit = runGit(t, work, "rev-parse", "HEAD")
	runGit(t, root, "clone", "--bare", work, bare)
	return work, bare, commit
}

func TestPinnedCommitSnapshot(t *testing.T) {
	ctx := context.Background()
	wantBody := []byte("pinned evidence body\n")
	_, bare, commit := makeBareFixture(t, map[string][]byte{
		"docs/a.txt": wantBody,
		"sub/b.txt":  []byte("second\n"),
	}, nil)

	snap, err := Open(ctx, bare, commit, []string{"docs/a.txt", "sub/b.txt"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	rec := snap.Record()
	if rec.Commit != commit || rec.Format != "sha1" || len(rec.Files) != 2 {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if !bytes.Equal(rec.Files[0].Body, wantBody) || rec.Files[0].SHA != model.StrongArtifactDigest(wantBody) {
		t.Fatalf("unexpected file 0: %+v", rec.Files[0])
	}
	d1, err := rec.Digest()
	if err != nil || d1 == "" {
		t.Fatalf("Digest: %q err=%v", d1, err)
	}
	// Mutating the returned copy must not affect the snapshot.
	rec.Files[0].Body[0] = 'X'
	rec2 := snap.Record()
	if !bytes.Equal(rec2.Files[0].Body, wantBody) {
		t.Fatal("Record did not clone file body")
	}
	d2, err := rec2.Digest()
	if err != nil || d2 != d1 {
		t.Fatalf("Digest mismatch: %q vs %q err=%v", d2, d1, err)
	}
}

func TestRejectsRefAndNonBare(t *testing.T) {
	ctx := context.Background()
	work, bare, commit := makeBareFixture(t, map[string][]byte{"a.txt": []byte("ok")}, nil)
	runGit(t, bare, "tag", "v1", commit)

	for _, ref := range []string{"HEAD", "main", "refs/heads/main", "v1", commit[:12]} {
		if _, err := Open(ctx, bare, ref, []string{"a.txt"}); !errors.Is(err, model.ErrStrongArtifact) {
			t.Fatalf("expected ErrStrongArtifact for ref %q, got %v", ref, err)
		}
	}
	if _, err := ReadStrongSnapshot(ctx, work, commit, []string{"a.txt"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact for non-bare repo, got %v", err)
	}
}

func TestRejectsSymlinkAndDirectory(t *testing.T) {
	ctx := context.Background()
	_, bare, commit := makeBareFixture(t,
		map[string][]byte{"dir/real.txt": []byte("real")},
		map[string]string{"link.txt": "dir/real.txt"},
	)

	if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{"link.txt"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact for symlink, got %v", err)
	}
	if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{"dir"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact for directory, got %v", err)
	}
	for _, bad := range []string{"", ".", "../a", "/a", `a\b`, "a:b"} {
		if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{bad}); !errors.Is(err, model.ErrStrongArtifact) {
			t.Fatalf("expected ErrStrongArtifact for path %q, got %v", bad, err)
		}
	}
}

func TestRejectsAlternates(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"alternates", "http-alternates"} {
		t.Run(name, func(t *testing.T) {
			_, bare, commit := makeBareFixture(t, map[string][]byte{"a.txt": []byte("ok")}, nil)
			altPath := filepath.Join(bare, "objects", "info", name)
			if err := os.MkdirAll(filepath.Dir(altPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(altPath, []byte("/tmp\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{"a.txt"}); !errors.Is(err, model.ErrStrongArtifact) {
				t.Fatalf("expected ErrStrongArtifact for %s, got %v", name, err)
			}
		})
	}
}

func TestSizeBoundaries2MiBAnd4MiB(t *testing.T) {
	ctx := context.Background()
	twoMiB := bytes.Repeat([]byte("a"), DeliveryMax)
	twoMiBPlus := bytes.Repeat([]byte("b"), DeliveryMax+1)
	oneByte := []byte("c")

	_, bare, commit := makeBareFixture(t, map[string][]byte{
		"exact2m.bin":  twoMiB,
		"exact2m2.bin": bytes.Repeat([]byte("d"), DeliveryMax),
		"over2m.bin":   twoMiBPlus,
		"one.bin":      oneByte,
	}, nil)

	// Single file at exactly 2 MiB succeeds for both ReadStrongSnapshot and Open.
	if _, err := Open(ctx, bare, commit, []string{"exact2m.bin"}); err != nil {
		t.Fatalf("Open 2 MiB exact failed: %v", err)
	}
	// Single file at 2 MiB + 1 fails ReadStrongSnapshot and Open.
	if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{"over2m.bin"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact for 2 MiB + 1, got %v", err)
	}
	// Two 2 MiB files (4 MiB total): ReadStrongSnapshot allows 4 MiB total...
	files, err := ReadStrongSnapshot(ctx, bare, commit, []string{"exact2m.bin", "exact2m2.bin"})
	if err != nil {
		t.Fatalf("ReadStrongSnapshot 4 MiB exact failed: %v", err)
	}
	if len(files) != 2 || len(files[0].Body)+len(files[1].Body) != maxStrongSnapshotBytes {
		t.Fatalf("unexpected 4 MiB result: %d files", len(files))
	}
	// ...but Open enforces the 2 MiB DeliveryMax cap.
	if _, err := Open(ctx, bare, commit, []string{"exact2m.bin", "exact2m2.bin"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact when Open exceeds 2 MiB DeliveryMax, got %v", err)
	}
	// 4 MiB + 1 byte fails ReadStrongSnapshot.
	if _, err := ReadStrongSnapshot(ctx, bare, commit, []string{"exact2m.bin", "exact2m2.bin", "one.bin"}); !errors.Is(err, model.ErrStrongArtifact) {
		t.Fatalf("expected ErrStrongArtifact for 4 MiB + 1, got %v", err)
	}
}
