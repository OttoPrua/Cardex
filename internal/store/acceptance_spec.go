package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/OttoPrua/Cardex/internal/model"
)

var (
	// ErrAcceptanceSpecFrozen means this card already has a creation-time
	// spec. A later write cannot replace it.
	ErrAcceptanceSpecFrozen = errors.New("acceptance spec is already frozen")
	// ErrAcceptanceSpecBindingConflict indicates a changed freeze or a
	// different frozen range for an already bound source attempt.
	ErrAcceptanceSpecBindingConflict = errors.New("acceptance spec binding conflict")
)

// AcceptanceBindingState is the stored handoff binding, if any.
type AcceptanceBindingState int

const (
	AcceptanceBindingAbsent AcceptanceBindingState = iota
	AcceptanceBindingReady
	AcceptanceBindingUnusable
)

// SaveAcceptanceSpec appends the creation-time freeze for card. The source
// is card import only. Author bodies, result files, and planner output are
// not accepted here. A second spec is rejected so it cannot replace the first.
func (s *Store) SaveAcceptanceSpec(ctx context.Context, card model.Card, spec model.AcceptanceSpec) error {
	if !modelID(card.ID) {
		return errors.New("acceptance spec requires a card")
	}
	canonical, err := model.ParseAcceptanceSpec(mustSpecJSON(spec))
	if err != nil {
		return err
	}
	digest, ok := canonical.Digest()
	if !ok {
		return model.ErrAcceptanceSpecInvalid
	}
	rec := model.AcceptanceSpecRecord{
		SubjectCard: card.ID,
		TaskVersion: model.AcceptanceTaskVersion(card),
		SpecDigest:  digest,
		Source:      model.AcceptanceSpecSourceCardImport,
		Spec:        canonical,
	}
	if _, ok := model.ParseAcceptanceSpecRecord(mustJSONRaw(rec)); !ok {
		return model.ErrAcceptanceSpecInvalid
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		exists, err := s.HasEvent(ctx, "card:"+card.ID, model.AcceptanceSpecEvent)
		if err != nil {
			return err
		}
		if exists {
			return ErrAcceptanceSpecFrozen
		}
		return s.AppendEvent(ctx, &model.Event{Entity: "card:" + card.ID, Type: model.AcceptanceSpecEvent, Data: mustJSONRaw(rec)})
	})
}

// LoadAcceptanceSpec returns the first trusted freeze when it still matches
// this card's task version. Missing, corrupt, oversized, wrong-version,
// untrusted, or replaced-by-identity records are not usable. Later events
// are ignored so they cannot replace the first freeze.
func (s *Store) LoadAcceptanceSpec(ctx context.Context, card model.Card) (model.AcceptanceSpecRecord, bool, error) {
	rec, ok, err := s.storedAcceptanceSpec(ctx, card.ID)
	if !ok || rec.TaskVersion != model.AcceptanceTaskVersion(card) {
		return model.AcceptanceSpecRecord{}, false, err
	}
	return rec, true, nil
}

func (s *Store) storedAcceptanceSpec(ctx context.Context, cardID string) (model.AcceptanceSpecRecord, bool, error) {
	events, err := s.ListEntityEvents(ctx, "card:"+cardID, model.AcceptanceSpecEvent)
	if err != nil || len(events) == 0 {
		return model.AcceptanceSpecRecord{}, false, err
	}
	rec, ok := model.ParseAcceptanceSpecRecord(events[0].Data)
	if !ok || rec.SubjectCard != cardID {
		return model.AcceptanceSpecRecord{}, false, nil
	}
	return rec, true, nil
}

// LoadAcceptanceSpecBinding returns the first handoff binding. A later
// binding event cannot retarget it. A corrupt first event is unusable.
func (s *Store) LoadAcceptanceSpecBinding(ctx context.Context, cardID string) (model.AcceptanceSpecBinding, AcceptanceBindingState, error) {
	return s.acceptanceBinding(ctx, cardID, nil)
}

// With a requested binding, the first event for that attempt wins. All
// attempts must still refer to the same creation-time freeze.
func (s *Store) acceptanceBinding(ctx context.Context, cardID string, want *model.AcceptanceSpecBinding) (model.AcceptanceSpecBinding, AcceptanceBindingState, error) {
	events, err := s.ListEntityEvents(ctx, "card:"+cardID, model.AcceptanceSpecBindingEvent)
	if err != nil {
		return model.AcceptanceSpecBinding{}, AcceptanceBindingAbsent, err
	}
	for _, event := range events {
		b, ok := model.ParseAcceptanceSpecBinding(event.Data)
		if !ok || b.SubjectCard != cardID || (want != nil && (b.TaskVersion != want.TaskVersion || b.SpecDigest != want.SpecDigest)) {
			return model.AcceptanceSpecBinding{}, AcceptanceBindingUnusable, nil
		}
		if want == nil || b.SourceAttempt == want.SourceAttempt {
			return b, AcceptanceBindingReady, nil
		}
	}
	return model.AcceptanceSpecBinding{}, AcceptanceBindingAbsent, nil
}

// SaveAcceptanceSpecBinding atomically checks or appends the first binding
// for a source attempt. Replaying an identical binding is idempotent.
func (s *Store) SaveAcceptanceSpecBinding(ctx context.Context, binding model.AcceptanceSpecBinding) error {
	if !binding.Complete() {
		return model.ErrAcceptanceSpecInvalid
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		existing, state, err := s.acceptanceBinding(ctx, binding.SubjectCard, &binding)
		if err != nil {
			return err
		}
		switch state {
		case AcceptanceBindingReady:
			if existing.Same(binding) {
				return nil
			}
			return ErrAcceptanceSpecBindingConflict
		case AcceptanceBindingUnusable:
			return ErrAcceptanceSpecBindingConflict
		}
		rec, ok, err := s.storedAcceptanceSpec(ctx, binding.SubjectCard)
		if err != nil {
			return err
		}
		if !ok || rec.TaskVersion != binding.TaskVersion || rec.SpecDigest != binding.SpecDigest {
			return ErrAcceptanceSpecBindingConflict
		}
		return s.AppendEvent(ctx, &model.Event{
			Entity: "card:" + binding.SubjectCard,
			Type:   model.AcceptanceSpecBindingEvent,
			Data:   mustJSONRaw(binding),
		})
	})
}

func mustSpecJSON(spec model.AcceptanceSpec) []byte {
	raw, err := json.Marshal(spec)
	if err != nil {
		return []byte("{}")
	}
	return raw
}

func mustJSONRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}

func modelID(id string) bool {
	return id != "" && len(id) <= 128
}
