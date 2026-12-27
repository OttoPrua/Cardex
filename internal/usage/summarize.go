package usage

import (
	"math"
	"strings"
)

// Summarize attributes every attempt to one original task, or to the
// objective shared bucket, or to unknown. It counts a repair chain as one
// task. Cumulative snapshots and duplicate attempt IDs are not added twice.
func Summarize(g Graph) Report {
	idx := buildIndex(g)
	type bucket struct {
		root     Card
		shared   bool
		cards    []Card
		cardSet  map[string]bool
		attempts []resolved
	}
	addCard := func(b *bucket, card Card) {
		if b.cardSet == nil {
			b.cardSet = map[string]bool{}
		}
		if !b.cardSet[card.ID] {
			b.cardSet[card.ID] = true
			b.cards = append(b.cards, card)
		}
	}
	roots := map[string]*bucket{}
	shared := map[string]*bucket{}
	var unknownCards []UnattributedCard
	var unknownAttempts []resolved
	pinnedPlacedCards := map[string]bool{}

	ids := make([]string, 0, len(idx.cards))
	for id := range idx.cards {
		ids = append(ids, id)
	}
	sortStrings(ids)
	for _, id := range ids {
		card := idx.cards[id]
		rootID, reason := idx.place(id)
		if reason != "" {
			unknownCards = append(unknownCards, UnattributedCard{ID: id, Reason: reason})
			continue
		}
		root := idx.cards[rootID]
		if idx.shared[root.Kind] {
			b := shared[root.ObjectiveID]
			if b == nil {
				b = &bucket{root: root, shared: true}
				shared[root.ObjectiveID] = b
			}
			addCard(b, card)
			continue
		}
		b := roots[root.ID]
		if b == nil {
			b = &bucket{root: root}
			roots[root.ID] = b
		}
		addCard(b, card)
	}

	prepared, dupConflict := dedupeAttempts(g.Attempts)
	for _, attempt := range prepared {
		item := resolveAttempt(attempt)
		if dupConflict[item.ID] {
			clearTrusted(&item)
		}
		cardID := strings.TrimSpace(attempt.CardID)
		item.CardID = cardID
		if cardID == "" {
			item.Reason = "card_missing"
			noteDuplicate(&item, dupConflict)
			unknownAttempts = append(unknownAttempts, item)
			continue
		}
		if reason := idx.bad[cardID]; reason != "" {
			item.Reason = reason
			item.ObjectiveID = ""
			noteDuplicate(&item, dupConflict)
			unknownAttempts = append(unknownAttempts, item)
			continue
		}
		card, ok := idx.cards[cardID]
		if !ok {
			item.Reason = "card_missing"
			noteDuplicate(&item, dupConflict)
			unknownAttempts = append(unknownAttempts, item)
			continue
		}
		item.Stage = card.Kind
		item.ObjectiveID = card.ObjectiveID
		rootID, reason := idx.placeAttempt(cardID, attempt.ReviewPin)
		if reason != "" {
			item.Reason = reason
			noteDuplicate(&item, dupConflict)
			unknownAttempts = append(unknownAttempts, item)
			continue
		}
		root := idx.cards[rootID]
		if idx.shared[root.Kind] {
			b := shared[root.ObjectiveID]
			if b == nil {
				b = &bucket{root: root, shared: true}
				shared[root.ObjectiveID] = b
			}
			if card.Kind == kindReview && attempt.ReviewPin != nil {
				addCard(b, card)
				pinnedPlacedCards[card.ID] = true
			}
			item.ObjectiveID = root.ObjectiveID
			noteDuplicate(&item, dupConflict)
			b.attempts = append(b.attempts, item)
			continue
		}
		b := roots[root.ID]
		if b == nil {
			b = &bucket{root: root}
			roots[root.ID] = b
		}
		if card.Kind == kindReview && attempt.ReviewPin != nil {
			addCard(b, card)
			pinnedPlacedCards[card.ID] = true
		}
		noteDuplicate(&item, dupConflict)
		b.attempts = append(b.attempts, item)
	}
	if len(pinnedPlacedCards) > 0 {
		filtered := unknownCards[:0]
		for _, uc := range unknownCards {
			if !pinnedPlacedCards[uc.ID] {
				filtered = append(filtered, uc)
			}
		}
		unknownCards = filtered
	}

	report := Report{}
	rootIDs := make([]string, 0, len(roots))
	for id := range roots {
		rootIDs = append(rootIDs, id)
	}
	sortStrings(rootIDs)
	for _, id := range rootIDs {
		b := roots[id]
		root := assembleRoot(b.root, b.cards, b.attempts)
		report.Roots = append(report.Roots, root)
		if root.Merged {
			report.CompletedTasks++
		}
	}

	objIDs := make([]string, 0, len(shared))
	for id := range shared {
		objIDs = append(objIDs, id)
	}
	sortStrings(objIDs)
	for _, id := range objIDs {
		report.Shared = append(report.Shared, assembleShared(id, shared[id].cards, shared[id].attempts))
	}

	report.Unknown = assembleUnknown(unknownCards, unknownAttempts)
	if report.Roots == nil {
		report.Roots = []Root{}
	}
	if report.Shared == nil {
		report.Shared = []Shared{}
	}
	return report
}

type index struct {
	cards  map[string]Card
	bad    map[string]string
	binds  map[string][]string
	shared map[string]bool
}

