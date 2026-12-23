package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestExpandPathsFollowsSymlinkedChild(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	external := t.TempDir()
	link := filepath.Join(writable, "sessions")
	if err := os.Symlink(external, link); err != nil {
		t.Fatal(err)
	}

	// Default Profile treats all roots as FixedRoots: must NOT follow child symlinks.
	profile := Profile([]string{writable})
	if profileMentions(profile, external) {
		t.Fatalf("default profile unexpectedly allowed symlink target %s\n%s", external, profile)
	}

	// Approved relocation under RunnerRoots MUST be allowed.
	profileWritable := t.TempDir()
	profileExternal := outsideDefaultWritable(t)
	profileLink := filepath.Join(profileWritable, "sessions")
	if err := os.Symlink(profileExternal, profileLink); err != nil {
		t.Fatal(err)
	}
	scoped, err := ProfileScoped(Scope{
		RunnerRoots: []string{profileWritable},
		Relocations: []Relocation{{Source: profileLink, Target: profileExternal}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !profileMentions(scoped, profileExternal) {
		t.Fatalf("scoped profile missing approved symlink target %s\n%s", profileExternal, scoped)
	}
}

func TestExpandPathsFollowsRelativeSymlinkedChild(t *testing.T) {
	skipWindowsSymlink(t)
	base := t.TempDir()
	writable := filepath.Join(base, "home")
	external := filepath.Join(base, "relocated")
	if err := os.Mkdir(writable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(external, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "relocated"), filepath.Join(writable, "projects")); err != nil {
		t.Fatal(err)
	}

	got := expandPaths([]string{writable})
	if !containsExpanded(got, external) {
		t.Fatalf("expanded paths missing relative symlink target %s: %v", external, got)
	}
}

func TestExpandPathsDanglingSymlinkChild(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	parent := t.TempDir()
	missing := filepath.Join(parent, "not-yet")
	if err := os.Symlink(missing, filepath.Join(writable, "sessions")); err != nil {
		t.Fatal(err)
	}

	profile := Profile([]string{writable})
	if profileMentions(profile, missing) {
		t.Fatalf("default profile allowed dangling target %s\n%s", missing, profile)
	}

	profileWritable := t.TempDir()
	profileParent := outsideDefaultWritable(t)
	profileMissing := filepath.Join(profileParent, "not-yet")
	profileLink := filepath.Join(profileWritable, "sessions")
	if err := os.Symlink(profileMissing, profileLink); err != nil {
		t.Fatal(err)
	}
	scoped, err := ProfileScoped(Scope{
		RunnerRoots: []string{profileWritable},
		Relocations: []Relocation{{Source: profileLink, Target: profileMissing}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if profileMentions(scoped, profileMissing) {
		t.Fatalf("scoped profile allowed dangling target %s\n%s", profileMissing, scoped)
	}
}

func TestExpandPathsIgnoresAncestorAndHomeSymlinks(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	parent := filepath.Dir(writable)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"to-parent":  parent,
		"to-home":    home,
		"to-root":    string(filepath.Separator),
		"to-users":   "/Users",
		"to-volumes": "/Volumes",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(writable, name)); err != nil {
			t.Fatal(err)
		}
	}

	got := expandPaths([]string{writable})
	for _, banned := range []string{parent, home, "/", "/Users", "/Volumes"} {
		if containsExpanded(got, banned) && filepath.Clean(banned) != filepath.Clean(writable) {
			t.Fatalf("expanded paths included unsafe target %s: %v", banned, got)
		}
	}
	if realHome, err := filepath.EvalSymlinks(home); err == nil && realHome != home {
		if containsExpanded(got, realHome) {
			t.Fatalf("expanded paths included resolved home %s: %v", realHome, got)
		}
	}

	profile := Profile([]string{writable})
	if profileAllows(profile, home) {
		t.Fatalf("profile allow-writes home %s\n%s", home, profile)
	}
	if realHome, err := filepath.EvalSymlinks(home); err == nil && profileAllows(profile, realHome) {
		t.Fatalf("profile allow-writes resolved home %s\n%s", realHome, profile)
	}
	if profileAllows(profile, "/") || profileAllows(profile, "/Users") || profileAllows(profile, "/Volumes") {
		t.Fatalf("profile allow-writes a banned root\n%s", profile)
	}
}

// TestExpandPathsIgnoresAncestorSymlinksThroughAlias reproduces the macOS
// /var -> /private/var layout on every Unix host: the writable root is reached
// through a symlink alias, and child links point at the parent via both the
// alias and the canonical path. Neither parent form may enter expandPaths.
func TestExpandPathsIgnoresAncestorSymlinksThroughAlias(t *testing.T) {
	skipWindowsSymlink(t)

	realBase := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(realBase); err == nil {
		realBase = resolved
	}
	aliasParent := t.TempDir()
	aliasBase := filepath.Join(aliasParent, "alias")
	if err := os.Symlink(realBase, aliasBase); err != nil {
		t.Fatal(err)
	}

	realWritable := filepath.Join(realBase, "writable")
	if err := os.Mkdir(realWritable, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasWritable := filepath.Join(aliasBase, "writable")

	if err := os.Symlink(aliasBase, filepath.Join(realWritable, "to-alias-parent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realBase, filepath.Join(realWritable, "to-real-parent")); err != nil {
		t.Fatal(err)
	}

	external := t.TempDir()
	if err := os.Symlink(external, filepath.Join(realWritable, "sessions")); err != nil {
		t.Fatal(err)
	}

	for _, writable := range []string{aliasWritable, realWritable} {
		got := expandPaths([]string{writable})
		if !containsExpanded(got, writable) {
			t.Fatalf("expanded paths missing writable root %s: %v", writable, got)
		}
		if !containsExpanded(got, external) {
			t.Fatalf("expanded paths missing relocated child %s via writable %s: %v", external, writable, got)
		}
		for _, banned := range []string{aliasBase, realBase, aliasParent} {
			if containsExpanded(got, banned) {
				t.Fatalf("expanded paths included unsafe ancestor %s via writable %s: %v", banned, writable, got)
			}
			for _, p := range got {
				if p == banned {
					t.Fatalf("expanded paths included raw unsafe ancestor %s via writable %s: %v", banned, writable, got)
				}
			}
		}
	}
}

// TestExpandPathsKeepsAliasAndCanonicalRelocatedChild reproduces the macOS
// wrap-test layout on every Unix host: the relocated child is reached through
// a symlink alias of the real directory (like /var/tmp -> /private/var/tmp).
// Seatbelt checks the canonical target, so expandPaths must keep both forms.
func TestExpandPathsKeepsAliasAndCanonicalRelocatedChild(t *testing.T) {
	skipWindowsSymlink(t)

	realBase := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(realBase); err == nil {
		realBase = resolved
	}
	aliasParent := t.TempDir()
	aliasBase := filepath.Join(aliasParent, "alias")
	if err := os.Symlink(realBase, aliasBase); err != nil {
		t.Fatal(err)
	}

	realWritable := filepath.Join(realBase, "writable")
	realOutside := filepath.Join(realBase, "outside")
	if err := os.Mkdir(realWritable, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(realOutside, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasWritable := filepath.Join(aliasBase, "writable")
	aliasOutside := filepath.Join(aliasBase, "outside")

	if err := os.Symlink(aliasOutside, filepath.Join(realWritable, "sessions")); err != nil {
		t.Fatal(err)
	}

	for _, writable := range []string{aliasWritable, realWritable} {
		// Default Profile must NOT expand child symlinks.
		defaultProf := Profile([]string{writable})
		if profileAllows(defaultProf, aliasOutside) || profileAllows(defaultProf, realOutside) {
			t.Fatalf("default profile allowed unapproved relocated child via %s\n%s", writable, defaultProf)
		}

		// Approved relocation under RunnerRoots keeps both alias and canonical forms.
		linkPath := filepath.Join(writable, "sessions")
		scoped, err := ProfileScoped(Scope{
			RunnerRoots: []string{writable},
			Relocations: []Relocation{{Source: linkPath, Target: aliasOutside}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !profileAllows(scoped, aliasOutside) && !profileAllows(scoped, realOutside) {
			t.Fatalf("scoped profile missing approved relocated child via writable %s\n%s", writable, scoped)
		}
		if !profileAllows(scoped, realOutside) {
			t.Fatalf("scoped profile missing canonical relocated child %s via writable %s\n%s", realOutside, writable, scoped)
		}
	}
}

func containsExact(paths []string, want string) bool {
	want = filepath.Clean(want)
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

func TestExpandPathsSymlinkLoop(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	if err := os.Symlink("b", filepath.Join(writable, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(writable, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop", filepath.Join(writable, "loop")); err != nil {
		t.Fatal(err)
	}

	got := expandPaths([]string{writable})
	if !containsExpanded(got, writable) {
		t.Fatalf("expanded paths missing writable dir %s: %v", writable, got)
	}
	profile := Profile([]string{writable})
	if !profileMentions(profile, writable) {
		t.Fatalf("profile missing writable dir %s\n%s", writable, profile)
	}
}

func TestExpandPathsBrokenSymlinkAndReadDirError(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	if err := os.Symlink(filepath.Join(writable, "missing-parent", "child"), filepath.Join(writable, "broken")); err != nil {
		t.Fatal(err)
	}

	got := expandPaths([]string{writable})
	if !containsExpanded(got, writable) {
		t.Fatalf("broken symlink broke expansion: %v", got)
	}

	locked := t.TempDir()
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("ReadDir still succeeds on a mode 000 directory")
	}
	got = expandPaths([]string{locked})
	if !containsExpanded(got, locked) {
		t.Fatalf("unreadable dir dropped from expansion: %v", got)
	}
}

func TestExpandPathsSkipsCoveredTarget(t *testing.T) {
	skipWindowsSymlink(t)
	writable := t.TempDir()
	nested := filepath.Join(writable, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nested, filepath.Join(writable, "alias")); err != nil {
		t.Fatal(err)
	}

	got := expandPaths([]string{writable})
	count := 0
	realNested := nested
	if real, err := filepath.EvalSymlinks(nested); err == nil {
		realNested = real
	}
	for _, p := range got {
		if p == nested || p == realNested {
			count++
		}
	}
	if count != 0 {
		t.Fatalf("covered nested target was added again: %v", got)
	}
}

func skipWindowsSymlink(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink writable-path expansion is for Unix seatbelt hosts")
	}
}

// outsideDefaultWritable returns a directory that Profile does not already
// cover through TMPDIR or /tmp. Relocated CLI homes typically live here.
func outsideDefaultWritable(t *testing.T) string {
	t.Helper()
	base := ""
	for _, candidate := range []string{"/var/tmp", os.TempDir()} {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		real := candidate
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			real = resolved
		}
		tmpReal := os.TempDir()
		if resolved, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
			tmpReal = resolved
		}
		sep := string(os.PathSeparator)
		if real == "/tmp" || real == "/private/tmp" || strings.HasPrefix(real, "/tmp"+sep) || strings.HasPrefix(real, "/private/tmp"+sep) {
			continue
		}
		if real == tmpReal || strings.HasPrefix(real, tmpReal+sep) || strings.HasPrefix(tmpReal, real+sep) {
			continue
		}
		base = candidate
		break
	}
	if base == "" {
		t.Fatal("no directory outside the default sandbox write list")
	}
	dir, err := os.MkdirTemp(base, "cardex-relocated-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func containsExpanded(paths []string, want string) bool {
	want = filepath.Clean(want)
	real := want
	if resolved, err := filepath.EvalSymlinks(want); err == nil {
		real = resolved
	} else if resolved, ok := resolveExisting(want); ok {
		real = resolved
	}
	for _, p := range paths {
		if p == want || p == real {
			return true
		}
	}
	return false
}

func profileMentions(profile, path string) bool {
	if strings.Contains(profile, path) {
		return true
	}
	if real, err := filepath.EvalSymlinks(path); err == nil && strings.Contains(profile, real) {
		return true
	}
	if real, ok := resolveExisting(path); ok && strings.Contains(profile, real) {
		return true
	}
	return false
}

func profileAllows(profile, path string) bool {
	return strings.Contains(profile, `(allow file-write* (subpath "`+path+`"))`)
}
