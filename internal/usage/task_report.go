package usage

import (
	"math"
	"strings"
)

// Coverage reports the attempts with usable evidence beside the total. Percent
// is nil when there are no attempts.
type Coverage struct {
	KnownAttempts int      `json:"known_attempts"`
	TotalAttempts int      `json:"total_attempts"`
	Percent       *float64 `json:"coverage_percentage,omitempty"`
}

// TaskUsage is the operator cost view for one completed original task. Full
// totals stay nil when any attempt is missing that value; known totals sum only
// the attempts that recorded it.
type TaskUsage struct {
	ObjectiveID  string `json:"objective_id,omitempty"`
	RootCardID   string `json:"root_card_id,omitempty"`
	AttemptCount int    `json:"attempt_count"`
	Tokens       Tokens `json:"tokens"`

	TotalTokens         *int64   `json:"total_tokens,omitempty"`
	KnownTotalTokens    *int64   `json:"known_total_tokens,omitempty"`
	NonCacheTokens      *int64   `json:"non_cache_tokens,omitempty"`
	KnownNonCacheTokens *int64   `json:"known_non_cache_tokens,omitempty"`
	NonCacheCoverage    Coverage `json:"non_cache_coverage"`
	TokenCoverage       Coverage `json:"token_coverage"`

	AcceptanceSeconds      *float64 `json:"acceptance_seconds,omitempty"`
	KnownAcceptanceSeconds *float64 `json:"known_acceptance_seconds,omitempty"`
	AcceptanceCoverage     Coverage `json:"acceptance_coverage"`
	TestSeconds            *float64 `json:"test_seconds,omitempty"`
	KnownTestSeconds       *float64 `json:"known_test_seconds,omitempty"`
	TestCoverage           Coverage `json:"test_coverage"`

	acceptance  durationSum
	test        durationSum
	totalTokens durationSum
	nonCache    durationSum
}

// TaskReport contains only completed original tasks. Total is their aggregate;
// shared design/research and unattributed costs are not copied onto them.
type TaskReport struct {
	CompletedTasks int         `json:"completed_tasks"`
	Tasks          []TaskUsage `json:"tasks"`
	Total          TaskUsage   `json:"total"`
}

// SummarizeTasks builds an operator report from the same deduplicated lineage
// as Summarize. Merged roots without a counted attempt are omitted.
func SummarizeTasks(g Graph) TaskReport {
	base := Summarize(g)
	out := TaskReport{Tasks: []TaskUsage{}}
	acceptance := acceptanceDurations(g.Attempts)
	for _, root := range base.Roots {
		if !root.Merged || root.AttemptCount == 0 {
			continue
		}
		task := TaskUsage{
			ObjectiveID:  root.ObjectiveID,
			RootCardID:   root.RootCardID,
			AttemptCount: root.AttemptCount,
			Tokens:       root.Tokens,
		}
		for _, attempt := range root.Attempts {
			task.totalTokens.observe(totalTokenOf(attempt))
			task.nonCache.observe(nonCacheOf(attempt))
			task.acceptance.observe(acceptance.value(attempt.ID))
			task.test.observe(testDuration(attempt))
		}
		task.setTotalTokens()
		task.setNonCache()
		task.setDurations()
		out.Tasks = append(out.Tasks, task)
		out.CompletedTasks++
		out.Total.add(task)
	}
	return out
}

func coverage(known, total int) Coverage {
	c := Coverage{KnownAttempts: known, TotalAttempts: total}
	if total > 0 {
		p := float64(known) * 100 / float64(total)
		c.Percent = &p
	}
	return c
}

func totalTokenOf(a AttemptView) *int64 {
	if a.Quality != QualityPartial && a.Quality != QualityTerminal {
		return nil
	}
	if a.ReceiptTotal != nil {
		return cloneIntPtr(a.ReceiptTotal)
	}
	return cloneIntPtr(a.LegacyTokens)
}

func nonCacheOf(a AttemptView) *int64 {
	if a.UncachedInput == nil || a.Output == nil || *a.Output > math.MaxInt64-*a.UncachedInput {
		return nil
	}
	n := *a.UncachedInput + *a.Output
	return &n
}

func testDuration(a AttemptView) *int64 {
	if a.Tools == nil || a.Tools.Categories == nil || a.Tools.Categories.Test == nil {
		return nil
	}
	return a.Tools.Categories.Test.DurationMS
}

type tokenSum struct {
	full     *int64
	known    *int64
	missing  bool
	overflow bool
	observed bool
}

func (s *tokenSum) observe(v *int64) {
	s.observed = true
	if v == nil {
		s.missing = true
		return
	}
	s.full = addInt(s.full, *v, &s.overflow)
	s.known = addInt(s.known, *v, &s.overflow)
}

func (s *tokenSum) add(full, known *int64, overflow bool) {
	s.observed = true
	if full == nil {
		s.missing = true
	} else {
		s.full = addInt(s.full, *full, &s.overflow)
	}
	if known != nil {
		s.known = addInt(s.known, *known, &s.overflow)
	}
	s.overflow = s.overflow || overflow
}

func (s tokenSum) values() (full, known *int64) {
	if !s.observed || s.overflow {
		return nil, nil
	}
	if s.missing {
		return nil, cloneIntPtr(s.known)
	}
	return cloneIntPtr(s.full), cloneIntPtr(s.known)
}

func addInt(sum *int64, v int64, overflow *bool) *int64 {
	if *overflow {
		return nil
	}
	if v < 0 || (sum != nil && v > math.MaxInt64-*sum) {
		*overflow = true
		return nil
	}
	if sum == nil {
		sum = new(int64)
	}
	*sum += v
	return sum
}