func buildIndex(g Graph) index {
	idx := index{
		cards:  map[string]Card{},
		bad:    map[string]string{},
		binds:  map[string][]string{},
		shared: map[string]bool{},
	}
	for _, kind := range g.sharedKindList() {
		idx.shared[kind] = true
	}
	for _, card := range g.Cards {
		card.ID = strings.TrimSpace(card.ID)
		if card.ID == "" {
			continue
		}
		card.ObjectiveID = strings.TrimSpace(card.ObjectiveID)
		card.Kind = strings.TrimSpace(card.Kind)
		card.Status = strings.TrimSpace(card.Status)
		card.Deps = normalizeDeps(card.Deps)
		if prev, ok := idx.cards[card.ID]; ok {
			if !cardEqual(prev, card) {
				delete(idx.cards, card.ID)
				idx.bad[card.ID] = "card_conflict"
			}
			continue
		}
		if _, bad := idx.bad[card.ID]; bad {
			continue
		}
		idx.cards[card.ID] = card
	}
	for _, bind := range g.ReviewBinds {
		review := strings.TrimSpace(bind.ReviewCardID)
		subject := strings.TrimSpace(bind.SubjectCardID)
		if review == "" {
			continue
		}
		idx.binds[review] = append(idx.binds[review], subject)
	}
	return idx
}

func (g Graph) sharedKindList() []string {
	if g.SharedKinds == nil {
		return []string{kindDesign, kindResearch}
	}
	out := make([]string, 0, len(g.SharedKinds))
	for _, kind := range g.SharedKinds {
		kind = strings.TrimSpace(kind)
		if kind != "" {
			out = append(out, kind)
		}
	}
	return out
}

func (idx index) place(id string) (string, string) {
	return idx.walk(id, map[string]bool{})
}

func (idx index) placeAttempt(cardID string, pin *ReviewPin) (string, string) {
	if reason := idx.bad[cardID]; reason != "" {
		return "", reason
	}
	card, ok := idx.cards[cardID]
	if !ok {
		return "", "card_missing"
	}
	if card.Kind == kindReview && pin != nil {
		return idx.pinnedReviewRoot(card, *pin)
	}
	return idx.place(cardID)
}

func (idx index) pinnedReviewRoot(card Card, pin ReviewPin) (string, string) {
	if pin.Invalid {
		return "", "review_subject_mismatch"
	}
	if pin.Standalone {
		return "", "review_standalone"
	}
	subject := strings.TrimSpace(pin.SubjectCardID)
	if subject == "" || subject == card.ID {
		return "", "review_subject_mismatch"
	}
	if reason := idx.bad[subject]; reason != "" {
		return "", reason
	}
	if _, ok := idx.cards[subject]; !ok {
		return "", "review_subject_missing"
	}
	return idx.walk(subject, map[string]bool{card.ID: true})
}

func (idx index) walk(id string, seen map[string]bool) (string, string) {
	if seen[id] {
		return "", "cycle"
	}
	seen[id] = true
	if reason := idx.bad[id]; reason != "" {
		return "", reason
	}
	card, ok := idx.cards[id]
	if !ok {
		return "", "card_missing"
	}
	switch card.Kind {
	case kindReview:
		return idx.reviewRoot(card, seen)
	case kindRepair, kindRebase:
		next := firstDep(card)
		if next == "" {
			return "", "broken_chain"
		}
		return idx.walk(next, seen)
	default:
		return card.ID, ""
	}
}

func (idx index) reviewRoot(card Card, seen map[string]bool) (string, string) {
	subjects := uniqueStrings(idx.binds[card.ID])
	if len(subjects) == 0 {
		return "", "review_unbound"
	}
	if len(subjects) != 1 {
		return "", "review_subject_mismatch"
	}
	subject := subjects[0]
	if subject == "" || subject == card.ID {
		return "", "review_subject_mismatch"
	}
	if _, ok := idx.cards[subject]; !ok {
		return "", "review_subject_missing"
	}
	if dep := firstDep(card); dep != "" && dep != subject {
		return "", "review_subject_mismatch"
	}
	return idx.walk(subject, seen)
}

type resolved struct {
	ID           string
	CardID       string
	ObjectiveID  string
	Stage        string
	Evidence     string
	Quality      string
	Reason       string
	Index        int
	Terminal     bool
	Cumulative   bool
	Input        *int64
	Uncached     *int64
	UncachedOK   bool
	CacheRead    *int64
	CacheWrite   *int64
	Output       *int64
	Reasoning    *int64
	LegacyTokens *int64
	ReceiptTotal *int64
	LegacyMatch  *bool
	LegacyOnly   bool
	Comparable   bool
	Overflow     bool
	Tools        *ToolReport

	totalTokens           *int64
	nonCacheTokens        *int64
	acceptanceDurationMS  *int64
	acceptanceTestMS      *int64
	acceptanceTestUnknown bool
}

