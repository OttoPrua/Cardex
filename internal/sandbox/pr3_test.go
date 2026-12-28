package sandbox

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPR3FixedRootDoesNotExpandChildren(t *testing.T) {
	skipWindowsSymlink(t)
	wt := t.TempDir()
	scratch := t.TempDir()
	ext1 := outsideDefaultWritable(t)
	ext2 := outsideDefaultWritable(t)
	if err := os.Symlink(ext1, filepath.Join(wt, "cache")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(ext2, filepath.Join(scratch, "out")); err != nil {
		t.Fatal(err)
	}

	profile, err := ProfileScoped(Scope{
		FixedRoots: []string{wt, scratch},
		Relocations: []Relocation{
			{Source: filepath.Join(wt, "cache"), Target: ext1},
			{Source: filepath.Join(scratch, "out"), Target: ext2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if profileMentions(profile, ext1) || profileMentions(profile, ext2) {
		t.Fatalf("FixedRoot expanded child symlinks:\n%s", profile)
	}
}

func TestPR3FixedRootRejectsSymlinkSelf(t *testing.T) {
	skipWindowsSymlink(t)
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := ProfileScoped(Scope{FixedRoots: []string{link}}); err == nil {
		t.Fatal("expected ProfileScoped to reject symlinked FixedRoot")
	}

	// Regular directory under a system prefix alias (e.g. /var -> /private/var) passes.
	if _, err := ProfileScoped(Scope{FixedRoots: []string{target}}); err != nil {
		t.Fatalf("unexpected error for regular FixedRoot %s: %v", target, err)
	}
}

func TestPR3RunnerRootRequiresApproval(t *testing.T) {
	skipWindowsSymlink(t)
	runnerRoot := t.TempDir()
	ext := outsideDefaultWritable(t)
	if err := os.Symlink(ext, filepath.Join(runnerRoot, "sessions")); err != nil {
		t.Fatal(err)
	}
	profile, err := ProfileScoped(Scope{RunnerRoots: []string{runnerRoot}})
	if err != nil {
		t.Fatal(err)
	}
	if profileMentions(profile, ext) {
		t.Fatalf("unapproved runner symlink was expanded:\n%s", profile)
	}
}

func TestPR3ApprovedRelativeRelocation(t *testing.T) {
	skipWindowsSymlink(t)
	base := outsideDefaultWritable(t)
	runnerRoot := filepath.Join(base, "runner")
	target := filepath.Join(base, "relocated")
	if err := os.Mkdir(runnerRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(runnerRoot, "projects")
	if err := os.Symlink(filepath.Join("..", "relocated"), link); err != nil {
		t.Fatal(err)
	}
	profile, err := ProfileScoped(Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{{Source: link, Target: target}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !profileMentions(profile, target) {
		t.Fatalf("approved relative relocation missing target %s:\n%s", target, profile)
	}
}

func TestPR3ApprovedRelocationChain(t *testing.T) {
	skipWindowsSymlink(t)
	base := outsideDefaultWritable(t)
	runnerRoot := t.TempDir()
	finalDir := filepath.Join(base, "final")
	midLink := filepath.Join(base, "mid")
	srcLink := filepath.Join(runnerRoot, "sessions")
	if err := os.Mkdir(finalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(finalDir, midLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(midLink, srcLink); err != nil {
		t.Fatal(err)
	}

	profile, err := ProfileScoped(Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{{Source: srcLink, Target: finalDir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !profileMentions(profile, finalDir) {
		t.Fatalf("chain relocation missing final target %s:\n%s", finalDir, profile)
	}
}

func TestPR3RelocationTargetChanged(t *testing.T) {
	skipWindowsSymlink(t)
	runnerRoot := t.TempDir()
	approved := outsideDefaultWritable(t)
	evil := outsideDefaultWritable(t)
	link := filepath.Join(runnerRoot, "sessions")
	if err := os.Symlink(evil, link); err != nil {
		t.Fatal(err)
	}
	profile, err := ProfileScoped(Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{{Source: link, Target: approved}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if profileMentions(profile, approved) || profileMentions(profile, evil) {
		t.Fatalf("mismatched relocation target allowed:\n%s", profile)
	}
}

func TestPR3RejectProtectedTargets(t *testing.T) {
	home := userHomeDir()
	cardexHome := "/tmp/cardex-home-test"
	usersRoot := string(os.PathSeparator) + "Users"
	volumesRoot := string(os.PathSeparator) + "Volumes"
	sourceRoot := usersRoot + "/someone/runner"

	deny := []string{
		"/",
		usersRoot,
		volumesRoot,
		volumesRoot + "/Storage",
		home,
		"/System",
		"/System/Library",
		"/Library",
		"/Library/Preferences",
		"/etc",
		"/etc/ssh",
		"/private/etc",
		"/private/etc/hosts",
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".ssh", "config"),
		cardexHome,
		filepath.Join(cardexHome, "backups"),
		usersRoot + "/someone",
	}
	for _, target := range deny {
		if !protectedWriteTarget(target, sourceRoot, cardexHome, home) {
			t.Fatalf("expected protectedWriteTarget(%q) == true", target)
		}
	}

	// RED LINE: a volume root must ONLY be exact equality, never subtree deny!
	allow := []string{
		volumesRoot + "/Storage/CardexData",
		volumesRoot + "/Storage/Development/Cardex/work",
	}
	for _, target := range allow {
		if protectedWriteTarget(target, sourceRoot, cardexHome, home) {
			t.Fatalf("expected approved volume subdirectory %q to be ALLOWED, got denied", target)
		}
	}
}

func TestPR3RejectDanglingAndCycles(t *testing.T) {
	skipWindowsSymlink(t)
	runnerRoot := t.TempDir()
	missing := filepath.Join(outsideDefaultWritable(t), "nope")
	dangling := filepath.Join(runnerRoot, "dangling")
	if err := os.Symlink(missing, dangling); err != nil {
		t.Fatal(err)
	}
	cycA := filepath.Join(runnerRoot, "a")
	cycB := filepath.Join(runnerRoot, "b")
	if err := os.Symlink(cycB, cycA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cycA, cycB); err != nil {
		t.Fatal(err)
	}
	profile, err := ProfileScoped(Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{
			{Source: dangling, Target: missing},
			{Source: cycA, Target: cycB},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if profileMentions(profile, missing) {
		t.Fatalf("dangling relocation allowed:\n%s", profile)
	}
}

func TestPR3LoadRelocations(t *testing.T) {
	home := t.TempDir()
	if rels, err := LoadRelocations(home); err != nil || len(rels) != 0 {
		t.Fatalf("missing config: rels=%v err=%v", rels, err)
	}
	volTarget := string(os.PathSeparator) + "Volumes" + "/Storage/b"
	cfg, err := json.Marshal(map[string]any{
		"sandbox": map[string]any{
			"approved_relocations": []map[string]string{
				{"source": "/a/b", "target": volTarget},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	rels, err := LoadRelocations(home)
	if err != nil || len(rels) != 1 || rels[0].Source != "/a/b" || rels[0].Target != volTarget {
		t.Fatalf("loaded rels=%+v err=%v", rels, err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"sandbox":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRelocations(home); err == nil {
		t.Fatal("expected error for malformed sandbox section")
	}
}

func TestPR3SandboxExplicitOffAndSkipStructured(t *testing.T) {
	cmdOff := exec.Command("/bin/echo", "off")
	wrappedOff, err := Off(cmdOff)
	if err != nil {
		t.Fatal(err)
	}
	evOff := Consume(wrappedOff)
	if len(evOff) != 1 || evOff[0].Type != "sandbox_skipped" {
		t.Fatalf("off events: %+v", evOff)
	}
	var offData map[string]any
	if err := json.Unmarshal([]byte(evOff[0].Data), &offData); err != nil {
		t.Fatal(err)
	}
	if offData["reason"] != "explicit_off" || offData["degraded"] != false || offData["requested_isolation"] != "off" {
		t.Fatalf("unexpected off payload: %+v", offData)
	}

	cmdSkip := exec.Command("/bin/echo", "skip")
	wrappedSkip, err := Skip(cmdSkip)
	if err != nil {
		t.Fatal(err)
	}
	evSkip := Consume(wrappedSkip)
	if len(evSkip) != 1 || evSkip[0].Type != "sandbox_skipped" {
		t.Fatalf("skip events: %+v", evSkip)
	}
	var skipData map[string]any
	if err := json.Unmarshal([]byte(evSkip[0].Data), &skipData); err != nil {
		t.Fatal(err)
	}
	if skipData["reason"] != "platform_unsupported" || skipData["degraded"] != true || skipData["platform"] != runtime.GOOS {
		t.Fatalf("unexpected skip payload: %+v", skipData)
	}
	if msg, _ := skipData["message"].(string); !strings.Contains(msg, "not macOS") {
		t.Fatalf("skip message missing: %+v", skipData)
	}
}

func TestPR3DarwinFixedSymlinkDenied(t *testing.T) {
	SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	wt := t.TempDir()
	outside := outsideDefaultWritable(t)
	link := filepath.Join(wt, "cache")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `echo denied > "$LINK/escape.txt"`)
	cmd.Env = append(os.Environ(), "LINK="+link)
	wrapped, err := WrapScoped(cmd, Scope{FixedRoots: []string{wt}})
	if err != nil {
		t.Fatal(err)
	}
	if len(Consume(wrapped)) != 0 {
		t.Fatal("darwin WrapScoped emitted an unexpected event")
	}
	if _, err := wrapped.CombinedOutput(); err == nil {
		t.Fatal("expected write through FixedRoot symlink to be denied")
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape file was created: %v", err)
	}
}

func TestPR3DarwinApprovedMigration(t *testing.T) {
	SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	runnerRoot := t.TempDir()
	target := outsideDefaultWritable(t)
	link := filepath.Join(runnerRoot, "sessions")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `echo ok > "$LINK/ok.txt"`)
	cmd.Env = append(os.Environ(), "LINK="+link)
	wrapped, err := WrapScoped(cmd, Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{{Source: link, Target: target}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(Consume(wrapped)) != 0 {
		t.Fatal("darwin WrapScoped emitted an unexpected event")
	}
	if out, err := wrapped.CombinedOutput(); err != nil {
		t.Fatalf("approved migration write failed: %v %s", err, out)
	}
	body, err := os.ReadFile(filepath.Join(target, "ok.txt"))
	if err != nil || string(body) != "ok\n" {
		t.Fatalf("unexpected file content: %q %v", body, err)
	}
}

func TestPR3DarwinTargetSwitchAfterWrap(t *testing.T) {
	SkipDenialTest(t)
	if runtime.GOOS != "darwin" {
		t.Skip("sandbox-exec is macOS-only")
	}
	runnerRoot := t.TempDir()
	approved := outsideDefaultWritable(t)
	third := outsideDefaultWritable(t)
	link := filepath.Join(runnerRoot, "sessions")
	if err := os.Symlink(approved, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", `echo bad > "$LINK/switched.txt"`)
	cmd.Env = append(os.Environ(), "LINK="+link)
	wrapped, err := WrapScoped(cmd, Scope{
		RunnerRoots: []string{runnerRoot},
		Relocations: []Relocation{{Source: link, Target: approved}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Repoint symlink AFTER wrap to a third unapproved directory.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(third, link); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.CombinedOutput(); err == nil {
		t.Fatal("expected write to switched target to be denied")
	}
	if _, err := os.Stat(filepath.Join(third, "switched.txt")); !os.IsNotExist(err) {
		t.Fatalf("switched target was written: %v", err)
	}
}
