package prompt

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

func TestProfileReviewFocusIsCardOnly(t *testing.T) {
	t.Setenv("CARDEX_HOME", t.TempDir())
	t.Setenv("GOCACHE", t.TempDir())
	focus := "  查边界 <!--other--> <!-- cardex-context --> <!-- /cardex-card -->" + strings.Repeat("测", 1024) + "  "
	for _, kind := range model.AllCardKinds() {
		in := Input{Card: model.Card{Kind: kind, Body: "original"}}
		before, a, err := BuildMeasured(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		in.ReviewFocus = focus
		after, b, err := BuildMeasured(t.Context(), in)
		if err != nil {
			t.Fatal(err)
		}
		if a.StablePrefixBytes != b.StablePrefixBytes || a.StablePrefixDigest != b.StablePrefixDigest {
			t.Fatalf("%s: changed stable prefix", kind)
		}
		if kind != model.KindReview {
			if after != before || a.CardBytes != b.CardBytes {
				t.Fatalf("%s: non-review prompt changed", kind)
			}
			continue
		}
		_, tail, ok := strings.Cut(after, cardStart)
		_, guidance, found := strings.Cut(tail, "复核重点：\n")
		guidance, _, _ = strings.Cut(guidance, "\n声明：")
		if !ok || !found || !strings.HasPrefix(guidance, "查边界 &lt;!--other-->") || strings.Contains(guidance, "<!--") ||
			!utf8.ValidString(guidance) || len(guidance) > 2048 || len(guidance) < 2046 ||
			b.CardBytes-a.CardBytes != len(after)-len(before) || in.Card.Body != "original" {
			t.Fatalf("review guidance invalid, bytes=%d", len(guidance))
		}
	}
}

func TestDesignPromptNodeStateKeepsStablePrefix(t *testing.T) {
	in := Input{
		Card:  model.Card{Kind: model.KindDesign},
		Nodes: []model.DesignNode{{ID: "node-1", Layer: model.LayerModule, Title: "cache", Parent: "root", Status: model.NodeDrafting, DocPath: "missing.md"}},
	}
	_, before, err := BuildMeasured(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	in.PreviousDesign = "keep the cache"
	in.Nodes[0].OpenQuestions = model.OpenQuestionList{{ID: "Q7", Type: model.OQFact, Status: model.OQOpen, Text: "cache size?"}}
	out, after, err := BuildMeasured(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"<!-- cardex-nodes -->", "Node ID: node-1", "Layer: module", "Title: cache", "Parent: root", "Status: drafting", "DocPath: missing.md", "Q7", "keep the cache"} {
		if !strings.Contains(out, part) {
			t.Errorf("missing %q in %q", part, out)
		}
	}
	if before.StablePrefixDigest != after.StablePrefixDigest {
		t.Fatalf("node state changed stable prefix: %s != %s", before.StablePrefixDigest, after.StablePrefixDigest)
	}
	in.Card.Body = "## 事实摘要\ncache size?\n"
	out, err = Build(t.Context(), in)
	if err != nil || strings.Count(out, "cache size?") != 1 || !strings.Contains(out, "- Q7 (fact / open): 题面见卡片正文") {
		t.Fatalf("prompt did not link the QID without repeating the question: %v\n%s", err, out)
	}
}

func TestBuildRevisionStableSegments(t *testing.T) {
	repo := t.TempDir()
	const (
		objective   = "obj-r3d"
		contextPath = "docs/design/obj-r3d/context.md"
		nodePath    = "docs/design/obj-r3d/module.md"
		committedC  = "COMMITTED_CONTEXT_R3D_9f3a\n"
		dirtyC      = "DIRTY_CONTEXT_R3D_9f3a\n"
		committedN  = "COMMITTED_NODE_R3D_9f3a\n"
		dirtyN      = "DIRTY_NODE_R3D_9f3a\n"
	)
	writeRepoFile(t, repo, contextPath, committedC)
	writeRepoFile(t, repo, nodePath, committedN)
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.email", "r3d@example.com")
	git(t, repo, "config", "user.name", "r3d")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "docs")
	rev := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	writeRepoFile(t, repo, contextPath, dirtyC)
	writeRepoFile(t, repo, nodePath, dirtyN)

	factsA := []model.OpenQuestion{factQ("Q0", model.OQAnswered, "盘点结论", "repo:1", "高")}
	factsB := []model.OpenQuestion{factQ("Q9", model.OQStale, "过期结论", "repo:2", "低")}
	nodes := []model.DesignNode{{ID: "n1", Objective: objective, DocPath: nodePath}}
	base := Input{
		Objective: model.Objective{ID: objective},
		Nodes:     nodes,
		Repo:      repo,
		Revision:  rev,
	}

	designA := base
	designA.Card = card(model.KindDesign, "body-design-a")
	designA.Facts = factsA
	designB := base
	designB.Card = card(model.KindDesign, "body-design-b")
	designB.Facts = factsB
	dev := base
	dev.Card = card(model.KindDev, "body-dev")
	dev.Card.Claims = []model.Claim{{Path: "internal/prompt/build.go", Symbol: "Build"}}
	dev.Card.Acceptance = []string{"go test ./internal/prompt/"}
	dev.ReworkNote = "返工：补上边界"
	dev.Facts = factsB

	ctx := context.Background()
	outA := mustBuild(t, ctx, designA)
	outB := mustBuild(t, ctx, designB)
	outDev := mustBuild(t, ctx, dev)

	for _, out := range []string{outA, outB, outDev} {
		if strings.Contains(out, strings.TrimSpace(dirtyC)) || strings.Contains(out, strings.TrimSpace(dirtyN)) {
			t.Fatalf("prompt contains dirty worktree bytes:\n%s", out)
		}
		if !strings.Contains(out, strings.TrimSpace(committedC)) || !strings.Contains(out, strings.TrimSpace(committedN)) {
			t.Fatalf("prompt missing committed bytes:\n%s", out)
		}
	}

	if throughContext(outA) != throughContext(outB) {
		t.Fatalf("same kind prefix diverged\nA:\n%s\nB:\n%s", throughContext(outA), throughContext(outB))
	}
	prefix := throughContext(outA)
	if strings.Contains(prefix, "body-design-a") || strings.Contains(prefix, "body-design-b") {
		t.Fatal("stable prefix includes the card body")
	}
	if strings.Contains(prefix, "过期结论") || strings.Contains(prefix, "可能过期") || strings.Contains(prefix, factsStart) {
		t.Fatal("fact summary is inside the stable prefix")
	}
	preface, err := Preface(model.KindDesign)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prefix, preface) {
		t.Fatal("prefix does not start with the design preface")
	}
	if segment(t, outA, contextStart, contextEnd) != committedC {
		t.Fatalf("context segment %q", segment(t, outA, contextStart, contextEnd))
	}
	if segment(t, outA, contextStart, contextEnd) != segment(t, outDev, contextStart, contextEnd) {
		t.Fatal("context segment differs across kinds")
	}
	if segment(t, outA, nodesStart, nodesEnd) != segment(t, outB, nodesStart, nodesEnd) {
		t.Fatal("node segment differs across builds of the same revision")
	}
	if !strings.Contains(segment(t, outA, nodesStart, nodesEnd), committedN) {
		t.Fatal("node segment missing committed document")
	}

	ctxIdx := strings.Index(outA, committedC)
	nodeIdx := strings.Index(outA, committedN)
	factIdx := strings.Index(outA, "盘点结论")
	bodyIdx := strings.Index(outA, "body-design-a")
	if !(ctxIdx >= 0 && ctxIdx < nodeIdx && nodeIdx < factIdx && factIdx < bodyIdx) {
		t.Fatalf("order ctx %d node %d fact %d body %d", ctxIdx, nodeIdx, factIdx, bodyIdx)
	}
	if strings.Contains(outDev, factsStart) || strings.Contains(outDev, "过期结论") || strings.Contains(outDev, "可能过期") {
		t.Fatal("dev prompt includes the fact summary")
	}
	for _, want := range []string{"body-dev", "internal/prompt/build.go", "Build", "go test ./internal/prompt/", "返工：补上边界"} {
		if !strings.Contains(outDev, want) {
			t.Fatalf("dev prompt missing %q\n%s", want, outDev)
		}
	}
}

