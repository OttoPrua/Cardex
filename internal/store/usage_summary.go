package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"github.com/OttoPrua/Cardex/internal/runner"
)

// AttemptUsageSummary is numeric evidence for one persisted attempt. It does
// not count provider turns or tool calls as additional attempts.
type AttemptUsageSummary struct {
	ID       string               `json:"id"`
	Index    int                  `json:"index"`
	Total    *int64               `json:"total"`
	Source   string               `json:"source,omitempty"`
	Receipt  *runner.UsageReceipt `json:"usage_receipt,omitempty"`
	NonCache *int64               `json:"non_cache"`
}

// CardUsageSummary separates the sum of known values from a complete total.
// Total is null when any attempt is unknown or the sum overflows.
type CardUsageSummary struct {
	Card             string                `json:"card"`
	Attempts         []AttemptUsageSummary `json:"attempts"`
	Total            *int64                `json:"total"`
	KnownTotal       *int64                `json:"known_total"`
	UnknownAttempts  int                   `json:"unknown_attempts"`
	Overflow         bool                  `json:"overflow"`
	NonCacheTotal    *int64                `json:"non_cache_total"`
	NonCacheKnown    *int64                `json:"non_cache_known_total"`
	NonCacheUnknown  int                   `json:"non_cache_unknown_attempts"`
	NonCacheOverflow bool                  `json:"non_cache_overflow"`
}

// SummarizeCardUsage counts each persisted attempt exactly once. Looking at
// stream samples or host events here would double count cumulative usage.
func (s *Store) SummarizeCardUsage(ctx context.Context, cardID string) (CardUsageSummary, error) {
	if cardID == "" {
		return CardUsageSummary{}, fmt.Errorf("a card id is required")
	}
	if _, err := s.GetCard(ctx, cardID); err != nil {
		return CardUsageSummary{}, err
	}
	attempts, err := s.ListAttempts(ctx, cardID)
	if err != nil {
		return CardUsageSummary{}, err
	}
	sort.Slice(attempts, func(i, j int) bool {
		if attempts[i].Index == attempts[j].Index {
			return attempts[i].ID < attempts[j].ID
		}
		return attempts[i].Index < attempts[j].Index
	})
	report := CardUsageSummary{Card: cardID, Attempts: make([]AttemptUsageSummary, 0, len(attempts))}
	var sum int64
	var known int
	var nonCacheSum int64
	var nonCacheKnown int
	for _, a := range attempts {
		x := AttemptUsageSummary{ID: a.ID, Index: a.Index, Source: a.Usage.Source}
		if a.Usage.Source == "" || a.Usage.Confidence <= 0 || a.Usage.Tokens < 0 {
			report.UnknownAttempts++
		} else {
			n := a.Usage.Tokens
			x.Total = &n
			known++
			if n > math.MaxInt64-sum {
				report.Overflow = true
			} else {
				sum += n
			}
		}
		if receipt, ok := s.attemptUsageReceipt(ctx, a.ID); ok {
			x.Receipt = &receipt
			x.NonCache = runner.NonCacheFromReceipt(receipt)
		}
		if x.NonCache == nil {
			report.NonCacheUnknown++
		} else if *x.NonCache > math.MaxInt64-nonCacheSum {
			report.NonCacheOverflow = true
		} else {
			nonCacheSum += *x.NonCache
			nonCacheKnown++
		}
		report.Attempts = append(report.Attempts, x)
	}
	if !report.Overflow && (known > 0 || len(attempts) == 0) {
		report.KnownTotal = &sum
		if report.UnknownAttempts == 0 {
			report.Total = &sum
		}
	}
	if !report.NonCacheOverflow && (nonCacheKnown > 0 || len(attempts) == 0) {
		report.NonCacheKnown = &nonCacheSum
		if report.NonCacheUnknown == 0 {
			report.NonCacheTotal = &nonCacheSum
		}
	}
	return report, nil
}

func (s *Store) attemptUsageReceipt(ctx context.Context, attemptID string) (runner.UsageReceipt, bool) {
	events, err := s.ListEvents(ctx, "attempt:"+attemptID)
	if err != nil {
		return runner.UsageReceipt{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type != "host_finish" && events[i].Type != "host_lost" {
			continue
		}
		var payload struct {
			Receipt runner.UsageReceipt `json:"usage_receipt"`
		}
		if json.Unmarshal(events[i].Data, &payload) != nil || payload.Receipt.Version == 0 && payload.Receipt.Source == "" && payload.Receipt.Total == nil {
			continue
		}
		return payload.Receipt, true
	}
	return runner.UsageReceipt{}, false
}
