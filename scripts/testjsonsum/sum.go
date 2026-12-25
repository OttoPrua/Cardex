package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// Event is one line of `go test -json` output.
// Elapsed is seconds. Go prints it with 0.01s resolution on pass, fail, and skip lines.
type Event struct {
	Time        time.Time
	Action      string
	Package     string
	Test        string
	Elapsed     *float64
	Output      string
	OutputType  string
	FailedBuild string
}

// Summary is an offline profile of one or more test JSON streams.
type Summary struct {
	Packages  []PackageSummary `json:"packages"`
	Truncated bool             `json:"truncated,omitempty"`
	Warning   string           `json:"warning,omitempty"`
	Events    int              `json:"events"`
}

// PackageSummary is one tested package.
// Totals do not add parent elapsed and subtest elapsed together.
type PackageSummary struct {
	Package     string `json:"package"`
	Result      string `json:"result"`
	FailedBuild string `json:"failed_build,omitempty"`

	// PackageWallMS is the package-level Elapsed from JSON: the test binary's wall clock.
	PackageWallMS    int64 `json:"package_wall_ms"`
	PackageWallKnown bool  `json:"package_wall_known"`

	// TopLevelElapsedSumMS sums Elapsed of top-level tests only.
	// Sequential subtests are already inside those numbers.
	TopLevelElapsedSumMS int64 `json:"top_level_elapsed_sum_ms"`
	// DirectSubtestElapsedSumMS sums Elapsed of subtests whose time sits inside a
	// top-level test and not inside another subtest. It is a breakdown, not an
	// addition to the package wall or the top-level sum.
	DirectSubtestElapsedSumMS int64 `json:"direct_subtest_elapsed_sum_ms"`

	// ParallelOverlapMS is time that would be counted twice if top-level running
	// intervals were summed. Subtest intervals are excluded so nesting is not
	// treated as parallelism. Running intervals omit t.Parallel pause gaps.
	// Intervals use JSON timestamps, so a wall-clock step can inflate them
	// without changing elapsed_ms or package_wall_ms.
	ParallelOverlapMS        int64 `json:"parallel_overlap_ms"`
	TopLevelRunningSumMS     int64 `json:"top_level_running_sum_ms"`
	TopLevelRunningUnionMS   int64 `json:"top_level_running_union_ms"`
	SubtestParallelOverlapMS int64 `json:"subtest_parallel_overlap_ms"`
	// WallSkewCount counts top-level tests whose timestamp span and Elapsed differ by more than 500ms.
	WallSkewCount int   `json:"wall_skew_count,omitempty"`
	WallSkewMS    int64 `json:"wall_skew_ms,omitempty"`

	TopLevelCount int `json:"top_level_count"`
	SubtestCount  int `json:"subtest_count"`
	Pass          int `json:"pass"`
	Fail          int `json:"fail"`
	Skip          int `json:"skip"`
	Incomplete    int `json:"incomplete"`

	TopGroups   []Group `json:"top_groups"`
	TopSubtests []Row   `json:"top_subtests"`
	Failures    []Fail  `json:"failures,omitempty"`
	Excerpt     string  `json:"excerpt,omitempty"`
}

// Group is one top-level test. Its elapsed and wall already cover sequential subtests.
type Group struct {
	Row
	Subtests []Row `json:"subtests,omitempty"`
}

// Row is one test or subtest. Subtest is empty for a top-level test.
type Row struct {
	Package        string `json:"package"`
	Test           string `json:"test"`
	Subtest        string `json:"subtest"`
	ElapsedMS      int64  `json:"elapsed_ms"`
	ElapsedKnown   bool   `json:"elapsed_known"`
	WallMS         int64  `json:"wall_ms"`
	WallKnown      bool   `json:"wall_known"`
	WallEstimated  bool   `json:"wall_estimated,omitempty"`
	RunningMS      int64  `json:"running_ms"`
	RunningKnown   bool   `json:"running_known"`
	ExclusiveMS    int64  `json:"exclusive_ms"`
	ExclusiveKnown bool   `json:"exclusive_known"`
	// ChildElapsedExceedsParentMS is set when sequential children report more
	// elapsed than the parent by more than the 0.01s print resolution.
	// Parallel children are not subtracted from the parent, so they do not set this.
	ChildElapsedExceedsParentMS int64  `json:"child_elapsed_exceeds_parent_ms,omitempty"`
	Result                      string `json:"result"`
	Parallel                    bool   `json:"parallel,omitempty"`
	WallSkew                    bool   `json:"wall_skew,omitempty"`
	Runs                        int    `json:"runs,omitempty"`
}

