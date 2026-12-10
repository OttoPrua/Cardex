package loop

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func fullScanHasEvent(events []model.Event, entity, typ string) bool {
	for _, e := range events {
		if e.Entity == entity && e.Type == typ {
			return true
		}
	}
	return false
}

func fullScanLatestMergeSuccess(events []model.Event, entity string) time.Time {
	var best time.Time
	for _, e := range events {
		if e.Entity == entity && e.Type == "merge_success" && e.TS.After(best) {
			best = e.TS
		}
	}
	return best
}

func fullScanCount(events []model.Event, entity, typ string) int {
	n := 0
	for _, e := range events {
		if e.Entity == entity && e.Type == typ {
			n++
		}
	}
	return n
}

func fullScanReopenConsumedSinceGap(events []model.Event, entity string) bool {
	consumed := false
	for _, e := range events {
		if e.Entity != entity {
			continue
		}
		switch e.Type {
		case "reopen_gap":
			consumed = false
		case "replan_consumed":
			var data struct {
				Kind string `json:"kind"`
			}
			if json.Unmarshal(e.Data, &data) == nil && data.Kind == "reopen" {
				consumed = true
			}
		}
	}
	return consumed
}

func fullScanEpisodeDelivered(events []model.Event, id, episode string) bool {
	for _, e := range events {
		if e.Entity == "notice:"+id && e.Type == "notice_delivered" && eventEpisode(e) == episode {
			return true
		}
	}
	return false
}

func fullScanDueEpisode(events []model.Event, id string) (string, bool) {
	found := false
	ep := ""
	for _, e := range events {
		if e.Entity == "notice:"+id && e.Type == "notice_due" {
			ep = eventEpisode(e)
			found = true
		}
	}
	return ep, found
}

func fullScanPinnedReviewSubject(events []model.Event, attemptID string) (string, bool, bool) {
	if attemptID == "" {
		return "", false, false
	}
	entity := "attempt:" + attemptID
	var found model.PinnedReviewSubject
	seen := false
	for _, e := range events {
		if e.Entity != entity || e.Type != model.ReviewSubjectEvent {
			continue
		}
		if json.Unmarshal(e.Data, &found) != nil {
			continue
		}
		seen = true
	}
	if !seen {
		return "", false, false
	}
	return found.Subject, found.Standalone, true
}

