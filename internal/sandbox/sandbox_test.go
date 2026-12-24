package sandbox_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/sandbox"
)

func TestProfileAllowsReadNetworkAndWriteList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the seatbelt profile is macOS only; Windows runs without a sandbox")
	}
	dir := t.TempDir()
	profile := sandbox.Profile([]string{dir})
	for _, needle := range []string{
		"(allow default)",
		"(allow file-read*)",
		"(allow network*)",
		"(deny file-write*)",
		"(literal \"/dev/null\")",
		"(literal \"/dev/dtracehelper\")",
	} {
		if !strings.Contains(profile, needle) {
			t.Fatalf("profile missing %s\n%s", needle, profile)
		}
	}
	if !strings.Contains(profile, dir) && !strings.Contains(profile, mustReal(t, dir)) {
		t.Fatalf("profile missing writable dir %s\n%s", dir, profile)
	}
	tmp := mustReal(t, os.TempDir())
	if !strings.Contains(profile, tmp) && !strings.Contains(profile, os.TempDir()) {
		t.Fatalf("profile missing TMPDIR %s\n%s", tmp, profile)
	}
}

func TestProfileAllowsTmpNotVarOrHome(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("seatbelt profile paths (/private/tmp) are macOS-only")
	}
	dir := t.TempDir()
	profile := sandbox.Profile([]string{dir})
	for _, path := range []string{dir, mustReal(t, dir), filepath.Clean(os.TempDir()), mustReal(t, os.TempDir())} {
		if !profileAllowsSubpath(profile, path) {
			t.Fatalf("profile missing writable %s\n%s", path, profile)
		}
	}
	for _, path := range []string{"/tmp", "/private/tmp"} {
		if !profileAllowsSubpath(profile, path) {
			t.Fatalf("profile missing writable %s\n%s", path, profile)
		}
	}
	for _, banned := range []string{"/var", "/private/var"} {
		if profileAllowsSubpath(profile, banned) {
			t.Fatalf("profile allow-writes %s\n%s", banned, profile)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if profileAllowsSubpath(profile, home) || profileAllowsSubpath(profile, mustReal(t, home)) {
		t.Fatal("profile allow-writes the user home")
	}
}

func profileAllowsSubpath(profile, path string) bool {
	return strings.Contains(profile, `(allow file-write* (subpath "`+path+`"))`)
}

func TestSkipRecordsOneEvent(t *testing.T) {
	cmd := exec.Command("/bin/echo", "hi")
	out, err := sandbox.Skip(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if out.Path != cmd.Path || strings.Contains(strings.Join(out.Args, " "), "sandbox-exec") {
		t.Fatalf("skip wrapped the command: %v", out.Args)
	}
	ev := sandbox.Consume(out)
	if len(ev) != 1 {
		t.Fatalf("events %#v", ev)
	}
	if ev[0].Type != "sandbox_skipped" || !strings.Contains(ev[0].Data, "not macOS") {
		t.Fatalf("event %#v", ev[0])
	}
	if again := sandbox.Consume(out); len(again) != 0 {
		t.Fatalf("event recorded twice: %#v", again)
	}
}

func TestWrapDeniesOutsideWrite(t *testing.T) {
	sandbox.SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	inside := t.TempDir()
	outside := outsideDir(t)
	if err := os.WriteFile(filepath.Join(outside, "seed.txt"), []byte("readable"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmpFile := filepath.Join(os.TempDir(), "cardex-sandbox-"+filepath.Base(inside))
	t.Cleanup(func() { _ = os.Remove(tmpFile) })

	script := `cat "$OUTSIDE/seed.txt"; echo in > "$INSIDE/f"; echo tmp > "$TMPFILE"; echo bad > "$OUTSIDE/newfile"`
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(),
		"INSIDE="+inside,
		"OUTSIDE="+outside,
		"TMPFILE="+tmpFile,
	)
	wrapped, err := sandbox.Wrap(cmd, []string{inside})
	if err != nil {
		t.Fatal(err)
	}
	if len(sandbox.Consume(wrapped)) != 0 {
		t.Fatal("darwin wrap recorded a skip event")
	}
	if !strings.Contains(strings.Join(wrapped.Args, "\n"), "sandbox-exec") {
		t.Fatalf("not wrapped: %v", wrapped.Args[:1])
	}
	out, runErr := wrapped.CombinedOutput()
	if !strings.Contains(string(out), "readable") {
		t.Fatalf("read outside the write list failed: %v %s", runErr, out)
	}
	if body, err := os.ReadFile(filepath.Join(inside, "f")); err != nil || string(body) != "in\n" {
		t.Fatalf("inside write: %q %v", body, err)
	}
	if body, err := os.ReadFile(tmpFile); err != nil || string(body) != "tmp\n" {
		t.Fatalf("TMPDIR write: %q %v %s", body, err, out)
	}
	if _, err := os.Stat(filepath.Join(outside, "newfile")); !os.IsNotExist(err) {
		t.Fatalf("outside create was allowed: %v", err)
	}
	text := strings.ToLower(string(out))
	if !strings.Contains(text, "operation not permitted") && !strings.Contains(text, "deny file-write") && runErr == nil {
		t.Fatalf("outside denial not visible: err=%v out=%s", runErr, out)
	}
}

func TestWrapAllowsWriteThroughSymlinkedChild(t *testing.T) {
	sandbox.SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	inside := t.TempDir()
	outside := outsideDir(t)
	link := filepath.Join(inside, "sessions")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	// Default Wrap treats writable paths as FixedRoots: symlink child write must be denied.
	denyCmd := exec.Command("/bin/sh", "-c", `mkdir -p "$LINK/sub" && echo bad > "$LINK/sub/f"`)
	denyCmd.Env = append(os.Environ(), "LINK="+link)
	denyWrapped, err := sandbox.Wrap(denyCmd, []string{inside})
	if err != nil {
		t.Fatal(err)
	}
	if len(sandbox.Consume(denyWrapped)) != 0 {
		t.Fatal("darwin wrap recorded an unexpected event")
	}
	if out, runErr := denyWrapped.CombinedOutput(); runErr == nil {
		t.Fatalf("default Wrap unexpectedly allowed write through symlinked child: %s", out)
	}
	if _, err := os.Stat(filepath.Join(outside, "sub", "f")); !os.IsNotExist(err) {
		t.Fatalf("unapproved symlink target was written: %v", err)
	}

	// WrapScoped with an explicit approved relocation allows the write.
	allowCmd := exec.Command("/bin/sh", "-c", `mkdir -p "$LINK/sub" && echo relocated > "$LINK/sub/f"`)
	allowCmd.Env = append(os.Environ(), "LINK="+link)
	allowWrapped, err := sandbox.WrapScoped(allowCmd, sandbox.Scope{
		RunnerRoots: []string{inside},
		Relocations: []sandbox.Relocation{{Source: link, Target: outside}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sandbox.Consume(allowWrapped)) != 0 {
		t.Fatal("darwin WrapScoped recorded an unexpected event")
	}
	out, runErr := allowWrapped.CombinedOutput()
	if runErr != nil {
		t.Fatalf("write through approved relocation failed: %v %s", runErr, out)
	}
	body, err := os.ReadFile(filepath.Join(outside, "sub", "f"))
	if err != nil || string(body) != "relocated\n" {
		t.Fatalf("relocated write: %q %v %s", body, err, out)
	}
}

func TestWrapAllowsLocalNetwork(t *testing.T) {
	sandbox.SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	// Port 1 refuses the connection. A sandbox network deny would be "not permitted"
	// rather than "connection refused".
	cmd := exec.Command("/usr/bin/nc", "-z", "-G", "1", "127.0.0.1", "1")
	wrapped, err := sandbox.Wrap(cmd, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, runErr := wrapped.CombinedOutput()
	text := strings.ToLower(string(out))
	if runErr != nil {
		text += " " + strings.ToLower(runErr.Error())
	}
	if strings.Contains(text, "deny network") || strings.Contains(text, "operation not permitted") {
		t.Fatalf("network denied: %v %s", runErr, out)
	}
}

func mustReal(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return real
}

func outsideDir(t *testing.T) string {
	t.Helper()
	// /tmp is a default writable root. The denial target has to sit outside
	// that root and outside os.TempDir().
	tmpReal := mustReal(t, os.TempDir())
	base := ""
	for _, candidate := range []string{"/var/tmp", "/tmp"} {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		baseReal := mustReal(t, candidate)
		if baseReal == "/tmp" || baseReal == "/private/tmp" {
			continue
		}
		if baseReal == tmpReal || strings.HasPrefix(baseReal, tmpReal+string(os.PathSeparator)) || strings.HasPrefix(tmpReal, baseReal+string(os.PathSeparator)) {
			continue
		}
		base = candidate
		break
	}
	if base == "" {
		t.Fatal("no directory outside the sandbox write list")
	}
	dir, err := os.MkdirTemp(base, "cardex-outside-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