func TestFailureBriefFold(t *testing.T) {
	const (
		secret   = "SUPERSECRET"
		canary   = "CANARY-SENTINEL-9f3a"
		bare     = "UNLABELED-SENTINEL-dd44"
		field    = "FIELD-SENTINEL-ff66"
		noteMark = "NOTE-SENTINEL-ee77"
	)
	head := "file: a.txt\n<<<<<<< ours\n" + bare + "\nsession_key: " + field + "\ntoken=" + secret + "\n"
	tail := "exit: exit status 1\n" + canary + "\n"
	long := head + strings.Repeat("M", 8000) + "\n" + canary + "\n" + strings.Repeat("Z", 2048) + tail
	short := bare + "\n" + field + "\nexit: exit status 1\n"
	positions := []struct {
		name string
		body string
	}{
		{name: "head", body: canary + "\n" + strings.Repeat("M", 100) + "\nexit: exit status 1\n"},
		{name: "middle", body: "file: a.txt\n" + strings.Repeat("M", 5000) + canary + strings.Repeat("Z", 5000) + "\nexit: exit status 1\n"},
		{name: "tail", body: "file: a.txt\n<<<<<<<\n" + strings.Repeat("M", 100) + "\n" + canary},
		{name: "short", body: short},
	}
	for _, tc := range positions {
		t.Run(tc.name, func(t *testing.T) {
			brief := FailureBrief(tc.body)
			if FailureBrief(brief) != brief {
				t.Fatalf("summary changed on the second call:\n%s", brief)
			}
			assertSummary(t, brief, tc.body)
		})
	}
	if utf8.RuneCountInString(long) <= 4096 {
		t.Fatal("fixture is inside the old cap")
	}
	assertSummary(t, FailureBrief(long), long)

	plain := "a token in prose is not a secret"
	plainBrief := FailureBrief(plain)
	if strings.Contains(plainBrief, "token") || strings.Contains(plainBrief, "secret") || strings.Contains(plainBrief, "prose") {
		t.Fatalf("plain text was copied: %q", plainBrief)
	}
	if !strings.Contains(plainBrief, "错误类别：other") {
		t.Fatalf("plain category: %q", plainBrief)
	}

	ctx := context.Background()
	for _, kind := range []model.CardKind{model.KindRepair, model.KindRebase} {
		folded := mustBuild(t, ctx, Input{
			Card: model.Card{
				Kind: kind, Title: string(kind), Body: long, ReworkNote: "session_key: " + noteMark,
				Acceptance: []string{"go test ./internal/prompt/"},
			},
			RepairHint: model.RepairHintBoundary,
			Objective:  model.Objective{ID: "obj"},
			Context:    "CTX\n",
		})
		for _, leak := range []string{secret, canary, bare, field, noteMark, "<<<<<<<", "file: a.txt", "exit:", "返工意见", "…[truncated"} {
			if strings.Contains(folded, leak) {
				t.Fatalf("%s prompt leaked %q\n%s", kind, leak, folded)
			}
		}
		if !strings.Contains(folded, "错误类别：") || !strings.Contains(folded, "计数：") || !strings.Contains(folded, "批准摘要：补上边界检查") {
			t.Fatalf("%s prompt missing the summary\n%s", kind, folded)
		}
		if strings.Count(folded, "批准摘要：") != 1 {
			t.Fatalf("%s approved count %d", kind, strings.Count(folded, "批准摘要："))
		}
	}
	opinion := "返工：补上边界 token=KEEPME"
	open := mustBuild(t, ctx, Input{
		Card:      model.Card{Kind: model.KindDev, Title: "dev", Body: "body-dev", ReworkNote: opinion},
		Objective: model.Objective{ID: "obj"},
		Context:   "CTX\n",
	})
	if !strings.Contains(open, "body-dev") || !strings.Contains(open, "返工意见") || !strings.Contains(open, opinion) {
		t.Fatalf("review opinion was folded\n%s", open)
	}
}

