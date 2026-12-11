package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDispatchSkillModeAndCardBody keeps the management skill able to choose
// auto or manual and to write a card without reading the rest of the docs.
// manual must stay "do not generate inventory, design, split, or replan cards",
// while cards already on the objective are still dispatched and merged.
func TestDispatchSkillModeAndCardBody(t *testing.T) {
	root := moduleRoot(t)
	skill := string(readRepoFile(t, filepath.Join(root, "skills", "cardex-dispatch", "SKILL.md")))

	mode := markdownSection(t, skill, "## Choosing a mode")
	for _, phrase := range []string{
		"| `--mode` |",
		"`auto`",
		"`manual`",
		"No inventory, design, split, or replan cards.",
		"`card add` cards are still dispatched and merged.",
		"`manual` does not stop dispatch or merge of cards already on the objective.",
		"`objective pause <id>`",
		"`objective resume <id>`",
		"That pause is not `manual`.",
	} {
		if !strings.Contains(mode, phrase) {
			t.Errorf("mode section lacks %q", phrase)
		}
	}

	card := markdownSection(t, skill, "## Writing a card")
	for _, phrase := range []string{
		"what not to touch",
		"`--claim`",
		"`--dep`",
		"`--acceptance`",
		"`--origin`",
		"batch import",
		"`card import`",
		"`--apply`",
	} {
		if !strings.Contains(card, phrase) {
			t.Errorf("card-body section lacks %q", phrase)
		}
	}

	guide := string(readRepoFile(t, filepath.Join(root, "docs", "v2", "agent-guide.md")))
	choice := markdownSection(t, guide, "## 三、怎么选目标模式")
	for _, phrase := range []string{
		"`card add` 放入的卡仍会派发和合并",
		"派发、收割、复核和合并队列照常运行",
		"`manual` 不阻止已有卡的派发和合并",
		"`objective pause <id>`",
		"这不是 `manual`",
	} {
		if !strings.Contains(choice, phrase) {
			t.Errorf("agent-guide mode section lacks %q", phrase)
		}
	}
	if strings.Contains(choice, "只跑你用") {
		t.Error(`agent-guide still says manual "只跑你用 card add 放进去的卡"`)
	}
}

func TestDispatchSkillChecksOnlyWhenNeeded(t *testing.T) {
	root := moduleRoot(t)
	skill := string(readRepoFile(t, filepath.Join(root, "skills", "cardex-dispatch", "SKILL.md")))
	_, check, found := strings.Cut(skill, "- **Check:**")
	if !found {
		t.Fatal("skill has no Check bullet")
	}
	check, _, _ = strings.Cut(check, "\n- ")
	guide := string(readRepoFile(t, filepath.Join(root, "docs", "v2", "agent-guide.md")))
	guide, _, _ = strings.Cut(guide, "\n## ")
	for _, spec := range []struct {
		name    string
		text    string
		phrases []string
	}{
		{"skill", check, []string{
			"notifications for this objective are verified to reach this thread, do not poll",
			"Without reliable notifications, only if waiting for a specific condition now",
			"`cardex wait <id> --until <status> --timeout 5m` once",
			"On timeout, stop; do not loop",
			"`cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`",
			"deduplicate by card ID",
			"If nothing changed, stop",
		}},
		{"guide", guide, []string{
			"通知能送达当前线程时，不做例行巡检",
			"没有可靠通知且眼下有明确等待事项时，只执行一次",
			"`cardex wait <id> --until <status> --timeout 5m`",
			"超时就停",
			"`cardex card list --objective <id> --fields id,status --changed-since <RFC3339-cutoff>`",
			"按卡 ID 去重",
			"没有变化就停",
		}},
	} {
		for _, phrase := range spec.phrases {
			if !strings.Contains(spec.text, phrase) {
				t.Errorf("%s check instructions lack %q", spec.name, phrase)
			}
		}
	}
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

func readRepoFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func markdownSection(t *testing.T, body, heading string) string {
	t.Helper()
	i := strings.Index(body, heading)
	if i < 0 {
		t.Fatalf("no %q section", heading)
	}
	rest := body[i+len(heading):]
	if j := strings.Index(rest, "\n## "); j >= 0 {
		rest = rest[:j]
	}
	return rest
}
