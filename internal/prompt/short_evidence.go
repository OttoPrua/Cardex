package prompt

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OttoPrua/Cardex/internal/harvest"
)

const unknownVerdictLine = "verdict 坐标：unknown\n"

// presentShortEvidence keeps the stage handoff and projects its short pack.
// A missing, damaged, or unbound pack becomes the unknown document. The
// returned line is the only coordinate text added for a reviewer, and it
// never echoes rejected bytes.
func presentShortEvidence(data json.RawMessage) (json.RawMessage, string) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(data, &doc) != nil || doc == nil {
		return data, unknownVerdictLine
	}
	raw, ok := doc["short_evidence"]
	if !ok {
		return data, unknownVerdictLine
	}
	base, head, attempt := stageBinding(doc)
	pack, ok := harvest.ProjectShortEvidence(raw, base, head)
	if !ok || (attempt != "" && pack.Attempt != attempt) {
		return replaceShortEvidence(doc, harvest.UnknownShortEvidenceJSON()), unknownVerdictLine
	}
	body, err := json.Marshal(pack)
	if err != nil {
		return replaceShortEvidence(doc, harvest.UnknownShortEvidenceJSON()), unknownVerdictLine
	}
	return replaceShortEvidence(doc, body), reviewPackLine(pack)
}

func stageBinding(doc map[string]json.RawMessage) (base, head, attempt string) {
	var source struct {
		Attempt   string `json:"attempt"`
		Base      string `json:"base"`
		Candidate string `json:"candidate"`
	}
	if raw, ok := doc["source"]; ok {
		_ = json.Unmarshal(raw, &source)
	}
	if source.Base != "" && source.Candidate != "" {
		return source.Base, source.Candidate, source.Attempt
	}
	var diff struct {
		Base      string `json:"base"`
		Candidate string `json:"candidate"`
	}
	if raw, ok := doc["diff"]; ok {
		_ = json.Unmarshal(raw, &diff)
	}
	return diff.Base, diff.Candidate, source.Attempt
}

func replaceShortEvidence(doc map[string]json.RawMessage, pack json.RawMessage) json.RawMessage {
	doc["short_evidence"] = pack
	out, err := json.Marshal(doc)
	if err != nil {
		return harvest.UnknownShortEvidenceJSON()
	}
	return out
}

func reviewPackLine(pack harvest.ShortEvidencePack) string {
	var b strings.Builder
	fmt.Fprintf(&b, "短证据包 v%d\nbase %s\nhead %s\n未证实\n", pack.Version, pack.Base, pack.Head)
	for _, item := range pack.Unverified {
		fmt.Fprintf(&b, "- %s %s\n", item.Item, item.Reason)
	}
	fmt.Fprintf(&b, "verdict 坐标：bound %s %s\n", pack.Verdict.Base, pack.Verdict.Head)
	return b.String()
}