func fullScanByEntityType(events []model.Event, entity, typ string) []model.Event {
	var out []model.Event
	for _, e := range events {
		if e.Entity == entity && e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func fullScanByType(events []model.Event, typ string) []model.Event {
	var out []model.Event
	for _, e := range events {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func assertSnapIndexMatchesFullScan(t *testing.T, label string, s *snap) {
	t.Helper()
	entities := []string{
		"card:c1", "card:c2", "card:missing",
		"node:n1", "node:n2", "node:missing",
		"attempt:a1", "attempt:a2", "attempt:missing",
		"notice:q1", "notice:q2", "notice:missing",
		"objective:obj1", "question:q1", model.StallNoticeEntity,
	}
	types := []string{
		"merge_success", "retry_backoff", "reopen_gap", "replan_consumed",
		"plan_split", "notice_due", "notice_delivered", "dev_disposed",
		model.ReviewSubjectEvent, comparisonExemptionObservedEvent,
		comparisonAcceptanceRejected, comparisonGitHeld, model.EventStallNotice,
		"nonexistent",
	}

	for _, ent := range entities {
		for _, typ := range types {
			got := s.hasEvent(ent, typ)
			want := fullScanHasEvent(s.events, ent, typ)
			if got != want {
				t.Fatalf("%s: hasEvent(%q, %q) = %v, want %v", label, ent, typ, got, want)
			}
		}
		if got, want := s.latestMergeSuccess(ent), fullScanLatestMergeSuccess(s.events, ent); !got.Equal(want) {
			t.Fatalf("%s: latestMergeSuccess(%q) = %v, want %v", label, ent, got, want)
		}
		if got, want := s.retryBackoffCount(ent), fullScanCount(s.events, ent, "retry_backoff"); got != want {
			t.Fatalf("%s: retryBackoffCount(%q) = %d, want %d", label, ent, got, want)
		}
		if got, want := s.reopenGapCount(ent), fullScanCount(s.events, ent, "reopen_gap"); got != want {
			t.Fatalf("%s: reopenGapCount(%q) = %d, want %d", label, ent, got, want)
		}
		if got, want := s.reopenConsumedSinceGap(ent), fullScanReopenConsumedSinceGap(s.events, ent); got != want {
			t.Fatalf("%s: reopenConsumedSinceGap(%q) = %v, want %v", label, ent, got, want)
		}
		if got, want := s.replanConsumedEvents(ent), fullScanByEntityType(s.events, ent, "replan_consumed"); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: replanConsumedEvents(%q) mismatch", label, ent)
		}
	}

	if got, want := s.planSplitEvents(), fullScanByType(s.events, "plan_split"); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: planSplitEvents mismatch", label)
	}
	if got, want := s.noticeDueEvents(), fullScanByType(s.events, "notice_due"); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: noticeDueEvents mismatch", label)
	}
	for _, id := range []string{"q1", "q2", "missing"} {
		gotEp, gotOK := s.dueEpisode(id)
		wantEp, wantOK := fullScanDueEpisode(s.events, id)
		if gotEp != wantEp || gotOK != wantOK {
			t.Fatalf("%s: dueEpisode(%q) = (%q, %v), want (%q, %v)", label, id, gotEp, gotOK, wantEp, wantOK)
		}
		for _, ep := range []string{"", "ep1", "ep2", "ep3"} {
			if got, want := s.episodeDelivered(id, ep), fullScanEpisodeDelivered(s.events, id, ep); got != want {
				t.Fatalf("%s: episodeDelivered(%q, %q) = %v, want %v", label, id, ep, got, want)
			}
		}
	}
	for _, attID := range []string{"", "a1", "a2", "missing"} {
		gs, ga, gok := s.pinnedReviewSubject(attID)
		ws, wa, wok := fullScanPinnedReviewSubject(s.events, attID)
		if gs != ws || ga != wa || gok != wok {
			t.Fatalf("%s: pinnedReviewSubject(%q) = (%q,%v,%v), want (%q,%v,%v)", label, attID, gs, ga, gok, ws, wa, wok)
		}
	}
	for _, pair := range []eventKey{
		{entity: "objective:obj1", typ: comparisonExemptionObservedEvent},
		{entity: "question:q1", typ: comparisonAcceptanceRejected},
		{entity: "question:q1", typ: comparisonGitHeld},
		{entity: model.StallNoticeEntity, typ: model.EventStallNotice},
	} {
		got := s.eventsFor(pair.entity, pair.typ)
		want := fullScanByEntityType(s.events, pair.entity, pair.typ)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: eventsFor(%q, %q) mismatch", label, pair.entity, pair.typ)
		}
	}
}

