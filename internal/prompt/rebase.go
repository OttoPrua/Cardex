package prompt

import (
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	conflictFilesHeader      = "conflict_files:"
	conflictFilesPlaceholder = "{{conflict_files}}"
	maxConflictFiles         = 64
	maxConflictPathBytes     = 512
)

// ConflictFilesFromCard returns the exact conflict paths recorded on a rebase
// card. Legacy cards that only stored `file:` lines still yield those paths.
// A manual or empty card returns nil.
func ConflictFilesFromCard(card model.Card) []string {
	if files := parseConflictFiles(card.Body); len(files) > 0 {
		return files
	}
	return parseConflictFiles(card.ReworkNote)
}

func rebaseConflictFiles(in Input) []string {
	if files := boundConflictFiles(in.ConflictFiles); len(files) > 0 {
		return files
	}
	if files := ConflictFilesFromCard(in.Card); len(files) > 0 {
		return files
	}
	return parseConflictFiles(in.ReworkNote)
}

func renderRebasePreface(files []string) (string, error) {
	raw, err := prefaces.ReadFile("templates/rebase.md")
	if err != nil {
		return "", err
	}
	text := string(raw)
	section := rebaseConflictSection(files)
	if strings.Contains(text, conflictFilesPlaceholder) {
		text = strings.ReplaceAll(text, conflictFilesPlaceholder, section)
	} else if section != "" {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += section
	}
	text = strings.ReplaceAll(text, conflictFilesPlaceholder, "")
	if strings.Contains(text, "{{") || strings.Contains(text, "}}") {
		text = strings.ReplaceAll(text, "{{", "")
		text = strings.ReplaceAll(text, "}}", "")
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return text, nil
}

func rebaseConflictSection(files []string) string {
	files = boundConflictFiles(files)
	var b strings.Builder
	if len(files) == 0 {
		b.WriteString("冲突文件列表未记录。请在工作区查找仍冲突的文件并解决合并冲突。不要倾倒整份 diff。\n")
		return b.String()
	}
	b.WriteString("冲突文件（只处理这些路径，不要倾倒整份 diff）：\n")
	for _, name := range files {
		fmt.Fprintf(&b, "- %s\n", name)
	}
	return b.String()
}

func parseConflictFiles(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	var structured []string
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == conflictFilesHeader {
			inBlock = true
			continue
		}
		if !inBlock {
			continue
		}
		if trimmed == "" {
			if len(structured) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(trimmed, "(+") && strings.Contains(trimmed, "more conflict files omitted)") {
			break
		}
		if strings.HasPrefix(trimmed, "file:") {
			break
		}
		name := trimmed
		if strings.HasPrefix(name, "- ") {
			name = strings.TrimSpace(strings.TrimPrefix(name, "- "))
		}
		if name == "" {
			continue
		}
		structured = append(structured, name)
	}
	if files := boundConflictFiles(structured); len(files) > 0 {
		return files
	}
	var legacy []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "file:") {
			continue
		}
		name := strings.TrimSpace(strings.TrimPrefix(trimmed, "file:"))
		if name != "" {
			legacy = append(legacy, name)
		}
	}
	return boundConflictFiles(legacy)
}

func boundConflictFiles(names []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] || len(name) > maxConflictPathBytes {
			continue
		}
		if strings.ContainsAny(name, "\x00\n\r") {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) == maxConflictFiles {
			break
		}
	}
	return out
}
