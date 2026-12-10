package loop

import (
	"encoding/json"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

type eventKey struct {
	entity string
	typ    string
}

type noticeEpisodeKey struct {
	entity  string
	episode string
}

type snapEventIndex struct {
	seenIndexed int
	seen        map[eventKey]struct{}

	typedInit       bool
	typedIndexed    int
	mergeAt         map[string]time.Time
	retryBackoff    map[string]int
	reopenGap       map[string]int
	reopenConsumed  map[string]bool
	replanConsumed  map[string][]model.Event
	planSplits      []model.Event
	noticeDue       []model.Event
	dueEpisodes     map[string]string
	noticeDelivered map[noticeEpisodeKey]struct{}
	reviewSubject   map[string]model.PinnedReviewSubject
	byKey           map[eventKey][]model.Event
}

func (idx *snapEventIndex) syncSeen(events []model.Event) {
	if idx.seen == nil || idx.seenIndexed > len(events) {
		idx.seen = make(map[eventKey]struct{})
		idx.seenIndexed = 0
	}
	for i := idx.seenIndexed; i < len(events); i++ {
		e := &events[i]
		idx.seen[eventKey{entity: e.Entity, typ: e.Type}] = struct{}{}
	}
	idx.seenIndexed = len(events)
}

func (idx *snapEventIndex) syncTyped(events []model.Event) {
	if !idx.typedInit || idx.typedIndexed > len(events) {
		idx.mergeAt = nil
		idx.retryBackoff = nil
		idx.reopenGap = nil
		idx.reopenConsumed = nil
		idx.replanConsumed = nil
		idx.planSplits = nil
		idx.noticeDue = nil
		idx.dueEpisodes = nil
		idx.noticeDelivered = nil
		idx.reviewSubject = nil
		idx.byKey = nil
		idx.typedIndexed = 0
		idx.typedInit = true
	}
	for i := idx.typedIndexed; i < len(events); i++ {
		e := &events[i]
		switch e.Type {
		case "merge_success":
			if idx.mergeAt == nil {
				idx.mergeAt = make(map[string]time.Time)
			}
			if e.TS.After(idx.mergeAt[e.Entity]) {
				idx.mergeAt[e.Entity] = e.TS
			}
		case "retry_backoff":
			if idx.retryBackoff == nil {
				idx.retryBackoff = make(map[string]int)
			}
			idx.retryBackoff[e.Entity]++
		case "reopen_gap":
			if idx.reopenGap == nil {
				idx.reopenGap = make(map[string]int)
			}
			idx.reopenGap[e.Entity]++
			if idx.reopenConsumed == nil {
				idx.reopenConsumed = make(map[string]bool)
			}
			idx.reopenConsumed[e.Entity] = false
		case "replan_consumed":
			if idx.replanConsumed == nil {
				idx.replanConsumed = make(map[string][]model.Event)
			}
			idx.replanConsumed[e.Entity] = append(idx.replanConsumed[e.Entity], *e)
			var data struct {
				Kind string `json:"kind"`
			}
			if json.Unmarshal(e.Data, &data) == nil && data.Kind == "reopen" {
				if idx.reopenConsumed == nil {
					idx.reopenConsumed = make(map[string]bool)
				}
				idx.reopenConsumed[e.Entity] = true
			}
		case "plan_split":
			idx.planSplits = append(idx.planSplits, *e)
		case "notice_due":
			idx.noticeDue = append(idx.noticeDue, *e)
			if idx.dueEpisodes == nil {
				idx.dueEpisodes = make(map[string]string)
			}
			idx.dueEpisodes[e.Entity] = eventEpisode(*e)
		case "notice_delivered":
			if idx.noticeDelivered == nil {
				idx.noticeDelivered = make(map[noticeEpisodeKey]struct{})
			}
			idx.noticeDelivered[noticeEpisodeKey{entity: e.Entity, episode: eventEpisode(*e)}] = struct{}{}
		case model.ReviewSubjectEvent:
			found := idx.reviewSubject[e.Entity]
			if json.Unmarshal(e.Data, &found) == nil {
				if idx.reviewSubject == nil {
					idx.reviewSubject = make(map[string]model.PinnedReviewSubject)
				}
				idx.reviewSubject[e.Entity] = found
			}
		case comparisonExemptionObservedEvent, comparisonAcceptanceRejected, comparisonGitHeld, model.EventStallNotice:
			if idx.byKey == nil {
				idx.byKey = make(map[eventKey][]model.Event)
			}
			k := eventKey{entity: e.Entity, typ: e.Type}
			idx.byKey[k] = append(idx.byKey[k], *e)
		}
	}
	idx.typedIndexed = len(events)
}

func (s *snap) hasEvent(entity, typ string) bool {
	s.eventIdx.syncSeen(s.events)
	_, ok := s.eventIdx.seen[eventKey{entity: entity, typ: typ}]
	return ok
}

func (s *snap) latestMergeSuccess(entity string) time.Time {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.mergeAt[entity]
}

func (s *snap) retryBackoffCount(entity string) int {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.retryBackoff[entity]
}

func (s *snap) reopenGapCount(entity string) int {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.reopenGap[entity]
}

func (s *snap) reopenConsumedSinceGap(entity string) bool {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.reopenConsumed[entity]
}

func (s *snap) replanConsumedEvents(entity string) []model.Event {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.replanConsumed[entity]
}

func (s *snap) planSplitEvents() []model.Event {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.planSplits
}

func (s *snap) noticeDueEvents() []model.Event {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.noticeDue
}

func (s *snap) episodeDelivered(id, episode string) bool {
	s.eventIdx.syncTyped(s.events)
	_, ok := s.eventIdx.noticeDelivered[noticeEpisodeKey{entity: "notice:" + id, episode: episode}]
	return ok
}

func (s *snap) dueEpisode(id string) (string, bool) {
	s.eventIdx.syncTyped(s.events)
	ep, ok := s.eventIdx.dueEpisodes["notice:"+id]
	return ep, ok
}

func (s *snap) pinnedReviewSubject(attemptID string) (subject string, standalone, ok bool) {
	if attemptID == "" {
		return "", false, false
	}
	s.eventIdx.syncTyped(s.events)
	found, ok := s.eventIdx.reviewSubject["attempt:"+attemptID]
	if !ok {
		return "", false, false
	}
	return found.Subject, found.Standalone, true
}

func (s *snap) eventsFor(entity, typ string) []model.Event {
	s.eventIdx.syncTyped(s.events)
	return s.eventIdx.byKey[eventKey{entity: entity, typ: typ}]
}