func TestSnapEventIndexMatchesFullScan(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := &snap{
		obj: model.Objective{ID: "obj1"},
		events: []model.Event{
			{ID: "1", Entity: "card:c1", Type: "merge_success", TS: t0.Add(2 * time.Minute)},
			{ID: "2", Entity: "card:c1", Type: "merge_success", TS: t0.Add(1 * time.Minute)}, // out-of-order earlier TS
			{ID: "3", Entity: "card:c2", Type: "merge_success", TS: time.Time{}},            // zero TS
			{ID: "4", Entity: "card:c1", Type: "retry_backoff"},
			{ID: "5", Entity: "card:c1", Type: "retry_backoff"},
			{ID: "6", Entity: "node:n1", Type: "replan_consumed", Data: []byte(`{"kind":"reopen","key":"0"}`)},
			{ID: "7", Entity: "node:n2", Type: "replan_consumed", Data: []byte(`{"kind":"reopen","key":"0"}`)},
			{ID: "8", Entity: "node:n2", Type: "reopen_gap"},
			{ID: "9", Entity: "node:n1", Type: "replan_consumed", Data: []byte(`not-json`)},
			{ID: "10", Entity: "card:p1", Type: "plan_split", Data: []byte(`{"node":"n1","cards":["c1"]}`)},
			{ID: "11", Entity: "notice:q1", Type: "notice_due", Data: []byte(`{"kind":"breaker","episode":"ep1"}`)},
			{ID: "12", Entity: "notice:q1", Type: "notice_delivered", Data: []byte(`{"episode":"ep1"}`)},
			{ID: "13", Entity: "notice:q2", Type: "notice_due", Data: []byte(`bad-json`)},
			{ID: "14", Entity: "attempt:a1", Type: "dev_disposed"},
			{ID: "15", Entity: "attempt:a1", Type: model.ReviewSubjectEvent, Data: []byte(`{"subject":"c1","standalone":false}`)},
			{ID: "16", Entity: "attempt:a1", Type: model.ReviewSubjectEvent, Data: []byte(`invalid-json`)},
			{ID: "16b", Entity: "attempt:a1", Type: model.ReviewSubjectEvent, Data: []byte(`{"standalone":true}`)}, // omits subject: must preserve "c1"
			{ID: "17", Entity: "attempt:a2", Type: model.ReviewSubjectEvent, Data: []byte(`{"subject":"","standalone":true}`)},
			{ID: "18", Entity: "objective:obj1", Type: comparisonExemptionObservedEvent, Data: []byte(`{}`)},
			{ID: "19", Entity: "question:q1", Type: comparisonAcceptanceRejected, Data: []byte(`{}`)},
			{ID: "20", Entity: "question:q1", Type: comparisonGitHeld, Data: []byte(`{"reason":"busy"}`)},
			{ID: "21", Entity: model.StallNoticeEntity, Type: model.EventStallNotice, Data: []byte(`{}`)},
		},
	}

	assertSnapIndexMatchesFullScan(t, "initial", s)

	// Append new events and verify incremental indexing updates every structure.
	s.events = append(s.events,
		model.Event{ID: "22", Entity: "card:c1", Type: "merge_success", TS: t0.Add(5 * time.Minute)},
		model.Event{ID: "23", Entity: "card:c2", Type: "merge_success", TS: t0.Add(3 * time.Minute)},
		model.Event{ID: "24", Entity: "card:c1", Type: "retry_backoff"},
		model.Event{ID: "25", Entity: "node:n1", Type: "reopen_gap"},
		model.Event{ID: "26", Entity: "node:n2", Type: "replan_consumed", Data: []byte(`{"kind":"reopen","key":"1"}`)},
		model.Event{ID: "27", Entity: "notice:q1", Type: "notice_due", Data: []byte(`{"kind":"breaker","episode":"ep2"}`)},
		model.Event{ID: "28", Entity: "notice:q2", Type: "notice_delivered", Data: []byte(`{"episode":""}`)},
		model.Event{ID: "29", Entity: "attempt:a1", Type: model.ReviewSubjectEvent, Data: []byte(`{"subject":"c2","standalone":false}`)},
		model.Event{ID: "30", Entity: "attempt:a2", Type: "dev_disposed"},
		model.Event{ID: "31", Entity: "card:p2", Type: "plan_split", Data: []byte(`{"node":"n2","cards":["c2"]}`)},
	)
	assertSnapIndexMatchesFullScan(t, "after-append", s)

	// Shrink events slice and verify index resets cleanly when indexed > len(events).
	s.events = s.events[:5]
	assertSnapIndexMatchesFullScan(t, "after-shrink", s)
}

