package model

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAcceptanceSpecShapeDigestAndTaskVersion(t *testing.T) {
	ok := AcceptanceSpec{
		Version:      AcceptanceSpecVersion,
		Purpose:      "验收超时后保留已完成候选",
		Requirements: []string{"验收超时不重新启动开发模型", "候选变化后拒绝复用旧验收"},
		NonGoals:     []string{"不修改执行器硬时限", "不修改 Windows 基线"},
	}
	digest, valid := ok.Digest()
	if !valid || !validDigest(digest) {
		t.Fatalf("digest %q valid %v", digest, valid)
	}
	again, _ := ok.Digest()
	if again != digest {
		t.Fatal("digest changed")
	}
	raw := []byte(`{"version":1,"purpose":"验收超时后保留已完成候选","requirements":["验收超时不重新启动开发模型","候选变化后拒绝复用旧验收"],"non_goals":["不修改执行器硬时限","不修改 Windows 基线"]}`)
	parsed, err := ParseAcceptanceSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	parsedDigest, _ := parsed.Digest()
	if parsedDigest != digest {
		t.Fatalf("parsed digest %s want %s", parsedDigest, digest)
	}

	card := Card{ID: "c1", Objective: "o1", Kind: KindDev, Title: "保留候选", Body: "SYNTHETIC-AUTHOR-TASK-BODY", Status: CardRunning}
	version := AcceptanceTaskVersion(card)
	card.Status = CardReviewing
	card.Body = "作者改了正文"
	card.Acceptance = []string{"go test ./internal/model"}
	card.ReworkNote = "SYNTHETIC-PREVIOUS-REVIEW"
	if AcceptanceTaskVersion(card) != version {
		t.Fatal("scheduling fields changed the task version")
	}
	card.Title = "另一个任务"
	if AcceptanceTaskVersion(card) == version {
		t.Fatal("title change kept the task version")
	}

	_, err = ParseAcceptanceSpec([]byte(`{"version":2,"purpose":"x","requirements":[],"non_goals":[]}`))
	if err != ErrAcceptanceSpecVersion {
		t.Fatalf("version: %v", err)
	}
	tooMany := `{"version":1,"purpose":"x","requirements":["1","2","3","4","5","6","7","8","9"],"non_goals":[]}`
	if _, err := ParseAcceptanceSpec([]byte(tooMany)); err != ErrAcceptanceSpecInvalid {
		t.Fatalf("requirements: %v", err)
	}
	tooManyGoals := `{"version":1,"purpose":"x","requirements":[],"non_goals":["1","2","3","4","5","6"]}`
	if _, err := ParseAcceptanceSpec([]byte(tooManyGoals)); err != ErrAcceptanceSpecInvalid {
		t.Fatalf("non-goals: %v", err)
	}
	if _, err := ParseAcceptanceSpec([]byte(`{"version":1,"purpose":"x","requirements":[],"non_goals":[],"verdict":"pass"}`)); err != ErrAcceptanceSpecInvalid {
		t.Fatalf("unknown field: %v", err)
	}
	if _, err := ParseAcceptanceSpec([]byte("{\"version\":1,\"purpose\":\"line\nbreak\",\"requirements\":[],\"non_goals\":[]}")); err != ErrAcceptanceSpecInvalid {
		t.Fatalf("newline: %v", err)
	}
	huge := `{"version":1,"purpose":"` + strings.Repeat("测", 2000) + `","requirements":[],"non_goals":[]}`
	if _, err := ParseAcceptanceSpec([]byte(huge)); err != ErrAcceptanceSpecSize {
		t.Fatalf("size: %v", err)
	}

	rec := AcceptanceSpecRecord{
		SubjectCard: "c1", TaskVersion: version, SpecDigest: digest,
		Source: AcceptanceSpecSourceCardImport, Spec: ok,
	}
	stored, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	got, okRec := ParseAcceptanceSpecRecord(stored)
	if !okRec || got.SpecDigest != digest || got.Source != AcceptanceSpecSourceCardImport {
		t.Fatalf("record %+v %v", got, okRec)
	}
	rec.Source = "planner"
	planner, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseAcceptanceSpecRecord(planner); ok {
		t.Fatal("planner source became a freeze")
	}
	rec.Source = "result"
	result, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseAcceptanceSpecRecord(result); ok {
		t.Fatal("result file source became a freeze")
	}
	if _, ok := ParseAcceptanceSpecRecord([]byte("{")); ok {
		t.Fatal("corrupt record accepted")
	}
}

func TestAcceptanceSpecDoesNotChangeStrictComparisonInput(t *testing.T) {
	card := Card{
		ID: "compare", Kind: KindResearch, Title: "must not send this title",
		Body: "Explicitly approved question?", Channel: "fixture-route", Model: "fixture-model",
		Requires: []string{RequireStrictComparison},
	}
	before, digest := card.ComparisonInput()
	spec := AcceptanceSpec{Version: 1, Purpose: "not the comparison question", Requirements: []string{"r"}, NonGoals: []string{"n"}}
	if _, ok := spec.Digest(); !ok {
		t.Fatal("spec")
	}
	_ = AcceptanceTaskVersion(card)
	after, digest2 := card.ComparisonInput()
	if before != after || digest != digest2 || strings.Contains(before, "not the comparison question") || strings.Contains(before, "must not send") {
		t.Fatal("comparison input changed")
	}
}