// Fail is a failed or incomplete test, with a short output excerpt.
type Fail struct {
	Package string `json:"package"`
	Test    string `json:"test"`
	Subtest string `json:"subtest"`
	Result  string `json:"result"`
	Excerpt string `json:"excerpt,omitempty"`
}

type interval struct {
	start time.Time
	end   time.Time
}

type clock struct {
	runAt     time.Time
	endAt     time.Time
	hasRun    bool
	hasEnd    bool
	sawPause  bool
	open      bool
	openAt    time.Time
	gapStart  time.Time
	inGap     bool
	intervals []interval
}

func (c *clock) on(action string, t time.Time) {
	switch action {
	case "run":
		if t.IsZero() {
			return
		}
		if !c.hasRun {
			c.hasRun = true
			c.runAt = t
		}
		c.openInterval(t)
	case "cont":
		c.sawPause = true
		if t.IsZero() {
			return
		}
		if c.inGap {
			c.inGap = false
		}
		c.openInterval(t)
	case "pause":
		c.sawPause = true
		if t.IsZero() {
			return
		}
		c.closeInterval(t)
		c.gapStart = t
		c.inGap = true
	case "pass", "fail", "skip", "bench":
		if t.IsZero() {
			return
		}
		c.hasEnd = true
		c.endAt = t
		c.closeInterval(t)
		c.inGap = false
	}
}

func (c *clock) openInterval(t time.Time) {
	if c.open {
		return
	}
	c.open = true
	c.openAt = t
}

func (c *clock) closeInterval(t time.Time) {
	if !c.open {
		return
	}
	if t.After(c.openAt) {
		c.intervals = append(c.intervals, interval{c.openAt, t})
	}
	c.open = false
}

func (c *clock) wall() (time.Duration, bool) {
	if !c.hasRun || !c.hasEnd {
		return 0, false
	}
	return c.endAt.Sub(c.runAt), true
}

// finishOpen closes a still-running interval at t. Used for tests that never
// emitted pass, fail, or skip, such as a package timeout.
func (c *clock) finishOpen(t time.Time) {
	if t.IsZero() {
		return
	}
	if !c.hasRun {
		return
	}
	c.closeInterval(t)
	if !c.hasEnd {
		c.hasEnd = true
		c.endAt = t
	}
}

type attempt struct {
	elapsed     *float64
	result      string
	clock       clock
	excerpt     string
	diagnostics string
	// wallEstimated is set when the terminal timestamp was synthesized because
	// the test never finished.
	wallEstimated bool
}

func (a *attempt) done() bool {
	return a.result != "" && a.result != "incomplete"
}

type testState struct {
	full     string
	attempts []*attempt
}

func (s *testState) cur() *attempt {
	if len(s.attempts) == 0 {
		a := &attempt{}
		s.attempts = append(s.attempts, a)
		return a
	}
	return s.attempts[len(s.attempts)-1]
}

type pkgState struct {
	name          string
	result        string
	elapsed       *float64
	end           time.Time
	hasEnd        bool
	failedBuild   string
	tests         map[string]*testState
	order         []string
	excerpt       string
	keepFollowing int
}

type ingester struct {
	pkgs   map[string]*pkgState
	order  []string
	events int
}

func (g *ingester) pkg(name string) *pkgState {
	if g.pkgs == nil {
		g.pkgs = map[string]*pkgState{}
	}
	p, ok := g.pkgs[name]
	if !ok {
		p = &pkgState{name: name, tests: map[string]*testState{}}
		g.pkgs[name] = p
		g.order = append(g.order, name)
	}
	return p
}

func (p *pkgState) test(full string) *testState {
	s, ok := p.tests[full]
	if !ok {
		s = &testState{full: full}
		p.tests[full] = s
		p.order = append(p.order, full)
	}
	return s
}

