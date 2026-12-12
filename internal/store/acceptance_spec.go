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
	// ErrAcceptanceSpecBindingConflict means a handoff binding is already
	// stored for a different attempt or candidate.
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
		_, n, err := s.firstEvent(ctx, "card:"+card.ID, model.AcceptanceSpecEvent)
		if err != nil {
			return err
		}
		if n != 0 {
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
	raw, n, err := s.firstEvent(ctx, "card:"+card.ID, model.AcceptanceSpecEvent)
	if err != nil || n == 0 {
		return model.AcceptanceSpecRecord{}, false, err
	}
	rec, ok := model.ParseAcceptanceSpecRecord(raw)
	if !ok || rec.SubjectCard != card.ID || rec.TaskVersion != model.AcceptanceTaskVersion(card) {
		return model.AcceptanceSpecRecord{}, false, nil
	}
	return rec, true, nil
}

// LoadAcceptanceSpecBinding returns the first handoff binding. A later
// binding event cannot retarget it. A corrupt first event is unusable.
func (s *Store) LoadAcceptanceSpecBinding(ctx context.Context, cardID string) (model.AcceptanceSpecBinding, AcceptanceBindingState, error) {
	raw, n, err := s.firstEvent(ctx, "card:"+cardID, model.AcceptanceSpecBindingEvent)
	if err != nil || n == 0 {
		return model.AcceptanceSpecBinding{}, AcceptanceBindingAbsent, err
	}
	binding, ok := model.ParseAcceptanceSpecBinding(raw)
	if !ok || binding.SubjectCard != cardID {
		return model.AcceptanceSpecBinding{}, AcceptanceBindingUnusable, nil
	}
	return binding, AcceptanceBindingReady, nil
}

// SaveAcceptanceSpecBinding appends the first handoff binding. The same
// binding may be saved again. A different candidate or attempt conflicts
// and is not written.
func (s *Store) SaveAcceptanceSpecBinding(ctx context.Context, binding model.AcceptanceSpecBinding) error {
	if !binding.Complete() {
		return model.ErrAcceptanceSpecInvalid
	}
	return s.WithWriteTx(ctx, func(ctx context.Context) error {
		existing, state, err := s.LoadAcceptanceSpecBinding(ctx, binding.SubjectCard)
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
		return s.AppendEvent(ctx, &model.Event{
			Entity: "card:" + binding.SubjectCard,
			Type:   model.AcceptanceSpecBindingEvent,
			Data:   mustJSONRaw(binding),
		})
	})
}

func (s *Store) firstEvent(ctx context.Context, entity, typ string) (json.RawMessage, int, error) {
	events, err := s.ListEvents(ctx, entity)
	if err != nil {
		return nil, 0, err
	}
	var first json.RawMessage
	n := 0
	for _, event := range events {
		if event.Type != typ {
			continue
		}
		if n == 0 {
			first = append(json.RawMessage(nil), event.Data...)
		}
		n++
	}
	return first, n, nil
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
