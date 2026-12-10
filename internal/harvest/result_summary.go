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
	headings := headingRE.FindAllStringSubmatchIndex(text, -1)
	for i, h := range headings {
		title := normHeading(text[h[4]:h[5]])
		if title != "结论" && title != "复核结论" {
			continue
		}
		end := len(text)
		for _, next := range headings[i+1:] {
			if next[3]-next[2] <= h[3]-h[2] {
				end = next[0]
				break
			}
		}
		line := ""
		for candidate := range strings.SplitSeq(text[h[1]:end], "\n") {
			candidate = strings.TrimSpace(candidate)
			if candidate != "" && !headingRE.MatchString(candidate) {
				line = candidate
				break
			}
		}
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