func (t *TaskUsage) setTotalTokens() {
	full, known := t.totalTokens.tokenSum.values()
	t.TotalTokens, t.KnownTotalTokens = full, known
	t.TokenCoverage = coverage(t.totalTokens.knownAttempts, t.totalTokens.totalAttempts)
}

func (t *TaskUsage) setNonCache() {
	full, known := t.nonCache.tokenSum.values()
	t.NonCacheTokens, t.KnownNonCacheTokens = full, known
	t.NonCacheCoverage = coverage(t.nonCache.knownAttempts, t.nonCache.totalAttempts)
}

type durationSum struct {
	tokenSum
	knownAttempts int
	totalAttempts int
}

func (s *durationSum) observe(v *int64) {
	s.totalAttempts++
	if v != nil {
		s.knownAttempts++
	}
	s.tokenSum.observe(v)
}

func (s *durationSum) add(other durationSum) {
	s.knownAttempts += other.knownAttempts
	s.totalAttempts += other.totalAttempts
	s.tokenSum.add(other.full, other.known, other.overflow)
	s.missing = s.missing || other.missing
}

func (s durationSum) values() (full, known *float64) {
	fullMS, knownMS := s.tokenSum.values()
	return millisecondsSeconds(fullMS), millisecondsSeconds(knownMS)
}

func millisecondsSeconds(v *int64) *float64 {
	if v == nil {
		return nil
	}
	seconds := float64(*v) / 1000
	return &seconds
}

func (t *TaskUsage) setDurations() {
	t.AcceptanceSeconds, t.KnownAcceptanceSeconds = t.acceptance.values()
	t.AcceptanceCoverage = coverage(t.acceptance.knownAttempts, t.acceptance.totalAttempts)
	t.TestSeconds, t.KnownTestSeconds = t.test.values()
	t.TestCoverage = coverage(t.test.knownAttempts, t.test.totalAttempts)
}

func (t *TaskUsage) add(other TaskUsage) {
	first := t.AttemptCount == 0
	t.AttemptCount += other.AttemptCount
	t.totalTokens.add(other.totalTokens)
	t.nonCache.add(other.nonCache)
	t.acceptance.add(other.acceptance)
	t.test.add(other.test)

	if first {
		t.Tokens = cloneTokens(other.Tokens)
	} else {
		addTokenTotals(&t.Tokens, other.Tokens)
	}
	t.setTotalTokens()
	t.setNonCache()
	t.setDurations()
}

func cloneTokens(in Tokens) Tokens {
	return Tokens{
		Input:              cloneIntPtr(in.Input),
		UncachedInput:      cloneIntPtr(in.UncachedInput),
		CacheRead:          cloneIntPtr(in.CacheRead),
		CacheWrite:         cloneIntPtr(in.CacheWrite),
		Output:             cloneIntPtr(in.Output),
		Reasoning:          cloneIntPtr(in.Reasoning),
		KnownInput:         cloneIntPtr(in.KnownInput),
		KnownUncachedInput: cloneIntPtr(in.KnownUncachedInput),
		KnownCacheRead:     cloneIntPtr(in.KnownCacheRead),
		KnownCacheWrite:    cloneIntPtr(in.KnownCacheWrite),
		KnownOutput:        cloneIntPtr(in.KnownOutput),
		KnownReasoning:     cloneIntPtr(in.KnownReasoning),
		Overflow:           in.Overflow,
	}
}

func addTokenTotals(total *Tokens, other Tokens) {
	total.Overflow = total.Overflow || other.Overflow
	addTokenField(&total.Input, &total.KnownInput, other.Input, other.KnownInput, &total.Overflow)
	addTokenField(&total.UncachedInput, &total.KnownUncachedInput, other.UncachedInput, other.KnownUncachedInput, &total.Overflow)
	addTokenField(&total.CacheRead, &total.KnownCacheRead, other.CacheRead, other.KnownCacheRead, &total.Overflow)
	addTokenField(&total.CacheWrite, &total.KnownCacheWrite, other.CacheWrite, other.KnownCacheWrite, &total.Overflow)
	addTokenField(&total.Output, &total.KnownOutput, other.Output, other.KnownOutput, &total.Overflow)
	addTokenField(&total.Reasoning, &total.KnownReasoning, other.Reasoning, other.KnownReasoning, &total.Overflow)
}

func addTokenField(full, known **int64, otherFull, otherKnown *int64, overflow *bool) {
	if otherFull == nil {
		*full = nil
	} else if *full != nil {
		*full = addInt(*full, *otherFull, overflow)
	}
	if otherKnown != nil {
		*known = addInt(*known, *otherKnown, overflow)
	}
	if *overflow {
		*full = nil
		*known = nil
	}
}

type durationLookup struct {
	values    map[string]*int64
	conflicts map[string]bool
}

func acceptanceDurations(attempts []Attempt) durationLookup {
	out := durationLookup{values: map[string]*int64{}, conflicts: map[string]bool{}}
	for _, attempt := range attempts {
		id := strings.TrimSpace(attempt.ID)
		if previous, ok := out.values[id]; ok && !intEqual(previous, attempt.AcceptanceDurationMS) {
			out.conflicts[id] = true
		}
		out.values[id] = cloneIntPtr(attempt.AcceptanceDurationMS)
	}
	return out
}

func (l durationLookup) value(id string) *int64 {
	if l.conflicts[id] {
		return nil
	}
	return cloneIntPtr(l.values[id])
}
