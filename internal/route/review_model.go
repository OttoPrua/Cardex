package route

import (
	"slices"

	"github.com/OttoPrua/Cardex/internal/model"
)

type ReviewModelMode string

const (
	PreferDifferent  ReviewModelMode = "prefer_different"
	RequireDifferent ReviewModelMode = "require_different"
	AllowSame        ReviewModelMode = "allow_same"
)

func (m ReviewModelMode) Valid() bool {
	return m == PreferDifferent || m == RequireDifferent || m == AllowSame
}

type ReviewRouting struct {
	Mode            ReviewModelMode
	AuthorModel     string
	ExcludeFamilies []string
	ResolveModel    func(model.Channel, string) string
}

func reviewAuthorReason(req Request, ch model.Channel, name, family string) string {
	if req.Card.Kind != model.KindReview || req.ReviewRouting.Mode == AllowSame {
		return ""
	}
	if author := req.ReviewRouting.AuthorModel; author != "" {
		name = routeSurface(name, ch.ID)
		if resolve := req.ReviewRouting.ResolveModel; resolve != nil {
			name = resolve(ch, name)
		}
		if name == author {
			return ReasonAuthorModel
		}
	}
	if family != "" && (family == authorFamily(req) || slices.Contains(req.ReviewRouting.ExcludeFamilies, family)) {
		return ReasonFamily
	}
	return ""
}

// ReviewAuthorConflict reports whether a concrete route matches its review subject.
func ReviewAuthorConflict(req Request, ch model.Channel, name string) string {
	family := ch.Family
	for _, row := range req.Positioning {
		if row.Model == name {
			if row.Family != "" {
				family = row.Family
			}
			break
		}
	}
	return reviewAuthorReason(req, ch, name, family)
}
