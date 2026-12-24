package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDoctorNonDarwinSandboxNotice(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			got := sandboxFindingsForOS(goos)
			if len(got) != 1 || got[0].problem != "no OS sandbox; execution allowed" {
				t.Fatalf("findings %+v", got)
			}
		})
	}
}

func TestDoctorGitAbsolutePathCapability(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	git := filepath.Join(bin, "git")
	writeGit := func(body string) {
		t.Helper()
		if err := os.WriteFile(git, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	findingsText := func() string {
		var text string
		for _, item := range toolFindings() {
			text += item.problem + "\n"
		}
		return text
	}

	writeGit("echo /tmp/cardex-doctor-index")
	if got := findingsText(); strings.Contains(got, "path-format=absolute") {
		t.Fatalf("capable Git reported unsupported: %s", got)
	}
	writeGit("exit 1")
	if got := findingsText(); !strings.Contains(got, "git does not support rev-parse --path-format=absolute") {
		t.Fatalf("unsupported Git not reported: %s", got)
	}
}

func TestDoctorBackupHardLinkDiagnostic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix diagnostic")
	}
	home := t.TempDir()
	lines, _ := storageReport(home, nil)
	if len(lines) == 0 || !strings.Contains(lines[0], "name=backups") || !strings.Contains(lines[0], "hardlinks=ok") {
		t.Fatalf("hard-link success diagnostic %v", lines)
	}
	entries, err := os.ReadDir(home)
	if err != nil || len(entries) != 0 {
		t.Fatalf("hard-link probe left files: %v, %v", entries, err)
	}

	saved := backupHardLinkProbe
	t.Cleanup(func() { backupHardLinkProbe = saved })
	backupHardLinkProbe = func(string) error { return errors.New("links unsupported") }
	lines, warnings := storageReport(home, nil)
	if len(lines) == 0 || !strings.Contains(lines[0], "hardlinks=unavailable") {
		t.Fatalf("hard-link failure diagnostic %v", lines)
	}
	found := false
	for _, item := range warnings {
		found = found || strings.Contains(item.problem, "hard-link capability check failed: links unsupported")
	}
	if !found {
		t.Fatalf("hard-link failure finding %+v", warnings)
	}
}

func TestCLIFindingsLogin(t *testing.T) {
	bin, _ := sentinelBin(t, "codex", "claude")
	t.Setenv("PATH", bin)
	saved := loginProbe
	defer func() { loginProbe = saved }()
	var ran []bool
	loginProbe = func(_ context.Context, r model.RunnerName, _ string, run bool) loginState {
		ran = append(ran, run)
		if r == model.RunnerCodex {
			return loginMissing
		}
		return loginOK
	}
	chs := []model.Channel{
		{ID: "a", Runner: model.RunnerCodex},
		{ID: "b", Runner: model.RunnerCodex},
		{ID: "c", Runner: model.RunnerClaude, Health: model.HealthAuthFailed},
	}
	got := cliFindings(context.Background(), chs, true)
	text := ""
	for _, f := range got {
		text += f.problem + " | " + f.suggestion + "\n"
	}
	if strings.Count(text, "codex is not signed in") != 1 || !strings.Contains(text, "run codex login") {
		t.Fatalf("codex sign-in finding once:\n%s", text)
	}
	if strings.Contains(text, "claude is not signed in") {
		t.Fatalf("signed-in CLI reported:\n%s", text)
	}
	if !strings.Contains(text, "channel c is marked auth_failed") || !strings.Contains(text, "channel set -id c -health ok") {
		t.Fatalf("auth_failed finding:\n%s", text)
	}
	if len(ran) != 2 || !ran[0] {
		t.Fatalf("probes %v", ran)
	}
}

func TestCLIFindingsNoChannel(t *testing.T) {
	bin, _ := sentinelBin(t, "grok")
	t.Setenv("PATH", bin)
	got := cliFindings(context.Background(), nil, false)
	if len(got) != 1 || !strings.Contains(got[0].problem, "no channel is configured") || !strings.Contains(got[0].suggestion, "found grok") {
		t.Fatalf("%+v", got)
	}
}

func TestLoginProbeNoExecInDoctor(t *testing.T) {
	bin, marker := sentinelBin(t, "codex")
	t.Setenv("PATH", bin)
	if st := loginProbe(context.Background(), model.RunnerCodex, "codex", false); st != loginUnknown {
		t.Fatalf("state %v", st)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("probe ran a binary in doctor mode: %v", err)
	}
}

func TestLoginProbeStatusExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx := context.Background()
	if st := loginProbe(ctx, model.RunnerCodex, write("codex-out", "echo Not logged in; exit 1"), true); st != loginMissing {
		t.Fatalf("codex logged out: %v", st)
	}
	if st := loginProbe(ctx, model.RunnerCodex, write("codex-in", "echo Logged in; exit 0"), true); st != loginOK {
		t.Fatalf("codex logged in: %v", st)
	}
	if st := loginProbe(ctx, model.RunnerClaude, write("claude-out", `echo '{"loggedIn": false}'`), true); st != loginMissing {
		t.Fatalf("claude logged out: %v", st)
	}
	if st := loginProbe(ctx, model.RunnerClaude, write("claude-in", `echo '{"loggedIn": true}'`), true); st != loginOK {
		t.Fatalf("claude logged in: %v", st)
	}
	if st := loginProbe(ctx, model.RunnerKimi, write("kimi", "exit 1"), true); st != loginUnknown {
		t.Fatalf("kimi has no probe: %v", st)
	}
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	if st := loginProbe(ctx, model.RunnerGrok, "grok", false); st != loginMissing {
		t.Fatalf("grok without auth.json: %v", st)
	}
}
