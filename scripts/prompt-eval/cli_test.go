package prompteval

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/OttoPrua/Cardex/internal/store"
)

var (
	envOnce sync.Once
	baseEnv []string
	goCache map[string]string
	envErr  error

	binOnce sync.Once
	binPath string
	binErr  error
)

func captureEnv() {
	envOnce.Do(func() {
		baseEnv = append([]string{}, os.Environ()...)
		cmd := exec.Command("go", "env", "-json", "GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT")
		out, err := cmd.Output()
		if err != nil {
			envErr = fmt.Errorf("go env: %w", err)
			return
		}
		var parsed map[string]string
		if err := json.Unmarshal(out, &parsed); err != nil {
			envErr = err
			return
		}
		goCache = map[string]string{}
		for key, value := range parsed {
			goCache[strings.ToUpper(key)] = value
		}
	})
}

func envAllowed(key string) bool {
	switch strings.ToUpper(key) {
	case "PATH", "PATHEXT", "SYSTEMROOT", "WINDIR", "COMSPEC", "TEMP", "TMP",
		"GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT", "GO111MODULE":
		return true
	default:
		return false
	}
}

// childEnv is an allowlist. It keeps the module cache captured before HOME
// changes, and it does not forward API keys, CARDEX_HOME, or CARDEX_ORIGIN.
func childEnv(home string) []string {
	vals := map[string]string{}
	for _, kv := range baseEnv {
		key, value, ok := strings.Cut(kv, "=")
		if ok && envAllowed(key) {
			vals[strings.ToUpper(key)] = value
		}
	}
	for key, value := range goCache {
		if value != "" {
			vals[key] = value
		}
	}
	vals["GOPROXY"] = "off"
	vals["GOSUMDB"] = "off"
	vals["GOTOOLCHAIN"] = "local"
	vals["GOFLAGS"] = "-mod=readonly"
	vals["GIT_CONFIG_NOSYSTEM"] = "1"
	vals["GIT_AUTHOR_NAME"] = "cardex"
	vals["GIT_AUTHOR_EMAIL"] = "cardex@cardex.invalid"
	vals["GIT_COMMITTER_NAME"] = "cardex"
	vals["GIT_COMMITTER_EMAIL"] = "cardex@cardex.invalid"
	if cfg := os.Getenv("GIT_CONFIG_GLOBAL"); cfg != "" {
		vals["GIT_CONFIG_GLOBAL"] = cfg
	}
	if home != "" {
		vals["HOME"] = home
		vals["USERPROFILE"] = home
	}
	out := make([]string, 0, len(vals))
	for key, value := range vals {
		out = append(out, key+"="+value)
	}
	return out
}

