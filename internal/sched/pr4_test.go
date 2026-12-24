package sched

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestPR4NoCandidateHintsDistinct(t *testing.T) {
	ch := []model.Channel{{ID: "ch", Health: model.HealthOK}}
	hintFor := func(reason string) string {
		ex, ok := describeFiltered(noCandidateExplanation{Card: "c", Tier: "T2"}, ch, model.RouteReason{
			Filtered: []model.FilteredCandidate{{Channel: "ch", Model: "m", Reason: reason}},
		})
		if !ok {
			t.Fatalf("expected show=true for %s", reason)
		}
		return ex.Hint
	}
	hints := map[string]string{
		route.ReasonRedline:        hintFor(route.ReasonRedline),
		route.ReasonCutoff:         hintFor(route.ReasonCutoff),
		route.ReasonBlocked:        hintFor(route.ReasonBlocked),
		route.ReasonUnknownQuota:   hintFor(route.ReasonUnknownQuota),
		route.ReasonInvalidRedline: hintFor(route.ReasonInvalidRedline),
	}
	seen := map[string]string{}
	for reason, hint := range hints {
		if hint == "" {
			t.Fatalf("empty hint for %s", reason)
		}
		if prev, dup := seen[hint]; dup {
			t.Fatalf("hint for %s duplicates %s: %q", reason, prev, hint)
		}
		seen[hint] = reason
	}
}
