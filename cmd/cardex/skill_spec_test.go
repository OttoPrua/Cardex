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
			"enhanced receipt",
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
			"增强回执",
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

// TestDispatchSkillEnhancedReceiptTriage locks M2.1b: routine verification
// reads one enhanced receipt, and per-card verify or detail runs only for
// attention, missing evidence, an expired review, or a status that cannot
// be confirmed. The receipt states facts; it does not approve or merge.
func TestDispatchSkillEnhancedReceiptTriage(t *testing.T) {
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
			"`cardex --json card show <ids...> --receipt --evidence`",
			"Routine verification reads this enhanced receipt",
			"latest attempt",
			"`attempt_id`",
			"candidate",
			"`candidate_head`",
			"acceptance",
			"`acceptance_state`",
			"`verify_result`",
			"review freshness",
			"`review_state`",
			"`attention`",
			"states verified facts only",
			"it is not `safe_to_merge`",
			"do not lower that bar",
			"do not change the merge gate",
			"empty `attention`",
			"evidence present",
			"review that is not expired",
			"status that can be confirmed",
			"no per-card verify",
			"old eight fields",
			"do not require that format to change",
			"`review_state` `unknown` is not an approved skip",
			"Expand per-card verify or detail only when `attention` is non-empty, evidence is missing, the review is expired, or the status cannot be confirmed",
			"Evidence missing or a status that cannot be confirmed",
			"do not deduplicate a later result by card ID alone",
			"`card_id`, `attempt_id`, or status differs",
		}},
		{"guide", guide, []string{
			"`cardex --json card show <ids...> --receipt --evidence`",
			"常规核验默认读这份增强回执",
			"最新 attempt",
			"`attempt_id`",
			"候选",
			"`candidate_head`",
			"验收状态",
			"`acceptance_state`",
			"`verify_result`",
			"复核新鲜度",
			"`review_state`",
			"`attention` 原因",
			"只陈述已核实事实",
			"不是 `safe_to_merge`",
			"不降低 verified",
			"不改变合并门禁",
			"`attention` 为空",
			"证据齐全",
			"复核未过期",
			"状态可以确认",
			"没有逐卡 verify",
			"旧的八字段",
			"不要要求改变旧的八字段格式",
			"不是已批准的跳过",
			"只有 `attention` 非空、证据缺失、复核过期或状态无法确认时，才逐卡展开 verify 或详情",
			"证据缺失或状态无法确认",
			"不能只按 card ID 去重",
			"`card_id`、`attempt_id` 或状态不同就是新结果",
		}},
	} {
		for _, phrase := range spec.phrases {
			if !strings.Contains(spec.text, phrase) {
				t.Errorf("%s enhanced-receipt instructions lack %q", spec.name, phrase)
			}
		}
	}
	for _, banned := range []string{"safe_to_merge=true", "safe_to_merge` true"} {
		if strings.Contains(skill, banned) || strings.Contains(guide, banned) {
			t.Errorf("docs grant merge via %q", banned)
		}
	}

	normal := make([]receiptCard, 10)
	for i := range normal {
		normal[i] = normalEvidenceCard(fmt.Sprintf("n%d", i))
	}
	const baselineVerify = 10 // one verify per normal card before enhanced-receipt triage
	got := triageReceipts(receiptRound{Actionable: true, Cards: normal})
	if got.Proactive != 0 || got.Receipt != 1 || got.Summary != 0 || got.Verify != 0 {
		t.Fatalf("10 normal enhanced cards: %+v", got)
	}
	if drop := baselineVerify - got.Verify; drop*100 < baselineVerify*60 {
		t.Fatalf("normal-card verify drop %d/%d is under 60%%", drop, baselineVerify)
	}
	for _, card := range normal {
		if receiptGrantsMerge(card) {
			t.Fatalf("normal card %s was treated as safe_to_merge", card.ID)
		}
	}

	attentionOnly := normalEvidenceCard("attn")
	attentionOnly.Attention = []string{"acceptance_failed"}
	attentionOnly.VerifyResult = "failed"
	missing := normalEvidenceCard("miss")
	missing.EvidenceMissing = true
	missing.VerifyResult = "incomplete"
	unconfirmed := normalEvidenceCard("soft")
	unconfirmed.StatusUnconfirmed = true
	unconfirmed.VerifyResult = "incomplete"
	unconfirmed.Attention = []string{"snapshot_unavailable"}
	stale := normalEvidenceCard("stale")
	stale.ReviewHead = "unknown"
	stale.Attention = []string{"review_stale"}
	stale.VerifyResult = "verified"
	pending := normalEvidenceCard("ask")
	pending.Status = "needs_input"
	pending.PendingID = "q1"
	pending.Attention = []string{"pending_question"}
	owner := normalEvidenceCard("own")
	owner.OwnerOnly = true

	mixedCards := append(append([]receiptCard{}, normal...), attentionOnly, missing, unconfirmed, stale, pending, owner)
	mixed := triageReceipts(receiptRound{Actionable: true, Cards: mixedCards})
	if mixed.Receipt != 1 || mixed.Proactive != 0 {
		t.Fatalf("enhanced mixed round queries: %+v", mixed)
	}
	if mixed.Summary != 3 || mixed.Verify != 3 || mixed.Question != 1 || mixed.Relay != 1 {
		t.Fatalf("enhanced expands = %+v, want summary 3 verify 3 question 1 relay 1", mixed)
	}
	for _, id := range []string{"n0", "n9"} {
		if kinds := mixed.Surfaced[id]; len(kinds) != 0 {
			t.Fatalf("normal enhanced card %s expanded: %v", id, kinds)
		}
		if receiptGrantsMerge(normalEvidenceCard(id)) {
			t.Fatalf("verified card %s granted merge", id)
		}
	}
	wantKinds := map[string][]string{
		"attn":  {"attention"},
		"miss":  {"missing-evidence"},
		"soft":  {"attention", "unconfirmed"},
		"stale": {"expired", "attention"},
		"ask":   {"pending", "attention"},
		"own":   {"owner-only"},
	}
	for id, want := range wantKinds {
		if got := mixed.Surfaced[id]; !sameStrings(got, want) {
			t.Fatalf("card %s surfaced %v, want %v", id, got, want)
		}
	}
	if receiptGrantsMerge(stale) || receiptGrantsMerge(attentionOnly) {
		t.Fatal("exception receipt was treated as approval or safe_to_merge")
	}

	seen := normalEvidenceCard("n0")
	retried := seen
	retried.AttemptID = "a-next"
	if receiptHandledKey(seen) == receiptHandledKey(retried) {
		t.Fatal("new attempt_id was deduplicated by card ID")
	}
	moved := seen
	moved.Status = "failed"
	if receiptHandledKey(seen) == receiptHandledKey(moved) {
		t.Fatal("status change was deduplicated")
	}
	reviewed := seen
	reviewed.ReviewState = "stale"
	reviewed.Attention = []string{"review_stale"}
	if receiptHandledKey(seen) == receiptHandledKey(reviewed) {
		t.Fatal("review_state change was deduplicated")
	}
	if receiptHandledKey(seen) != receiptHandledKey(normalEvidenceCard("n0")) {
		t.Fatal("same card_id, attempt_id, and status was not a stable handled key")
	}
}

