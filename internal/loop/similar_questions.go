package loop

import (
	"sort"
	"strings"
	"unicode"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	similarReasonExact         = "exact"
	similarReasonNearDuplicate = "near_duplicate"
	similarReasonTokenOverlap  = "token_overlap"
	similarTokenDiceMin        = 0.67
	similarTokenOverlapMin     = 2
)

// QuestionSimilarity is a deterministic, local comparison of two question texts.
// It does not call a model and does not change stored questions.
type QuestionSimilarity struct {
	Similar bool    `json:"similar"`
	Score   float64 `json:"score"`
	Reason  string  `json:"reason,omitempty"`
}

// SimilarQuestionRef identifies one open question in a similar group.
type SimilarQuestionRef struct {
	Objective string                   `json:"objective"`
	Node      string                   `json:"node"`
	ID        string                   `json:"id"`
	Text      string                   `json:"text"`
	Type      model.OpenQuestionType   `json:"type,omitempty"`
	Status    model.OpenQuestionStatus `json:"status,omitempty"`
}

// SimilarQuestionGroup is a conservative clique of similar open questions.
// Scope is "node" when every member is on the same design node, otherwise "objective".
type SimilarQuestionGroup struct {
	Scope     string               `json:"scope"`
	Objective string               `json:"objective"`
	Node      string               `json:"node,omitempty"`
	Reason    string               `json:"reason"`
	Score     float64              `json:"score"`
	Questions []SimilarQuestionRef `json:"questions"`
}

// SimilarQuestionReport is the read-only grouping of similar open questions.
type SimilarQuestionReport struct {
	Groups []SimilarQuestionGroup `json:"groups"`
	Counts similarQuestionCounts  `json:"counts"`
}

type similarQuestionCounts struct {
	Groups    int `json:"groups"`
	Questions int `json:"questions"`
}

// CompareOpenQuestionText reports whether two question texts are similar.
// Exact and P1 near-duplicate matches reuse dedupKey and nearDuplicateQuestion.
// Remaining pairs use content-token overlap after local synonym and frame folding.
func CompareOpenQuestionText(a, b string) QuestionSimilarity {
	ka, kb := dedupKey(a), dedupKey(b)
	if ka == "" || kb == "" {
		return QuestionSimilarity{}
	}
	if ka == kb {
		return QuestionSimilarity{Similar: true, Score: 1, Reason: similarReasonExact}
	}
	if nearDuplicateQuestion(a, b) {
		return QuestionSimilarity{Similar: true, Score: questionBigramDice(a, b), Reason: similarReasonNearDuplicate}
	}
	ca, cb := canonicalQuestionText(a), canonicalQuestionText(b)
	if ca != "" && cb != "" && (ca == cb || nearDuplicateQuestion(ca, cb)) {
		score := 1.0
		if ca != cb {
			score = questionBigramDice(ca, cb)
		}
		return QuestionSimilarity{Similar: true, Score: score, Reason: similarReasonNearDuplicate}
	}
	ta, tb := questionContentTokens(a), questionContentTokens(b)
	score, overlap := tokenDice(ta, tb)
	if overlap >= similarTokenOverlapMin && score >= similarTokenDiceMin && distinctiveOverlap(ta, tb) {
		return QuestionSimilarity{Similar: true, Score: score, Reason: similarReasonTokenOverlap}
	}
	return QuestionSimilarity{Score: score}
}

