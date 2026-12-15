package sched

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
)

// shortEvidenceBudget matches the harvest short-pack ceiling. The frozen
// acceptance spec counts against this ceiling and the stage prompt limit.
// It is left off the handoff when attaching it would drop the frozen diff,
// the source evidence, or a bound short pack.
const shortEvidenceBudget = 16 << 10

// frozenAcceptanceForReview loads a creation-time spec and binds it to this
// review's source attempt and frozen diff. A missing, illegal, or stale
// spec returns nil and leaves the cold review unchanged. Result files,
// author bodies, and planner events are not read.
func frozenAcceptanceForReview(ctx context.Context, db *store.Store, source model.Card, attempt model.Attempt, diff *stageDiff) (*model.FrozenAcceptanceSpec, error) {
	if diff == nil {
		return nil, nil
	}
	rec, ok, err := db.LoadAcceptanceSpec(ctx, source)
	if err != nil || !ok {
		return nil, err
	}
	want := model.AcceptanceSpecBinding{
		SubjectCard:   source.ID,
		TaskVersion:   rec.TaskVersion,
		SpecDigest:    rec.SpecDigest,
		SourceAttempt: attempt.ID,
		Base:          diff.Base,
		Candidate:     diff.Candidate,
	}
	if !want.Complete() {
		return nil, nil
	}
	existing, state, err := db.LoadAcceptanceSpecBinding(ctx, source.ID)
	if err != nil {
		return nil, err
	}
	switch state {
	case store.AcceptanceBindingUnusable:
		return nil, nil
	case store.AcceptanceBindingReady:
		if !existing.Same(want) {
			return nil, nil
		}
	default:
		if err := db.SaveAcceptanceSpecBinding(ctx, want); err != nil {
			if errors.Is(err, store.ErrAcceptanceSpecBindingConflict) {
				return nil, nil
			}
			return nil, err
		}
	}
	frozen := rec.Frozen(want)
	if !frozen.Bound() {
		return nil, nil
	}
	return &frozen, nil
}

// acceptsAcceptanceSpec reports whether adding the spec keeps every other
// stage field, stays inside the stage prompt budget, and does not push the
// spec plus the short pack over the short-evidence budget.
func acceptsAcceptanceSpec(without, with []byte) bool {
	if len(with) == 0 || len(with) > stagePromptLimit || !onlyAddsAcceptanceSpec(without, with) {
		return false
	}
	var doc struct {
		Spec json.RawMessage `json:"acceptance_spec"`
		Pack json.RawMessage `json:"short_evidence"`
	}
	if json.Unmarshal(with, &doc) != nil || len(doc.Spec) == 0 {
		return false
	}
	return len(doc.Spec)+len(doc.Pack) <= shortEvidenceBudget
}

func onlyAddsAcceptanceSpec(without, with []byte) bool {
	var base, next map[string]json.RawMessage
	if json.Unmarshal(without, &base) != nil || json.Unmarshal(with, &next) != nil || base == nil || next == nil {
		return false
	}
	raw, ok := next["acceptance_spec"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	delete(next, "acceptance_spec")
	if len(base) != len(next) {
		return false
	}
	for key, value := range base {
		if !bytes.Equal(value, next[key]) {
			return false
		}
	}
	return true
}