func resolveAttempt(a Attempt) resolved {
	item := resolved{
		ID:                    strings.TrimSpace(a.ID),
		Evidence:              evidenceOf(a.Evidence),
		Index:                 a.Index,
		Quality:               QualityUnknown,
		acceptanceDurationMS:  cloneIntPtr(a.AcceptanceDurationMS),
		acceptanceTestMS:      cloneIntPtr(a.AcceptanceTestMS),
		acceptanceTestUnknown: a.AcceptanceTestUnknown,
	}
	combined := combineReadings(readingsOf(a))
	receipt := combined.receipt
	item.Quality = combined.quality
	item.Cumulative = combined.cumulative
	item.Overflow = combined.overflow
	item.nonCacheTokens = cloneIntPtr(combined.nonCache)
	if receipt != nil {
		item.Terminal = receipt.Terminal
		item.ReceiptTotal = cloneIntPtr(receipt.Total)
		if combined.quality == QualityPartial || combined.quality == QualityTerminal {
			item.Input = cloneIntPtr(receipt.Input)
			item.CacheRead = cloneIntPtr(receipt.CacheRead)
			item.CacheWrite = cloneIntPtr(receipt.CacheWrite)
			item.Output = cloneIntPtr(receipt.Output)
			item.Reasoning = cloneIntPtr(receipt.Reasoning)
			if u, ok := uncachedOf(*receipt); ok {
				item.Uncached = cloneInt(u)
				item.UncachedOK = true
			}
		}
	}
	if item.Quality == QualityUnknown && confirmedLegacy(a.Legacy) {
		item.Quality = QualityPartial
	}
	if confirmedLegacy(a.Legacy) {
		item.LegacyTokens = cloneInt(a.Legacy.Tokens)
	}
	if item.Quality != QualityConflict && item.LegacyTokens != nil && item.ReceiptTotal != nil {
		item.Comparable = true
		same := *item.LegacyTokens == *item.ReceiptTotal
		item.LegacyMatch = &same
	} else if item.Quality != QualityConflict && item.LegacyTokens != nil && (receipt == nil || receipt.Total == nil) {
		item.LegacyOnly = true
	}
	if item.Quality == QualityConflict {
		item.Cumulative = false
		item.nonCacheTokens = nil
	}
	if (item.Quality == QualityPartial || item.Quality == QualityTerminal) && !item.Cumulative && !item.Overflow {
		if item.ReceiptTotal != nil {
			item.totalTokens = cloneIntPtr(item.ReceiptTotal)
		} else if !combined.hasStructured && item.LegacyTokens != nil {
			item.totalTokens = cloneIntPtr(item.LegacyTokens)
		}
	}
	if strings.TrimSpace(a.ToolStream) != "" {
		var trusted *int64
		if item.Quality == QualityPartial || item.Quality == QualityTerminal {
			trusted = cloneIntPtr(item.Input)
		}
		item.Tools = parseToolStream(a.ToolStream, trusted)
	}
	return item
}

func dedupeAttempts(in []Attempt) ([]Attempt, map[string]bool) {
	seen := map[string]int{}
	out := make([]Attempt, 0, len(in))
	conflict := map[string]bool{}
	for _, attempt := range in {
		id := strings.TrimSpace(attempt.ID)
		if id == "" {
			duplicate := false
			for _, prev := range out {
				if strings.TrimSpace(prev.ID) == "" && attemptEqual(prev, attempt) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				out = append(out, attempt)
			}
			continue
		}
		if prev, ok := seen[id]; ok {
			if !attemptEqual(out[prev], attempt) {
				conflict[id] = true
			}
			continue
		}
		seen[id] = len(out)
		out = append(out, attempt)
	}
	return out, conflict
}

func noteDuplicate(item *resolved, conflict map[string]bool) {
	if item.ID != "" && conflict[item.ID] && item.Reason == "" {
		item.Reason = "duplicate_attempt"
	}
}

func clearTrusted(item *resolved) {
	item.Quality = QualityConflict
	item.Input = nil
	item.Uncached = nil
	item.UncachedOK = false
	item.CacheRead = nil
	item.CacheWrite = nil
	item.Output = nil
	item.Reasoning = nil
	item.Terminal = false
	item.Cumulative = false
	item.LegacyTokens = nil
	item.ReceiptTotal = nil
	item.LegacyMatch = nil
	item.LegacyOnly = false
	item.Comparable = false
	item.Overflow = false
	item.Tools = nil
	item.totalTokens = nil
	item.nonCacheTokens = nil
	item.acceptanceDurationMS = nil
	item.acceptanceTestMS = nil
	item.acceptanceTestUnknown = false
}

func attemptEqual(a, b Attempt) bool {
	if strings.TrimSpace(a.CardID) != strings.TrimSpace(b.CardID) || a.Index != b.Index || a.Outcome != b.Outcome || evidenceOf(a.Evidence) != evidenceOf(b.Evidence) || strings.TrimSpace(a.ToolStream) != strings.TrimSpace(b.ToolStream) ||
		!intEqual(a.AcceptanceDurationMS, b.AcceptanceDurationMS) || !intEqual(a.AcceptanceTestMS, b.AcceptanceTestMS) ||
		a.AcceptanceTestUnknown != b.AcceptanceTestUnknown || !reviewPinEqual(a.ReviewPin, b.ReviewPin) {
		return false
	}
	if !legacyEqual(a.Legacy, b.Legacy) {
		return false
	}
	ar := readingsOf(a)
	br := readingsOf(b)
	if len(ar) != len(br) {
		return false
	}
	for i := range ar {
		if strings.TrimSpace(ar[i].ID) != strings.TrimSpace(br[i].ID) || ar[i].Cumulative != br[i].Cumulative || !receiptEqual(ar[i].Receipt, br[i].Receipt) {
			return false
		}
	}
	return true
}

func legacyEqual(a, b *LegacyUsage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Tokens == b.Tokens && a.Source == b.Source && a.Confidence == b.Confidence
}

func reviewPinEqual(a, b *ReviewPin) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return strings.TrimSpace(a.SubjectCardID) == strings.TrimSpace(b.SubjectCardID) &&
		a.Standalone == b.Standalone && a.Invalid == b.Invalid
}

func readingsOf(a Attempt) []Reading {
	if len(a.Readings) > 0 {
		out := make([]Reading, len(a.Readings))
		copy(out, a.Readings)
		return out
	}
	if a.Receipt != nil {
		return []Reading{{Receipt: *a.Receipt}}
	}
	return nil
}

type combinedReading struct {
	receipt       *Receipt
	quality       string
	cumulative    bool
	overflow      bool
	hasStructured bool
	nonCache      *int64
}

