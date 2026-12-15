package prompt

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	factCommitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	factCommitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func TestFactMeasureIdenticalEvidence(t *testing.T) {
	const (
		evidence = "internal/prompt/build.go:419 事实段由 renderFacts 写出"
		answer   = "仓库已有事实段"
	)
	if len(evidence) == utf8.RuneCountInString(evidence) {
		t.Fatal("evidence fixture must contain multibyte text")
	}
	paths := []string{"internal/prompt/build.go"}
	shared := []model.OpenQuestion{
		factRecord("Q0", "方向约束是什么", "保留方向节点", evidence, factCommitA, paths, model.OQAnswered),
		factRecord("Q12", "模块约束是什么", "模块沿用该证据", evidence, factCommitA, []string{"internal/prompt/build.go"}, model.OQAnswered),
	}
	// A repeated cited path is the same parsed source as one entry.
	shared[1].CitedPaths = []string{"internal/prompt/build.go", "internal/prompt/build.go"}
	deduped := append([]model.OpenQuestion(nil), shared...)
	deduped[0].CitedPaths = []string{"internal/prompt/build.go"}
	deduped[1].CitedPaths = []string{"internal/prompt/build.go"}

	for _, kind := range []model.CardKind{model.KindDesign, model.KindPlan, model.KindReplan} {
		t.Run(string(kind), func(t *testing.T) {
			m := MeasureFacts(kind, shared)
			assertFactMeasure(t, m, shared, len(evidence), 0)
			if m.PotentialSavedBytes == 0 {
				t.Fatal("identical evidence produced no potential saving")
			}
			again := MeasureFacts(kind, deduped)
			if again != m {
				t.Fatalf("repeated cited path changed measurement: %+v vs %+v", again, m)
			}
		})
	}

	sameAnswer := []model.OpenQuestion{
		factRecord("Q1", "入口在哪", answer, evidence, factCommitA, paths, model.OQAnswered),
		factRecord("Q2", "调用点在哪", answer, evidence, factCommitA, paths, model.OQAnswered),
		factRecord("Q3", "还有别的结论吗", "另一结论", evidence, factCommitA, paths, model.OQAnswered),
	}
	m := MeasureFacts(model.KindDesign, sameAnswer)
	assertFactMeasure(t, m, sameAnswer, 2*len(evidence), len(answer))

	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var shape map[string]int
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"facts_count", "facts_bytes", "duplicate_evidence_bytes", "duplicate_answer_bytes", "potential_saved_bytes"} {
		if _, ok := shape[key]; !ok {
			t.Fatalf("missing %s in %s", key, raw)
		}
	}
}

func TestFactMeasureDifferentVersionSameName(t *testing.T) {
	const (
		name     = "端口在哪"
		evidence = "svc.go:10"
		answer   = "8080"
	)
	facts := []model.OpenQuestion{
		factRecord("Q1", name, answer, evidence, factCommitA, []string{"svc.go"}, model.OQAnswered),
		factRecord("Q1", name, answer, evidence, factCommitB, []string{"svc.go"}, model.OQAnswered),
	}
	m := MeasureFacts(model.KindPlan, facts)
	assertFactMeasure(t, m, facts, 0, 0)
	if m.FactsBytes == 0 {
		t.Fatal("different versions were dropped from the fact section")
	}
}

func TestFactMeasureConflictingFacts(t *testing.T) {
	t.Run("same answer different evidence", func(t *testing.T) {
		facts := []model.OpenQuestion{
			factRecord("Q1", "能否复用现有入口", "可以", "a.go:1 已有实现", factCommitA, []string{"a.go"}, model.OQAnswered),
			factRecord("Q2", "是否另有入口", "可以", "b.go:2 另一实现", factCommitA, []string{"b.go"}, model.OQAnswered),
		}
		assertFactMeasure(t, MeasureFacts(model.KindDesign, facts), facts, 0, 0)
	})
	t.Run("same name contradictory answers", func(t *testing.T) {
		const evidence = "api.go:4"
		facts := []model.OpenQuestion{
			factRecord("Q4", "接口是否稳定", "稳定", evidence, factCommitA, []string{"api.go"}, model.OQAnswered),
			factRecord("Q5", "接口是否稳定", "不稳定", evidence, factCommitA, []string{"api.go"}, model.OQAnswered),
		}
		assertFactMeasure(t, MeasureFacts(model.KindReplan, facts), facts, 0, 0)
	})
	t.Run("conflict is retained while another question shares evidence", func(t *testing.T) {
		const evidence = "api.go:4 当前签名"
		facts := []model.OpenQuestion{
			factRecord("Q4", "接口是否稳定", "稳定", evidence, factCommitA, []string{"api.go"}, model.OQAnswered),
			factRecord("Q5", "接口是否稳定", "不稳定", evidence, factCommitA, []string{"api.go"}, model.OQAnswered),
			factRecord("Q6", "签名写在哪", "见证据", evidence, factCommitA, []string{"api.go"}, model.OQAnswered),
		}
		// The contradiction stays. The other question can share the one kept evidence payload.
		assertFactMeasure(t, MeasureFacts(model.KindDesign, facts), facts, len(evidence), 0)
	})
}

