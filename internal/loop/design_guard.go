package loop

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

const (
	designDispatched        = "loop.design_dispatched"
	designRound             = "loop.design_round"
	designResumed           = "loop.design_resumed"
	designHeld              = "loop.design_held"
	designRate              = "design_rate_limit"
	designLimit             = "design_round_limit"
	designStagnant          = "design_stagnant"
	designQuestionsOverflow = "open_questions_overflow"
	designNodesLimit        = "design_max_nodes"
	designWindow            = 10 * time.Minute
)

type designRoundRecord struct {
	Card     string `json:"card"`
	Progress bool   `json:"progress"`
	Summary  string `json:"summary,omitempty"`
}

func designEventCard(id string) json.RawMessage {
	data, _ := json.Marshal(designRoundRecord{Card: id})
	return data
}

func designCardTitle(node model.DesignNode, prefix string) string {
	title := prefix + " " + string(node.Layer) + " " + node.ID
	if node.Title != "" {
		title += " " + node.Title
	}
	return title
}

func pausedDesign(cards []model.Card, nodeID string) bool {
	for _, card := range cards {
		if card.Node == nodeID && !card.StrictComparison() && card.Kind == model.KindDesign && card.Status == model.CardPaused {
			return true
		}
	}
	return false
}

func (d Deps) designSystemPaused(ctx context.Context, cards []model.Card, nodeID string) (bool, error) {
	for _, card := range cards {
		if card.Node == nodeID && !card.StrictComparison() && card.Status == model.CardPaused && systemNodePauseSubject(card) {
			if paused, err := d.nodePauseOpen(ctx, card.ID); paused || err != nil {
				return paused, err
			}
		}
	}
	return false, nil
}

func (d Deps) designDispatchAllowed(ctx context.Context, obj model.Objective, node model.DesignNode, cards []model.Card, kind model.CardKind, approvedReopen bool) (bool, error) {
	return d.designDispatchAllowedExcluding(ctx, obj, node, cards, kind, approvedReopen, "")
}

func (d Deps) designDispatchAllowedExcluding(ctx context.Context, obj model.Objective, node model.DesignNode, cards []model.Card, kind model.CardKind, approvedReopen bool, excludeCardID string) (bool, error) {
	if excludeCardID != "" {
		filtered := make([]model.Card, 0, len(cards))
		for _, c := range cards {
			if c.ID != excludeCardID {
				filtered = append(filtered, c)
			}
		}
		cards = filtered
	}
	if node.DesignHoldReason != "" || (excludeCardID == "" && activeWork(cards, node.ID)) || (kind == model.KindDesign && pausedDesign(cards, node.ID)) {
		return false, nil
	}
	if approvedReopen {
		return true, nil
	}
	if paused, err := d.designSystemPaused(ctx, cards, node.ID); paused || err != nil {
		return false, err
	}
	questions, err := d.Store.ListQuestions(ctx, obj.ID)
	if err != nil {
		return false, err
	}
	for _, q := range questions {
		if q.Scope == node.ID && q.Kind == model.QuestionBreaker && strings.TrimSpace(q.Answer) == "" {
			return false, nil
		}
	}
	events, err := d.Store.EntityEventSequence(ctx, "node:"+node.ID)
	if err != nil {
		return false, err
	}
	rounds := 0
	generation := designGeneration(events)
	now := clockFrom(ctx)
	dispatched := map[string]bool{}
	for i, e := range events {
		if e.Type != designDispatched {
			continue
		}
		var r designRoundRecord
		if json.Unmarshal(e.Data, &r) == nil {
			dispatched[r.Card] = true
		}
		if i >= generation {
			rounds++
		}
	}
	if generation == 0 {
		for _, card := range cards {
			if card.Node == node.ID && card.Kind == model.KindDesign && !card.StrictComparison() && !dispatched[card.ID] {
				rounds++
			}
		}
	}
	if rounds >= 6 {
		return false, d.holdDesign(ctx, &node, designLimit)
	}
	if !boundedResearchRecheck(node, kind) && recentDesignDispatches(events, now) >= 3 {
		return false, d.holdDesign(ctx, &node, designRate)
	}
	s := &snap{attempts: map[string][]model.Attempt{}}
	for _, card := range cards {
		if card.Node != node.ID || card.StrictComparison() {
			continue
		}
		attempts, err := d.Store.ListAttempts(ctx, card.ID)
		if err != nil {
			return false, err
		}
		if card.Status == model.CardMerged || len(attempts) > 0 {
			events, err := d.Store.ListEvents(ctx, "card:"+card.ID)
			if err != nil {
				return false, err
			}
			s.events = append(s.events, events...)
		}
		s.cards = append(s.cards, card)
		s.attempts[card.ID] = attempts
	}
	st := step{snap: s, now: now, cfg: LoadConfig(HomeFrom(ctx))}
	_, tripped := EvaluateBreaker(st.breakerInput(node.ID))
	return !tripped, nil
}