func combineReadings(in []Reading) combinedReading {
	list, conflict := dedupeReadings(in)
	if conflict {
		return combinedReading{quality: QualityConflict, hasStructured: true}
	}
	if len(list) == 0 {
		return combinedReading{quality: QualityUnknown}
	}
	var cumulative []Reading
	var increments []Reading
	hasStructured := false
	for _, reading := range list {
		if qualityOf(&reading.Receipt) != QualityUnknown {
			hasStructured = true
		}
		if reading.Cumulative || reading.Receipt.Scope == ScopeCumulativeThreadLast {
			cumulative = append(cumulative, reading)
		} else {
			increments = append(increments, reading)
		}
	}
	if len(cumulative) > 0 {
		for i := 1; i < len(cumulative); i++ {
			if !monotonicReceipt(cumulative[i-1].Receipt, cumulative[i].Receipt) {
				return combinedReading{quality: QualityConflict, cumulative: true, hasStructured: true}
			}
		}
		chosen := cumulative[len(cumulative)-1].Receipt
		if hasNegative(chosen) || cacheExceedsInput(chosen) {
			return combinedReading{quality: QualityConflict, cumulative: true, hasStructured: true}
		}
		q := qualityOf(&chosen)
		var nc *int64
		if q == QualityPartial || q == QualityTerminal {
			nc = NonCacheTokens(chosen)
		}
		return combinedReading{receipt: &chosen, quality: q, cumulative: true, hasStructured: true, nonCache: nc}
	}
	for i := range increments {
		if hasNegative(increments[i].Receipt) || cacheExceedsInput(increments[i].Receipt) || qualityOf(&increments[i].Receipt) == QualityConflict {
			return combinedReading{quality: QualityConflict, hasStructured: true}
		}
	}
	if len(increments) == 1 {
		chosen := increments[0].Receipt
		q := qualityOf(&chosen)
		var nc *int64
		if q == QualityPartial || q == QualityTerminal {
			nc = NonCacheTokens(chosen)
		}
		return combinedReading{receipt: &chosen, quality: q, hasStructured: q != QualityUnknown, nonCache: nc}
	}
	summed, overflow := sumIncrements(increments)
	if overflow {
		return combinedReading{quality: QualityPartial, overflow: true, hasStructured: true}
	}
	q := qualityOf(&summed)
	var nc *int64
	if q == QualityPartial || q == QualityTerminal {
		nc = sumNonCache(increments)
	}
	return combinedReading{receipt: &summed, quality: q, hasStructured: hasStructured, nonCache: nc}
}

func sumNonCache(in []Reading) *int64 {
	if len(in) == 0 {
		return nil
	}
	var total int64
	for _, reading := range in {
		// A bucket reported in only some increments is incomplete, even
		// when its observed values are all zero.
		if (reading.Receipt.CacheWrite == nil) != (in[0].Receipt.CacheWrite == nil) ||
			(reading.Receipt.Reasoning == nil) != (in[0].Receipt.Reasoning == nil) {
			return nil
		}
		part := NonCacheTokens(reading.Receipt)
		if part == nil || *part < 0 || *part > math.MaxInt64-total {
			return nil
		}
		total += *part
	}
	return &total
}

func dedupeReadings(in []Reading) ([]Reading, bool) {
	seen := map[string]Receipt{}
	out := make([]Reading, 0, len(in))
	for _, reading := range in {
		id := strings.TrimSpace(reading.ID)
		if id != "" {
			if prev, ok := seen[id]; ok {
				if !receiptEqual(prev, reading.Receipt) {
					return nil, true
				}
				continue
			}
			seen[id] = reading.Receipt
		}
		reading.ID = id
		out = append(out, reading)
	}
	return out, false
}

func qualityOf(r *Receipt) string {
	if r == nil {
		return QualityUnknown
	}
	if r.Disagreement || r.Coverage == CoverageConflict || hasNegative(*r) || cacheExceedsInput(*r) {
		return QualityConflict
	}
	if r.Coverage == CoverageComplete {
		if r.Input == nil || r.Output == nil {
			return QualityConflict
		}
		if r.Terminal {
			return QualityTerminal
		}
		return QualityPartial
	}
	if r.Coverage == CoverageTotal || r.Total != nil || r.Input != nil || r.Output != nil || r.CacheRead != nil || r.CacheWrite != nil || r.Reasoning != nil {
		return QualityPartial
	}
	return QualityUnknown
}

func uncachedOf(r Receipt) (int64, bool) {
	switch r.InputSemantics {
	case SemanticsIncludesCacheRead:
		if r.Input == nil || r.CacheRead == nil || *r.CacheRead > *r.Input {
			return 0, false
		}
		return *r.Input - *r.CacheRead, true
	case SemanticsDisjointFromCache:
		if r.Input == nil {
			return 0, false
		}
		return *r.Input, true
	default:
		return 0, false
	}
}

func cacheExceedsInput(r Receipt) bool {
	return r.InputSemantics == SemanticsIncludesCacheRead && r.Input != nil && r.CacheRead != nil && *r.CacheRead > *r.Input
}

func hasNegative(r Receipt) bool {
	for _, p := range []*int64{r.Total, r.Input, r.Output, r.CacheRead, r.CacheWrite, r.Reasoning, r.ProviderTurns, r.ToolCalls} {
		if p != nil && *p < 0 {
			return true
		}
	}
	return false
}