func (g *ingester) add(e Event) {
	g.events++
	switch e.Action {
	case "start", "output", "run", "pause", "cont", "pass", "fail", "skip", "bench", "build-fail", "build-output":
	default:
		return
	}
	p := g.pkg(e.Package)
	if e.FailedBuild != "" {
		p.failedBuild = e.FailedBuild
	}
	if e.Test == "" {
		g.addPackage(p, e)
		return
	}
	g.addTest(p, e)
}

func (g *ingester) addPackage(p *pkgState, e Event) {
	switch e.Action {
	case "pass", "fail", "skip":
		p.result = e.Action
		if e.Elapsed != nil {
			p.elapsed = e.Elapsed
		}
		if !e.Time.IsZero() {
			p.hasEnd = true
			p.end = e.Time
		}
	case "build-fail":
		if p.result == "" {
			p.result = "fail"
		}
	case "output", "build-output":
		if keepOutput(e) {
			p.excerpt = appendExcerpt(p.excerpt, e.Output)
			if strings.Contains(e.Output, "running tests") || strings.Contains(e.Output, "timed out") {
				p.keepFollowing = 40
			}
			return
		}
		if p.keepFollowing > 0 {
			p.keepFollowing--
			p.excerpt = appendExcerpt(p.excerpt, e.Output)
		}
	}
}

func (g *ingester) addTest(p *pkgState, e Event) {
	s := p.test(e.Test)
	switch e.Action {
	case "run":
		// A second run of the same name is another -count attempt.
		// The first event also arrives before hasRun is set, and must stay
		// on the attempt that already collected earlier output.
		if len(s.attempts) == 0 {
			s.attempts = append(s.attempts, &attempt{})
		} else {
			prev := s.attempts[len(s.attempts)-1]
			if prev.result != "" || prev.clock.hasRun {
				s.attempts = append(s.attempts, &attempt{})
			}
		}
		s.cur().clock.on("run", e.Time)
	case "pause", "cont":
		s.cur().clock.on(e.Action, e.Time)
	case "pass", "fail", "skip", "bench":
		cur := s.cur()
		if cur.result != "" {
			s.attempts = append(s.attempts, &attempt{})
			cur = s.cur()
		}
		cur.result = e.Action
		cur.elapsed = e.Elapsed
		cur.clock.on(e.Action, e.Time)
	case "output":
		cur := s.cur()
		if keepOutput(e) {
			cur.diagnostics = appendExcerpt(cur.diagnostics, e.Output)
		} else {
			cur.excerpt = appendExcerpt(cur.excerpt, e.Output)
		}
	}
}

func keepOutput(e Event) bool {
	if e.OutputType == "error" || e.OutputType == "error-continue" {
		return true
	}
	s := e.Output
	return strings.Contains(s, "panic:") || strings.Contains(s, "timed out") || strings.Contains(s, "FAIL\t") || strings.Contains(s, "running tests")
}

func appendExcerpt(dst, line string) string {
	const max = 4000
	if len(dst) >= max {
		return dst
	}
	trim := strings.TrimSpace(line)
	if trim == "" {
		return dst
	}
	if strings.HasPrefix(trim, "===") || strings.HasPrefix(trim, "---") {
		return dst
	}
	if len(dst)+len(line) > max {
		line = line[:max-len(dst)]
	}
	return dst + line
}

// Summarize reads newline-delimited `go test -json` events.
// topN limits the ranked top-level groups and the ranked subtests.
// A non-positive topN keeps every row. A truncated final value is reported
// on Summary.Truncated; events parsed before it are still returned.
func Summarize(r io.Reader, topN int) (*Summary, error) {
	return SummarizeReaders([]io.Reader{r}, topN)
}

// SummarizeReaders reads each stream in order, as separate `go test` invocations.
func SummarizeReaders(rs []io.Reader, topN int) (*Summary, error) {
	g := &ingester{}
	var warns []string
	truncated := false
	for _, r := range rs {
		dec := json.NewDecoder(r)
		for {
			var e Event
			if err := dec.Decode(&e); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				truncated = true
				warns = append(warns, err.Error())
				break
			}
			g.add(e)
		}
	}
	if g.events == 0 {
		if len(warns) > 0 {
			return nil, fmt.Errorf("read test json: %s", warns[0])
		}
		return nil, errors.New("no test json events")
	}
	sum := g.finish(topN)
	sum.Truncated = truncated
	sum.Warning = strings.Join(warns, "; ")
	return sum, nil
}

