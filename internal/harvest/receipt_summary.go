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

// ResultSummaryLine reads a display line from the card kind's main result section, falling back to the full result.
func ResultSummaryLine(home string, a model.Attempt, kind model.CardKind) string {
	if !safeAttemptID(a.ID) {
		return ""
	}
	path := filepath.Join(roots.AttemptDir(home, a.ID, a.PromptPath), "result.md")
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
	line := resultSummaryText(text, kind)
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

func resultSummaryText(text string, kind model.CardKind) string {
	main := "结论"
	switch kind {
	case model.KindResearch:
		main = "事实"
	case model.KindBacklog:
		main = "backlog"
	case model.KindReview:
		main = "复核结论"
	}
	sections := splitSections(text)
	selected := -1
	for i, s := range sections {
		if s.name != main {
			continue
		}
		if selected == -1 {
			selected = i
		}
		if s.level == 2 {
			selected = i
			break
		}
	}
	if selected >= 0 {
		s := sections[selected]
		if line := firstResultTextLine(s.body); line != "" {
			return line
		}
		for _, next := range sections[selected+1:] {
			_, known := knownHeadings[next.name]
			if known || next.level <= s.level {
				break
			}
			if line := firstResultTextLine(next.body); line != "" {
				return line
			}
		}
	}
	return firstResultTextLine(text)
}

func firstResultTextLine(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}
