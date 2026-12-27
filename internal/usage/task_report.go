package usage

import "math"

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

	// Only Total has a manager rollup. Objective reads cannot be apportioned to roots.
	Manager *ManagerAttribution `json:"manager,omitempty"`

	fields      fieldSet
	acceptance  durationSum
	test        durationSum
	totalTokens durationSum
	nonCache    durationSum
}

// TaskReport contains only completed original tasks. Total is their aggregate;
// shared design/research and unattributed costs are not copied onto them.
type TaskReport struct {
	CompletedTasks     int                           `json:"completed_tasks"`
	Tasks              []TaskUsage                   `json:"tasks"`
	Total              TaskUsage                     `json:"total"`
	ManagerByObjective map[string]ManagerAttribution `json:"manager_by_objective,omitempty"`
}

// SummarizeTasks builds an operator report from the same deduplicated lineage
// as Summarize. Merged roots without a counted attempt are omitted.
func SummarizeTasks(g Graph) TaskReport {
	base := Summarize(g)
	out := TaskReport{Tasks: []TaskUsage{}}
	for _, root := range base.Roots {
		if !root.Merged {
			continue
		}
		task := TaskUsage{
			ObjectiveID: root.ObjectiveID,
			RootCardID:  root.RootCardID,
		}
		for _, attempt := range root.Attempts {
			if attempt.Evidence != EvidenceNormal {
				continue
			}
			task.AttemptCount++
			task.fields.addView(attempt)
			task.totalTokens.observe(totalTokenOf(attempt))
			task.nonCache.observe(nonCacheOf(attempt))
			task.acceptance.observe(attempt.acceptanceDurationMS)
			task.test.observe(testDuration(attempt))
		}
		if task.AttemptCount == 0 {
			continue
		}
		task.Tokens = task.fields.tokens()
		task.setTotalTokens()
		task.setNonCache()
		task.setDurations()
		out.Tasks = append(out.Tasks, task)
		out.CompletedTasks++
		out.Total.add(task)
	}
	if len(g.Managers) > 0 && out.CompletedTasks > 0 {
		out.addManagers(g.Managers)
	}
	return out
}

func (r *TaskReport) addManagers(managers map[string]ManagerAttribution) {
	completed := make(map[string]int)
	for _, task := range r.Tasks {
		completed[task.ObjectiveID]++
	}
	r.ManagerByObjective = make(map[string]ManagerAttribution, len(completed))
	var reads, polls, wakes tokenSum
	for id, count := range completed {
		m := managers[id]
		m.Coverage = CoveragePartial
		m.PollsPerCompletedTask = pollsPerTask(m.PollCalls, count)
		r.ManagerByObjective[id] = m
		reads.observe(m.ReadCalls)
		polls.observe(m.PollCalls)
		wakes.observe(m.WakeCount)
	}
	m := &ManagerAttribution{Coverage: CoveragePartial}
	m.ReadCalls, _ = reads.values()
	m.PollCalls, _ = polls.values()
	m.WakeCount, _ = wakes.values()
	m.PollsPerCompletedTask = pollsPerTask(m.PollCalls, r.CompletedTasks)
	r.Total.Manager = m
}

func pollsPerTask(polls *int64, completed int) *float64 {
	if polls == nil || completed == 0 {
		return nil
	}
	n := float64(*polls) / float64(completed)
	return &n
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
	return cloneIntPtr(a.totalTokens)
}

func nonCacheOf(a AttemptView) *int64 {
	return cloneIntPtr(a.nonCacheTokens)
}

func testDuration(a AttemptView) *int64 {
	// Acceptance can supply test time when there is no executor protocol
	// or a complete stream has no tests. It cannot fill a gap in a run.
	tools := a.Tools
	if tools == nil {
		return a.acceptanceTestMS
	}
	if tools.interrupted || tools.streamUnclosed || tools.mayHaveUncountedTests {
		return nil
	}
	if tools.Coverage == CoverageUnknown {
		return a.acceptanceTestMS
	}
	if !a.Terminal && !tools.streamCompleted {
		return nil
	}
	if cats := tools.Categories; cats != nil && cats.Test != nil && cats.Test.Calls > 0 {
		// Measured zero and missing timing are both authoritative here.
		return cloneIntPtr(cats.Test.DurationMS)
	}
	if tools.Coverage != CoverageComplete {
		return nil
	}
	// A test-free executor cannot establish zero test time for separately
	// recorded acceptance work whose test portion is unknown.
	if a.acceptanceTestMS != nil || (a.acceptanceDurationMS != nil && *a.acceptanceDurationMS > 0) {
		return a.acceptanceTestMS
	}
	return cloneInt(0)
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
	t.AttemptCount += other.AttemptCount
	t.fields.merge(other.fields)
	t.totalTokens.add(other.totalTokens)
	t.nonCache.add(other.nonCache)
	t.acceptance.add(other.acceptance)
	t.test.add(other.test)

	t.Tokens = t.fields.tokens()
	t.setTotalTokens()
	t.setNonCache()
	t.setDurations()
}