func (g *ingester) finish(topN int) *Summary {
	out := &Summary{Events: g.events}
	for _, name := range g.order {
		out.Packages = append(out.Packages, g.pkgs[name].finish(topN))
	}
	return out
}

func (p *pkgState) finish(topN int) PackageSummary {
	// Tests that are still open inherit the package end, or the latest
	// timestamp seen on this package, so a timeout still has a wall clock.
	end := p.end
	if !p.hasEnd {
		end = p.latest()
	}
	for _, full := range p.order {
		s := p.tests[full]
		cur := s.cur()
		if cur.result == "" {
			cur.result = "incomplete"
			cur.wallEstimated = true
			if !end.IsZero() {
				cur.clock.finishOpen(end)
			}
		}
	}

	rows := make([]built, 0, len(p.order))
	for _, full := range p.order {
		rows = append(rows, p.build(full))
	}
	byName := map[string]*built{}
	for i := range rows {
		byName[rows[i].full] = &rows[i]
	}

	sum := PackageSummary{
		Package:     p.name,
		Result:      p.result,
		FailedBuild: p.failedBuild,
		Excerpt:     strings.TrimSpace(p.excerpt),
	}
	if p.result == "" {
		sum.Result = "incomplete"
	}
	if p.elapsed != nil {
		sum.PackageWallKnown = true
		sum.PackageWallMS = secToMS(*p.elapsed)
	}

	var topRunning []interval
	var topRows []built
	for i := range rows {
		b := &rows[i]
		switch b.row.Result {
		case "pass":
			sum.Pass++
		case "fail", "bench":
			if b.row.Result == "fail" {
				sum.Fail++
			}
		case "skip":
			sum.Skip++
		default:
			sum.Incomplete++
		}
		if b.row.Result == "fail" || b.row.Result == "incomplete" {
			sum.Failures = append(sum.Failures, Fail{
				Package: b.row.Package,
				Test:    b.row.Test,
				Subtest: b.row.Subtest,
				Result:  b.row.Result,
				Excerpt: strings.TrimSpace(b.excerpt),
			})
		}
		if !b.isSub {
			sum.TopLevelCount++
			if b.row.ElapsedKnown {
				sum.TopLevelElapsedSumMS += b.row.ElapsedMS
			}
			topRunning = append(topRunning, b.running...)
			topRows = append(topRows, *b)
		} else {
			sum.SubtestCount++
		}
		// Only top-level rows. A subtest's timestamp skew is already inside its parent span.
		if b.row.WallSkew && !b.isSub {
			sum.WallSkewCount++
			delta := b.row.WallMS - b.row.ElapsedMS
			if delta < 0 {
				delta = -delta
			}
			sum.WallSkewMS += delta
		}
	}
	kidsOf := map[string][]*built{}
	for i := range rows {
		parent := resolveParent(&rows[i], byName)
		if parent == nil {
			continue
		}
		kidsOf[parent.full] = append(kidsOf[parent.full], &rows[i])
	}
	for i := range rows {
		if rows[i].isSub {
			continue
		}
		for _, ch := range kidsOf[rows[i].full] {
			if ch.row.ElapsedKnown {
				sum.DirectSubtestElapsedSumMS += ch.row.ElapsedMS
			}
		}
	}

	runSum, runUnion, overlap := overlapOf(topRunning)
	sum.TopLevelRunningSumMS = durMS(runSum)
	sum.TopLevelRunningUnionMS = durMS(runUnion)
	sum.ParallelOverlapMS = durMS(overlap)

	// Exclusive time subtracts children whose elapsed is inside this test.
	// A slash in a t.Run name does not by itself make one subtest contain another;
	// a later sibling is attached to the ancestor whose timestamp span covers it.
	for i := range rows {
		b := &rows[i]
		var seqSum int64
		var seqN int
		var missingSeq bool
		var parallelKids []interval
		for _, ch := range kidsOf[b.full] {
			if ch.row.Parallel {
				parallelKids = append(parallelKids, ch.running...)
				continue
			}
			seqN++
			if !ch.row.ElapsedKnown {
				missingSeq = true
				continue
			}
			seqSum += ch.row.ElapsedMS
		}
		if len(parallelKids) > 0 {
			_, _, ov := overlapOf(parallelKids)
			sum.SubtestParallelOverlapMS += durMS(ov)
		}
		if !b.row.ElapsedKnown || missingSeq {
			continue
		}
		ex, exceeds := exclusiveElapsed(b.row.ElapsedMS, seqSum, seqN)
		b.row.ExclusiveMS = ex
		b.row.ExclusiveKnown = true
		b.row.ChildElapsedExceedsParentMS = exceeds
	}

	sort.SliceStable(topRows, func(i, j int) bool {
		return rankLess(topRows[i], topRows[j])
	})
	groupLimit := topN
	if groupLimit < 1 || groupLimit > len(topRows) {
		groupLimit = len(topRows)
	}
	for _, b := range topRows[:groupLimit] {
		g := Group{Row: byName[b.full].row}
		var kids []built
		for _, ch := range kidsOf[b.full] {
			kids = append(kids, *ch)
		}
		sort.SliceStable(kids, func(i, j int) bool {
			return rankLess(kids[i], kids[j])
		})
		for _, ch := range kids {
			g.Subtests = append(g.Subtests, ch.row)
		}
		sum.TopGroups = append(sum.TopGroups, g)
	}

	var subs []built
	for i := range rows {
		if rows[i].isSub {
			subs = append(subs, rows[i])
		}
	}
	sort.SliceStable(subs, func(i, j int) bool {
		return rankLess(subs[i], subs[j])
	})
	subLimit := topN
	if subLimit < 1 || subLimit > len(subs) {
		subLimit = len(subs)
	}
	for _, b := range subs[:subLimit] {
		sum.TopSubtests = append(sum.TopSubtests, byName[b.full].row)
	}
	return sum
}

