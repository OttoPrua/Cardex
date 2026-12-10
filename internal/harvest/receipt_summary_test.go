package harvest

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestResultSummaryMainSection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       model.CardKind
		text, want string
	}{
		{"F20 backlog document title", model.KindBacklog, "# Backlog\n导语\n## backlog\n实际摘要", "实际摘要"},
		{"F21 conclusion subheading", model.KindDev, "导语\n## 结论\n### 交付\n实际摘要", "实际摘要"},
		{"F22 indented research heading", model.KindResearch, "导语\n## 事实\n  ### Q1\n实际摘要", "实际摘要"},
		{"F19 indented conclusion heading", model.KindDev, "导语\n## 结论\n\t### 交付\n实际摘要", "实际摘要"},
		{"main missing uses full text", model.KindReview, "# 标题\n\n导语\n## 结论\n另一段", "导语"},
		{"main empty uses full text", model.KindDev, "# 标题\n导语\n# 结论\n## 新卡\n[]", "导语"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resultSummaryText(tc.text, tc.kind); got != tc.want {
				t.Fatalf("summary %q, want %q", got, tc.want)
			}
		})
	}
}