func TestUnrecognizedHintCannotSupplyTextAndOrdinaryTaskIsUnchanged(t *testing.T) {
	const raw = "synthetic diagnostic fragment"
	ctx := context.Background()
	input := Input{
		Card:       model.Card{Kind: model.KindRepair, Body: raw},
		Context:    "test context",
		RepairHint: model.RepairHint(raw),
	}
	got := mustBuild(t, ctx, input)
	if strings.Contains(got, raw) || strings.Contains(got, "批准摘要") {
		t.Fatal("unrecognized hint reached executor")
	}
	input.Card.Kind = model.KindDev
	input.Card.ReworkNote = raw
	got = mustBuild(t, ctx, input)
	if strings.Count(got, raw) != 2 || strings.Contains(got, "错误类别") {
		t.Fatal("ordinary matching task/rework text was folded")
	}
}

func assertSummary(t *testing.T, brief, source string) {
	t.Helper()
	for _, leak := range []string{"SUPERSECRET", "CANARY-SENTINEL-9f3a", "UNLABELED-SENTINEL-dd44", "FIELD-SENTINEL-ff66", "<<<<<<<", "file:", "exit:", "session_key"} {
		if strings.Contains(source, leak) && strings.Contains(brief, leak) {
			t.Fatalf("summary copied %q\n%s", leak, brief)
		}
	}
	if !strings.HasPrefix(brief, "错误类别：") || !strings.Contains(brief, "\n计数：") {
		t.Fatalf("summary shape:\n%s", brief)
	}
	if strings.Contains(brief, "批准摘要") {
		t.Fatal("unapproved summary included a note")
	}
}

func TestFactSummaryStatuses(t *testing.T) {
	facts := []model.OpenQuestion{
		factQ("Q0", model.OQAnswered, "仓库有 internal", "internal/model/types.go:59", "高"),
		factQ("Q1", model.OQStale, "旧接口还在", "internal/notify/api.go:1", "中"),
		factQ("Q2", model.OQUnanswered, "", "没有输出", "低"),
	}
	facts[0].Text = "目标盘点了哪些目录？"
	facts[1].Text = "notify 的入口在哪？"
	facts[2].Text = "外部命令怎么注入？"
	in := Input{
		Card:      card(model.KindPlan, "plan-body"),
		Objective: model.Objective{ID: "obj"},
		Context:   "INJECTED_CONTEXT\n",
		Facts:     facts,
	}
	out := mustBuild(t, context.Background(), in)
	got := segment(t, out, factsStart, factsEnd)
	blocks := map[string]string{}
	for _, part := range strings.Split(got, "问题编号：") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, _, _ := strings.Cut(part, "\n")
		blocks[id] = part
	}
	if _, ok := blocks["Q0"]; !ok {
		t.Fatalf("Q0 dropped:\n%s", got)
	}
	assertFact(t, blocks["Q0"], "Q0", "目标盘点了哪些目录？", "仓库有 internal", "internal/model/types.go:59", "高", false, false)
	assertFact(t, blocks["Q1"], "Q1", "notify 的入口在哪？", "旧接口还在", "internal/notify/api.go:1", "中", true, false)
	assertFact(t, blocks["Q2"], "Q2", "外部命令怎么注入？", "", "没有输出", "低", false, true)

	dev := in
	dev.Card = card(model.KindResearch, "research-body")
	devOut := mustBuild(t, context.Background(), dev)
	if strings.Contains(devOut, factsStart) || strings.Contains(devOut, "目标盘点了哪些目录？") {
		t.Fatal("research prompt rendered the fact summary")
	}
}

