package harvest

import (
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

// ReceiptSummaryLine reads the first content line of a result summary.
func ReceiptSummaryLine(home string, a model.Attempt) string {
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
	factsLevel := 0
	for _, s := range splitSections(text) {
		if known := isResultSection(s.name); known || s.level <= factsLevel {
			factsLevel = 0
		}
		switch s.name {
		case "事实":
			factsLevel = s.level
		case "结论", "复核结论", "backlog":
		default:
			if factsLevel == 0 {
				continue
			}
		}
		line, _, _ := strings.Cut(strings.TrimSpace(s.body), "\n")
		if line != "" {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

func isResultSection(name string) bool {
	_, ok := knownHeadings[name]
	return ok
}
