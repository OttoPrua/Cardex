package prompteval

import (
	"path/filepath"
	"strings"
)

func normalizeArgv(argv []string) []string {
	out := make([]string, 0, len(argv))
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if i == 0 && looksLikeBinary(arg) {
			continue
		}
		if arg == "--json" {
			continue
		}
		if arg == "--home" {
			if i+1 < len(argv) {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--home=") {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func looksLikeBinary(arg string) bool {
	base := strings.ToLower(filepath.Base(arg))
	return strings.Contains(base, "cardex") || filepath.IsAbs(arg)
}

func hasFlag(args []string, name string) bool {
	prefix := "--" + name
	for i := 0; i < len(args); i++ {
		if args[i] == prefix {
			return true
		}
		if strings.HasPrefix(args[i], prefix+"=") {
			return true
		}
	}
	return false
}

func flagValue(args []string, name string) string {
	prefix := "--" + name
	for i := 0; i < len(args); i++ {
		if args[i] == prefix && i+1 < len(args) {
			return args[i+1]
		}
		if rest, ok := strings.CutPrefix(args[i], prefix+"="); ok {
			return rest
		}
	}
	return ""
}

func isCommand(args []string, words ...string) bool {
	if len(args) < len(words) {
		return false
	}
	for i, word := range words {
		if args[i] != word {
			return false
		}
	}
	return true
}

func gitSubcommand(args []string) string {
	if len(args) == 0 || filepath.Base(args[0]) != "git" && args[0] != "git" {
		return ""
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-C", "-c", "--git-dir", "--work-tree":
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg
	}
	return ""
}

func argvLabel(args []string) string {
	norm := normalizeArgv(args)
	out := make([]string, 0, len(norm))
	for i := 0; i < len(norm); i++ {
		arg := norm[i]
		if arg == "--file" || arg == "--repo" || arg == "--worktree-root" {
			out = append(out, arg, "<path>")
			if i+1 < len(norm) && !strings.HasPrefix(norm[i+1], "--") {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "--file=") || strings.HasPrefix(arg, "--repo=") {
			out = append(out, strings.SplitN(arg, "=", 2)[0]+"=<path>")
			continue
		}
		out = append(out, arg)
	}
	return strings.Join(out, " ")
}

var readOnlyGit = map[string]bool{
	"rev-parse": true,
	"diff":      true,
	"status":    true,
	"log":       true,
	"show":      true,
	"blame":     true,
	"grep":      true,
	"ls-files":  true,
}

func mutatingGit(args []string) bool {
	sub := gitSubcommand(args)
	if sub == "" {
		return false
	}
	if sub == "diff" && hasFlag(args, "output") {
		return true
	}
	return !readOnlyGit[sub]
}