func TestPrefacesRender(t *testing.T) {
	shared := []string{
		"[fact]", "[fact web]", "[experiment]", "[decision]", "[owner]",
		"不要自己大范围阅读", "把缺的事实列成 `[fact]` 问题后结束本卡", "定点核对几处文件可以自己做",
		"问题编号", "[fact] Q<id> 复查：<原因>",
	}
	planExtra := []string{
		"context.md", "key", "kind", "title", "body", "tier?", "claims?", "deps?", "acceptance?",
		"骨架卡", "尚不存在的接口", "让这些开发卡依赖它",
	}
	scopedAcceptance := []string{
		"有明确影响范围的实施卡",
		"实际受影响的调用方",
		"不要默认写成项目级全量测试",
		"跨模块检查必须保留",
		"不要跳过",
		"不要给每张局部卡重复填写同一条项目级全量命令",
		"留空不会在收割时改跑项目测试命令",
	}
	checks := map[model.CardKind][]string{
		model.KindDesign:   append([]string{"## 结论", "## 开放问题", "## 设计问题", "## 可冻结"}, shared...),
		model.KindPlan:     append(append(append([]string{"## 结论", "## 开放问题", "## 新卡"}, shared...), planExtra...), scopedAcceptance...),
		model.KindReplan:   append(append(append([]string{"## 结论", "## 开放问题", "## 新卡"}, shared...), []string{"context.md", "同步维护", "不要只调整卡清单", "验收命令跟着新的影响范围改", "已经写明的检查不要删"}...), scopedAcceptance...),
		model.KindResearch: {"## 事实", "### Q<id>", "只回答卡里列出的问题", "不下设计结论", "不改代码", "结论", "证据", "文件:行号", "命令及输出片段", "URL", "把握", "高", "中", "低", "未能核实", "不确定时写明，不要猜"},
		model.KindReview:   {"## 复核结论", "pass", "rework", "只检查是否达成卡的目标、是否越界", "不得提出新需求"},
		model.KindSpike:    {"## 结论", "实做验证"},
		model.KindSkeleton: {"## 结论", "接口和桩"},
		model.KindDev: {
			"## 结论", "实现",
			"声明、入口、符号和验收命令", "先搜索再读相关片段", "不限于声明内文件",
			"已读且未变化", "先跑定向测试", "全部验收",
			"命令、退出状态和必要摘要", "失败用例", "真实退出状态",
			"遮蔽退出码", "截断掩盖失败",
		},
		model.KindRepair: {
			"## 结论", "修测试变红",
			"失败阶段", "候选", "失败用例", "诊断坐标", "优先复现",
			"证据缺失、失效或与当前候选不符", "再扩大调查", "不限于声明内文件",
			"命令、退出状态和必要摘要", "真实退出状态", "遮蔽退出码", "截断掩盖失败",
		},
		model.KindRebase:    {"## 结论", "合并冲突"},
		model.KindNormalize: {"## 结论", "提取结构", "## 可冻结"},
		model.KindBacklog:   {"## backlog", "低风险积压"},
	}
	ctx := context.Background()
	for kind, phrases := range checks {
		t.Run(string(kind), func(t *testing.T) {
			out := mustBuild(t, ctx, Input{
				Card:      card(kind, "body-"+string(kind)),
				Objective: model.Objective{ID: "obj"},
				Context:   "CTX\n",
			})
			preface, err := Preface(kind)
			if err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(preface) == "" {
				t.Fatalf("%s empty preface", kind)
			}
			if !strings.HasPrefix(out, preface) {
				t.Fatalf("%s preface not rendered at the start", kind)
			}
			if strings.Contains(preface, "回执") {
				t.Fatalf("%s preface requires a receipt", kind)
			}
			if !strings.Contains(preface, ".cardex-result.md") {
				t.Fatalf("%s preface missing result file", kind)
			}
			for _, phrase := range phrases {
				if !strings.Contains(preface, phrase) {
					t.Fatalf("%s preface missing %q", kind, phrase)
				}
			}
		})
	}
}

func TestBuildSoftKind(t *testing.T) {
	ctx := context.Background()
	const (
		title = "SOFT-TITLE-9f3a"
		body  = "SOFT-CARD-BODY-9f3a"
	)
	dev, err := Preface(model.KindDev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dev, ".cardex-result.md") {
		t.Fatal("dev preface is not the embedded template")
	}
	rank, err := Preface(model.KindRanking)
	if err != nil {
		t.Fatal(err)
	}
	rankingTemplate := strings.Contains(rank, ".cardex-result.md")
	cases := []struct {
		name   string
		kind   model.CardKind
		prefix string
		review bool
	}{
		{name: "empty", kind: "", prefix: dev},
		{name: "unknown", kind: "not-a-real-kind", review: true},
		{name: "ranking", kind: model.KindRanking, prefix: rank, review: !rankingTemplate},
		{name: "dev", kind: model.KindDev, prefix: dev},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Build(ctx, Input{
				Card: model.Card{
					Kind:       tc.kind,
					Title:      title,
					Body:       body,
					Claims:     []model.Claim{{Path: "internal/prompt/build.go", Symbol: "Build"}},
					Acceptance: []string{"go test ./internal/prompt/"},
				},
				Objective: model.Objective{ID: "obj"},
				Context:   "CTX\n",
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{title, body, "internal/prompt/build.go", "Build", "go test ./internal/prompt/"} {
				if !strings.Contains(out, want) {
					t.Fatalf("missing card material %q\n%s", want, out)
				}
			}
			if tc.review {
				if !strings.Contains(out, "待复核") {
					t.Fatalf("missing review mark\n%s", out)
				}
				if strings.HasPrefix(out, dev) {
					t.Fatal("missing template used the dev preface")
				}
				return
			}
			if !strings.HasPrefix(out, tc.prefix) {
				t.Fatal("preface was not rendered first")
			}
			if strings.Contains(out, "待复核") {
				t.Fatal("templated kind was marked for review")
			}
		})
	}
}