func TestSnapEventIndexDefaultConfigStep(t *testing.T) {
	f := newFx(t, model.ModeAuto)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	card := &model.Card{
		ID: "c-merged", Objective: f.obj.ID, Node: f.node.ID,
		Kind: model.KindDev, Title: "merged card", Tier: model.TierT2,
		Status: model.CardMerged,
	}
	if err := f.db.CreateCard(f.ctx, card); err != nil {
		t.Fatal(err)
	}
	if err := f.db.AppendEvent(f.ctx, &model.Event{
		Entity: "card:" + card.ID, Type: "merge_success", Data: []byte(`{}`), TS: t0,
	}); err != nil {
		t.Fatal(err)
	}
	ctx := WithClock(f.ctx, t0.Add(time.Minute))
	if err := DevStep(ctx, f.obj.ID); err != nil {
		t.Fatalf("DevStep: %v", err)
	}
	s, err := loadSnap(f.ctx, f.db, f.obj.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := &step{snap: s, now: t0.Add(time.Minute)}
	in := st.breakerInput(f.node.ID)
	if in.MergeUnknown || !in.MergeAt.Equal(t0) {
		t.Fatalf("breakerInput = (MergeUnknown=%v, MergeAt=%v), want (false, %v)", in.MergeUnknown, in.MergeAt, t0)
	}
}

func buildLargeSnap(numEvents, numNodes, cardsPerNode, attemptsPerCard int) *snap {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := &snap{
		obj:      model.Objective{ID: "obj-bench", Mode: model.ModeAuto},
		attempts: make(map[string][]model.Attempt, numNodes*cardsPerNode),
		events:   make([]model.Event, 0, numEvents),
	}
	for n := 0; n < numNodes; n++ {
		nodeID := fmt.Sprintf("node-%d", n)
		s.nodes = append(s.nodes, model.DesignNode{ID: nodeID, Objective: s.obj.ID, Status: model.NodeFrozen})
		for c := 0; c < cardsPerNode; c++ {
			cardID := fmt.Sprintf("card-%d-%d", n, c)
			s.cards = append(s.cards, model.Card{
				ID:        cardID,
				Objective: s.obj.ID,
				Node:      nodeID,
				Kind:      model.KindDev,
				Status:    model.CardMerged,
			})
			atts := make([]model.Attempt, 0, attemptsPerCard)
			for a := 0; a < attemptsPerCard; a++ {
				attID := fmt.Sprintf("att-%d-%d-%d", n, c, a)
				atts = append(atts, model.Attempt{
					ID:        attID,
					Card:      cardID,
					Index:     a + 1,
					Outcome:   model.OutcomePassed,
					StartedAt: base.Add(time.Duration(a) * time.Minute),
					EndedAt:   base.Add(time.Duration(a+1) * time.Minute),
				})
			}
			s.attempts[cardID] = atts
		}
	}
	for i := 0; i < numEvents-numNodes*cardsPerNode; i++ {
		s.events = append(s.events, model.Event{
			ID:     fmt.Sprintf("ev-%d", i),
			Entity: fmt.Sprintf("card:other-%d", i%500),
			Type:   "tick_heartbeat",
			Data:   []byte(`{}`),
			TS:     base.Add(time.Duration(i) * time.Second),
		})
	}
	for n := 0; n < numNodes; n++ {
		for c := 0; c < cardsPerNode; c++ {
			cardID := fmt.Sprintf("card-%d-%d", n, c)
			s.events = append(s.events, model.Event{
				ID:     fmt.Sprintf("ev-merge-%d-%d", n, c),
				Entity: "card:" + cardID,
				Type:   "merge_success",
				Data:   []byte(`{}`),
				TS:     base.Add(time.Duration(numEvents+n*cardsPerNode+c) * time.Second),
			})
		}
	}
	return s
}

func cloneBenchSnap(src *snap) *snap {
	return &snap{
		obj:      src.obj,
		nodes:    src.nodes,
		cards:    src.cards,
		attempts: src.attempts,
		events:   src.events,
	}
}

func BenchmarkBreakerInput_1e5Events(b *testing.B) {
	base := buildLargeSnap(100_000, 5, 10, 2)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := &step{snap: cloneBenchSnap(base), now: now}
		for _, node := range st.snap.nodes {
			_ = st.breakerInput(node.ID)
		}
	}
}

func BenchmarkTickEventQueries_1e5Events(b *testing.B) {
	base := buildLargeSnap(100_000, 5, 10, 2)
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := &step{snap: cloneBenchSnap(base), now: now}
		for _, card := range st.snap.cards {
			for _, att := range st.snap.attempts[card.ID] {
				_ = st.snap.disposed(att.ID)
			}
			_ = st.backoffHolds(card.ID)
		}
		for _, node := range st.snap.nodes {
			_ = st.reopenConsumedSinceGap(node.ID)
			_ = st.breakerInput(node.ID)
			_ = st.completedSplit(node.ID)
			_ = st.reopenKey(node.ID)
			_ = st.triggerConsumed(node.ID, "reopen", "0")
		}
		_ = st.queueRedelivery()
	}
}
