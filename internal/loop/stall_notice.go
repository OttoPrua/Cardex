package loop

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/notify"
	"github.com/OttoPrua/Cardex/internal/stallwake"
)

const stallQuestionText = "breaker: " + model.StallBreakerReason

// A question and its episode are stored in the same DevStep transaction.
// An answer must not reopen the same episode on the next tick. A new anchor
// gets its own question and doesn't inherit the previous answer.
func (st *step) openStallQuestion(node string, in BreakerInput) error {
	anchor := stallAnchorKey(in, in.Attempts)
	notice := model.StallNotice{
		Objective: st.snap.obj.ID, Node: node, Episode: model.StallBreakerReason + "\n" + anchor,
		Anchor: anchor, AnchorKind: "first attempt", Spend: in.Spend,
	}
	if !in.MergeAt.IsZero() {
		notice.AnchorKind = "last merge_success"
	}
	// The local replacement itself can survive even if there is no usable
	// outbox record. Dedup only when the operator can see a matching question.
	localOnly := false
	for _, q := range st.snap.questions {
		if q.Objective == notice.Objective && q.Scope == node && q.StallWakeEpisode() == notice.Episode {
			if q.HasStallBreakerShape() {
				return nil
			}
			localOnly = true
		}
	}
	hadEpisode := false
	evidence, historyErr := stallwake.Parse(st.snap.events)
	for _, ev := range st.snap.events {
		if ev.Entity != model.StallNoticeEntity {
			continue
		}
		if ev.Type != model.EventStallNotice {
			continue
		}
		var prior model.StallNotice
		if json.Unmarshal(ev.Data, &prior) != nil || !prior.HasIdentity() {
			if prior.Objective == notice.Objective && prior.Node == node && prior.Episode == notice.Episode {
				localOnly = true
			}
			continue
		}
		if prior.Objective != notice.Objective || prior.Node != node {
			continue
		}
		hadEpisode = true
		if prior.Episode == notice.Episode {
			if st.hasStallOperatorQuestion(prior) {
				return nil
			}
			// Missing or edited local questions must not stop operations.
			// But an orphaned record cannot grant a new external route.
			localOnly = true
		}
	}
	// A surviving question hold must not mint a new external grant even
	// if the original provenance marker and creation record went missing.
	for _, q := range st.snap.questions {
		if !hadEpisode && q.Objective == notice.Objective && q.Scope == node && q.HasStallBreakerShape() &&
			q.StallWakeEpisode() == "" && evidence.Protects(q.ID) {
			if q.Answer == "" {
				return nil // the operator already has a local answerable row
			}
			localOnly = true
		}
	}
	// Adopt an existing pre-upgrade question without waking its receiver
	// a second time. If answered, require the old replan ledger to tie it
	// to the still-active stall anchor.
	// Bad history cannot prove an old question was adopted, but it also
	// cannot prevent creating a marked, locally answerable question.
	// The scheduler independently holds external stall delivery.
	if !localOnly && !hadEpisode && historyErr == nil {
		consumed := st.triggerConsumed(node, "breaker", st.breakerKey(node, model.StallBreakerReason))
		for _, q := range st.snap.questions {
			if q.Objective == notice.Objective && q.Scope == node && evidence.Classify(q, false) == stallwake.LegacyStall &&
				(q.Answer == "" || consumed) {
				notice.Question, notice.Legacy = q.ID, true
				break
			}
		}
	}
	if notice.Question == "" {
		id, err := st.openFreshQuestionWithWake(model.QuestionBreaker, node, "node", stallQuestionText, true, notice.Episode, false)
		if err != nil {
			return err
		}
		if localOnly {
			// The hold is another durable provenance fact: even if the
			// row marker later disappears, this recovery was never granted
			// an external route.
			return st.event(model.StallNoticeEntity, model.EventStallWakeRouteHeld, model.StallQuestionHoldKey(id))
		}
		notice.Question = id
		notice.Destinations = st.stallDestinations(id)
	}
	return st.event(model.StallNoticeEntity, model.EventStallNotice, notice)
}

func (st *step) hasStallOperatorQuestion(prior model.StallNotice) bool {
	for _, q := range st.snap.questions {
		if q.ID != prior.Question || q.Objective != prior.Objective || q.Scope != prior.Node ||
			!q.HasStallBreakerShape() {
			continue
		}
		episode := q.StallWakeEpisode()
		// Historical questions predate the marker. Their recorded identity
		// is enough for local dedup, never for granting a new route.
		return episode == "" || episode == prior.Episode
	}
	return false
}

// Freeze the delivery scope in the creation transaction, before queued
// questions can ever see a different receiver configuration.
func (st *step) stallDestinations(id string) []string {
	return notify.ConfiguredDestinationFingerprints(notify.Message{
		QuestionID: id, Objective: st.snap.obj.ID, Kind: string(model.QuestionBreaker),
		Home: st.home, Project: st.snap.obj.Project, Dir: st.snap.project.RepoPath,
		Origin: st.snap.obj.Origin,
	})
}