// GroupSimilarOpenQuestions clusters active open questions within each node and
// across nodes of the same objective. Unrelated objectives stay separate.
// Stored questions are only read.
func GroupSimilarOpenQuestions(nodes []model.DesignNode) SimilarQuestionReport {
	byObjective := map[string][]model.DesignNode{}
	order := make([]string, 0)
	for _, n := range nodes {
		if _, ok := byObjective[n.Objective]; !ok {
			order = append(order, n.Objective)
		}
		byObjective[n.Objective] = append(byObjective[n.Objective], n)
	}
	sort.Strings(order)

	var groups []SimilarQuestionGroup
	seen := map[string]struct{}{}
	for _, objective := range order {
		objNodes := byObjective[objective]
		sort.Slice(objNodes, func(i, j int) bool { return objNodes[i].ID < objNodes[j].ID })
		var objectiveRefs []SimilarQuestionRef
		for _, n := range objNodes {
			refs := activeQuestionRefs(n)
			objectiveRefs = append(objectiveRefs, refs...)
			for _, g := range cliqueSimilarGroups(refs, "node") {
				groups = append(groups, g)
				for _, q := range g.Questions {
					seen[q.Objective+"\x00"+q.Node+"\x00"+q.ID] = struct{}{}
				}
			}
		}
		for _, g := range cliqueSimilarGroups(objectiveRefs, "objective") {
			if similarGroupNodeCount(g) < 2 {
				continue
			}
			groups = append(groups, g)
			for _, q := range g.Questions {
				seen[q.Objective+"\x00"+q.Node+"\x00"+q.ID] = struct{}{}
			}
		}
	}
	if groups == nil {
		groups = []SimilarQuestionGroup{}
	}
	return SimilarQuestionReport{
		Groups: groups,
		Counts: similarQuestionCounts{Groups: len(groups), Questions: len(seen)},
	}
}