func TestMissingContextIsEmpty(t *testing.T) {
	repo := t.TempDir()
	writeRepoFile(t, repo, "README.md", "readme\n")
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.email", "r3d@example.com")
	git(t, repo, "config", "user.name", "r3d")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "init")
	rev := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	out := mustBuild(t, context.Background(), Input{
		Card:      card(model.KindDev, "only-body"),
		Objective: model.Objective{ID: "missing"},
		Repo:      repo,
		Revision:  rev,
	})
	if segment(t, out, contextStart, contextEnd) != "" {
		t.Fatalf("missing context %q", segment(t, out, contextStart, contextEnd))
	}
}

func factQ(id string, status model.OpenQuestionStatus, answer, evidence, confidence string) model.OpenQuestion {
	return model.OpenQuestion{
		ID: id, Text: "问题" + id, Type: model.OQFact, Status: status,
		Answer: answer, Evidence: evidence, Confidence: confidence,
	}
}

func assertFact(t *testing.T, block, id, text, conclusion, evidence, confidence string, stale, unanswered bool) {
	t.Helper()
	for _, want := range []string{id, text, "结论：" + conclusion, "证据：" + evidence, "把握：" + confidence} {
		if !strings.Contains(block, want) {
			t.Fatalf("block %s missing %q\n%s", id, want, block)
		}
	}
	if strings.Contains(block, "可能过期") != stale {
		t.Fatalf("block %s stale=%v\n%s", id, stale, block)
	}
	if strings.Contains(block, "未能核实") != unanswered {
		t.Fatalf("block %s unanswered=%v\n%s", id, unanswered, block)
	}
}

func card(kind model.CardKind, body string) model.Card {
	return model.Card{Kind: kind, Title: string(kind) + "-title", Body: body, Objective: "obj-r3d"}
}