// A delayed stall question cannot shadow an urgent breaker on the same node.
func (st *step) openUrgentBreaker(node, reason string) error {
	evidence, _ := stallwake.Parse(st.snap.events)
	for _, q := range st.snap.questions {
		if q.Objective == st.snap.obj.ID && q.Scope == node && q.ScopeKind == "node" &&
			q.Kind == model.QuestionBreaker && q.Answer == "" && evidence.Classify(q, false) == stallwake.Immediate {
			return nil
		}
	}
	_, err := st.openFreshQuestionWithWake(model.QuestionBreaker, node, "node", "breaker: "+reason, true, "", true)
	return err
}

// An urgent hold is not an operator pause. Only this marked wait may be
// released by an approval, and only while its original continuation is valid.
const urgentNormalizationWait = "waiting for urgent breaker approval: "
const urgentNormalizationDecisionEvent = "loop.urgent_normalization_decision"

type urgentNormalizationDecision struct {
	Evidence   string `json:"evidence"`
	Question   string `json:"question"`
	Normalize  string `json:"normalize"`
	Supersedes string `json:"supersedes,omitempty"`
}

func (st *step) handleUrgentNormalization(node, reason string, urgent bool, keep map[string]bool) (bool, error) {
	if len(keep) == 0 {
		return false, nil
	}
	questions := make(map[string]model.Question)
	for _, q := range st.snap.questions {
		if q.Objective == st.snap.obj.ID && q.Scope == node && q.ScopeKind == "node" &&
			q.Kind == model.QuestionBreaker && q.HasUrgentBreakerProvenance() {
			questions[q.ID] = q
		}
	}
	key := ""
	if urgent {
		key = st.breakerKey(node, reason)
		if key == "" {
			ids := breakerEvidenceIDs(st.breakerInput(node).Attempts, reason)
			sort.Strings(ids)
			key = reason + "\n" + strings.Join(ids, ",")
		}
	}
	decisions := make(map[string]urgentNormalizationDecision)
	superseded := make(map[string]bool)
	seen := make(map[string]bool)
	for _, ev := range st.snap.events {
		if ev.Entity != "node:"+node || ev.Type != urgentNormalizationDecisionEvent {
			continue
		}
		var entry urgentNormalizationDecision
		if json.Unmarshal(ev.Data, &entry) != nil {
			continue
		}
		if _, ok := questions[entry.Question]; ok {
			decisions[entry.Question] = entry
			superseded[entry.Supersedes] = true
			if entry.Evidence == key {
				seen[entry.Normalize] = true
			}
		}
	}
	// The newest decision remains the only authority even after it has
	// released its card to Ready. Follow the explicit predecessor links,
	// not event timestamps or question IDs, which don't encode ordering.
	active := make(map[string]urgentNormalizationDecision)
	for id, entry := range decisions {
		if !superseded[id] {
			active[entry.Normalize] = entry
		}
	}

	bound := false
	for _, card := range append([]model.Card(nil), st.snap.cards...) {
		if !keep[card.ID] || card.Kind != model.KindNormalize {
			continue
		}
		decision := active[card.ID]
		heldID, marked := strings.CutPrefix(card.WaitReason, urgentNormalizationWait)
		held := card.Status == model.CardWaiting && marked && decisions[heldID].Normalize == card.ID
		if !held && card.Status != model.CardReady && !card.GeneratedFileClaimWait() {
			continue
		}
		answer := questions[decision.Question].Answer
		if urgent {
			bound = true
			// Do not churn back to old evidence while the active decision
			// still awaits approval. An old answer can never authorize a
			// different decision, even if its evidence is current again.
			if decision.Question == "" || (decision.Evidence != key && (!seen[card.ID] || answer == "approve")) {
				id, err := st.openFreshQuestionWithWake(model.QuestionBreaker, node, "node", "breaker: "+reason, true, "", true)
				if err != nil {
					return false, err
				}
				decision = urgentNormalizationDecision{Evidence: key, Question: id, Normalize: card.ID, Supersedes: decision.Question}
				if err := st.event("node:"+node, urgentNormalizationDecisionEvent, decision); err != nil {
					return false, err
				}
				answer = ""
			}
			if answer != "approve" {
				if !held || heldID != decision.Question {
					card.Status, card.WaitReason = model.CardWaiting, urgentNormalizationWait+decision.Question
					if err := st.saveCard(card); err != nil {
						return false, err
					}
				}
				continue
			}
		}
		if !held || heldID != decision.Question || answer != "approve" {
			continue
		}

		// A former claim wait goes back through normal admission and claim checks.
		card.Status, card.WaitReason, card.WaitQuestionID = model.CardReady, "", ""
		if err := st.saveCard(card); err != nil {
			return false, err
		}
	}
	return bound, nil
}

func (st *step) hasPendingUrgentNormalization(node string) bool {
	for _, c := range st.snap.cards {
		if c.Node == node && c.Kind == model.KindNormalize && c.Status == model.CardWaiting && strings.HasPrefix(c.WaitReason, urgentNormalizationWait) {
			return true
		}
	}
	return false
}