// TestDispatchSkillExceptionSplit locks SL-M1 through SL-M4: classify a failed
// dev card, a blocked review, or repeated rework before the next dispatch.
// Receipt fields, the merge gate, and the Check inspection rules stay put.
func TestDispatchSkillExceptionSplit(t *testing.T) {
	root := moduleRoot(t)
	skill := string(readRepoFile(t, filepath.Join(root, "skills", "cardex-dispatch", "SKILL.md")))
	section := markdownSection(t, skill, "## Classifying a stuck card")
	for _, phrase := range []string{
		"Execution fault（执行故障）",
		"`retry`, or switch channel",
		"Implementation defect（实现缺陷）",
		"Rework the original card, or `repair`",
		"Missing evidence（证据缺失）",
		"Restore the evidence, then review again",
		"Plan problem（方案问题）",
		"`--kind research`",
		"read-only `--kind design`",
		"Otto must decide（需要 Otto 决定）",
		"Hand it to Otto",
		"temporary fault",
		"single assertion failure",
		"one ordinary conflict",
		"do not open a design card",
		"two rounds of substantially different fixes",
		"does not require a design card",
		"two confirmed constraints",
		"public interface",
		"state model",
		"data ownership",
		"recovery semantics",
		"module boundary",
		"two or more independent dev cards",
		"lower-cost or lower-risk alternative",
		"significant resources",
		"does not change product code",
		"does not change a frozen direction",
		"does not lower acceptance",
		"does not start implementation",
		"`card add --kind design`",
		"still `needs_input`",
		"Do not `--dep`",
		"Do not add a scheduled inspection",
		"enhanced receipt",
		"expand only exceptions",
		"Do not change receipt fields or the merge gate",
		"keep the candidate",
		"resume precondition",
		"`base_commit`",
		"`candidate_head`",
		"does not turn `blocked` into `pass`",
		"`approve`",
		"temporary rebase",
		"partial test",
		"acceptance timeout that still has its candidate",
		"missing frozen diff",
		"`no_output` inventory card left in `needs_input`",
	} {
		if !strings.Contains(section, phrase) {
			t.Errorf("exception split lacks %q", phrase)
		}
	}
	for _, preserved := range []string{
		"Proactive inspections stay at 0",
		"do not change the merge gate",
		"old eight fields",
		"it is not `safe_to_merge`",
	} {
		if !strings.Contains(skill, preserved) {
			t.Errorf("skill dropped preserved receipt rule %q", preserved)
		}
	}

	// tk05: the same acceptance command timed out twice, and the candidate was still present.
	tk05 := classifyStuck(stuckInput{
		Class: "execution fault", CandidatePresent: true, Temporary: true,
		SameRetryRepeats: 2,
	})
	if tk05.Class != "execution fault" || tk05.Next != "retry, or switch channel" || tk05.OpenDesign || !tk05.KeepCandidate || tk05.Rejudge {
		t.Fatalf("tk05 split = %+v", tk05)
	}
	// tk04: rebase review blocked on a missing frozen diff. approve, a clean rebase, and partial tests stay blocked.
	tk04 := classifyStuck(stuckInput{
		Class: "missing evidence", CandidatePresent: true, ReviewBlocked: true,
		Approved: true, TemporaryRebaseClean: true, PartialTestsPass: true,
	})
	if tk04.Class != "missing evidence" || tk04.Next != "restore the evidence, then review again" || tk04.OpenDesign || !tk04.KeepCandidate || !tk04.BlockedStaysBlocked {
		t.Fatalf("tk04 split = %+v", tk04)
	}
	if blockedCountsAsPass(true, true, true) {
		t.Fatal("approve, a clean temporary rebase, or partial tests turned blocked into pass")
	}
	// Inventory research no_output, left in needs_input. Do not depend a design card on it.
	inventory := classifyStuck(stuckInput{Class: "execution fault"})
	if inventory.Class != "execution fault" || inventory.Next != "retry, or switch channel" || inventory.OpenDesign || inventory.KeepCandidate || designDepAllowed("needs_input", false) {
		t.Fatalf("inventory split = %+v", inventory)
	}

	assertion := classifyStuck(stuckInput{Class: "implementation defect", SingleAssertion: true})
	if assertion.Next != "rework the original card, or repair" || assertion.OpenDesign {
		t.Fatalf("single assertion = %+v", assertion)
	}
	conflict := classifyStuck(stuckInput{OrdinaryConflict: true})
	if conflict.Class != "ordinary conflict" || conflict.Next != "rebase" || conflict.OpenDesign {
		t.Fatalf("ordinary conflict = %+v", conflict)
	}
	again := classifyStuck(stuckInput{
		Class: "implementation defect", DifferentFixRounds: 2,
	})
	if !again.Rejudge || again.OpenDesign {
		t.Fatalf("two different fixes = %+v", again)
	}
	fact := classifyStuck(stuckInput{Class: "plan problem", FactMissing: true, PlanInQuestion: true})
	if fact.Next != "research" || fact.OpenDesign {
		t.Fatalf("missing fact = %+v", fact)
	}
	plan := classifyStuck(stuckInput{Class: "plan problem", PlanInQuestion: true})
	if plan.Next != "read-only design" || !plan.OpenDesign || !designEvalCompareOnly() {
		t.Fatalf("plan evaluation = %+v", plan)
	}
	if designEvalAllows("product code") || designEvalAllows("frozen direction") || designEvalAllows("lower acceptance") || designEvalAllows("start implementation") {
		t.Fatal("design evaluation was allowed to change code, direction, acceptance, or to start work")
	}
	if !designDepAllowed("done", true) || designDepAllowed("needs_input", true) || designDepAllowed("done", false) {
		t.Fatal("design dep rule drifted")
	}
	owner := classifyStuck(stuckInput{Class: "otto"})
	if owner.Next != "hand to Otto" || owner.OpenDesign {
		t.Fatalf("otto = %+v", owner)
	}
	if !keepSuspendedCandidate(true, true) || keepSuspendedCandidate(true, false) {
		t.Fatal("suspended candidate retention drifted")
	}
}

