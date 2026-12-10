package harvest

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

// ResultSummaryLine reads one display line from the harvested conclusion.
func ResultSummaryLine(home string, attempt model.Attempt) string {
	if !safeAttemptID(attempt.ID) {
		return ""
	}
	path := filepath.Join(roots.AttemptDir(home, attempt.ID, attempt.PromptPath), "result.md")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, evidenceLimit+1))
	if err != nil || len(raw) > evidenceLimit {
		return ""
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(raw), "\uFEFF"), "\r\n", "\n")
	sections := splitSections(text)
	for i, s := range sections {
		if s.name != "结论" && s.name != "复核结论" {
			continue
		}
		line, _, _ := strings.Cut(strings.TrimSpace(s.body), "\n")
		for _, next := range sections[i+1:] {
			if line != "" {
				break
			}
			_, known := knownHeadings[next.name]
			if known || next.level <= s.level {
				break
			}
			line, _, _ = strings.Cut(strings.TrimSpace(next.body), "\n")
		}
		line = strings.TrimSpace(line)
		const limit = 240
		if len(line) > limit {
			end := limit
			for end > 0 && !utf8.RuneStart(line[end]) {
				end--
			}
			line = line[:end]
		}
		return strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return ' '
			}
			return r
		}, line)
	}
	return ""
}
