package prompt

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	frozenAcceptanceSpecStart = "<!-- cardex-frozen-acceptance-spec -->\n"
	frozenAcceptanceSpecEnd   = "<!-- /cardex-frozen-acceptance-spec -->"
)

// splitFrozenAcceptanceSpec separates the optional review-template section
// from the preface. Cards without a bound freeze keep the historical preface.
func splitFrozenAcceptanceSpec(raw string) (body, instructions string) {
	i := strings.Index(raw, frozenAcceptanceSpecStart)
	if i < 0 {
		return raw, ""
	}
	rest := raw[i+len(frozenAcceptanceSpecStart):]
	j := strings.Index(rest, frozenAcceptanceSpecEnd)
	if j < 0 {
		return raw, ""
	}
	return raw[:i], rest[:j]
}

func frozenAcceptanceInstructions() string {
	raw, err := prefaces.ReadFile("templates/review.md")
	if err != nil {
		return ""
	}
	_, instructions := splitFrozenAcceptanceSpec(string(raw))
	if !strings.Contains(instructions, "未证实") || !strings.Contains(instructions, "既有通过结论") {
		return ""
	}
	return instructions
}

// presentAcceptanceSpec keeps a frozen spec only when its binding matches
// the stage source and the frozen diff. Anything else is removed. The
// instruction line is empty when no bound spec remains, so a review without
// one keeps today's prompt bytes.
func presentAcceptanceSpec(data json.RawMessage) (json.RawMessage, string) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return data, ""
	}
	raw, ok := doc["acceptance_spec"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return data, ""
	}
	if !acceptanceSpecBound(doc, raw) {
		delete(doc, "acceptance_spec")
		out, err := json.Marshal(doc)
		if err != nil {
			return data, ""
		}
		return out, ""
	}
	return data, frozenAcceptanceInstructions()
}

func acceptanceSpecBound(doc map[string]json.RawMessage, raw json.RawMessage) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var spec model.FrozenAcceptanceSpec
	if err := dec.Decode(&spec); err != nil || !spec.Bound() {
		return false
	}
	var source struct {
		Attempt   string `json:"attempt"`
		Card      string `json:"card"`
		Candidate string `json:"candidate"`
	}
	var diff struct {
		Base      string `json:"base"`
		Candidate string `json:"candidate"`
	}
	if json.Unmarshal(doc["source"], &source) != nil || json.Unmarshal(doc["diff"], &diff) != nil {
		return false
	}
	if spec.SubjectCard != source.Card || spec.SourceAttempt != source.Attempt {
		return false
	}
	if !harvest.IsCommitID(diff.Base) || !harvest.IsCommitID(diff.Candidate) || !harvest.IsCommitID(source.Candidate) {
		return false
	}
	return spec.Base == diff.Base && spec.Candidate == diff.Candidate && spec.Candidate == source.Candidate
}