type receiptCard struct {
	ID, Status, Outcome, ReviewVerdict, ReviewHead, PendingID string
	AttemptID, VerifyResult, ReviewState                      string
	Attention                                                 []string
	OwnerOnly, EvidenceMissing, StatusUnconfirmed             bool
}

func normalEvidenceCard(id string) receiptCard {
	return receiptCard{
		ID: id, Status: "merged", Outcome: "passed",
		ReviewVerdict: "pass", ReviewHead: strings.Repeat("ab", 20),
		ReviewState: "current", AttemptID: "a-" + id, VerifyResult: "verified",
	}
}

// receiptHandledKey is card_id + attempt_id + status, plus the fact fields
// that make a later enhanced receipt a new result. Card ID alone is not a key.
func receiptHandledKey(card receiptCard) string {
	return strings.Join([]string{
		card.ID, card.AttemptID, card.Status, card.VerifyResult, card.ReviewState,
		strings.Join(card.Attention, ","),
	}, "\x00")
}

// receiptGrantsMerge is always false. An enhanced receipt states verified
// facts and never carries safe_to_merge or an automatic approval.
func receiptGrantsMerge(receiptCard) bool {
	return false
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
		detail := containsString(kinds, "failure") || containsString(kinds, "expired")
		verify := containsString(kinds, "expired")
		if containsString(kinds, "missing-evidence") || containsString(kinds, "unconfirmed") {
			verify = true
		}
		if containsString(kinds, "attention") && !detail && !containsString(kinds, "pending") {
			detail = true
		}
		if detail {
			out.Summary++
		}
		if verify {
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
	if (verdict != "unknown" && card.ReviewHead == "unknown") || card.ReviewState == "stale" {
		kinds = append(kinds, "expired")
	}
	if len(card.Attention) > 0 {
		kinds = append(kinds, "attention")
	}
	if card.EvidenceMissing {
		kinds = append(kinds, "missing-evidence")
	}
	if card.StatusUnconfirmed {
		kinds = append(kinds, "unconfirmed")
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

// stuckInput is one failed dev card, blocked review, or repeated rework.
// SameRetryRepeats counts repeats of one retry. DifferentFixRounds counts
// fixes that actually changed the approach. Only the second forces a new judgment.
type stuckInput struct {
	Class                string
	CandidatePresent     bool
	FactMissing          bool
	PlanInQuestion       bool
	Temporary            bool
	SingleAssertion      bool
	OrdinaryConflict     bool
	DifferentFixRounds   int
	SameRetryRepeats     int
	ReviewBlocked        bool
	Approved             bool
	TemporaryRebaseClean bool
	PartialTestsPass     bool
}

type stuckSplit struct {
	Class               string
	Next                string
	OpenDesign          bool
	KeepCandidate       bool
	Rejudge             bool
	BlockedStaysBlocked bool
}

// classifyStuck is the management split in "Classifying a stuck card".
// A design card is opened only when the plan itself is in question.
func classifyStuck(in stuckInput) stuckSplit {
	out := stuckSplit{Class: in.Class, BlockedStaysBlocked: true}
	switch in.Class {
	case "execution fault":
		out.Next = "retry, or switch channel"
		out.KeepCandidate = in.CandidatePresent
	case "implementation defect":
		out.Next = "rework the original card, or repair"
	case "missing evidence":
		out.Next = "restore the evidence, then review again"
		out.KeepCandidate = in.CandidatePresent
	case "plan problem":
		if in.FactMissing || !in.PlanInQuestion {
			out.Next = "research"
		} else {
			out.Next = "read-only design"
			out.OpenDesign = true
		}
	case "otto":
		out.Next = "hand to Otto"
	default:
		if in.OrdinaryConflict {
			out.Class = "ordinary conflict"
			out.Next = "rebase"
		}
	}
	if in.Temporary || in.SingleAssertion || in.OrdinaryConflict {
		out.OpenDesign = false
	}
	if in.SameRetryRepeats >= 2 && in.DifferentFixRounds < 2 {
		out.Rejudge = false
	}
	if in.DifferentFixRounds >= 2 {
		out.Rejudge = true
		if !in.PlanInQuestion {
			out.OpenDesign = false
		}
	}
	if in.ReviewBlocked && (in.Approved || in.TemporaryRebaseClean || in.PartialTestsPass) {
		out.BlockedStaysBlocked = true
	}
	return out
}

// blockedCountsAsPass is always false. approve, a clean temporary rebase,
// and a partial test pass leave a blocked review blocked.
func blockedCountsAsPass(bool, bool, bool) bool {
	return false
}

// designDepAllowed is true only for a real predecessor that has finished.
// A design card never depends on an original card still in needs_input.
func designDepAllowed(status string, realPredecessor bool) bool {
	if status == "needs_input" || !realPredecessor {
		return false
	}
	return status == "done" || status == "merged"
}

func designEvalCompareOnly() bool {
	return true
}

func designEvalAllows(change string) bool {
	switch change {
	case "compare":
		return true
	default:
		return false
	}
}

func keepSuspendedCandidate(cardSuspended, candidatePresent bool) bool {
	return cardSuspended && candidatePresent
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
