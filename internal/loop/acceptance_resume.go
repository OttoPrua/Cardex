package loop

import (
	"context"
	"encoding/json"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// EventAcceptanceResume records one resume of an acceptance_pending file.
// A later resume of the same attempt, candidate, and contract does not append
// another execution, and the pending file itself is never marked passed.
const EventAcceptanceResume = "acceptance_resume"

// AcceptanceResumeNote is the event payload. Outcome is empty when resume
// did not run. Reason is a stable refusal token. An execution also keeps the
// result that disposition needs, because the note is written before deliver
// and a later pass does not harvest again.
type AcceptanceResumeNote struct {
	AttemptID        string        `json:"attempt_id"`
	CardID           string        `json:"card_id"`
	CandidateHead    string        `json:"candidate_head"`
	AcceptanceDigest string        `json:"acceptance_digest"`
	Outcome          string        `json:"outcome,omitempty"`
	Reason           string        `json:"reason,omitempty"`
	ResultText       string        `json:"result_text,omitempty"`
	Claims           []model.Claim `json:"claims,omitempty"`
	Evidence         string        `json:"evidence,omitempty"`
	Excerpt          string        `json:"excerpt,omitempty"`
	ErrorClass       string        `json:"error_class,omitempty"`
	TimeoutSource    string        `json:"timeout_source,omitempty"`
}

// Matches reports that this note is for the same pending record.
func (n AcceptanceResumeNote) Matches(p model.AcceptancePending) bool {
	return n.AttemptID != "" && n.AttemptID == p.AttemptID &&
		n.CandidateHead == p.CandidateHead && n.AcceptanceDigest == p.AcceptanceDigest
}

// MatchingAcceptanceResume returns the execution note for this pending record,
// or the latest refusal when acceptance has not been resumed.
func MatchingAcceptanceResume(ctx context.Context, db *store.Store, pending model.AcceptancePending) (AcceptanceResumeNote, bool, error) {
	if db == nil || pending.AttemptID == "" {
		return AcceptanceResumeNote{}, false, nil
	}
	events, err := db.ListEvents(ctx, "attempt:"+pending.AttemptID)
	if err != nil {
		return AcceptanceResumeNote{}, false, err
	}
	var last AcceptanceResumeNote
	var saw, executed bool
	var execution AcceptanceResumeNote
	for _, event := range events {
		if event.Type != EventAcceptanceResume {
			continue
		}
		var note AcceptanceResumeNote
		if json.Unmarshal(event.Data, &note) != nil || !note.Matches(pending) {
			continue
		}
		last = note
		saw = true
		if note.Outcome != "" {
			execution = note
			executed = true
		}
	}
	if executed {
		return execution, true, nil
	}
	if saw {
		return last, true, nil
	}
	return AcceptanceResumeNote{}, false, nil
}

// NoteAcceptanceResume appends the note once per pending record.
// An execution is not appended again. The same refusal is not appended again.
// A refusal can be followed by one execution when the record later qualifies.
func NoteAcceptanceResume(ctx context.Context, db *store.Store, note AcceptanceResumeNote) error {
	if db == nil || note.AttemptID == "" {
		return nil
	}
	pending := model.AcceptancePending{
		AttemptID:        note.AttemptID,
		CandidateHead:    note.CandidateHead,
		AcceptanceDigest: note.AcceptanceDigest,
	}
	existing, ok, err := MatchingAcceptanceResume(ctx, db, pending)
	if err != nil {
		return err
	}
	if ok && existing.Outcome != "" {
		return nil
	}
	if ok && note.Outcome == "" && existing.Reason == note.Reason {
		return nil
	}
	raw, err := json.Marshal(note)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + note.AttemptID,
		Type:   EventAcceptanceResume,
		Data:   raw,
	})
}
