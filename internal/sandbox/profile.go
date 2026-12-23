package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// deviceLiterals are the /dev nodes a short-lived CLI needs to open for write.
var deviceLiterals = []string{
	"/dev/null",
	"/dev/zero",
	"/dev/dtracehelper",
	"/dev/random",
	"/dev/urandom",
	"/dev/tty",
	"/dev/ptmx",
	"/dev/stdin",
	"/dev/stdout",
	"/dev/stderr",
}

// Profile is the seatbelt profile for writable paths.
// Read is allowed by default, network is allowed, and writes are limited to
// writable, TMPDIR, /tmp, and the /dev nodes above. Paths are expanded through
// symlinks so a /tmp alias and its /private/tmp target are both covered.
// Immediate symlink children of an existing writable directory are followed
// one level so a relocated subdirectory remains writable.
func Profile(writable []string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	b.WriteString("(allow file-read*)\n")
	b.WriteString("(allow network*)\n")
	b.WriteString("(deny file-write*)\n")
	for _, p := range profileWritePaths(writable) {
		fmt.Fprintf(&b, "(allow file-write* (subpath %s))\n", sbString(p))
	}
	for _, dev := range deviceLiterals {
		fmt.Fprintf(&b, "(allow file-write* (literal %s))\n", sbString(dev))
	}
	b.WriteString("(allow file-write* (regex #\"^/dev/ttys[0-9]+$\"))\n")
	b.WriteString("(allow file-write* (regex #\"^/dev/pts(/|$)\"))\n")
	return b.String()
}

func profileWritePaths(writable []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(paths []string) {
		for _, p := range paths {
			if p == "" || p == "/" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	// Scan declared writable roots for relocated children. TMPDIR and /tmp
	// stay on root expansion only: they are large, and a symlink planted
	// there must not widen the write list.
	add(expandPaths(writable))
	add(expandRoots(append([]string{}, os.TempDir(), "/tmp")))
	return out
}

func expandPaths(paths []string) []string {
	return expand(paths, true)
}

func expandRoots(paths []string) []string {
	return expand(paths, false)
}

func expand(paths []string, scanChildren bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" || p == "/" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	var roots []string
	rootSeen := map[string]bool{}
	addRoot := func(p string) {
		if p == "" || rootSeen[p] {
			return
		}
		rootSeen[p] = true
		roots = append(roots, p)
	}
	for _, p := range paths {
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		add(abs)
		addRoot(abs)
		if real, ok := resolveExisting(abs); ok {
			add(real)
			addRoot(real)
		}
	}
	if !scanChildren {
		return out
	}
	home := userHomeDir()
	for _, root := range roots {
		for _, target := range symlinkChildTargets(root) {
			if unsafeWritableTarget(target, root, home) {
				continue
			}
			if coveredBy(target, out) {
				continue
			}
			// Seatbelt may check either the alias or the resolved path, so a
			// safe relocated child has to keep both forms on the allowlist.
			for _, form := range pathForms(target) {
				add(form)
			}
		}
	}
	return out
}

// pathForms returns the cleaned path and, when it can be resolved, the
// canonical form. Ancestor, home, and coverage checks compare every form so a
// /var alias and its /private/var target cannot slip past each other.
func pathForms(p string) []string {
	p = filepath.Clean(p)
	if p == "" || p == "." {
		return nil
	}
	forms := []string{p}
	if real, ok := resolveExisting(p); ok {
		real = filepath.Clean(real)
		if real != "" && real != p {
			forms = append(forms, real)
		}
	}
	return forms
}

// symlinkChildTargets lists resolved targets of immediate symlink children.
// ReadDir, permission, dangling, and cycle errors are skipped so sandbox
// setup still succeeds.
func symlinkChildTargets(dir string) []string {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var targets []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		targets = append(targets, p)
	}
	for _, entry := range entries {
		child := filepath.Join(dir, entry.Name())
		if !isSymlink(child, entry) {
			continue
		}
		link, err := os.Readlink(child)
		if err != nil {
			continue
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(dir, link)
		}
		abs, err := filepath.Abs(link)
		if err != nil {
			continue
		}
		add(abs)
		if real, ok := resolveExisting(abs); ok {
			add(real)
		}
	}
	return targets
}

func isSymlink(path string, entry os.DirEntry) bool {
	if entry.Type()&os.ModeSymlink != 0 {
		return true
	}
	if entry.Type() != 0 {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

func coveredBy(path string, allowed []string) bool {
	// A location is already writable when any of its forms sits under any
	// form of an allowed path. Callers still emit every form of a newly
	// accepted target, because Seatbelt does not treat those forms as
	// interchangeable.
	for _, p := range pathForms(path) {
		for _, root := range allowed {
			for _, r := range pathForms(root) {
				if isSameOrUnder(p, r) {
					return true
				}
			}
		}
	}
	return false
}

func unsafeWritableTarget(target, root, home string) bool {
	targetForms := pathForms(target)
	if len(targetForms) == 0 {
		return true
	}
	rootForms := pathForms(root)
	homeForms := pathForms(home)
	protectedForms := protectedRootForms()
	for _, t := range targetForms {
		if t == "" || t == string(filepath.Separator) {
			return true
		}
		for _, banned := range protectedForms {
			if t == banned {
				return true
			}
		}
		for _, h := range homeForms {
			if t == h {
				return true
			}
		}
		for _, r := range rootForms {
			if isAncestorOrSame(t, r) {
				return true
			}
		}
	}
	return false
}

func protectedRootForms() []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range []string{string(filepath.Separator), "/Users", "/Volumes"} {
		for _, form := range pathForms(p) {
			if form == "" || seen[form] {
				continue
			}
			seen[form] = true
			out = append(out, form)
		}
	}
	return out
}

func isAncestorOrSame(ancestor, path string) bool {
	return isSameOrUnder(filepath.Clean(path), filepath.Clean(ancestor))
}

func isSameOrUnder(path, root string) bool {
	path = filepath.Clean(path)
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	if root == string(filepath.Separator) {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(path, root+sep)
}

func userHomeDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return os.Getenv("HOME")
}

func resolveExisting(p string) (string, bool) {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real, true
	}
	parent, base := filepath.Dir(p), filepath.Base(p)
	if parent == p {
		return "", false
	}
	realParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", false
	}
	return filepath.Join(realParent, base), true
}

func sbString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
