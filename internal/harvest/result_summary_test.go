package harvest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/roots"
)

func TestResultSummaryLineUnderSubheading(t *testing.T) {
	home := t.TempDir()
	attempt := model.Attempt{ID: "a"}
	dir := roots.AttemptDir(home, attempt.ID, attempt.PromptPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "result.md")
	for _, fixture := range []struct{ body, want string }{
		{"## 结论\n\n### 交付\n\n实际摘要\n## 新卡\n不属于摘要", "实际摘要"},
		{"## 结论\n### 交付\n## 新卡\n不属于结论，但可作全文摘要", "不属于结论，但可作全文摘要"},
		{"# 结论\n## 新卡\n[]", "[]"},
		{"# 结论\n## 交付\n##\t新卡\n[]", "[]"},
	} {
		if err := os.WriteFile(path, []byte(fixture.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := ResultSummaryLine(home, attempt, model.KindDev); got != fixture.want {
			t.Fatalf("summary=%q, want %q", got, fixture.want)
		}
	}
}
