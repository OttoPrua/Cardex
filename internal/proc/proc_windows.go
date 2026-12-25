//go:build windows

package proc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

const createNoWindow = 0x08000000

// shPrelude puts Git for Windows' POSIX tools (sleep, grep, sed...) first on
// PATH. A bare sh.exe started outside Git Bash does not add /usr/bin itself,
// so without it a script cannot run even sleep.
const shPrelude = `PATH="/usr/bin:$PATH"; export PATH; `

var (
	shMu   sync.Mutex
	shPath string
	// startPath is PATH as cardex started, so sh.exe is still found after a
	// caller (or a test) narrows PATH for a child.
	startPath = os.Getenv("PATH")
)

// lookIn is exec.LookPath against a given PATH list.
func lookIn(list, name string) string {
	for _, dir := range filepath.SplitList(list) {
		if dir == "" {
			continue
		}
		for _, ext := range []string{".exe", ""} {
			p := filepath.Join(dir, name+ext)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}

// gitSh finds sh.exe: CARDEX_SH, then PATH, then next to git.exe (Git for
// Windows keeps it in usr\bin, which is not on PATH by default), then the
// default Git for Windows install dirs. A hit is cached; a miss is retried,
// since PATH can change during the process.
func gitSh() string {
	shMu.Lock()
	defer shMu.Unlock()
	if shPath != "" {
		return shPath
	}
	shPath = findSh()
	return shPath
}

func findSh() string {
	if p := strings.TrimSpace(os.Getenv("CARDEX_SH")); p != "" {
		return p
	}
	if p, err := exec.LookPath("sh"); err == nil {
		return p
	}
	if p := lookIn(startPath, "sh"); p != "" {
		return p
	}
	var cands []string
	git, err := exec.LookPath("git")
	if err != nil {
		if p := lookIn(startPath, "git"); p != "" {
			git, err = p, nil
		}
	}
	if err == nil {
		root := filepath.Dir(filepath.Dir(git)) // …\Git\cmd\git.exe -> …\Git
		cands = append(cands,
			filepath.Join(root, "usr", "bin", "sh.exe"),
			filepath.Join(root, "bin", "sh.exe"),
			filepath.Join(filepath.Dir(root), "usr", "bin", "sh.exe"), // …\mingw64\bin\git.exe
		)
	}
	for _, env := range []string{"ProgramFiles", "ProgramW6432", "ProgramFiles(x86)", "LOCALAPPDATA"} {
		base := os.Getenv(env)
		if base == "" {
			continue
		}
		if env == "LOCALAPPDATA" {
			base = filepath.Join(base, "Programs")
		}
		cands = append(cands, filepath.Join(base, "Git", "usr", "bin", "sh.exe"), filepath.Join(base, "Git", "bin", "sh.exe"))
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return c
		}
	}
	return ""
}

func shellArgv(line string) (string, []string, error) {
	if sh := gitSh(); sh != "" {
		return sh, []string{"-c", shPrelude + line}, nil
	}
	return "sh", []string{"-c", line}, errors.New(`POSIX shell "sh" not found; refusing cmd /C fallback because command semantics differ; install Git for Windows or set CARDEX_SH to the full path of sh.exe`)
}

// NewGroup puts cmd in a new console process group, so Ctrl-C to cardex does
// not reach it directly. Trees are stopped with taskkill /T.
func NewGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP
}

// Detach starts cmd in a new process group with its own hidden console, so it
// outlives the terminal that started cardex.
func Detach(cmd *exec.Cmd) {
	NewGroup(cmd)
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}

func scriptCmd(cmd *exec.Cmd) {
	// A bare name resolves in PATH order, so an extensionless "#!" stub earlier
	// on PATH wins over an installed .exe/.cmd later on, as it would on Unix.
	if len(cmd.Args) > 0 && cmd.Args[0] != "" && !strings.ContainsAny(cmd.Args[0], `/\:`) {
		if p, err := LookPath(cmd.Args[0], cmd.Env); err == nil {
			cmd.Path = p
			cmd.Err = nil
		}
	}
	// exec.Command already failed LookPath on an extensionless script; the
	// original name is still in Args[0].
	if cmd.Err != nil && len(cmd.Args) > 0 {
		cmd.Path = cmd.Args[0]
	}
	if !strings.ContainsAny(cmd.Path, `/\:`) {
		// A bare name LookPath could not resolve: an extensionless script on PATH.
		if p := findScript(cmd.Path, cmd.Env); p != "" {
			cmd.Path = p
		}
	}
	switch strings.ToLower(filepath.Ext(cmd.Path)) {
	case ".exe", ".com", ".bat", ".cmd":
		return
	}
	if !hasShebang(cmd.Path) {
		return
	}
	sh := gitSh()
	if sh == "" {
		return
	}
	args := []string{sh, "-c", shPrelude + `exec sh "$0" "$@"`, filepath.ToSlash(cmd.Path)}
	if len(cmd.Args) > 1 {
		args = append(args, cmd.Args[1:]...)
	}
	cmd.Path = sh
	cmd.Args = args
	cmd.Err = nil
}

// findScript looks for an extensionless "#!" file called name on PATH (from env
// when it sets PATH, else the process PATH).
func findScript(name string, env []string) string {
	path := os.Getenv("PATH")
	for _, kv := range env {
		if len(kv) > 5 && strings.EqualFold(kv[:5], "PATH=") {
			path = kv[5:]
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && hasShebang(p) {
			return p
		}
	}
	return ""
}

// Tool finds a POSIX tool such as false or sleep: PATH first, then the Git for
// Windows usr\bin directory that holds sh.exe.
func Tool(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	if sh := gitSh(); sh != "" {
		p := filepath.Join(filepath.Dir(sh), name+".exe")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// LookPath resolves a bare command name in PATH order (env's PATH when set),
// like a Unix shell: in each directory a PATHEXT match or an extensionless
// "#!" script counts. exec.LookPath skips extensionless scripts, so a stub
// earlier on PATH would lose to an installed .exe further down.
func LookPath(name string, env []string) (string, error) {
	if strings.ContainsAny(name, `/\:`) {
		return exec.LookPath(name)
	}
	path := os.Getenv("PATH")
	for _, kv := range env {
		if len(kv) > 5 && strings.EqualFold(kv[:5], "PATH=") {
			path = kv[5:]
		}
	}
	exts := []string{".com", ".exe", ".bat", ".cmd"}
	if pe := os.Getenv("PATHEXT"); pe != "" {
		exts = nil
		for _, e := range strings.Split(strings.ToLower(pe), ";") {
			if e != "" {
				exts = append(exts, e)
			}
		}
	}
	hasExt := filepath.Ext(name) != ""
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		base := filepath.Join(dir, name)
		if hasExt {
			if st, err := os.Stat(base); err == nil && st.Mode().IsRegular() {
				return base, nil
			}
		}
		for _, ext := range exts {
			if st, err := os.Stat(base + ext); err == nil && st.Mode().IsRegular() {
				return base + ext, nil
			}
		}
		if st, err := os.Stat(base); err == nil && st.Mode().IsRegular() && hasShebang(base) {
			return base, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}
