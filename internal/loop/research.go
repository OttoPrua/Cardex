package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/workspace"
)

// commitDiff is the two-commit comparison workspace.Manager does not provide yet.
// from is the attempt base recorded at dispatch; to is the integration branch HEAD.
type commitDiff interface {
	CompareCommits(ctx context.Context, repo, from, to string) (workspace.Diff, error)
}

// integrationHead is the integration-branch HEAD read workspace.Manager does not provide yet.
type integrationHead interface {
	Head(ctx context.Context, repo, ref string) (string, error)
}

func (d Deps) repoPath(ctx context.Context, obj model.Objective) (string, error) {
	if d.Store == nil || obj.Project == "" || d.WS == nil {
		return "", nil
	}
	p, err := d.Store.GetProject(ctx, obj.Project)
	if err != nil {
		return "", err
	}
	return p.RepoPath, nil
}

func (d Deps) dispatchResearch(ctx context.Context, obj model.Objective) error {
	if obj.Mode != model.ModeAuto {
		return nil
	}
	nodes, err := d.Store.ListNodes(ctx, obj.ID)
	if err != nil {
		return err
	}
	var cards []model.Card
	for _, node := range nodes {
		if !slices.ContainsFunc(node.OpenQuestions, func(q model.OpenQuestion) bool { return q.Type == model.OQFact && q.Status == model.OQOpen }) {
			continue
		}
		if cards == nil {
			cards, err = d.Store.ListStepCards(ctx, obj.ID)
			if err != nil {
				return err
			}
		}
		if unfinishedResearch(cards, node.ID) {
			continue
		}
		reused := false
		for i := range node.OpenQuestions {
			q := &node.OpenQuestions[i]
			if q.Type != model.OQFact || q.Status != model.OQOpen || q.Asks > 0 {
				continue
			}
			fk := objectiveFactKey(node, q.Text)
			if fk == "" {
				continue
			}
			fact, found, err := d.Store.GetObjectiveFact(ctx, obj.ID, fk)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			if fact.Status == "answered" && strings.TrimSpace(fact.Answer) != "" {
				q.Answer = fact.Answer
				q.Evidence = fact.Evidence
				q.CitedPaths = append([]string{}, fact.CitedPaths...)
				q.Confidence = fact.Confidence
				q.Commit = fact.Commit
				q.Status = model.OQAnswered
				reused = true
			} else if fact.Status == "researching" && hasActiveCard(cards, fact.SourceCardID) {
				q.Status = model.OQResearching
				reused = true
			}
		}
		groups := groupFacts(node.OpenQuestions)
		if len(groups) == 0 {
			if reused {
				if err := d.Store.UpdateNode(ctx, &node); err != nil {
					return err
				}
			}
			continue
		}
		allowed, err := d.designDispatchAllowed(ctx, obj, node, cards, model.KindResearch, false)
		if err != nil {
			return err
		}
		if !allowed {
			if reused {
				if err := d.Store.UpdateNode(ctx, &node); err != nil {
					return err
				}
			}
			continue
		}
		if err := d.Store.WithWriteTx(ctx, func(ctx context.Context) error {
			var firstCardID string
			for _, g := range groups {
				body := researchBody(g.items)
				card := &model.Card{
					Objective: obj.ID,
					Node:      node.ID,
					Kind:      model.KindResearch,
					Title:     "研究 " + node.ID,
					Body:      body,
					Tier:      g.tier,
					Status:    model.CardReady,
				}
				if g.web {
					card.Requires = []string{"web"}
				}
				if err := d.addCard(ctx, obj, card); err != nil {
					return err
				}
				if firstCardID == "" {
					firstCardID = card.ID
				}
				ids := make([]string, len(g.items))
				for i, q := range g.items {
					ids[i] = q.ID
					for j := range node.OpenQuestions {
						if node.OpenQuestions[j].ID == q.ID {
							node.OpenQuestions[j].Status = model.OQResearching
						}
					}
					if fk := objectiveFactKey(node, q.Text); fk != "" {
						if err := d.Store.UpsertObjectiveFact(ctx, model.ObjectiveFact{
							ObjectiveID:  obj.ID,
							FactKey:      fk,
							QuestionText: q.Text,
							SourceNodeID: node.ID,
							SourceCardID: card.ID,
							Status:       "researching",
						}); err != nil {
							return err
						}
					}
				}
				raw, err := json.Marshal(ids)
				if err != nil {
					return err
				}
				if err := d.noteEvent(ctx, "card:"+card.ID, evResearch, raw); err != nil {
					return err
				}
			}
			if firstCardID != "" {
				if err := d.Store.AppendEvent(ctx, &model.Event{
					Entity: "node:" + node.ID,
					Type:   designDispatched,
					TS:     clockFrom(ctx),
					Data:   designEventCard(firstCardID),
				}); err != nil {
					return err
				}
			}
			return d.Store.UpdateNode(ctx, &node)
		}); err != nil {
			return err
		}
		cards, err = d.Store.ListStepCards(ctx, obj.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func (d Deps) absorbResearch(ctx context.Context, obj model.Objective, card model.Card, text, base string) error {
	node, err := d.Store.GetNode(ctx, card.Node)
	if err != nil {
		return err
	}
	ids, err := d.researchIDs(ctx, card)
	if err != nil {
		return err
	}
	blocks := parseFactSection(splitSections(text)["事实"])
	type sharedUpdate struct {
		factKey  string
		q        model.OpenQuestion
		answered bool
	}
	var updates []sharedUpdate
	for _, id := range ids {
		b, ok := blocks[id]
		if !ok {
			b = factBlock{}
		}
		for i := range node.OpenQuestions {
			if node.OpenQuestions[i].ID != id {
				continue
			}
			applyBlock(&node.OpenQuestions[i], b, base)
			if fk := objectiveFactKey(node, node.OpenQuestions[i].Text); fk != "" {
				answered := node.OpenQuestions[i].Status == model.OQAnswered && strings.TrimSpace(node.OpenQuestions[i].Answer) != ""
				updates = append(updates, sharedUpdate{factKey: fk, q: node.OpenQuestions[i], answered: answered})
			}
		}
	}
	if err := d.Store.UpdateNode(ctx, &node); err != nil {
		return err
	}
	if len(updates) > 0 {
		siblings, err := d.Store.ListNodes(ctx, obj.ID)
		if err != nil {
			return err
		}
		for _, u := range updates {
			if u.answered {
				if err := d.Store.UpsertObjectiveFact(ctx, model.ObjectiveFact{
					ObjectiveID:  obj.ID,
					FactKey:      u.factKey,
					QuestionText: u.q.Text,
					Answer:       u.q.Answer,
					Evidence:     u.q.Evidence,
					CitedPaths:   append([]string{}, u.q.CitedPaths...),
					Confidence:   u.q.Confidence,
					Commit:       u.q.Commit,
					SourceNodeID: node.ID,
					SourceCardID: card.ID,
					Status:       "answered",
				}); err != nil {
					return err
				}
			} else {
				if err := d.Store.DeleteResearchingObjectiveFact(ctx, obj.ID, u.factKey, card.ID); err != nil {
					return err
				}
			}
			if !strings.HasPrefix(u.factKey, "obj:") {
				continue
			}
			for _, sib := range siblings {
				if sib.ID == node.ID {
					continue
				}
				dirty := false
				for j := range sib.OpenQuestions {
					sq := &sib.OpenQuestions[j]
					if sq.Type != model.OQFact || objectiveFactKey(sib, sq.Text) != u.factKey {
						continue
					}
					if u.answered && (sq.Status == model.OQResearching || sq.Status == model.OQOpen) {
						sq.Answer = u.q.Answer
						sq.Evidence = u.q.Evidence
						sq.CitedPaths = append([]string{}, u.q.CitedPaths...)
						sq.Confidence = u.q.Confidence
						sq.Commit = u.q.Commit
						sq.Status = model.OQAnswered
						dirty = true
					} else if !u.answered && sq.Status == model.OQResearching {
						sq.Status = model.OQOpen
						dirty = true
					}
				}
				if dirty {
					if err := d.Store.UpdateNode(ctx, &sib); err != nil {
						return err
					}
				}
			}
		}
	}
	fresh, err := d.Store.GetCard(ctx, card.ID)
	if err != nil {
		return err
	}
	if fresh.Status != model.CardDone && fresh.Status != model.CardMerged && fresh.Status != model.CardMergeQueued {
		fresh.Status = model.CardDone
		if err := d.Store.UpdateCard(ctx, &fresh); err != nil {
			return err
		}
	}
	if node.Status == model.NodeFrozen {
		return nil
	}
	return d.markAbsorbed(ctx, card.ID, nil)
}

func (d Deps) researchIDs(ctx context.Context, card model.Card) ([]string, error) {
	ev, err := d.Store.ListEntityEvents(ctx, "card:"+card.ID, evResearch)
	if err != nil {
		return nil, err
	}
	for _, e := range ev {
		if e.Type != evResearch || len(e.Data) == 0 {
			continue
		}
		var ids []string
		if err := json.Unmarshal(e.Data, &ids); err != nil {
			return nil, err
		}
		return ids, nil
	}
	return questionIDsInBody(card.Body), nil
}

func (d Deps) markStale(ctx context.Context, obj model.Objective, n *model.DesignNode) error {
	if d.WS == nil {
		return nil
	}
	heads, headOK := d.WS.(integrationHead)
	diffs, diffOK := d.WS.(commitDiff)
	if !headOK || !diffOK {
		return nil
	}
	citedFact := func(q model.OpenQuestion) bool {
		return q.Type == model.OQFact && q.Commit != "" && len(q.CitedPaths) > 0 && (q.Status == model.OQAnswered || q.Status == model.OQStale)
	}
	if !slices.ContainsFunc(n.OpenQuestions, citedFact) {
		return nil
	}
	repo, err := d.repoPath(ctx, obj)
	if err != nil || repo == "" {
		return err
	}
	head, err := heads.Head(ctx, repo, obj.IntegrationBranch)
	if err != nil || head == "" {
		return err
	}
	cache := map[string]map[string]bool{}
	for i, q := range n.OpenQuestions {
		if !citedFact(q) {
			continue
		}
		files, ok := cache[q.Commit]
		if !ok {
			diff, err := diffs.CompareCommits(ctx, repo, q.Commit, head)
			if err != nil {
				return err
			}
			files = map[string]bool{}
			for _, f := range diff.Files {
				files[normPath(f)] = true
			}
			cache[q.Commit] = files
		}
		for _, p := range q.CitedPaths {
			if files[normPath(p)] {
				n.OpenQuestions[i].Status = model.OQStale
				break
			}
		}
	}
	return nil
}

func (d Deps) harvested(ctx context.Context, card model.Card) (string, string, model.Outcome, string, error) {
	if d.Store == nil {
		return "", "", "", "", nil
	}
	attempts, err := d.Store.ListAttempts(ctx, card.ID)
	if err != nil {
		return "", "", "", "", err
	}
	cur := currentAttempt(attempts)
	if cur == nil {
		return "", "", "", "", nil
	}
	text, err := attemptResult(cur.Worktree)
	if err != nil {
		return "", "", "", "", err
	}
	return text, cur.BaseCommit, cur.Outcome, cur.ID, nil
}

// currentAttempt is the attempt under disposal: the highest index.
// A missing result file does not fall through to an older attempt.
func currentAttempt(attempts []model.Attempt) *model.Attempt {
	var best *model.Attempt
	for i := range attempts {
		if best == nil || attempts[i].Index > best.Index {
			cp := attempts[i]
			best = &cp
		}
	}
	return best
}

func attemptResult(worktree string) (string, error) {
	wt := strings.TrimSpace(worktree)
	if wt == "" {
		return "", nil
	}
	raw, err := os.ReadFile(filepath.Join(wt, ".cardex-result.md"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return string(raw), nil
}

func (d Deps) factList(ctx context.Context, obj model.Objective, node model.DesignNode) ([]model.OpenQuestion, error) {
	dir, ok, err := d.rootDirection(ctx, obj.ID)
	if err != nil {
		return nil, err
	}
	var out []model.OpenQuestion
	seen := map[string]bool{}
	add := func(q model.OpenQuestion) {
		if q.Type != model.OQFact || q.ID == "" || seen[q.ID] {
			return
		}
		seen[q.ID] = true
		out = append(out, q)
	}
	if ok {
		if err := d.markStale(ctx, obj, &dir); err != nil {
			return nil, err
		}
		if err := d.Store.UpdateNode(ctx, &dir); err != nil {
			return nil, err
		}
		for _, q := range dir.OpenQuestions {
			if q.ID == "Q0" {
				add(q)
			}
		}
	}
	for _, q := range node.OpenQuestions {
		add(q)
	}
	return out, nil
}

func summaryBody(intro string, facts []model.OpenQuestion) (string, error) {
	marked := make([]model.OpenQuestion, 0, len(facts))
	for _, q := range facts {
		marked = append(marked, markSummary(q))
	}
	if marked == nil {
		marked = []model.OpenQuestion{}
	}
	raw, err := json.Marshal(marked)
	if err != nil {
		return "", err
	}
	return intro + "\n## 事实摘要\n" + string(raw) + "\n", nil
}

func normPath(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	return p
}

var relativeFactPronouns = []string{
	"本模块", "该模块", "当前模块",
	"本节点", "该节点", "当前节点",
	"该接口", "本接口", "此接口",
	"本文件", "该文件", "当前文件",
	"本组件", "该组件", "当前组件",
	"这里",
	"this module", "current module", "this component", "this file", "this endpoint", "this node",
}

func objectiveFactKey(node model.DesignNode, text string) string {
	norm := dedupKey(text)
	if norm == "" {
		return ""
	}
	low := strings.ToLower(norm)
	for _, p := range relativeFactPronouns {
		if strings.Contains(low, p) {
			return "node:" + node.ID + ":" + norm
		}
	}
	return "obj:" + norm
}

func hasActiveCard(cards []model.Card, id string) bool {
	if id == "" {
		return false
	}
	for _, c := range cards {
		if c.ID == id {
			return !terminalCard(c.Status)
		}
	}
	return false
}