func TestFactMeasureNoDuplicate(t *testing.T) {
	facts := []model.OpenQuestion{
		factRecord("Q0", "方向盘点了哪些目录", "仓库有 internal", "internal/model/types.go:68", factCommitA, []string{"internal/model/types.go"}, model.OQAnswered),
		factRecord("Q1", "notify 的入口在哪", "入口在 api.go", "internal/notify/api.go:1", factCommitA, []string{"internal/notify/api.go"}, model.OQAnswered),
	}
	for _, kind := range []model.CardKind{model.KindDesign, model.KindPlan, model.KindReplan} {
		m := MeasureFacts(kind, facts)
		assertFactMeasure(t, m, facts, 0, 0)
		if m.PotentialSavedBytes != 0 || m.FactsCount != 2 || m.FactsBytes == 0 {
			t.Fatalf("%s measurement %+v", kind, m)
		}
	}
	if got := MeasureFacts(model.KindDesign, nil); got != (FactMeasurement{}) {
		t.Fatalf("nil facts %+v", got)
	}
	if got := MeasureFacts(model.KindDesign, []model.OpenQuestion{}); got != (FactMeasurement{}) {
		t.Fatalf("empty facts %+v", got)
	}
}

func TestDuplicateFactRetainsUnverifiedAndStale(t *testing.T) {
	const evidence = "internal/notify/api.go:1"
	paths := []string{"internal/notify/api.go"}
	base := func(id string, status model.OpenQuestionStatus) model.OpenQuestion {
		return factRecord(id, "入口在哪", "旧接口还在", evidence, factCommitA, paths, status)
	}
	for _, status := range []model.OpenQuestionStatus{model.OQStale, model.OQUnanswered, model.OQOpen, model.OQResearching} {
		t.Run(string(status), func(t *testing.T) {
			facts := []model.OpenQuestion{base("Q1", status), base("Q2", status)}
			m := MeasureFacts(model.KindDesign, facts)
			assertFactMeasure(t, m, facts, 0, 0)
			if m.FactsBytes == 0 {
				t.Fatal("retained facts missing from the section")
			}
		})
	}
	// A stale copy is kept and is not a second answered source.
	mixed := []model.OpenQuestion{base("Q1", model.OQAnswered), base("Q2", model.OQStale)}
	assertFactMeasure(t, MeasureFacts(model.KindDesign, mixed), mixed, 0, 0)

	answered := []model.OpenQuestion{
		base("Q1", model.OQAnswered),
		base("Q2", model.OQAnswered),
		base("Q3", model.OQStale),
		base("Q4", model.OQUnanswered),
	}
	m := MeasureFacts(model.KindDesign, answered)
	assertFactMeasure(t, m, answered, len(evidence), len("旧接口还在"))
	if m.FactsCount != 4 {
		t.Fatalf("retained facts dropped: %+v", m)
	}
}

func TestFactMeasureDoesNotMergeSimilarText(t *testing.T) {
	facts := []model.OpenQuestion{
		factRecord("Q1", "状态码是多少", "200", "internal/api.go:10 返回 200", factCommitA, []string{"internal/api.go"}, model.OQAnswered),
		factRecord("Q2", "状态码是多少？", "200", "internal/api.go:10 返回200", factCommitA, []string{"internal/api.go"}, model.OQAnswered),
	}
	assertFactMeasure(t, MeasureFacts(model.KindDesign, facts), facts, 0, 0)
}

func TestFactMeasureQuestionIDIsNotIdentity(t *testing.T) {
	const evidence = "main.go:3"
	paths := []string{"main.go"}
	sameID := []model.OpenQuestion{
		factRecord("Q1", "第一问", "甲", evidence, factCommitA, paths, model.OQAnswered),
		factRecord("Q1", "第二问", "乙", "other.go:9", factCommitA, []string{"other.go"}, model.OQAnswered),
	}
	assertFactMeasure(t, MeasureFacts(model.KindDesign, sameID), sameID, 0, 0)

	differentID := []model.OpenQuestion{
		factRecord("Q1", "第一问", "甲", evidence, factCommitA, paths, model.OQAnswered),
		factRecord("Q9", "另一问", "乙", evidence, factCommitA, paths, model.OQAnswered),
	}
	assertFactMeasure(t, MeasureFacts(model.KindDesign, differentID), differentID, len(evidence), 0)
}