func monotonicReceipt(prev, cur Receipt) bool {
	pairs := [][2]*int64{
		{prev.Input, cur.Input},
		{prev.Output, cur.Output},
		{prev.CacheRead, cur.CacheRead},
		{prev.CacheWrite, cur.CacheWrite},
		{prev.Reasoning, cur.Reasoning},
	}
	for _, pair := range pairs {
		if pair[0] == nil {
			continue
		}
		if pair[1] == nil || *pair[1] < *pair[0] {
			return false
		}
	}
	return true
}

func sumIncrements(in []Reading) (Receipt, bool) {
	out := Receipt{
		Scope:          ScopeSingleTurn,
		InputSemantics: commonSemantics(in),
		Terminal:       true,
		Coverage:       CoverageComplete,
	}
	var overflow bool
	out.Input, overflow = sumField(out.Input, in, func(r Receipt) *int64 { return r.Input }, overflow)
	out.Output, overflow = sumField(out.Output, in, func(r Receipt) *int64 { return r.Output }, overflow)
	out.CacheRead, overflow = sumField(out.CacheRead, in, func(r Receipt) *int64 { return r.CacheRead }, overflow)
	out.CacheWrite, overflow = sumField(out.CacheWrite, in, func(r Receipt) *int64 { return r.CacheWrite }, overflow)
	out.Reasoning, overflow = sumField(out.Reasoning, in, func(r Receipt) *int64 { return r.Reasoning }, overflow)
	out.Total, overflow = sumField(out.Total, in, func(r Receipt) *int64 { return r.Total }, overflow)
	for _, reading := range in {
		if !reading.Receipt.Terminal {
			out.Terminal = false
		}
		if reading.Receipt.Coverage != CoverageComplete {
			out.Coverage = CoverageTotal
		}
	}
	if out.Input == nil || out.Output == nil {
		if out.Total != nil || out.Input != nil || out.Output != nil || out.CacheRead != nil || out.CacheWrite != nil || out.Reasoning != nil {
			out.Coverage = CoverageTotal
		} else {
			out.Coverage = CoverageUnknown
		}
	}
	return out, overflow
}

func sumField(current *int64, in []Reading, pick func(Receipt) *int64, overflow bool) (*int64, bool) {
	if overflow {
		return nil, true
	}
	for _, reading := range in {
		value := pick(reading.Receipt)
		if value == nil {
			return nil, overflow
		}
		if current == nil {
			current = cloneInt(0)
		}
		if *value > math.MaxInt64-*current {
			return nil, true
		}
		*current += *value
	}
	return current, false
}

func commonSemantics(in []Reading) string {
	if len(in) == 0 {
		return SemanticsUnknown
	}
	first := in[0].Receipt.InputSemantics
	if first == "" {
		return SemanticsUnknown
	}
	for _, reading := range in[1:] {
		if reading.Receipt.InputSemantics != first {
			return SemanticsUnknown
		}
	}
	return first
}

func confirmedLegacy(l *LegacyUsage) bool {
	return l != nil && strings.TrimSpace(l.Source) != "" && l.Confidence > 0 && l.Tokens >= 0
}

func evidenceOf(s string) string {
	switch strings.TrimSpace(s) {
	case EvidenceStrict:
		return EvidenceStrict
	case EvidenceSynthetic:
		return EvidenceSynthetic
	default:
		return EvidenceNormal
	}
}

type fieldAcc struct {
	known    *int64
	missing  bool
	overflow bool
}

func (f *fieldAcc) observe(v *int64, ok bool) {
	if !ok {
		f.missing = true
		return
	}
	if f.overflow {
		return
	}
	if v == nil {
		f.missing = true
		return
	}
	if f.known == nil {
		f.known = cloneInt(0)
	}
	if *v > math.MaxInt64-*f.known {
		f.overflow = true
		f.known = nil
		return
	}
	*f.known += *v
}

func (f fieldAcc) full() *int64 {
	if f.overflow || f.missing {
		return nil
	}
	return cloneIntPtr(f.known)
}

func (f *fieldAcc) merge(other fieldAcc) {
	if f.overflow || other.overflow {
		f.overflow = true
		f.missing = true
		f.known = nil
		return
	}
	if other.missing {
		f.missing = true
	}
	if other.known != nil {
		if f.known == nil {
			f.known = cloneInt(*other.known)
		} else if *other.known > math.MaxInt64-*f.known {
			f.overflow = true
			f.missing = true
			f.known = nil
		} else {
			*f.known += *other.known
		}
	}
}

type fieldSet struct {
	input, uncached, cacheRead, cacheWrite, output, reasoning fieldAcc
}

func (s *fieldSet) addView(a AttemptView) {
	if a.overflow {
		s.input.overflow = true
		s.input.missing = true
		s.input.known = nil
		s.uncached.overflow = true
		s.uncached.missing = true
		s.uncached.known = nil
		s.cacheRead.overflow = true
		s.cacheRead.missing = true
		s.cacheRead.known = nil
		s.cacheWrite.overflow = true
		s.cacheWrite.missing = true
		s.cacheWrite.known = nil
		s.output.overflow = true
		s.output.missing = true
		s.output.known = nil
		s.reasoning.overflow = true
		s.reasoning.missing = true
		s.reasoning.known = nil
		return
	}
	use := a.Quality == QualityPartial || a.Quality == QualityTerminal
	s.input.observe(a.Input, use && a.Input != nil)
	s.output.observe(a.Output, use && a.Output != nil)
	s.cacheRead.observe(a.CacheRead, use && a.CacheRead != nil)
	s.cacheWrite.observe(a.CacheWrite, use && a.CacheWrite != nil)
	s.reasoning.observe(a.Reasoning, use && a.Reasoning != nil)
	s.uncached.observe(a.UncachedInput, use && a.UncachedInput != nil)
}

