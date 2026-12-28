package host

import (
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSignalGuard(t *testing.T) {
	var calls int
	prev := signalKill
	signalKill = func(int, syscall.Signal) error {
		calls++
		return nil
	}
	t.Cleanup(func() { signalKill = prev })

	reject := func(name string, fn func() error) {
		t.Helper()
		before := calls
		err := fn()
		if err == nil {
			t.Errorf("rejected %s: want error", name)
		}
		if calls != before {
			t.Errorf("rejected %s: injected syscall called", name)
		}
		t.Logf("rejected %s: %v injected syscall not called", name, err)
	}

	for _, id := range []int{-1, 0, 1} {
		id := id
		label := itoa(id)
		reject(label, func() error { return SignalProcess(id, syscall.SIGKILL) })
		reject("group "+label, func() error { return SignalGroup(id, syscall.SIGKILL) })
	}
	reject("this process", func() error { return SignalProcess(os.Getpid(), syscall.SIGKILL) })
	if g := ownGroup(); g > 1 {
		reject("this process group", func() error { return SignalGroup(g, syscall.SIGKILL) })
	}
	if calls != 0 {
		t.Fatalf("injected syscall called %d times", calls)
	}

	root := moduleRoot(t)
	needles := []string{
		"syscall" + ".Kill(",
		"unix" + ".Kill(",
		".Process" + ".Kill(",
	}
	var hits int
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "internal/host/signal.go" || rel == "internal/host/proc_unix.go" {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// String literals are data. A raw string that writes a child
		// module is not a call in this binary, so it is not a hit.
		for i, line := range strings.Split(codeWithoutStrings(string(body)), "\n") {
			if lineHitsSignal(line, needles) {
				hits++
				t.Errorf("offending file:line %s:%d", rel, i+1)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if hits == 0 {
		t.Log("source scan clean")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	if n < 0 {
		return "-" + itoa(-n)
	}
	var b [16]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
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

// codeWithoutStrings blanks string-literal contents and keeps every newline,
// so a later line scan still reports the original line number.
func codeWithoutStrings(src string) string {
	fset := token.NewFileSet()
	file := fset.AddFile("scan.go", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, []byte(src), func(token.Position, string) {}, scanner.ScanComments)
	buf := []byte(src)
	type tokSpan struct {
		pos token.Pos
		tok token.Token
	}
	var prev tokSpan
	seen := false
	blank := func(start, end int) {
		if start < 0 || start > len(buf) {
			return
		}
		if end > len(buf) {
			end = len(buf)
		}
		for i := start; i < end; i++ {
			if buf[i] != '\n' {
				buf[i] = ' '
			}
		}
	}
	for {
		pos, tok, _ := s.Scan()
		if seen && prev.tok == token.STRING {
			// Next-token offset is the real end. len(lit) drops raw-string CRs.
			blank(file.Offset(prev.pos), file.Offset(pos))
		}
		if tok == token.EOF {
			break
		}
		prev = tokSpan{pos: pos, tok: tok}
		seen = true
	}
	return string(buf)
}

func lineHitsSignal(line string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(line, needle) {
			return true
		}
	}
	return signalCallHasArgs(line)
}

// signalCallHasArgs reports a Signal call whose parentheses contain an argument.
// A parameterless WaitStatus call such as ws.Signal() is not a hit. There is no allowlist.
func signalCallHasArgs(line string) bool {
	mark := ".Signal" + "("
	rest := line
	for {
		idx := strings.Index(rest, mark)
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(mark):]
		end := strings.Index(rest, ")")
		if end < 0 {
			return true
		}
		if strings.TrimSpace(rest[:end]) != "" {
			return true
		}
		rest = rest[end+1:]
	}
}