func TestFactMeasureSourcePathsAndEmptyCommit(t *testing.T) {
	const evidence = "https://example.com/spec"
	differentPaths := []model.OpenQuestion{
		factRecord("Q1", "依据是什么", "规范", evidence, factCommitA, []string{"docs/a.md"}, model.OQAnswered),
		factRecord("Q2", "引用了哪份", "规范", evidence, factCommitA, []string{"docs/b.md"}, model.OQAnswered),
	}
	assertFactMeasure(t, MeasureFacts(model.KindDesign, differentPaths), differentPaths, 0, 0)

	noVersion := []model.OpenQuestion{
		factRecord("Q1", "依据是什么", "规范", evidence, "", []string{"docs/a.md"}, model.OQAnswered),
		factRecord("Q2", "引用了哪份", "规范", evidence, "", []string{"docs/a.md"}, model.OQAnswered),
	}
	assertFactMeasure(t, MeasureFacts(model.KindPlan, noVersion), noVersion, 0, 0)

	paths := []string{"b.go", "a.go"}
	ordered := []model.OpenQuestion{
		factRecord("Q1", "读过哪些文件", "两处", "见引用", factCommitA, paths, model.OQAnswered),
		factRecord("Q2", "依赖哪些文件", "两处", "见引用", factCommitA, []string{"a.go", "b.go"}, model.OQAnswered),
	}
	before := append([]string(nil), paths...)
	m := MeasureFacts(model.KindReplan, ordered)
	assertFactMeasure(t, m, ordered, len("见引用"), len("两处"))
	if paths[0] != before[0] || paths[1] != before[1] {
		t.Fatalf("cited paths mutated: %v", paths)
	}
}

func TestFactMeasurePromptUnchanged(t *testing.T) {
	const evidence = "internal/prompt/build.go:419"
	facts := []model.OpenQuestion{
		factRecord("Q0", "事实段怎么渲染", "结论-逐条保留", evidence, factCommitA, []string{"internal/prompt/build.go"}, model.OQAnswered),
		factRecord("Q1", "重复证据是否保留", "结论-第二份仍在", evidence, factCommitA, []string{"internal/prompt/build.go"}, model.OQAnswered),
	}
	handwritten := "## 事实摘要\n用户手写的事实摘要，不要解析或改写这段重复文字\n"
	for _, kind := range []model.CardKind{model.KindDesign, model.KindPlan, model.KindReplan} {
		m := MeasureFacts(kind, facts)
		assertFactMeasure(t, m, facts, len(evidence), 0)
		out := mustBuild(t, context.Background(), Input{
			Card:      card(kind, handwritten+"正文保持原样"),
			Objective: model.Objective{ID: "obj"},
			Context:   "CTX\n",
			Facts:     facts,
		})
		if strings.Count(out, evidence) != 2 {
			t.Fatalf("%s prompt no longer carries both evidence copies\n%s", kind, out)
		}
		if strings.Count(out, "结论-逐条保留") != 1 || strings.Count(out, "结论-第二份仍在") != 1 {
			t.Fatalf("%s prompt rewrote answers\n%s", kind, out)
		}
		if strings.Count(out, handwritten) != 1 {
			t.Fatalf("%s handwritten summary changed\n%s", kind, out)
		}
		seg := segment(t, out, factsStart, factsEnd)
		if len(seg) != m.FactsBytes || seg != renderFacts(facts) {
			t.Fatalf("%s facts_bytes %d segment %d", kind, m.FactsBytes, len(seg))
		}
	}
	dev := MeasureFacts(model.KindDev, facts)
	if dev != (FactMeasurement{}) {
		t.Fatalf("dev measurement %+v", dev)
	}
	research := MeasureFacts(model.KindResearch, facts)
	if research != (FactMeasurement{}) {
		t.Fatalf("research measurement %+v", research)
	}
	if MeasureFacts("", facts) != (FactMeasurement{}) {
		t.Fatal("empty kind measured facts")
	}
}

func factRecord(id, text, answer, evidence, commit string, paths []string, status model.OpenQuestionStatus) model.OpenQuestion {
	return model.OpenQuestion{
		ID: id, Text: text, Type: model.OQFact, Status: status,
		Answer: answer, Evidence: evidence, Confidence: "高",
		Commit: commit, CitedPaths: append([]string(nil), paths...),
	}
}

func assertFactMeasure(t *testing.T, m FactMeasurement, facts []model.OpenQuestion, evidenceBytes, answerBytes int) {
	t.Helper()
	if m.FactsCount != len(facts) {
		t.Fatalf("facts_count = %d, want %d", m.FactsCount, len(facts))
	}
	if want := len(renderFacts(facts)); m.FactsBytes != want {
		t.Fatalf("facts_bytes = %d, want %d", m.FactsBytes, want)
	}
	if m.DuplicateEvidenceBytes != evidenceBytes || m.DuplicateAnswerBytes != answerBytes || m.PotentialSavedBytes != evidenceBytes+answerBytes {
		t.Fatalf("evidence %d answer %d saved %d; want %d %d %d",
			m.DuplicateEvidenceBytes, m.DuplicateAnswerBytes, m.PotentialSavedBytes, evidenceBytes, answerBytes, evidenceBytes+answerBytes)
	}
	if m.PotentialSavedBytes > m.FactsBytes {
		t.Fatalf("saved %d exceeds fact section %d", m.PotentialSavedBytes, m.FactsBytes)
	}
}