func (s *fieldSet) merge(other fieldSet) {
	s.input.merge(other.input)
	s.uncached.merge(other.uncached)
	s.cacheRead.merge(other.cacheRead)
	s.cacheWrite.merge(other.cacheWrite)
	s.output.merge(other.output)
	s.reasoning.merge(other.reasoning)
}

func (s *fieldSet) add(item resolved) {
	if item.Overflow {
		s.input.overflow = true
		s.input.missing = true
		s.input.known = nil
		s.uncached.overflow = true
		s.uncached.missing = true
		s.uncached.known = nil
		s.cacheRead.overflow = true
		s.cacheRead.missing = true
		s.cacheRead.known = nil
		s.cacheWrite.overflow = true
		s.cacheWrite.missing = true
		s.cacheWrite.known = nil
		s.output.overflow = true
		s.output.missing = true
		s.output.known = nil
		s.reasoning.overflow = true
		s.reasoning.missing = true
		s.reasoning.known = nil
		return
	}
	use := item.Quality == QualityPartial || item.Quality == QualityTerminal
	s.input.observe(item.Input, use && item.Input != nil)
	s.output.observe(item.Output, use && item.Output != nil)
	s.cacheRead.observe(item.CacheRead, use && item.CacheRead != nil)
	s.cacheWrite.observe(item.CacheWrite, use && item.CacheWrite != nil)
	s.reasoning.observe(item.Reasoning, use && item.Reasoning != nil)
	s.uncached.observe(item.Uncached, use && item.UncachedOK)
}

func (s fieldSet) tokens() Tokens {
	return Tokens{
		Input:              s.input.full(),
		UncachedInput:      s.uncached.full(),
		CacheRead:          s.cacheRead.full(),
		CacheWrite:         s.cacheWrite.full(),
		Output:             s.output.full(),
		Reasoning:          s.reasoning.full(),
		KnownInput:         cloneIntPtr(s.input.known),
		KnownUncachedInput: cloneIntPtr(s.uncached.known),
		KnownCacheRead:     cloneIntPtr(s.cacheRead.known),
		KnownCacheWrite:    cloneIntPtr(s.cacheWrite.known),
		KnownOutput:        cloneIntPtr(s.output.known),
		KnownReasoning:     cloneIntPtr(s.reasoning.known),
		Overflow: s.input.overflow || s.uncached.overflow || s.cacheRead.overflow ||
			s.cacheWrite.overflow || s.output.overflow || s.reasoning.overflow,
	}
}

func meteringOf(items []resolved, evidence string) Metering {
	var m Metering
	for _, item := range items {
		if item.Evidence != evidence {
			continue
		}
		switch item.Quality {
		case QualityConflict:
			m.Conflict++
		case QualityTerminal:
			m.Terminal++
		case QualityPartial:
			m.Partial++
			if item.Terminal {
				m.TerminalPartial++
			}
		default:
			m.Unknown++
		}
	}
	return m
}

func completeOf(items []resolved, evidence string, overflow bool) bool {
	if overflow {
		return false
	}
	n := 0
	for _, item := range items {
		if item.Evidence != evidence {
			continue
		}
		n++
		if item.Quality != QualityTerminal || item.Overflow {
			return false
		}
	}
	return n > 0
}

func reconcileOf(items []resolved) Reconciliation {
	var r Reconciliation
	for _, item := range items {
		if item.Comparable {
			r.Comparable++
			if item.LegacyMatch != nil && *item.LegacyMatch {
				r.Matched++
			} else {
				r.Diverged++
			}
		}
		if item.LegacyOnly {
			r.LegacyOnly++
		}
		if item.Cumulative && (item.Quality == QualityPartial || item.Quality == QualityTerminal) {
			r.CumulativeExcluded++
		}
	}
	return r
}

func assembleRoot(root Card, cards []Card, attempts []resolved) Root {
	sortAttempts(attempts)
	out := Root{
		ObjectiveID:    root.ObjectiveID,
		RootCardID:     root.ID,
		CardCount:      len(cards),
		AttemptCount:   len(attempts),
		ByStage:        assembleStages(attempts),
		Attempts:       views(attempts),
		Reconciliation: reconcileOf(attempts),
		Merged:         root.Status == statusMerged,
	}
	if out.ByStage == nil {
		out.ByStage = []Stage{}
	}
	if out.Attempts == nil {
		out.Attempts = []AttemptView{}
	}
	var ordinary []resolved
	var strict []resolved
	var synthetic []resolved
	for _, item := range attempts {
		if item.Index > 0 {
			out.RetryCount++
		}
		switch item.Evidence {
		case EvidenceStrict:
			strict = append(strict, item)
		case EvidenceSynthetic:
			synthetic = append(synthetic, item)
		default:
			ordinary = append(ordinary, item)
		}
	}
	for _, card := range cards {
		switch card.Kind {
		case kindRepair:
			out.RepairCount++
		case kindReview:
			out.ReviewCount++
		case kindRebase:
			out.RebaseCount++
		}
	}
	fields := fieldSet{}
	for _, item := range ordinary {
		fields.add(item)
	}
	out.Tokens = fields.tokens()
	meter := meteringOf(attempts, EvidenceNormal)
	out.MeasuredAttempts = meter.Partial + meter.Terminal
	out.UnknownAttempts = meter.Unknown
	out.PartialAttempts = meter.Partial
	out.ConflictAttempts = meter.Conflict
	out.TerminalAttempts = meter.Terminal
	out.TerminalPartialAttempts = meter.TerminalPartial
	out.Complete = completeOf(attempts, EvidenceNormal, out.Overflow)
	out.Strict = evidenceCost(strict)
	out.Synthetic = evidenceCost(synthetic)
	out.Tools = rollupTools(ordinary, toolRollup{})
	if out.Strict != nil {
		out.Strict.Tools = rollupTools(strict, toolRollup{})
	}
	if out.Synthetic != nil {
		out.Synthetic.Tools = rollupTools(synthetic, toolRollup{})
	}
	return out
}