func activeQuestionRefs(n model.DesignNode) []SimilarQuestionRef {
	out := make([]SimilarQuestionRef, 0, len(n.OpenQuestions))
	for _, q := range n.OpenQuestions {
		if q.Status == model.OQAnswered {
			continue
		}
		if strings.TrimSpace(q.Text) == "" {
			continue
		}
		out = append(out, SimilarQuestionRef{
			Objective: n.Objective,
			Node:      n.ID,
			ID:        q.ID,
			Text:      q.Text,
			Type:      q.Type,
			Status:    q.Status,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func cliqueSimilarGroups(refs []SimilarQuestionRef, scope string) []SimilarQuestionGroup {
	used := make([]bool, len(refs))
	var groups []SimilarQuestionGroup
	for i := range refs {
		if used[i] {
			continue
		}
		members := []int{i}
		reason := ""
		score := 1.0
		for j := i + 1; j < len(refs); j++ {
			if used[j] {
				continue
			}
			ok := true
			pairReason := ""
			pairScore := 1.0
			for _, m := range members {
				sim := CompareOpenQuestionText(refs[m].Text, refs[j].Text)
				if !sim.Similar {
					ok = false
					break
				}
				if pairReason == "" || sim.Score < pairScore {
					pairReason = sim.Reason
					pairScore = sim.Score
				}
			}
			if !ok {
				continue
			}
			members = append(members, j)
			if reason == "" || pairScore < score {
				reason = pairReason
				score = pairScore
			}
		}
		if len(members) < 2 {
			continue
		}
		group := SimilarQuestionGroup{
			Scope:     scope,
			Objective: refs[i].Objective,
			Reason:    reason,
			Score:     score,
			Questions: make([]SimilarQuestionRef, 0, len(members)),
		}
		if scope == "node" {
			group.Node = refs[i].Node
		}
		for _, m := range members {
			used[m] = true
			group.Questions = append(group.Questions, refs[m])
		}
		groups = append(groups, group)
	}
	return groups
}

func similarGroupNodeCount(g SimilarQuestionGroup) int {
	seen := map[string]struct{}{}
	for _, q := range g.Questions {
		seen[q.Node] = struct{}{}
	}
	return len(seen)
}

func questionBigramDice(a, b string) float64 {
	ca, cb := normalizeQuestionCompact(a), normalizeQuestionCompact(b)
	if ca == "" || cb == "" {
		return 0
	}
	if ca == cb {
		return 1
	}
	ga, gb := questionGrams(ca), questionGrams(cb)
	if len(ga) == 0 || len(gb) == 0 {
		return 0
	}
	inter := 0
	for g := range ga {
		if _, ok := gb[g]; ok {
			inter++
		}
	}
	total := len(ga) + len(gb)
	if total == 0 {
		return 0
	}
	return float64(2*inter) / float64(total)
}

func canonicalQuestionText(text string) string {
	s := strings.ToLower(dedupKey(text))
	if s == "" {
		return ""
	}
	for _, pair := range questionSynonymFolds {
		s = strings.ReplaceAll(s, pair.from, pair.to)
	}
	var b strings.Builder
	for _, r := range s {
		if questionStopRune(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func questionContentTokens(text string) map[string]struct{} {
	s := canonicalQuestionText(text)
	for _, frame := range questionFramePhrases {
		s = strings.ReplaceAll(s, frame, " ")
	}
	out := map[string]struct{}{}
	var latin []rune
	var han []rune
	flushLatin := func() {
		if len(latin) == 0 {
			return
		}
		word := stemQuestionWord(string(latin))
		latin = latin[:0]
		if word == "" || questionStopWord(word) || questionFrameWord(word) {
			return
		}
		out[word] = struct{}{}
	}
	flushHan := func() {
		if len(han) == 0 {
			return
		}
		run := han
		han = nil
		if len(run) == 1 {
			tok := string(run)
			if !questionGenericToken(tok) {
				out[tok] = struct{}{}
			}
			return
		}
		for i := 0; i < len(run)-1; i++ {
			tok := string(run[i : i+2])
			if questionGenericToken(tok) {
				continue
			}
			out[tok] = struct{}{}
		}
	}
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			flushLatin()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			latin = append(latin, unicode.ToLower(r))
		default:
			flushLatin()
			flushHan()
		}
	}
	flushLatin()
	flushHan()
	return out
}

func tokenDice(a, b map[string]struct{}) (float64, int) {
	if len(a) == 0 || len(b) == 0 {
		return 0, 0
	}
	inter := 0
	for tok := range a {
		if _, ok := b[tok]; ok {
			inter++
		}
	}
	return float64(2*inter) / float64(len(a)+len(b)), inter
}

func distinctiveOverlap(a, b map[string]struct{}) bool {
	for tok := range a {
		if _, ok := b[tok]; !ok {
			continue
		}
		if !questionGenericToken(tok) {
			return true
		}
	}
	return false
}

func stemQuestionWord(word string) string {
	if len(word) > 4 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") {
		return strings.TrimSuffix(word, "s")
	}
	return word
}

func questionStopRune(r rune) bool {
	switch r {
	case '的', '了', '吗', '呢', '吧', '啊', '呀', '着', '过', '该':
		return true
	default:
		return false
	}
}

func questionStopWord(word string) bool {
	_, ok := questionStopWords[word]
	return ok
}

func questionFrameWord(word string) bool {
	_, ok := questionFrameWords[word]
	return ok
}

func questionGenericToken(tok string) bool {
	_, ok := questionGenericTokens[tok]
	return ok
}

var questionSynonymFolds = []struct{ from, to string }{
	{"可不可以", "是否"},
	{"是否可以", "是否"},
	{"能不能", "是否"},
	{"currently", "current"},
	{"怎样", "如何"},
	{"怎么", "如何"},
	{"目前", "当前"},
	{"现在", "当前"},
}

var questionFramePhrases = []string{
	"如何", "什么", "多少", "是否", "哪个", "哪些", "应该", "需要", "请问",
}

var questionStopWords = map[string]struct{}{
	"a": {}, "an": {}, "the": {}, "to": {}, "of": {}, "for": {}, "in": {}, "on": {},
	"at": {}, "by": {}, "with": {}, "from": {}, "and": {}, "or": {}, "be": {},
	"is": {}, "are": {}, "was": {}, "were": {}, "been": {}, "being": {},
	"do": {}, "does": {}, "did": {}, "can": {}, "could": {}, "should": {},
	"would": {}, "will": {}, "shall": {}, "may": {}, "might": {}, "must": {},
	"please": {},
}

var questionFrameWords = map[string]struct{}{
	"what": {}, "how": {}, "which": {}, "why": {}, "when": {}, "where": {},
	"who": {}, "whom": {}, "whose": {},
}

var questionGenericTokens = map[string]struct{}{
	"设置": {}, "配置": {}, "实现": {}, "设计": {}, "模块": {}, "系统": {},
	"问题": {}, "处理": {}, "使用": {}, "进行": {},
	"set": {}, "config": {}, "configure": {}, "implement": {}, "design": {},
	"module": {}, "system": {}, "question": {}, "handle": {}, "use": {},
}