func boundedResearchRecheck(node model.DesignNode, kind model.CardKind) bool {
	if kind != model.KindResearch {
		return false
	}
	found := false
	for _, q := range node.OpenQuestions {
		if q.Type != model.OQFact || q.Status != model.OQOpen {
			continue
		}
		if q.Asks == 0 {
			return false
		}
		found = true
	}
	return found
}

func designGeneration(events []model.Event) int {
	since := 0
	for i, e := range events {
		if e.Type == evReopenUsed || e.Type == designResumed {
			since = i + 1
		}
	}
	return since
}

func recentDesignDispatches(events []model.Event, now time.Time) int {
	n := 0
	for _, e := range events {
		if e.Type == designDispatched && e.TS.After(now.Add(-designWindow)) {
			n++
		}
	}
	return n
}

func designHoldQuestion(node model.DesignNode) model.Question {
	return model.Question{Objective: node.Objective, Scope: node.ID, ScopeKind: "node", Kind: model.QuestionBreaker,
		Text: "设计停派: " + node.DesignHoldReason, Options: []string{"恢复", "保持暂停"}}
}

func (d Deps) holdDesign(ctx context.Context, node *model.DesignNode, reason string) error {
	if node.DesignHoldReason != "" {
		return nil
	}
	node.DesignHoldReason = reason
	if err := d.Store.UpdateNode(ctx, node); err != nil {
		return err
	}
	q := designHoldQuestion(*node)
	if err := d.Store.CreateQuestion(ctx, &q); err != nil {
		return err
	}
	return d.Store.AppendEvent(ctx, &model.Event{Entity: "node:" + node.ID, Type: designHeld, Data: designEventCard(q.ID)})
}

func (d Deps) resumeDesign(ctx context.Context, node *model.DesignNode, questions []model.Question) error {
	want := designHoldQuestion(*node)
	events, err := d.Store.EntityEventSequence(ctx, "node:"+node.ID)
	if err != nil {
		return err
	}
	var hold designRoundRecord
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == designHeld {
			if err := json.Unmarshal(events[i].Data, &hold); err != nil {
				return err
			}
			break
		}
	}
	var current model.Question
	for _, q := range questions {
		if q.ID == hold.Card && q.Scope == node.ID && q.Kind == want.Kind && q.Text == want.Text {
			if q.Answer == "" {
				_, err := d.questions().Create(ctx, want)
				return err
			}
			current = q
		}
	}
	if current.Answer != "恢复" {
		return nil
	}
	return d.Store.WithWriteTx(ctx, func(ctx context.Context) error {
		if node.DesignHoldReason == designRate {
			if recentDesignDispatches(events, clockFrom(ctx)) >= 3 {
				return nil
			}
		} else if err := d.Store.AppendEvent(ctx, &model.Event{Entity: "node:" + node.ID, Type: designResumed, TS: clockFrom(ctx)}); err != nil {
			return err
		}
		node.DesignHoldReason = ""
		return d.Store.UpdateNode(ctx, node)
	})
}

func (d Deps) recordDesignRound(ctx context.Context, node model.DesignNode, cardID, result string, progress bool) error {
	events, err := d.Store.EntityEventSequence(ctx, "node:"+node.ID)
	if err != nil {
		return err
	}
	generation := designGeneration(events)
	streak := 0
	for _, e := range events[generation:] {
		if e.Type != designRound {
			continue
		}
		var round designRoundRecord
		if json.Unmarshal(e.Data, &round) != nil {
			continue
		}
		if round.Card == cardID {
			return nil
		}
		if round.Progress {
			streak = 0
		} else {
			streak++
		}
	}
	sections := splitSections(result)
	var summary []string
	for _, name := range []string{"结论", "设计", "可冻结"} {
		if body := strings.TrimSpace(sections[name]); body != "" {
			summary = append(summary, name+"： "+body)
		}
	}
	data, err := json.Marshal(designRoundRecord{Card: cardID, Progress: progress, Summary: strings.Join(summary, "\n")})
	if err != nil {
		return err
	}
	if err := d.Store.AppendEvent(ctx, &model.Event{Entity: "node:" + node.ID, Type: designRound, TS: clockFrom(ctx), Data: data}); err != nil {
		return err
	}
	if !progress && streak >= 1 && (node.Status == model.NodeDrafting || node.Status == model.NodeReopened) {
		return d.holdDesign(ctx, &node, designStagnant)
	}
	return nil
}

// LatestDesignSummary returns the last absorbed design round's conclusion.
func LatestDesignSummary(ctx context.Context, db *store.Store, nodeID string) (string, error) {
	events, err := db.EntityEventSequence(ctx, "node:"+nodeID)
	if err != nil {
		return "", err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != designRound {
			continue
		}
		var round designRoundRecord
		if err := json.Unmarshal(events[i].Data, &round); err != nil {
			return "", err
		}
		return round.Summary, nil
	}
	return "", nil
}