func assembleShared(objective string, cards []Card, attempts []resolved) Shared {
	sortAttempts(attempts)
	kinds := map[string]bool{}
	for _, card := range cards {
		if card.Kind != "" {
			kinds[card.Kind] = true
		}
	}
	out := Shared{
		ObjectiveID:    objective,
		Kinds:          mapKeys(kinds),
		CardCount:      len(cards),
		AttemptCount:   len(attempts),
		Attempts:       views(attempts),
		Reconciliation: reconcileOf(attempts),
	}
	if out.Attempts == nil {
		out.Attempts = []AttemptView{}
	}
	var ordinary, strict, synthetic []resolved
	for _, item := range attempts {
		switch item.Evidence {
		case EvidenceStrict:
			strict = append(strict, item)
		case EvidenceSynthetic:
			synthetic = append(synthetic, item)
		default:
			ordinary = append(ordinary, item)
		}
	}
	fields := fieldSet{}
	for _, item := range ordinary {
		fields.add(item)
	}
	out.Tokens = fields.tokens()
	out.Metering = meteringOf(attempts, EvidenceNormal)
	out.Complete = completeOf(attempts, EvidenceNormal, out.Overflow)
	out.Strict = evidenceCost(strict)
	out.Synthetic = evidenceCost(synthetic)
	out.Tools = rollupTools(ordinary, toolRollup{})
	if out.Strict != nil {
		out.Strict.Tools = rollupTools(strict, toolRollup{})
	}
	if out.Synthetic != nil {
		out.Synthetic.Tools = rollupTools(synthetic, toolRollup{})
	}
	return out
}

func assembleUnknown(cards []UnattributedCard, attempts []resolved) Unknown {
	sortAttempts(attempts)
	seen := map[string]bool{}
	for _, card := range cards {
		seen[card.ID] = true
	}
	for _, item := range attempts {
		if item.CardID != "" && !seen[item.CardID] {
			cards = append(cards, UnattributedCard{ID: item.CardID, Reason: item.Reason})
			seen[item.CardID] = true
		}
	}
	sortSlice(len(cards), func(i, j int) bool {
		if cards[i].ID != cards[j].ID {
			return cards[i].ID < cards[j].ID
		}
		return cards[i].Reason < cards[j].Reason
	}, func(i, j int) { cards[i], cards[j] = cards[j], cards[i] })
	out := Unknown{
		Cards:          cards,
		Attempts:       views(attempts),
		CardCount:      len(cards),
		AttemptCount:   len(attempts),
		Reconciliation: reconcileOf(attempts),
	}
	if out.Cards == nil {
		out.Cards = []UnattributedCard{}
	}
	if out.Attempts == nil {
		out.Attempts = []AttemptView{}
	}
	var ordinary, strict, synthetic []resolved
	for _, item := range attempts {
		switch item.Evidence {
		case EvidenceStrict:
			strict = append(strict, item)
		case EvidenceSynthetic:
			synthetic = append(synthetic, item)
		default:
			ordinary = append(ordinary, item)
		}
	}
	fields := fieldSet{}
	for _, item := range ordinary {
		fields.add(item)
		// Unattributed cost is never a complete chain total.
		fields.input.missing = true
		fields.uncached.missing = true
		fields.cacheRead.missing = true
		fields.cacheWrite.missing = true
		fields.output.missing = true
		fields.reasoning.missing = true
	}
	if len(ordinary) == 0 {
		fields.input.missing = true
		fields.uncached.missing = true
		fields.cacheRead.missing = true
		fields.cacheWrite.missing = true
		fields.output.missing = true
		fields.reasoning.missing = true
	}
	out.Tokens = fields.tokens()
	out.Metering = meteringOf(attempts, EvidenceNormal)
	out.Strict = incompleteEvidence(evidenceCost(strict))
	out.Synthetic = incompleteEvidence(evidenceCost(synthetic))
	unknownTools := toolRollup{forcePartial: true, dropFullUnattributed: true}
	out.Tools = rollupTools(ordinary, unknownTools)
	if out.Strict != nil {
		out.Strict.Tools = rollupTools(strict, unknownTools)
	}
	if out.Synthetic != nil {
		out.Synthetic.Tools = rollupTools(synthetic, unknownTools)
	}
	return out
}

func incompleteEvidence(cost *EvidenceCost) *EvidenceCost {
	if cost == nil {
		return nil
	}
	cost.Input = nil
	cost.UncachedInput = nil
	cost.CacheRead = nil
	cost.CacheWrite = nil
	cost.Output = nil
	cost.Reasoning = nil
	return cost
}

