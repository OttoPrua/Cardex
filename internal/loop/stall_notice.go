package loop

import (
	"encoding/json"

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
