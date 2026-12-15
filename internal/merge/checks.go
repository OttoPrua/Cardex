package merge

import "strings"

// effectiveMergeChecks is the command list a merge worktree runs.
// Acceptance commands stay in their original order. A non-empty project test
// is appended after them.
//
// dedup is off unless the home config sets deduplicate_appended_test. While
// it is off, the list matches the historical merge checks, including an
// appended project test that repeats the last acceptance command.
//
// While it is on, that appended command is omitted only when all of these
// hold: it equals the last non-empty acceptance command after trimming the
// ends, and it is one simple side-effect-free go test. Commands the author
// wrote stay, including deliberate duplicates. Different flags, shell
// compounds, environment prefixes, redirects, and an explicit -count are not
// the same command and are kept.
func effectiveMergeChecks(acceptance []string, projectTest string, dedup bool) []string {
	var out []string
	for _, command := range acceptance {
		command = strings.TrimSpace(command)
		if command == "" {
			continue
		}
		out = append(out, command)
	}
	project := strings.TrimSpace(projectTest)
	if project == "" {
		if len(out) == 0 {
			return nil
		}
		return out
	}
	if dedup && len(out) > 0 && out[len(out)-1] == project && simpleSideEffectFreeTest(project) {
		return out
	}
	return append(out, project)
}

// simpleSideEffectFreeTest reports whether command is a single `go test`
// invocation that can be skipped once it has already run in this merge.
// Anything with shell syntax, an environment assignment, a redirect, an
// explicit -count, or a flag that writes a file or launches another program
// is not simple.
func simpleSideEffectFreeTest(command string) bool {
	if hasShellMeta(command) {
		return false
	}
	fields, ok := commandFields(command)
	if !ok || len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
		return false
	}
	for _, field := range fields[2:] {
		if envAssignment(field) || repeatOrSideEffectFlag(field) {
			return false
		}
	}
	return true
}

func hasShellMeta(command string) bool {
	for _, r := range command {
		switch r {
		case '\n', '\r', '&', '|', ';', '<', '>', '`', '$', '\\', '!', '#',
			'(', ')', '*', '?', '[', ']', '{', '}', '~':
			return true
		}
	}
	return false
}

func commandFields(command string) ([]string, bool) {
	var fields []string
	var b strings.Builder
	var quote byte
	flush := func() {
		if b.Len() == 0 {
			return
		}
		fields = append(fields, b.String())
		b.Reset()
	}
	for i := 0; i < len(command); i++ {
		c := command[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case ' ', '\t':
			flush()
		default:
			b.WriteByte(c)
		}
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return fields, true
}

func envAssignment(field string) bool {
	name, _, ok := strings.Cut(field, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '_':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

func repeatOrSideEffectFlag(field string) bool {
	if !strings.HasPrefix(field, "-") {
		return false
	}
	name := strings.TrimLeft(field, "-")
	name, _, _ = strings.Cut(name, "=")
	switch name {
	case "count", "c", "o", "exec", "toolexec", "fuzz",
		"cpuprofile", "memprofile", "blockprofile", "mutexprofile",
		"trace", "coverprofile", "outputdir":
		return true
	default:
		return false
	}
}
