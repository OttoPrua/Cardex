package prompt

import (
	"sort"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

// FactMeasurement is a read-only count of repeated fact material.
// It never contains prompt text. Design, plan, and replan are the only
// kinds whose prompts carry this fact section; every other kind is zero.
type FactMeasurement struct {
	FactsCount             int `json:"facts_count"`
	FactsBytes             int `json:"facts_bytes"`
	DuplicateEvidenceBytes int `json:"duplicate_evidence_bytes"`
	DuplicateAnswerBytes   int `json:"duplicate_answer_bytes"`
	PotentialSavedBytes    int `json:"potential_saved_bytes"`
}

// evidenceKey is the parsed identity of one evidence payload.
// Wording that is merely similar does not share a key.
type evidenceKey struct {
	evidence string
	commit   string
	paths    string
}

// MeasureFacts reports repeated fact payloads in a design, plan, or replan
// prompt. It does not read or rewrite prompt text, card bodies, or templates.
//
// Two answered facts share evidence only when the evidence body, commit, and
// cited paths are exactly equal. Question IDs are not an identity. A copy can
// be counted as removable only when that identity matches and the fact is not
// unanswered, stale, open, researching, or one side of a same-name conflict.
// Those retained facts still contribute to facts_count and facts_bytes.
//
// duplicate_evidence_bytes and duplicate_answer_bytes are the extra payload
// bytes after one copy is kept. potential_saved_bytes is their sum, and it is
// 0 when no confirmed duplicate exists. The figure is the repeated payload,
// not an encoded replacement.
func MeasureFacts(kind model.CardKind, facts []model.OpenQuestion) FactMeasurement {
	if !wantsFacts(kind) || len(facts) == 0 {
		return FactMeasurement{}
	}
	m := FactMeasurement{
		FactsCount: len(facts),
		FactsBytes: len(renderFacts(facts)),
	}
	conflict := sameNameConflicts(facts)
	type tally struct {
		total      int
		droppable  int
		answerAll  map[string]int
		answerDrop map[string]int
	}
	groups := map[evidenceKey]*tally{}
	for i, q := range facts {
		if q.Status != model.OQAnswered {
			continue
		}
		key, ok := factEvidenceKey(q)
		if !ok {
			continue
		}
		g := groups[key]
		if g == nil {
			g = &tally{answerAll: map[string]int{}, answerDrop: map[string]int{}}
			groups[key] = g
		}
		g.total++
		if q.Answer != "" {
			g.answerAll[q.Answer]++
		}
		if !conflict[i] {
			g.droppable++
			if q.Answer != "" {
				g.answerDrop[q.Answer]++
			}
		}
	}
	for key, g := range groups {
		if g.total < 2 {
			continue
		}
		dropEv := g.droppable
		if dropEv > g.total-1 {
			dropEv = g.total - 1
		}
		m.DuplicateEvidenceBytes += dropEv * len(key.evidence)
		for answer, nDrop := range g.answerDrop {
			nAll := g.answerAll[answer]
			if answer == "" || nAll < 2 {
				continue
			}
			dropAns := nDrop
			if dropAns > nAll-1 {
				dropAns = nAll - 1
			}
			m.DuplicateAnswerBytes += dropAns * len(answer)
		}
	}
	m.PotentialSavedBytes = m.DuplicateEvidenceBytes + m.DuplicateAnswerBytes
	return m
}

// factEvidenceKey requires a non-empty evidence body and a non-empty commit.
// Without a version pin the payload is kept, even when the words match.
// Cited paths are the necessary source list: order and repeated entries do
// not create a second source, and a different path does.
func factEvidenceKey(q model.OpenQuestion) (evidenceKey, bool) {
	if q.Evidence == "" || q.Commit == "" {
		return evidenceKey{}, false
	}
	return evidenceKey{evidence: q.Evidence, commit: q.Commit, paths: pathKey(q.CitedPaths)}, true
}

func pathKey(paths []string) string {
	seen := make(map[string]struct{}, len(paths))
	cp := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		cp = append(cp, p)
	}
	sort.Strings(cp)
	return strings.Join(cp, "\x00")
}

// sameNameConflicts marks answered facts that share a question text with
// another answered fact but differ in answer, evidence, commit, cited paths,
// confidence, or type. Those contradictions are retained. A stale or
// unanswered fact with the same text does not disqualify the answered one.
func sameNameConflicts(facts []model.OpenQuestion) []bool {
	flags := make([]bool, len(facts))
	for i := range facts {
		if facts[i].Text == "" || facts[i].Status != model.OQAnswered {
			continue
		}
		for j := range facts {
			if i == j || facts[j].Status != model.OQAnswered || facts[j].Text != facts[i].Text {
				continue
			}
			if !sameFactMaterial(facts[i], facts[j]) {
				flags[i] = true
				break
			}
		}
	}
	return flags
}

func sameFactMaterial(a, b model.OpenQuestion) bool {
	return a.Type == b.Type &&
		a.Answer == b.Answer &&
		a.Evidence == b.Evidence &&
		a.Commit == b.Commit &&
		a.Status == b.Status &&
		a.Confidence == b.Confidence &&
		pathKey(a.CitedPaths) == pathKey(b.CitedPaths)
}
