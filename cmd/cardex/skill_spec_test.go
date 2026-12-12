package main

import (
	"fmt"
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

// TestDispatchSkillBatchReceiptTriage locks the management read order:
// one receipt for this round's cards, no summary when nothing changed,
// no proactive inspection once notifications are verified, and no missed
// owner-only, failure, pending-question, or expired-review exception.
func TestDispatchSkillBatchReceiptTriage(t *testing.T) {
	root := moduleRoot(t)
	skill := string(readRepoFile(t, filepath.Join(root, "skills", "cardex-dispatch", "SKILL.md")))
	_, check, found := strings.Cut(skill, "- **Check:**")
	if !found {
		t.Fatal("skill has no Check bullet")
	}
	check, _, _ = strings.Cut(check, "\n- ")
	guideFull := string(readRepoFile(t, filepath.Join(root, "docs", "v2", "agent-guide.md")))
	guide, _, _ := strings.Cut(guideFull, "\n## ")
	for _, spec := range []struct {
		name    string
		text    string
		phrases []string
	}{
		{"skill", check, []string{
			"Proactive inspections stay at 0",
			"Do not add a scheduled inspection",
			"deduplicate by card ID inside that window only",
			"do not deduplicate it permanently across rounds",
			"If nothing changed, stop; do not read summary",
			"`cardex --json card show <ids...> --receipt`",
			"existing receipt",
			"does not grant approval",
			"one-line summary is not acceptance proof",
			"at most one receipt query",
			"goes from one to zero, a drop of at least 70%",
			"`cardex verify <id>`",
			"the miss count is 0",
			"owner-only",
			"is not investigated",
			"do not open summary",
			"status `failed`",
			"outcome other than `passed`",
			"other than `pass` or `unknown`",
			"empty review verdict counts as `unknown`",
			"`cardex card show <id> --summary`",
			"pending question",
			"`pending_question_id`",
			"status `needs_input`",
			"`cardex --json question show <id>`",
			"does not answer an owner decision",
			"expired review",
			"`review_head` `unknown`",
			"`review_state` `stale`",
		}},
		{"guide", guide, []string{
			"主动巡检次数为 0",
			"不要新增定时巡检",
			"按卡 ID 去重，且只在这个重叠窗口内去重",
			"不能跨轮次永久去重",
			"没有变化就停，不读取 summary",
			"`cardex --json card show <ids...> --receipt`",
			"现有 receipt",
			"不授予批准",
			"一行摘要当成验收证明",
			"最多一次 receipt 查询",
			"从每张一次降到零，下降至少 70%",
			"`cardex verify <id>`",
			"漏报数为 0",
			"owner-only",
			"不调查",
			"不另开 summary",
			"状态 `failed`",
			"不是 `passed`",
			"不是 `pass` 也不是 `unknown`",
			"空的复核结论视为 `unknown`",
			"`cardex card show <id> --summary`",
			"待决问题",
			"`pending_question_id`",
			"状态 `needs_input`",
			"`cardex --json question show <id>`",
			"不代替 使用者（owner） 拍板",
			"复核过期",
			"`review_head` 为 `unknown`",
			"`review_state` 为 `stale`",
		}},
	} {
		for _, phrase := range spec.phrases {
			if !strings.Contains(spec.text, phrase) {
				t.Errorf("%s batch-receipt instructions lack %q", spec.name, phrase)
			}
		}
	}
	for _, phrase := range []string{
		"At ~80k context",
		"No source reads (`cat/sed/rg`), Git (`diff/log`), or direct SQLite",
		"Routine receipt triage does not replace this read.",
		"Handing a decision to 使用者（owner）",
		"Do not investigate or answer it.",
	} {
		if !strings.Contains(skill, phrase) {
			t.Errorf("skill dropped preserved rule %q", phrase)
		}
	}
	if !strings.Contains(guideFull, "上下文约 8 万 token") {
		t.Error("guide dropped the 80k handoff")
	}

	normal := make([]receiptCard, 10)
	for i := range normal {
		normal[i] = receiptCard{
			ID: fmt.Sprintf("n%d", i), Status: "merged", Outcome: "passed",
			ReviewVerdict: "pass", ReviewHead: strings.Repeat("ab", 20),
		}
	}
	const baselineSummary = 10 // one summary read per normal card before this order
	got := triageReceipts(receiptRound{Actionable: true, Cards: normal})
	if got.Proactive != 0 || got.Receipt != 1 || got.Summary != 0 {
		t.Fatalf("10 normal cards: proactive %d receipt %d summary %d", got.Proactive, got.Receipt, got.Summary)
	}
	if drop := baselineSummary - got.Summary; drop*100 < baselineSummary*70 {
		t.Fatalf("normal-card summary drop %d/%d is under 70%%", drop, baselineSummary)
	}

	idle := triageReceipts(receiptRound{NotificationsVerified: true, Cards: normal})
	if idle.Proactive != 0 || idle.Receipt != 0 || idle.Summary != 0 {
		t.Fatalf("verified notifications still inspected: %+v", idle)
	}
	quiet := triageReceipts(receiptRound{Actionable: true})
	if quiet.Summary != 0 || quiet.Receipt != 0 {
		t.Fatalf("unchanged round read results: %+v", quiet)
	}

	exceptions := []receiptCard{
		{ID: "own", Status: "merged", Outcome: "passed", ReviewVerdict: "pass", ReviewHead: "head", OwnerOnly: true},
		{ID: "bad", Status: "failed", Outcome: "tests_failed", ReviewVerdict: "unknown", ReviewHead: "unknown"},
		{ID: "ask", Status: "needs_input", PendingID: "q1", ReviewVerdict: "unknown", ReviewHead: "unknown"},
		{ID: "stale", Status: "merged", Outcome: "passed", ReviewVerdict: "pass", ReviewHead: "unknown"},
	}
	mixed := triageReceipts(receiptRound{Actionable: true, Cards: append(append([]receiptCard{}, normal...), exceptions...)})
	if mixed.Receipt != 1 || mixed.Proactive != 0 {
		t.Fatalf("mixed round queries: %+v", mixed)
	}
	if mixed.Summary != 2 || mixed.Verify != 1 || mixed.Question != 1 || mixed.Relay != 1 {
		t.Fatalf("exception expands = %+v, want summary 2 verify 1 question 1 relay 1", mixed)
	}
	for _, id := range []string{"n0", "n9"} {
		if kinds := mixed.Surfaced[id]; len(kinds) != 0 {
			t.Fatalf("normal card %s expanded: %v", id, kinds)
		}
	}
	wantKinds := map[string][]string{
		"own":   {"owner-only"},
		"bad":   {"failure"},
		"ask":   {"pending"},
		"stale": {"expired"},
	}
	for id, want := range wantKinds {
		if got := mixed.Surfaced[id]; !sameStrings(got, want) {
			t.Fatalf("card %s surfaced %v, want %v", id, got, want)
		}
	}

	again := receiptCard{ID: "n0", Status: "merged", Outcome: "passed", ReviewVerdict: "pass", ReviewHead: "head"}
	first := triageReceipts(receiptRound{Actionable: true, Cards: []receiptCard{again}})
	second := triageReceipts(receiptRound{Actionable: true, Cards: []receiptCard{again}})
	if first.Receipt != 1 || second.Receipt != 1 {
		t.Fatalf("redispatch was dropped across rounds: %+v %+v", first, second)
	}
}

type receiptCard struct {
	ID, Status, Outcome, ReviewVerdict, ReviewHead, PendingID string
	OwnerOnly                                                 bool
}

type receiptRound struct {
	NotificationsVerified bool
	Actionable            bool
	Cards                 []receiptCard
}

type receiptTriage struct {
	Proactive, Receipt, Summary, Verify, Question, Relay int
	Surfaced                                             map[string][]string
}

func triageReceipts(in receiptRound) receiptTriage {
	if (in.NotificationsVerified && !in.Actionable) || len(in.Cards) == 0 {
		return receiptTriage{}
	}
	out := receiptTriage{Receipt: 1, Surfaced: map[string][]string{}}
	for _, card := range in.Cards {
		kinds := receiptExceptionKinds(card)
		if len(kinds) == 0 {
			continue
		}
		out.Surfaced[card.ID] = kinds
		if containsString(kinds, "owner-only") {
			out.Relay++
			continue
		}
		if containsString(kinds, "failure") || containsString(kinds, "expired") {
			out.Summary++
		}
		if containsString(kinds, "expired") {
			out.Verify++
		}
		if containsString(kinds, "pending") {
			out.Question++
		}
	}
	return out
}

func receiptExceptionKinds(card receiptCard) []string {
	var kinds []string
	if card.OwnerOnly {
		kinds = append(kinds, "owner-only")
	}
	verdict := card.ReviewVerdict
	if verdict == "" {
		verdict = "unknown"
	}
	if card.Status == "failed" || (card.Outcome != "" && card.Outcome != "passed") || (verdict != "unknown" && verdict != "pass") {
		kinds = append(kinds, "failure")
	}
	if card.PendingID != "" || card.Status == "needs_input" {
		kinds = append(kinds, "pending")
	}
	if verdict != "unknown" && card.ReviewHead == "unknown" {
		kinds = append(kinds, "expired")
	}
	return kinds
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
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