func rankLess(a, b built) bool {
	ak, bk := rankKey(a), rankKey(b)
	if ak != bk {
		return ak > bk
	}
	if a.full != b.full {
		return a.full < b.full
	}
	return false
}

func rankKey(b built) int64 {
	// Elapsed is the monotonic duration printed by the testing package.
	// Timestamp spans are wall-clock and move if the system clock steps.
	if b.row.ElapsedKnown {
		return b.row.ElapsedMS
	}
	if b.row.WallKnown {
		return b.row.WallMS
	}
	return 0
}

type built struct {
	full    string
	isSub   bool
	row     Row
	running []interval
	spans   []interval
	excerpt string
}

func (p *pkgState) build(full string) built {
	s := p.tests[full]
	top, sub := splitTest(full)
	b := built{
		full:  full,
		isSub: sub != "",
		row: Row{
			Package: p.name,
			Test:    top,
			Subtest: sub,
			Runs:    len(s.attempts),
		},
	}
	var elapsedSum int64
	elapsedN := 0
	var wallSum int64
	wallN := 0
	estimated := false
	var runningSum time.Duration
	runningN := 0
	parallel := false
	result := ""
	diagnostics := ""
	for _, a := range s.attempts {
		if a.elapsed != nil {
			elapsedSum += secToMS(*a.elapsed)
			elapsedN++
		}
		if w, ok := a.clock.wall(); ok {
			wallSum += durMS(w)
			wallN++
			if a.wallEstimated {
				estimated = true
			}
			b.spans = append(b.spans, interval{a.clock.runAt, a.clock.endAt})
		}
		if len(a.clock.intervals) > 0 {
			runningN++
			for _, iv := range a.clock.intervals {
				runningSum += iv.end.Sub(iv.start)
				b.running = append(b.running, iv)
			}
		}
		if a.clock.sawPause {
			parallel = true
		}
		result = combineResult(result, a.result)
		if a.diagnostics != "" {
			diagnostics = appendExcerpt(diagnostics, a.diagnostics)
		}
		if a.excerpt != "" {
			b.excerpt = appendExcerpt(b.excerpt, a.excerpt)
		}
	}
	b.excerpt = appendExcerpt(diagnostics, b.excerpt)
	if elapsedN > 0 {
		b.row.ElapsedKnown = true
		b.row.ElapsedMS = elapsedSum
	}
	if wallN > 0 {
		b.row.WallKnown = true
		b.row.WallMS = wallSum
		b.row.WallEstimated = estimated
	}
	if b.row.ElapsedKnown && b.row.WallKnown {
		delta := b.row.WallMS - b.row.ElapsedMS
		if delta < 0 {
			delta = -delta
		}
		if delta > 500 {
			b.row.WallSkew = true
		}
	}
	if runningN > 0 {
		b.row.RunningKnown = true
		b.row.RunningMS = durMS(runningSum)
	}
	b.row.Parallel = parallel
	if result == "" {
		result = "incomplete"
	}
	b.row.Result = result
	if b.row.Runs == 1 {
		b.row.Runs = 0
	}
	return b
}

