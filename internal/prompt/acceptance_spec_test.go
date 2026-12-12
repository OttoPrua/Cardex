package prompt

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestAcceptanceSpecPrefaceStaysHistoricalUntilBound(t *testing.T) {
	got, err := Preface(model.KindReview)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := prefaces.ReadFile("templates/review.md")
	if err != nil {
		t.Fatal(err)
	}
	body, instructions := splitFrozenAcceptanceSpec(string(raw))
	if got != body {
		t.Fatalf("review preface changed without a bound spec")
	}
	for _, unwanted := range []string{"冻结的验收说明", "cardex-frozen-acceptance-spec"} {
		if strings.Contains(got, unwanted) {
			t.Fatalf("preface contains %q", unwanted)
		}
	}
	if !strings.Contains(got, "复核者只检查是否达成卡的目标") {
		t.Fatal("preface lost the review instructions")
	}
	for _, want := range []string{"逐项对照当前候选、冻结差异和可核验证据", "列为未证实", "既有通过结论"} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions missing %q", want)
		}
	}
}

func TestAcceptanceSpecPresentationBindsDiffAndDropsMismatch(t *testing.T) {
	base := strings.Repeat("ab", 20)
	head := strings.Repeat("cd", 20)
	other := strings.Repeat("ef", 20)
	card := model.Card{ID: "source-demo", Objective: "o", Kind: model.KindDev, Title: "synthetic"}
	spec := model.AcceptanceSpec{
		Version: 1, Purpose: "FROZEN-ACCEPTANCE-PURPOSE",
		Requirements: []string{"FROZEN-REQUIREMENT"}, NonGoals: []string{"FROZEN-NON-GOAL"},
	}
	digest, ok := spec.Digest()
	if !ok {
		t.Fatal("digest")
	}
	frozen := model.FrozenAcceptanceSpec{
		AcceptanceSpec: spec,
		SubjectCard:    card.ID,
		TaskVersion:    model.AcceptanceTaskVersion(card),
		SpecDigest:     digest,
		SourceAttempt:  "a-source",
		Base:           base,
		Candidate:      head,
	}
	if !frozen.Bound() {
		t.Fatal("fixture is not bound")
	}
	stage := func(candidate string, include bool) json.RawMessage {
		doc := map[string]any{
			"version": 1,
			"stage":   "independent_review",
			"source": map[string]any{
				"attempt": "a-source", "card": card.ID, "base": base, "candidate": head, "kind": "dev",
			},
			"diff": map[string]any{"base": base, "candidate": head, "paths": []string{"change.txt"}},
		}
		if include {
			view := frozen
			view.Candidate = candidate
			doc["acceptance_spec"] = view
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	plain := stage("", false)
	out, line := presentAcceptanceSpec(plain)
	if string(out) != string(plain) || line != "" {
		t.Fatal("missing spec changed the stage input")
	}
	bound := stage(head, true)
	out, line = presentAcceptanceSpec(bound)
	if string(out) != string(bound) || !strings.Contains(line, "列为未证实") || !strings.Contains(line, "既有通过结论") {
		t.Fatal("bound spec was rewritten or left unexplained")
	}
	mismatched := stage(other, true)
	out, line = presentAcceptanceSpec(mismatched)
	if line != "" || strings.Contains(string(out), "FROZEN-ACCEPTANCE-PURPOSE") {
		t.Fatal("candidate mismatch kept the spec")
	}

	ctx := context.Background()
	review := model.Card{Kind: model.KindReview, Title: "review", Body: "Perform this review"}
	without, err := Build(ctx, Input{Card: review, Stage: &StageContext{Data: plain, Review: true}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(without, "冻结的验收说明") || strings.Contains(without, "FROZEN-ACCEPTANCE-PURPOSE") {
		t.Fatal("unbound review gained a frozen spec")
	}
	with, err := Build(ctx, Input{Card: review, Stage: &StageContext{Data: bound, Review: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"FROZEN-ACCEPTANCE-PURPOSE", "FROZEN-REQUIREMENT", "FROZEN-NON-GOAL", "列为未证实", "既有通过结论", "逐项对照当前候选、冻结差异和可核验证据"} {
		if !strings.Contains(with, want) {
			t.Errorf("bound review missing %q", want)
		}
	}
}