func assembleStages(attempts []resolved) []Stage {
	byKind := map[string][]resolved{}
	for _, item := range attempts {
		byKind[item.Stage] = append(byKind[item.Stage], item)
	}
	kinds := mapKeys(boolMap(byKind))
	out := make([]Stage, 0, len(kinds))
	for _, kind := range kinds {
		items := byKind[kind]
		var ordinary, strict, synthetic []resolved
		retries := 0
		for _, item := range items {
			if item.Index > 0 {
				retries++
			}
			switch item.Evidence {
			case EvidenceStrict:
				strict = append(strict, item)
			case EvidenceSynthetic:
				synthetic = append(synthetic, item)
			default:
				ordinary = append(ordinary, item)
			}
		}
		fields := fieldSet{}
		for _, item := range ordinary {
			fields.add(item)
		}
		stage := Stage{
			Kind:      kind,
			Attempts:  len(items),
			Retries:   retries,
			Tokens:    fields.tokens(),
			Metering:  meteringOf(items, EvidenceNormal),
			Strict:    evidenceCost(strict),
			Synthetic: evidenceCost(synthetic),
			Tools:     rollupTools(ordinary, toolRollup{}),
		}
		if stage.Strict != nil {
			stage.Strict.Tools = rollupTools(strict, toolRollup{})
		}
		if stage.Synthetic != nil {
			stage.Synthetic.Tools = rollupTools(synthetic, toolRollup{})
		}
		out = append(out, stage)
	}
	return out
}

func evidenceCost(items []resolved) *EvidenceCost {
	if len(items) == 0 {
		return nil
	}
	fields := fieldSet{}
	for _, item := range items {
		fields.add(item)
	}
	return &EvidenceCost{
		AttemptCount: len(items),
		Tokens:       fields.tokens(),
		Metering:     meteringOf(items, items[0].Evidence),
	}
}

func views(items []resolved) []AttemptView {
	out := make([]AttemptView, 0, len(items))
	for _, item := range items {
		view := AttemptView{
			ID:            item.ID,
			CardID:        item.CardID,
			ObjectiveID:   item.ObjectiveID,
			Stage:         item.Stage,
			Evidence:      item.Evidence,
			Quality:       item.Quality,
			Reason:        item.Reason,
			Terminal:      item.Terminal,
			Cumulative:    item.Cumulative,
			Input:         cloneIntPtr(item.Input),
			UncachedInput: cloneIntPtr(item.Uncached),
			CacheRead:     cloneIntPtr(item.CacheRead),
			CacheWrite:    cloneIntPtr(item.CacheWrite),
			Output:        cloneIntPtr(item.Output),
			Reasoning:     cloneIntPtr(item.Reasoning),
			LegacyTokens:  cloneIntPtr(item.LegacyTokens),
			ReceiptTotal:  cloneIntPtr(item.ReceiptTotal),
			LegacyMatch:   item.LegacyMatch,
			Tools:         item.Tools,

			overflow:              item.Overflow,
			totalTokens:           cloneIntPtr(item.totalTokens),
			nonCacheTokens:        cloneIntPtr(item.nonCacheTokens),
			acceptanceDurationMS:  cloneIntPtr(item.acceptanceDurationMS),
			acceptanceTestMS:      cloneIntPtr(item.acceptanceTestMS),
			acceptanceTestUnknown: item.acceptanceTestUnknown,
		}
		out = append(out, view)
	}
	return out
}

func boolMap(in map[string][]resolved) map[string]bool {
	out := make(map[string]bool, len(in))
	for key := range in {
		out[key] = true
	}
	return out
}

func mapKeys(in map[string]bool) []string {
	out := make([]string, 0, len(in))
	for key := range in {
		out = append(out, key)
	}
	sortStrings(out)
	return out
}

func sortAttempts(items []resolved) {
	sortSlice(len(items), func(i, j int) bool {
		if items[i].CardID != items[j].CardID {
			return items[i].CardID < items[j].CardID
		}
		if items[i].Index != items[j].Index {
			return items[i].Index < items[j].Index
		}
		return items[i].ID < items[j].ID
	}, func(i, j int) {
		items[i], items[j] = items[j], items[i]
	})
}

func firstDep(card Card) string {
	if len(card.Deps) == 0 {
		return ""
	}
	return card.Deps[0]
}

func normalizeDeps(deps []string) []string {
	if deps == nil {
		return nil
	}
	out := make([]string, len(deps))
	for i, dep := range deps {
		out[i] = strings.TrimSpace(dep)
	}
	return out
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, item := range in {
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return out
}

func cardEqual(a, b Card) bool {
	if a.ID != b.ID || a.ObjectiveID != b.ObjectiveID || a.Kind != b.Kind || a.Status != b.Status || len(a.Deps) != len(b.Deps) {
		return false
	}
	for i := range a.Deps {
		if a.Deps[i] != b.Deps[i] {
			return false
		}
	}
	return true
}

func receiptEqual(a, b Receipt) bool {
	return a.Version == b.Version && a.Source == b.Source && a.Scope == b.Scope &&
		a.InputSemantics == b.InputSemantics && a.Coverage == b.Coverage &&
		a.Terminal == b.Terminal && a.Disagreement == b.Disagreement &&
		intEqual(a.Total, b.Total) && intEqual(a.Input, b.Input) && intEqual(a.Output, b.Output) &&
		intEqual(a.CacheRead, b.CacheRead) && intEqual(a.CacheWrite, b.CacheWrite) &&
		intEqual(a.Reasoning, b.Reasoning) && intEqual(a.ProviderTurns, b.ProviderTurns) &&
		intEqual(a.ToolCalls, b.ToolCalls)
}

func intEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func cloneInt(n int64) *int64 {
	v := n
	return &v
}

func cloneIntPtr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	return cloneInt(*p)
}

func sortStrings(s []string) {
	sortSlice(len(s), func(i, j int) bool { return s[i] < s[j] }, func(i, j int) { s[i], s[j] = s[j], s[i] })
}

func sortSlice(n int, less func(i, j int) bool, swap func(i, j int)) {
	for i := 1; i < n; i++ {
		for j := i; j > 0 && less(j, j-1); j-- {
			swap(j, j-1)
		}
	}
}