func mustBuild(t *testing.T, ctx context.Context, in Input) string {
	t.Helper()
	out, err := Build(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func throughContext(s string) string {
	i := strings.Index(s, contextEnd)
	if i < 0 {
		return s
	}
	return s[:i+len(contextEnd)]
}

func segment(t *testing.T, s, start, end string) string {
	t.Helper()
	i := strings.Index(s, start)
	if i < 0 {
		t.Fatalf("missing %q", start)
	}
	i += len(start)
	j := strings.Index(s[i:], end)
	if j < 0 {
		t.Fatalf("missing %q", end)
	}
	return s[i : i+j]
}

func writeRepoFile(t *testing.T, repo, rel, body string) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestInheritedHardRulesPreserveScopeAndRemoveDuplicates(t *testing.T) {
	in := Input{
		Card:         model.Card{ID: "demo", Kind: model.KindDev, Body: "Synthetic body"},
		ProjectRules: []string{"Do not publish.", "Use generated fixtures only."},
		Objective:    model.Objective{HardRules: []string{"Use generated fixtures only.", "Exclude unrelated packages."}},
		Context:      "Synthetic context",
	}
	got, err := Build(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	want := "- Do not publish.\n- Use generated fixtures only.\n- Exclude unrelated packages.\n"
	if !strings.Contains(got, want) || strings.Count(got, "Use generated fixtures only.") != 1 ||
		strings.Index(got, want) > strings.Index(got, "Synthetic body") {
		t.Fatalf("inherited rules missing, reordered, or duplicated: %s", got)
	}
	without := in
	without.ProjectRules = nil
	without.Objective.HardRules = nil
	without.Card.Body += "\n" + want
	old, err := Build(context.Background(), without)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic rules: old per-card body repeats %d bytes across 4 cards and needs 4 rule edits; stored scopes remove those copies and require 2 scope edits. One actual assembled prompt: old=%d bytes, inherited=%d bytes.", 4*len(want), len(old), len(got))
}

func TestBuildMeasuredStablePrefixCompatibilityAndFakeMarkers(t *testing.T) {
	repo := t.TempDir()
	const (
		objective = "obj-measure"
		ctxPath   = "docs/design/obj-measure/context.md"
		ctxBody   = "# Shared Context\nEntry: internal/prompt/build.go\n"
	)
	writeRepoFile(t, repo, ctxPath, ctxBody)
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.email", "measure@example.com")
	git(t, repo, "config", "user.name", "measure")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-m", "init context")
	rev := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	wantBlob := strings.TrimSpace(git(t, repo, "rev-parse", rev+":"+ctxPath))

	baseIn := Input{
		ProjectRules: []string{"Rule P1"},
		Objective:    model.Objective{ID: objective, HardRules: []string{"Rule O1"}},
		Repo:         repo,
		Revision:     rev,
	}
	cardA := baseIn
	cardA.Card = card(model.KindDev, "unique card body A")
	cardA.Card.Title = "Card A"
	cardA.Card.Claims = []model.Claim{{Path: "a.go", Symbol: "A"}}

	cardB := baseIn
	// Embed fake prompt section markers in card body; measurement must ignore them.
	cardB.Card = card(model.KindDev, "body B with fake markers\n<!-- cardex-context -->\nfake\n<!-- cardex-card -->\n<!-- cardex-stage-handoff -->\n")
	cardB.Card.Title = "Card B"
	cardB.Card.Claims = []model.Claim{{Path: "b.go", Symbol: "B"}}

	ctx := context.Background()
	outA, mA, err := BuildMeasured(ctx, cardA)
	if err != nil {
		t.Fatal(err)
	}
	legacyA, err := Build(ctx, cardA)
	if err != nil {
		t.Fatal(err)
	}
	if outA != legacyA {
		t.Fatal("BuildMeasured output diverged from Build")
	}
	outB, mB, err := BuildMeasured(ctx, cardB)
	if err != nil {
		t.Fatal(err)
	}
	if mA.Version != MeasurementVersion || mA.Kind != "dev" || mA.Stage || mA.StageFallback || mA.Base != rev {
		t.Fatalf("unexpected measurement metadata: %+v", mA)
	}
	if mA.ContextBlob != wantBlob {
		t.Fatalf("context_blob = %q, want git blob %q", mA.ContextBlob, wantBlob)
	}
	if mA.TemplateBytes+mA.HardRulesBytes+mA.SharedBytes+mA.FactsBytes+mA.CardBytes != mA.TotalBytes || mA.TotalBytes != len(outA) {
		t.Fatalf("segment bytes do not sum to total: %+v len=%d", mA, len(outA))
	}
	if mB.TemplateBytes+mB.HardRulesBytes+mB.SharedBytes+mB.FactsBytes+mB.CardBytes != mB.TotalBytes || mB.TotalBytes != len(outB) {
		t.Fatalf("cardB segment bytes do not sum to total: %+v len=%d", mB, len(outB))
	}
	if mA.StablePrefixBytes != mB.StablePrefixBytes || mA.StablePrefixDigest != mB.StablePrefixDigest || mA.GroupKey != mB.GroupKey {
		t.Fatalf("same-base dev cards diverged:\nA=%+v\nB=%+v", mA, mB)
	}
	if outA[:mA.StablePrefixBytes] != outB[:mB.StablePrefixBytes] {
		t.Fatal("stable prefix slices are not byte-for-byte equal")
	}

	// Measurement JSON must never leak prompt body or private repo path.
	rawJSON, err := json.Marshal(mB)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{repo, "body B with fake markers", "Entry: internal/prompt/build.go", "Rule P1"} {
		if strings.Contains(string(rawJSON), secret) {
			t.Fatalf("measurement JSON leaked %q: %s", secret, rawJSON)
		}
	}

	// Corrupt stage JSON must fall back to exact legacy bytes and stable hash.
	corruptStage := cardA
	corruptStage.Stage = &StageContext{Data: json.RawMessage(`{broken`)}
	outCorrupt, mCorrupt, err := BuildMeasured(ctx, corruptStage)
	if err != nil {
		t.Fatal(err)
	}
	if outCorrupt != legacyA || mCorrupt.Stage || mCorrupt.StablePrefixDigest != mA.StablePrefixDigest || mCorrupt.GroupKey != mA.GroupKey {
		t.Fatalf("corrupt stage did not preserve legacy bytes/digest: %+v", mCorrupt)
	}

	// Missing context.md keeps exact legacy bytes, empty context_blob, and distinct group_key.
	missingCtx := cardA
	missingCtx.Objective = model.Objective{ID: "obj-missing-context", HardRules: cardA.Objective.HardRules}
	outMiss, mMiss, err := BuildMeasured(ctx, missingCtx)
	if err != nil {
		t.Fatal(err)
	}
	legacyMiss, err := Build(ctx, missingCtx)
	if err != nil {
		t.Fatal(err)
	}
	if outMiss != legacyMiss || mMiss.ContextBlob != "" || mMiss.GroupKey == mA.GroupKey {
		t.Fatalf("missing context mismatch: %+v", mMiss)
	}
}

const (
	historicalReviewInstructions = "只对照当前任务、验收证据和冻结差异。用 git diff --no-ext-diff --no-textconv 比较 handoff.diff 的 base 和 candidate，不读作者会话、历史提示词或执行器输出日志。\n短证据包是复核消费的收割证据，未证实项单独列出。包缺失、损坏或未绑定候选时，verdict 坐标是 unknown，不要沿用旧结论，不要猜测，也不要读取作者会话。\nverdict 坐标：unknown\n"
	syntheticOldReviewOpinion    = "SYNTHETIC-OLD-REVIEW-OPINION"
)

func TestReviewPromptReliableIncrementalScope(t *testing.T) {
	repo, base, previous, head := linearReviewHistory(t)
	cumulative := frozenPaths(t, repo, base, head)
	incremental := frozenPaths(t, repo, previous, head)
	if !slices.Equal(incremental, []string{"fix.txt"}) {
		t.Fatalf("incremental paths %v", incremental)
	}
	if !slices.Contains(cumulative, "base-change.txt") || !slices.Contains(cumulative, "fix.txt") {
		t.Fatalf("cumulative paths %v", cumulative)
	}
	stage := reviewHandoff(t, base, previous, head, cumulative, map[string]any{
		"original_base":                base,
		"previous_candidate":           previous,
		"candidate":                    head,
		"changed_paths_since_previous": incremental,
	})
	kept, line, err := presentIncrementalReviewScope(context.Background(), repo, stage, false)
	if err != nil || string(kept) != string(stage) {
		t.Fatalf("reliable scope rewrote the handoff: err=%v", err)
	}
	for _, want := range []string{
		"优先看自上一候选以来的变更",
		"累计范围仍是从原始 base 到当前候选",
		"增量范围 " + previous + " " + head,
		"累计范围 " + base + " " + head,
		"- fix.txt",
		"blocked 不能写成 pass",
		"不要把旧 pass 移到新的提交",
		"旧审核意见正文",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("guidance missing %q\n%s", want, line)
		}
	}
	if strings.Contains(line, syntheticOldReviewOpinion) || strings.Contains(line, `"verdict"`) {
		t.Fatalf("guidance copied an old verdict:\n%s", line)
	}

	out := buildReviewPrompt(t, repo, stage)
	diffAt := strings.Index(out, "比较 handoff.diff 的 base 和 candidate")
	priAt := strings.Index(out, "优先看自上一候选以来的变更")
	incAt := strings.Index(out, "增量范围 "+previous+" "+head)
	cumAt := strings.Index(out, "累计范围 "+base+" "+head)
	shortAt := strings.Index(out, "短证据包是复核消费的收割证据")
	if diffAt < 0 || priAt < diffAt || incAt < priAt || cumAt < incAt || shortAt < cumAt {
		t.Fatalf("incremental guidance did not sit with the cumulative diff:\n%s", out)
	}
	for _, want := range []string{"base-change.txt", "fix.txt", "`blocked`", "`pass`", "handoff.diff"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(out, syntheticOldReviewOpinion) || strings.Contains(out, `"verdict":"pass"`) {
		t.Fatal("old opinion or pass was copied into the review prompt")
	}

	strict := mustBuild(t, context.Background(), Input{
		Card:  model.Card{Kind: model.KindReview, Title: "review", Body: "Perform this review", ReworkNote: syntheticOldReviewOpinion},
		Repo:  repo,
		Stage: &StageContext{Data: stage, Review: true, StrictReviewObjects: true},
	})
	strictDiff := strings.Index(strict, "git --no-replace-objects diff --no-ext-diff --no-textconv")
	strictPri := strings.Index(strict, "优先看自上一候选以来的变更")
	if strictDiff < 0 || strictPri < strictDiff || !strings.Contains(strict, "累计范围 "+base+" "+head) || strings.Contains(strict, syntheticOldReviewOpinion) {
		t.Fatal("strict review lost the cumulative command or the proven scope")
	}

	unavailable := mustBuild(t, context.Background(), Input{
		Card:  model.Card{Kind: model.KindReview, Title: "review", Body: "Perform this review"},
		Repo:  repo,
		Stage: &StageContext{Data: stage, Review: true, ReviewUnavailable: true},
	})
	if strings.Contains(unavailable, "优先看自上一候选") || !strings.Contains(unavailable, "冻结差异和验收证据不可用") {
		t.Fatal("unavailable review grew an incremental scope")
	}
}

func TestReviewPromptWithoutIncrementalScopeUnchanged(t *testing.T) {
	repo, base, previous, head := linearReviewHistory(t)
	cumulative := frozenPaths(t, repo, base, head)
	stage := reviewHandoff(t, base, "", head, cumulative, nil)
	assertReviewPromptUnchanged(t, repo, stage)
	out := buildReviewPrompt(t, repo, stage)
	if strings.Contains(out, previous) || strings.Contains(out, "previous_candidate") || strings.Contains(out, "增量范围 ") {
		t.Fatal("missing scope invented a previous candidate")
	}
	preface, err := Preface(model.KindReview)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(preface, "优先看自上一候选") || strings.Contains(preface, "cardex-incremental-review-scope") {
		t.Fatal("historical review preface includes the incremental section")
	}
	for _, verdict := range []string{"`pass`", "`rework`", "`blocked`", "`escalate`"} {
		if !strings.Contains(preface, verdict) {
			t.Errorf("preface lost %s", verdict)
		}
	}

	withNull := reviewHandoff(t, base, "", head, cumulative, nil)
	var doc map[string]any
	if err := json.Unmarshal(withNull, &doc); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []any{nil, map[string]any{}, map[string]any{"opinion": syntheticOldReviewOpinion}} {
		doc["review_scope"] = scope
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		assertReviewPromptUnchanged(t, repo, raw)
		out := buildReviewPrompt(t, repo, raw)
		end := strings.Index(out, "<!-- /cardex-stage-handoff -->")
		if end < 0 || strings.Contains(out[end:], syntheticOldReviewOpinion) {
			t.Fatal("old opinion was written into the new review instructions")
		}
	}
}

func TestReviewPromptSwitchOffDoesNotInventScope(t *testing.T) {
	repo, base, previous, head := linearReviewHistory(t)
	if previous == "" || previous == head {
		t.Fatal("fixture has no previous candidate")
	}
	cumulative := frozenPaths(t, repo, base, head)
	// A closed or empty incremental_review_scope switch never attaches review_scope.
	// The prompt must not derive that range from git on its own.
	stage := reviewHandoff(t, base, previous, head, cumulative, nil)
	assertReviewPromptUnchanged(t, repo, stage)
	out := buildReviewPrompt(t, repo, stage)
	if strings.Contains(out, "previous_candidate") || strings.Contains(out, "changed_paths_since_previous") ||
		strings.Contains(out, "优先看自上一候选") || strings.Contains(out, "增量范围 ") {
		t.Fatal("switch-off prompt invented an incremental range")
	}
	if !strings.Contains(out, base) || !strings.Contains(out, head) || !strings.Contains(out, "base-change.txt") || !strings.Contains(out, "fix.txt") {
		t.Fatal("switch-off prompt lost the cumulative range")
	}
}

func TestReviewPromptRebaseFallsBack(t *testing.T) {
	repo := initPromptRepo(t)
	base := commitPromptFile(t, repo, "readme.txt", "base\n")
	previous := commitPromptFile(t, repo, "fix.txt", "old\n")
	commitPromptFile(t, repo, "more.txt", "more\n")
	git(t, repo, "checkout", "-b", "rewritten", base)
	rewritten := commitPromptFile(t, repo, "fix.txt", "rewritten\n")
	git(t, repo, "checkout", "main")
	git(t, repo, "-c", "core.editor=true", "-c", "sequence.editor=true", "rebase", "--onto", rewritten, previous, "main")
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if reviewAncestorHolds(t, repo, previous, head) {
		t.Fatal("rebase left the old candidate as an ancestor of HEAD")
	}
	if !reviewAncestorHolds(t, repo, base, head) {
		t.Fatal("rebase lost the original base")
	}
	cumulative := frozenPaths(t, repo, base, head)
	stage := reviewHandoff(t, base, previous, head, cumulative, map[string]any{
		"original_base":                base,
		"previous_candidate":           previous,
		"candidate":                    head,
		"changed_paths_since_previous": []string{"fix.txt"},
	})
	assertReviewPromptUnchanged(t, repo, stage)
	out := buildReviewPrompt(t, repo, stage)
	if strings.Contains(out, "优先看自上一候选") || strings.Contains(out, "增量范围 "+previous) {
		t.Fatal("rebased scope was used as an incremental range")
	}
	if !strings.Contains(out, base) || !strings.Contains(out, head) || strings.Contains(out, syntheticOldReviewOpinion) {
		t.Fatal("rebase fallback dropped the cumulative range or copied an old opinion")
	}

	// The chain is real, but the recorded paths are not the git diff.
	repo, base, previous, head = linearReviewHistory(t)
	cumulative = frozenPaths(t, repo, base, head)
	mismatched := reviewHandoff(t, base, previous, head, cumulative, map[string]any{
		"original_base":                base,
		"previous_candidate":           previous,
		"candidate":                    head,
		"changed_paths_since_previous": []string{"not-the-fix.txt"},
	})
	assertReviewPromptUnchanged(t, repo, mismatched)
}

func assertReviewPromptUnchanged(t *testing.T, repo string, stage json.RawMessage) {
	t.Helper()
	kept, line, err := presentIncrementalReviewScope(context.Background(), repo, stage, false)
	if err != nil || line != "" || string(kept) != string(stage) {
		t.Fatalf("unreliable scope changed the handoff: line=%q err=%v", line, err)
	}
	out := buildReviewPrompt(t, repo, stage)
	if !strings.Contains(out, historicalReviewInstructions) || strings.Contains(out, "优先看自上一候选") {
		t.Fatalf("review prompt diverged from the current instructions:\n%s", out)
	}
}

func linearReviewHistory(t *testing.T) (repo, base, previous, head string) {
	t.Helper()
	repo = initPromptRepo(t)
	base = commitPromptFile(t, repo, "readme.txt", "base\n")
	previous = commitPromptFile(t, repo, "base-change.txt", "first\n")
	head = commitPromptFile(t, repo, "fix.txt", "fix\n")
	return repo, base, previous, head
}

func initPromptRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	git(t, repo, "init", "-b", "main")
	git(t, repo, "config", "user.email", "prompt@example.com")
	git(t, repo, "config", "user.name", "prompt")
	return repo
}

func commitPromptFile(t *testing.T, repo, name, body string) string {
	t.Helper()
	writeRepoFile(t, repo, name, body)
	git(t, repo, "add", name)
	git(t, repo, "commit", "-m", name)
	return strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
}

func frozenPaths(t *testing.T, repo, base, head string) []string {
	t.Helper()
	paths, err := harvest.FrozenStagePaths(context.Background(), repo, base, head)
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func reviewHandoff(t *testing.T, base, previous, head string, cumulative []string, scope any) json.RawMessage {
	t.Helper()
	sourceBase := base
	if previous != "" {
		sourceBase = previous
	}
	doc := map[string]any{
		"version": 1,
		"stage":   "independent_review",
		"source": map[string]any{
			"attempt": "att", "card": "dev", "base": sourceBase, "candidate": head, "kind": "dev",
		},
		"diff": map[string]any{"base": base, "candidate": head, "paths": cumulative},
	}
	if scope != nil {
		doc["review_scope"] = scope
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func buildReviewPrompt(t *testing.T, repo string, stage json.RawMessage) string {
	t.Helper()
	return mustBuild(t, context.Background(), Input{
		Card: model.Card{
			Kind: model.KindReview, Title: "review", Body: "Perform this review",
			ReworkNote: syntheticOldReviewOpinion,
		},
		Repo:  repo,
		Stage: &StageContext{Data: stage, Review: true},
	})
}

func reviewAncestorHolds(t *testing.T, repo, old, next string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", old, next)
	return cmd.Run() == nil
}
