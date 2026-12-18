package roots

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, item := range env {
		if k, v, ok := strings.Cut(item, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestApplyToolchainCacheEnv(t *testing.T) {
	dir := t.TempDir()
	emptyHome := t.TempDir()
	base := []string{"HOME=" + emptyHome, "NPM_CONFIG_CACHE=/custom/npm"}
	got := envMap(ApplyToolchainCacheEnv(base, dir))

	if got["NPM_CONFIG_CACHE"] != "/custom/npm" {
		t.Fatalf("explicit NPM_CONFIG_CACHE overwritten: %q", got["NPM_CONFIG_CACHE"])
	}
	for k, sub := range map[string]string{
		"YARN_CACHE_FOLDER": "yarn-cache",
		"PIP_CACHE_DIR":     "pip-cache",
		"UV_CACHE_DIR":      "uv-cache",
		"XDG_CACHE_HOME":    "xdg-cache",
		"GOMODCACHE":        "gomodcache",
	} {
		want := filepath.Join(dir, sub)
		if got[k] != want {
			t.Fatalf("%s = %q, want %q", k, got[k], want)
		}
	}
}

func TestApplyToolchainCacheEnvPreservesExistingGoModCache(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "go", "pkg", "mod"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := envMap(ApplyToolchainCacheEnv([]string{"HOME=" + home}, dir))
	if _, set := got["GOMODCACHE"]; set {
		t.Fatalf("unexpected GOMODCACHE override when $HOME/go/pkg/mod exists: %q", got["GOMODCACHE"])
	}
}