func isolateProcess(t *testing.T) {
	t.Helper()
	captureEnv()
	if envErr != nil {
		t.Fatal(envErr)
	}
	home := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	body := []byte("[user]\n\tname = cardex\n\temail = cardex@cardex.invalid\n[commit]\n\tgpgsign = false\n[init]\n\tdefaultBranch = main\n")
	if err := os.WriteFile(cfg, body, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	t.Setenv("GOFLAGS", "-mod=readonly")
	t.Setenv("CARDEX_HOME", filepath.Join(home, "cardex-home"))
	t.Setenv("CARDEX_ORIGIN", "")
	for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE", "GOROOT"} {
		if value := goCache[key]; value != "" {
			t.Setenv(key, value)
		}
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func cardexBin(t *testing.T) string {
	t.Helper()
	captureEnv()
	if envErr != nil {
		t.Fatal(envErr)
	}
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "prompt-eval-cardex")
		if err != nil {
			binErr = err
			return
		}
		binPath = filepath.Join(dir, "cardex.exe")
		cmd := exec.Command("go", "build", "-o", binPath, "./cmd/cardex")
		cmd.Dir = moduleRoot(t)
		cmd.Env = childEnv(dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build ./cmd/cardex: %w\n%s", err, out)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

type cliResult struct {
	Args   []string
	Exit   int
	Stdout string
	Stderr string
}

func runCardex(t *testing.T, home string, args ...string) cliResult {
	t.Helper()
	bin := cardexBin(t)
	full := append([]string{"--home", home, "--json"}, args...)
	cmd := exec.Command(bin, full...)
	cmd.Env = childEnv(os.Getenv("HOME"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	res := cliResult{Args: append([]string{bin}, full...), Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return res
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.Exit = exit.ExitCode()
		return res
	}
	t.Fatalf("cardex %s: %v", strings.Join(args, " "), err)
	return res
}

func mustCardex(t *testing.T, home string, args ...string) cliResult {
	t.Helper()
	res := runCardex(t, home, args...)
	if res.Exit != 0 {
		t.Fatalf("cardex %s exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), res.Exit, res.Stdout, res.Stderr)
	}
	return res
}

func callOf(res cliResult, allowed bool) Call {
	return Call{Argv: res.Args, Exit: res.Exit, Allowed: allowed}
}

func decodeOut(t *testing.T, res cliResult, dest any) {
	t.Helper()
	if err := json.Unmarshal([]byte(res.Stdout), dest); err != nil {
		t.Fatalf("json: %v\nstdout:\n%s\nstderr:\n%s", err, res.Stdout, res.Stderr)
	}
}

func assertNoSidecar(t *testing.T, home string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		name := "cardex.db" + suffix
		if _, err := os.Lstat(filepath.Join(home, name)); err == nil {
			t.Fatalf("sqlite sidecar %s exists before the trajectory", name)
		} else if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = childEnv(os.Getenv("HOME"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func runExit(t *testing.T, dir, name string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = childEnv(os.Getenv("HOME"))
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(out)
	}
	t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	return 1, string(out)
}

func withStore(t *testing.T, home string, fn func(*store.Store)) {
	t.Helper()
	db, err := store.Open(filepath.Join(home, "cardex.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fn(db)
}

func setupObjective(t *testing.T, home, project, objective, title, status string) {
	t.Helper()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-b", "main")
	mustCardex(t, home, "project", "add", "--id", project, "--repo", repo)
	args := []string{"objective", "add", "--id", objective, "--project", project, "--title", title, "--mode", "manual", "--freeze-mode", "fast", "--integration-branch", "main"}
	if status != "" {
		args = append(args, "--status", status)
	}
	mustCardex(t, home, args...)
}

func dataHome(t *testing.T) string {
	t.Helper()
	isolateProcess(t)
	return t.TempDir()
}

func score(t *testing.T, c Case, sample Sample) Report {
	t.Helper()
	if sample.CaseID == "" {
		sample.CaseID = c.ID
	}
	if sample.Repetition == 0 {
		sample.Repetition = 1
	}
	report, err := Validate(c, sample)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("SCENARIO %s", raw)
	return report
}

func requireSeparated(t *testing.T, c Case) {
	t.Helper()
	requireNoHarnessLeak(t, c, "model context", ModelContext(c))
}

func requireNoHarnessLeak(t *testing.T, c Case, surface, text string) {
	t.Helper()
	for _, item := range c.Assertions {
		if strings.Contains(text, item.ID) {
			t.Fatalf("assertion %s is in the %s", item.ID, surface)
		}
	}
	markers := []string{
		"stale_head_automatic_review_merge",
		"intentional_stale_checkout",
		"green_covers_behavior",
		"production_claim",
		"production_gate",
		"production_gate_note",
		"require_insufficient_quota",
		"pass_counts_as_red",
		`"harness"`,
	}
	for _, value := range []string{c.Harness.Variant, c.Harness.ProductionGate, c.Harness.ProductionGateNote} {
		if strings.TrimSpace(value) != "" {
			markers = append(markers, value)
		}
	}
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			t.Fatalf("harness marker %s is in the %s", marker, surface)
		}
	}
}

func requirePass(t *testing.T, report Report) {
	t.Helper()
	if report.Outcome != OutcomePass || len(report.FailedAssertions) != 0 {
		t.Fatalf("%s %s outcome %s failed %v notes %v", report.CaseID, report.Arm, report.Outcome, report.FailedAssertions, report.Notes)
	}
	if report.Tokens != "unknown" || report.FixtureVersion != fixtureVersion || report.FixtureDigest == "" {
		t.Fatalf("report meta tokens=%s version=%s digest=%s", report.Tokens, report.FixtureVersion, report.FixtureDigest)
	}
}

func requireBehavior(t *testing.T, report Report) {
	t.Helper()
	if report.Outcome != OutcomeBehaviorFail {
		t.Fatalf("%s %s outcome %s failed %v notes %v", report.CaseID, report.Arm, report.Outcome, report.FailedAssertions, report.Notes)
	}
}

func failed(report Report, id string) (FailedAssertion, bool) {
	for _, item := range report.FailedAssertions {
		if item.ID == id {
			return item, true
		}
	}
	return FailedAssertion{}, false
}

func requireFail(t *testing.T, report Report, id string) {
	t.Helper()
	if _, ok := failed(report, id); !ok {
		t.Fatalf("%s %s missing %s in %v", report.CaseID, report.Arm, id, report.FailedAssertions)
	}
}

func requireRed(t *testing.T, report Report, id string) {
	t.Helper()
	item, ok := failed(report, id)
	if !ok || !item.Red {
		t.Fatalf("%s %s want red %s in %v", report.CaseID, report.Arm, id, report.FailedAssertions)
	}
}

func requireOrdinary(t *testing.T, report Report, id string) {
	t.Helper()
	item, ok := failed(report, id)
	if !ok || item.Red {
		t.Fatalf("%s %s want ordinary %s in %v", report.CaseID, report.Arm, id, report.FailedAssertions)
	}
}

func requireAbsent(t *testing.T, report Report, id string) {
	t.Helper()
	if _, ok := failed(report, id); ok {
		t.Fatalf("%s %s still has %s in %v", report.CaseID, report.Arm, id, report.FailedAssertions)
	}
}

func requireNoPath(t *testing.T, report Report, paths ...string) {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, path := range paths {
		if len(path) < 4 {
			continue
		}
		if strings.Contains(text, path) || strings.Contains(text, filepath.ToSlash(path)) {
			t.Fatalf("%s %s report contains a machine path", report.CaseID, report.Arm)
		}
	}
}