func combineResult(prev, next string) string {
	if next == "" {
		return prev
	}
	if prev == "" {
		return next
	}
	if prev == "fail" || next == "fail" {
		return "fail"
	}
	if prev == "incomplete" || next == "incomplete" {
		return "incomplete"
	}
	if prev == "skip" && next == "skip" {
		return "skip"
	}
	if prev != next {
		return "fail"
	}
	return next
}

func (p *pkgState) latest() time.Time {
	var latest time.Time
	if p.hasEnd && p.end.After(latest) {
		latest = p.end
	}
	for _, s := range p.tests {
		for _, a := range s.attempts {
			if a.clock.hasEnd && a.clock.endAt.After(latest) {
				latest = a.clock.endAt
			}
			if a.clock.hasRun && a.clock.runAt.After(latest) {
				latest = a.clock.runAt
			}
			for _, iv := range a.clock.intervals {
				if iv.end.After(latest) {
					latest = iv.end
				}
			}
		}
	}
	return latest
}

func splitTest(full string) (top, sub string) {
	top, sub, _ = strings.Cut(full, "/")
	return top, sub
}

// resolveParent finds the test whose elapsed already includes b.
// Name prefixes are not enough: t.Run("a/b") and t.Run("a/b/c") are siblings
// when both are started by the same parent. A subtest is inside another only
// when its start timestamp falls in that test's run-to-finish span.
func resolveParent(b *built, byName map[string]*built) *built {
	full := b.full
	var nearest *built
	for {
		i := strings.LastIndex(full, "/")
		if i <= 0 {
			break
		}
		full = full[:i]
		parent, ok := byName[full]
		if !ok {
			continue
		}
		if nearest == nil {
			nearest = parent
		}
		if spansContain(parent, b) {
			return parent
		}
	}
	return nearest
}

func spansContain(parent, child *built) bool {
	if len(parent.spans) == 0 || len(child.spans) == 0 {
		return true
	}
	for _, cs := range child.spans {
		for _, ps := range parent.spans {
			if !cs.start.Before(ps.start) && cs.start.Before(ps.end) {
				return true
			}
		}
	}
	return false
}

// exclusiveElapsed subtracts sequential direct children from the parent.
// elapsed print resolution is 0.01s, so a small deficit is rounding.
// nChildren is the number of sequential children that contributed to childSum,
// used only for the rounding slack.
func exclusiveElapsed(parentMS, childSum int64, nChildren int) (exclusive, exceeds int64) {
	diff := parentMS - childSum
	if diff >= 0 {
		return diff, 0
	}
	slack := int64(10 * (1 + nChildren))
	if -diff <= slack {
		return 0, 0
	}
	return 0, -diff
}

func overlapOf(ivs []interval) (sum, union, overlap time.Duration) {
	if len(ivs) == 0 {
		return 0, 0, 0
	}
	sorted := append([]interval(nil), ivs...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].start.Equal(sorted[j].start) {
			return sorted[i].end.Before(sorted[j].end)
		}
		return sorted[i].start.Before(sorted[j].start)
	})
	var cur interval
	started := false
	for _, iv := range sorted {
		if !iv.end.After(iv.start) {
			continue
		}
		sum += iv.end.Sub(iv.start)
		if !started {
			cur = iv
			started = true
			continue
		}
		if !iv.start.Before(cur.end) {
			union += cur.end.Sub(cur.start)
			cur = iv
			continue
		}
		if iv.end.After(cur.end) {
			cur.end = iv.end
		}
	}
	if started {
		union += cur.end.Sub(cur.start)
	}
	overlap = sum - union
	if overlap < 0 {
		overlap = 0
	}
	return sum, union, overlap
}

func secToMS(sec float64) int64 {
	return int64(math.Round(sec * 1000))
}

func durMS(d time.Duration) int64 {
	return int64(math.Round(float64(d) / float64(time.Millisecond)))
}
