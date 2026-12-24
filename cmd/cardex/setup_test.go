package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSetupPlanAndApply(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	bin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("codex", "echo Logged in using ChatGPT; exit 0")
	write("grok", "exit 0") // no ~/.grok/auth.json in HOME: not signed in
	t.Setenv("PATH", bin)
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	t.Setenv("USERPROFILE", userHome)
	home := t.TempDir()

	code, out, errb := callCLI(t, []string{"--home", home, "setup"})
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	for _, want := range []string{"codex     ready", "grok      not_signed_in", "grok login", "claude    not_installed", "cardex setup --yes", "balance.mode=off", "cardex route simulate --policy balanced", "cardex route shadow"} {
		if !strings.Contains(out, want) {
			t.Fatalf("plan missing %q\n%s", want, out)
		}
	}
	if code, list, _ := callCLI(t, []string{"--home", home, "channel", "list"}); code != 0 || strings.Contains(list, "codex") {
		t.Fatalf("plan without --yes changed channels\n%s", list)
	}

	code, out, errb = callCLI(t, []string{"--home", home, "setup", "--yes"})
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errb)
	}
	if !strings.Contains(out, "created channels: codex") || !strings.Contains(out, "cardex positioning approve ") {
		t.Fatalf("apply\n%s", out)
	}
	_, show, _ := callCLI(t, []string{"--home", home, "--json", "channel", "show", "codex"})
	if !strings.Contains(show, "gpt-6.2-astra") {
		t.Fatalf("channel\n%s", show)
	}
	_, props, _ := callCLI(t, []string{"--home", home, "--json", "positioning", "proposals"})
	if !strings.Contains(props, "gpt-6.2-astra") {
		t.Fatalf("proposal\n%s", props)
	}

	code, out, _ = callCLI(t, []string{"--home", home, "setup", "--yes"})
	if code != 0 || !strings.Contains(out, "codex     configured") || strings.Contains(out, "created channels") {
		t.Fatalf("rerun is not idempotent\n%s", out)
	}
}

func TestSetupProvisionsOnlyDefaultBackupDirectory(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		bin := t.TempDir()
		t.Setenv("PATH", bin)
		userHome := t.TempDir()
		t.Setenv("HOME", userHome)
		t.Setenv("USERPROFILE", userHome)
		home := t.TempDir()
		code, out, errb := callCLI(t, []string{"--home", home, "setup", "--yes"})
		if code != 0 {
			t.Fatalf("exit %d\n%s\n%s", code, out, errb)
		}
		backups := filepath.Join(home, "backups")
		info, err := os.Stat(backups)
		if err != nil || !info.IsDir() {
			t.Fatalf("default backup directory: %v", err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
			t.Fatalf("backup directory permissions = %o, want 700", info.Mode().Perm())
		}
		entries, err := os.ReadDir(backups)
		if err != nil || len(entries) != 0 {
			t.Fatalf("setup changed opt-in backup policy: %v %v", entries, err)
		}
		code, out, errb = callCLI(t, []string{"--home", home, "backup", "--pre-upgrade", "--reason", "setup"})
		if code != 0 {
			t.Fatalf("pre-upgrade backup after setup: exit %d\n%s\n%s", code, out, errb)
		}
		entries, err = os.ReadDir(backups)
		if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "pre-upgrade-setup-") {
			t.Fatalf("pre-upgrade backup after setup: %v %v", entries, err)
		}
	})

	t.Run("explicit backups_dir", func(t *testing.T) {
		bin := t.TempDir()
		t.Setenv("PATH", bin)
		userHome := t.TempDir()
		t.Setenv("HOME", userHome)
		t.Setenv("USERPROFILE", userHome)
		home := t.TempDir()
		config := []byte(`{"backups_dir":"configured"}`)
		if err := os.WriteFile(filepath.Join(home, "config.json"), config, 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errb := callCLI(t, []string{"--home", home, "setup", "--yes"})
		if code != 0 {
			t.Fatalf("exit %d\n%s\n%s", code, out, errb)
		}
		if _, err := os.Stat(filepath.Join(home, "backups")); !os.IsNotExist(err) {
			t.Fatalf("setup ignored explicit backups_dir: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(home, "config.json")); err != nil || string(got) != string(config) {
			t.Fatalf("setup changed config.json: %q %v", got, err)
		}
	})
}

func TestVersionFlag(t *testing.T) {
	for _, a := range []string{"version", "--version", "-v"} {
		code, out, _ := callCLI(t, []string{a})
		if code != 0 || !strings.HasPrefix(out, "cardex ") {
			t.Fatalf("%s: %d %q", a, code, out)
		}
	}
}
