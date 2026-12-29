package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

func normalizeReviewSupplement(s *model.ReviewSupplement) bool {
	if !modelID(s.CandidateHead) || strings.TrimSpace(s.CandidateHead) != s.CandidateHead ||
		len(s.SourceAttemptID) > 128 || len(s.AddedBy) > 128 {
		return false
	}
	s.Note = textclip.TruncateHead(strings.TrimSpace(s.Note), 1024)
	var paths []string
	for _, p := range s.EvidencePaths {
		p = strings.TrimSpace(p)
		// Never shorten a pointer into a different filename or open the file.
		if p == "" || len(p) > 512 || strings.ContainsAny(p, "\x00\r\n") {
			continue
		}
		p = filepath.Clean(p)
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
			if len(paths) == 8 {
				break
			}
		}
	}
	s.EvidencePaths = paths
	return s.Note != "" || len(paths) > 0
}

func (s *Store) AppendReviewSupplement(ctx context.Context, parentCardID string, hint model.ReviewSupplement) error {
	if !modelID(parentCardID) || strings.TrimSpace(parentCardID) != parentCardID || !normalizeReviewSupplement(&hint) {
		return errors.New("review supplement requires a parent card, candidate and note or evidence path")
	}
	if hint.At.IsZero() {
		hint.At = time.Now().UTC()
	}
	data, err := json.Marshal(hint)
	if err != nil {
		return err
	}
	return s.AppendEvent(ctx, &model.Event{Entity: "card:" + parentCardID, Type: model.EventReviewSupplement, Data: data})
}

// ListReviewSupplements preserves event order. SourceAttemptID is provenance,
// while the exact candidate head determines eligibility across re-reviews.
func (s *Store) ListReviewSupplements(ctx context.Context, parentCardID, candidateHead string) ([]model.ReviewSupplement, error) {
	events, err := s.ListEntityEvents(ctx, "card:"+parentCardID, model.EventReviewSupplement)
	if err != nil {
		return nil, err
	}
	var hints []model.ReviewSupplement
	for _, event := range events {
		var hint model.ReviewSupplement
		if json.Unmarshal(event.Data, &hint) == nil && hint.CandidateHead == candidateHead && normalizeReviewSupplement(&hint) {
			hints = append(hints, hint)
		}
	}
	return hints, nil
}
