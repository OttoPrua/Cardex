package sched

import (
	"time"
)

type quotaHit struct {
	observed time.Time
	reset    time.Time
}

// effectiveQuotaBlock keeps the latest still-valid reset. An expired reset
// cannot replace it, and attempt ID order is not the order of observations.
func effectiveQuotaBlock(hits []quotaHit, now time.Time) (time.Time, bool) {
	var best, bestAt time.Time
	found := false
	for _, h := range hits {
		if !h.reset.After(now) {
			continue
		}
		if !found || h.observed.After(bestAt) || (h.observed.Equal(bestAt) && h.reset.After(best)) {
			found = true
			best = h.reset
			bestAt = h.observed
		}
	}
	return best, found
}
