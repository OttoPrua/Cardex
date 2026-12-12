package sched

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// prepareSeedRepo materializes the repository seedRepo hands to a test.
// The first call for a given Git init environment creates one immutable
// template with the historical init/add/commit sequence. Later calls copy
// that template into a new directory. Copies do not share a writable .git,
// refs, index, hooks, config, or object files.
//
// CARDEX_SEED_REPO_REAL_INIT=1 skips the template and runs that sequence
// on every call. An empty value is the acceptance default: copy the template.
// Production scheduling never reads this variable.
//
// Init environments that would make a shared template a different repository
// (object hash, template dir, identity dates, HOME, or a git dir that lives
// outside the work tree) do not reuse a template built for another environment.
const seedRepoRealInitEnv = "CARDEX_SEED_REPO_REAL_INIT"

// Referenced so a non-test build still compiles this helper. Production
// scheduling does not call it.
var prepareSeedRepoForTests = prepareSeedRepo

var (
	seedRepoMu        sync.Mutex
	seedRepoTemplates = map[string]string{}
)

func prepareSeedRepo(repo string) error {
	if seedRepoRealInitRequested() || seedRepoExternalGitDir() {
		return initSeedRepoReal(repo)
	}
	dir, err := seedRepoTemplate(seedRepoTemplateKey())
	if err != nil {
		return err
	}
	return copySeedTree(dir, repo)
}

func seedRepoRealInitRequested() bool {
	return os.Getenv(seedRepoRealInitEnv) == "1"
}

// seedRepoExternalGitDir is set when Git would not keep the new repository's
// objects and refs inside repo/.git. Copying a normal template would hide that.
func seedRepoExternalGitDir() bool {
	for _, key := range []string{
		"GIT_DIR",
		"GIT_WORK_TREE",
		"GIT_COMMON_DIR",
		"GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_INDEX_FILE",
		"GIT_NAMESPACE",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}
	return false
}

func seedRepoTemplateKey() string {
	keys := []string{
		"GIT_DEFAULT_HASH",
		"GIT_TEMPLATE_DIR",
		"GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_NOSYSTEM",
		"GIT_CONFIG_PARAMETERS",
		"GIT_AUTHOR_NAME",
		"GIT_AUTHOR_EMAIL",
		"GIT_AUTHOR_DATE",
		"GIT_COMMITTER_NAME",
		"GIT_COMMITTER_EMAIL",
		"GIT_COMMITTER_DATE",
		"HOME",
		"XDG_CONFIG_HOME",
	}
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key)
		b.WriteByte(0)
		b.WriteString(os.Getenv(key))
		b.WriteByte(0)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("GIT_CONFIG_COUNT"))); err == nil && n > 0 {
		for i := 0; i < n; i++ {
			b.WriteString(os.Getenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i)))
			b.WriteByte(0)
			b.WriteString(os.Getenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)))
			b.WriteByte(0)
		}
	}
	return b.String()
}

func seedRepoTemplate(key string) (string, error) {
	seedRepoMu.Lock()
	defer seedRepoMu.Unlock()
	if dir, ok := seedRepoTemplates[key]; ok {
		return dir, nil
	}
	// Outside any test TempDir: the first caller's cleanup must not delete
	// the template other tests still copy.
	dir, err := os.MkdirTemp("", "cardex-sched-seed-")
	if err != nil {
		return "", err
	}
	if err := initSeedRepoReal(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := freezeSeedTemplate(dir); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	seedRepoTemplates[key] = dir
	return dir, nil
}

func initSeedRepoReal(repo string) error {
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return err
	}
	if err := gitSeed(repo, "init", "-b", "main"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("base\n"), 0o644); err != nil {
		return err
	}
	ident := []string{"-c", "user.name=cardex", "-c", "user.email=cardex@cardex.invalid", "-c", "commit.gpgsign=false"}
	if err := gitSeed(repo, append(append([]string{}, ident...), "add", "a.txt")...); err != nil {
		return err
	}
	return gitSeed(repo, append(append([]string{}, ident...), "commit", "-m", "base")...)
}

func gitSeed(repo string, args ...string) error {
	cmd := exec.Command("git", args...)
	cmd.Dir = repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return nil
}

func freezeSeedTemplate(root string) error {
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		perm := info.Mode().Perm() &^ 0o222
		if d.IsDir() {
			perm |= 0o555
		} else {
			perm |= 0o444
		}
		return os.Chmod(path, perm)
	})
}

func copySeedTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			return os.Chmod(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("seed repo template has unsupported file %s (%s)", path, info.Mode())
		}
		return copySeedFile(path, target, seedCopyMode(rel))
	})
}

func seedCopyMode(rel string) os.FileMode {
	if isLooseGitObject(rel) || isPackedGitObject(rel) {
		return 0o444
	}
	return 0o644
}

func isLooseGitObject(rel string) bool {
	parts := strings.Split(rel, string(os.PathSeparator))
	return len(parts) == 4 && parts[0] == ".git" && parts[1] == "objects" && len(parts[2]) == 2 && len(parts[3]) >= 38
}

func isPackedGitObject(rel string) bool {
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) != 4 || parts[0] != ".git" || parts[1] != "objects" || parts[2] != "pack" {
		return false
	}
	return strings.HasSuffix(parts[3], ".pack") || strings.HasSuffix(parts[3], ".idx")
}

func copySeedFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Chmod(dst, mode); err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
