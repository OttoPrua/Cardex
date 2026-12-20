package runner

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
)

const UsageReceiptVersion = 1

const (
	InputSemanticsUnknown           = "unknown"
	InputSemanticsIncludesCacheRead = "includes_cache_read"
	InputSemanticsDisjointFromCache = "disjoint_from_cache"
)

const (
	UsageCoverageUnknown  = "unknown"
	UsageCoverageTotal    = "total_only"
	UsageCoverageComplete = "complete"
	UsageCoverageConflict = "conflict"
)

const (
	UsageScopeSingleTurn           = "single_turn"
	UsageScopeCumulativeThreadLast = "cumulative_thread_last"
)

// UsageReceipt is numerical evidence only. nil is unknown, not zero.
// Total preserves the legacy ParseUsage total for compatibility; when Scope is
// cumulative_thread_last, breakdown fields reflect the verified single-thread
// cumulative snapshot rather than legacy Total.
type UsageReceipt struct {
	Version        int    `json:"version,omitempty"`
	Source         string `json:"source,omitempty"`
	Scope          string `json:"scope,omitempty"`
	InputSemantics string `json:"input_semantics,omitempty"`
	Coverage       string `json:"coverage,omitempty"`
	Total          *int64 `json:"total"`
	Input          *int64 `json:"input"`
	Output         *int64 `json:"output"`
	CacheRead      *int64 `json:"cache_read"`
	CacheWrite     *int64 `json:"cache_write"`
	Reasoning      *int64 `json:"reasoning"`
	ProviderTurns  *int64 `json:"provider_turns"`
	ToolCalls      *int64 `json:"tool_calls"`
	Terminal       bool   `json:"terminal"`
	Disagreement   bool   `json:"disagreement"`
}

// DescribeUsage exposes only known provider fields. A provider turn count is
// not evidence that a tool ran; tool calls stay unknown until a trusted
// structured receipt can distinguish them from authored output.
func DescribeUsage(r Runner, output []byte, parsed model.Usage) UsageReceipt {
	u := UsageReceipt{
		Version:        UsageReceiptVersion,
		Source:         parsed.Source,
		InputSemantics: InputSemanticsUnknown,
		Coverage:       UsageCoverageUnknown,
	}
	if parsed.Source != "" && parsed.Confidence > 0 && parsed.Tokens >= 0 {
		total := parsed.Tokens
		u.Total = &total
		u.Coverage = UsageCoverageTotal
	}
	if u.Total == nil {
		return u
	}
	switch v := r.(type) {
	case Grok:
		if v.GoalMode {
			return u
		}
		return describeGrokUsage(u, output)
	case *Grok:
		if v == nil || v.GoalMode {
			return u
		}
		return describeGrokUsage(u, output)
	case Codex:
		return describeCodexUsage(u, output, parsed)
	case *Codex:
		if v == nil {
			return u
		}
		return describeCodexUsage(u, output, parsed)
	case Claude:
		return describeClaudeUsage(u, output)
	case *Claude:
		if v == nil {
			return u
		}
		return describeClaudeUsage(u, output)
	case Cursor:
		if v.GoalMode {
			return u
		}
		return describeCursorUsage(u, output)
	case *Cursor:
		if v == nil || v.GoalMode {
			return u
		}
		return describeCursorUsage(u, output)
	case Kimi:
		return describeKimiUsage(u, output)
	case *Kimi:
		if v == nil {
			return u
		}
		return describeKimiUsage(u, output)
	default:
		return u
	}
}

// scanUsageObjects yields only top-level JSON objects from a provider output
// stream. Multi-line JSON objects and JSON arrays are decoded as complete
// top-level JSON values so nested objects or array elements are never mistaken
// for top-level provider events.
func scanUsageObjects(output []byte, fn func(doc map[string]json.RawMessage, line []byte)) bool {
	ok, _ := scanUsageObjectsWithFraming(output, fn)
	return ok
}

func scanUsageObjectsWithFraming(output []byte, fn func(doc map[string]json.RawMessage, line []byte)) (ok bool, cleanJSONL bool) {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 {
		return true, true
	}
	if trimmed[0] == '[' && json.Valid(trimmed) {
		return true, false
	}
	if completeJSONObject(output) {
		var doc map[string]json.RawMessage
		if json.Unmarshal(trimmed, &doc) == nil {
			fn(doc, trimmed)
		}
		return true, true
	}
	i := 0
	n := len(output)
	allowLeadingSpace := true
	cleanJSONL = true
	for i < n {
		for i < n && (output[i] == '\r' || output[i] == '\n') {
			i++
		}
		if i >= n {
			break
		}
		if allowLeadingSpace {
			for i < n && (output[i] == ' ' || output[i] == '\t') {
				i++
			}
			if i >= n {
				break
			}
		}
		if output[i] == '{' || output[i] == '[' {
			dec := json.NewDecoder(bytes.NewReader(output[i:]))
			var raw json.RawMessage
			if err := dec.Decode(&raw); err == nil {
				end := i + int(dec.InputOffset())
				if end >= n || output[end] == '\n' || output[end] == '\r' || output[end] == ' ' || output[end] == '\t' {
					if len(raw) > 0 && raw[0] == '{' {
						var doc map[string]json.RawMessage
						if json.Unmarshal(raw, &doc) == nil {
							fn(doc, raw)
						}
					} else {
						cleanJSONL = false
					}
					i = end
					allowLeadingSpace = true
					continue
				}
			}
		}
		// Non-JSON or malformed line: advance to next line and require column-0
		// alignment so indented nested fragments are never treated as top-level.
		cleanJSONL = false
		nl := bytes.IndexByte(output[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
		allowLeadingSpace = false
	}
	return true, cleanJSONL
}

func breakdownCoverage(u UsageReceipt) string {
	if u.Input != nil && u.Output != nil {
		return UsageCoverageComplete
	}
	if u.Total != nil {
		return UsageCoverageTotal
	}
	return UsageCoverageUnknown
}

func exactNonnegInt(raw json.RawMessage) *int64 {
	if n, ok := nonnegJSONInt(raw); ok {
		return &n
	}
	return nil
}

func isNullOrEmpty(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

func hasInvalidTokenField(fields map[string]json.RawMessage, keys []string) bool {
	for _, key := range keys {
		raw, exists := fields[key]
		if !exists || isNullOrEmpty(raw) {
			continue
		}
		if _, ok := nonnegJSONInt(raw); !ok {
			return true
		}
	}
	return false
}

func resolveTokenAlias(fields map[string]json.RawMessage, primary, fallback string) (*int64, bool) {
	pRaw, pHas := fields[primary]
	fRaw, fHas := fields[fallback]
	pPresent := pHas && !isNullOrEmpty(pRaw)
	fPresent := fHas && !isNullOrEmpty(fRaw)
	var pVal, fVal int64
	if pPresent {
		var ok bool
		if pVal, ok = nonnegJSONInt(pRaw); !ok {
			return nil, false
		}
	}
	if fPresent {
		var ok bool
		if fVal, ok = nonnegJSONInt(fRaw); !ok {
			return nil, false
		}
	}
	if pPresent && fPresent {
		if pVal != fVal {
			return nil, false
		}
		return &pVal, true
	}
	if pPresent {
		return &pVal, true
	}
	if fPresent {
		return &fVal, true
	}
	return nil, true
}

func sumIntPtrs(ptrs ...*int64) (int64, bool) {
	var total int64
	for _, p := range ptrs {
		if p == nil {
			continue
		}
		if *p > math.MaxInt64-total {
			return 0, false
		}
		total += *p
	}
	return total, true
}

type usageBreakdown struct {
	total         int64
	input         *int64
	output        *int64
	cacheRead     *int64
	cacheWrite    *int64
	reasoning     *int64
	providerTurns *int64
	hasTotalField bool
}

func sameIntPtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func sameBreakdown(a, b usageBreakdown) bool {
	return a.total == b.total &&
		sameIntPtr(a.input, b.input) &&
		sameIntPtr(a.output, b.output) &&
		sameIntPtr(a.cacheRead, b.cacheRead) &&
		sameIntPtr(a.cacheWrite, b.cacheWrite) &&
		sameIntPtr(a.reasoning, b.reasoning) &&
		sameIntPtr(a.providerTurns, b.providerTurns)
}

func isMonotonicCumulative(prev, cur usageBreakdown) bool {
	ge := func(a, b *int64) bool {
		if a == nil {
			return true
		}
		if b == nil {
			return false
		}
		return *b >= *a
	}
	return ge(prev.input, cur.input) &&
		ge(prev.output, cur.output) &&
		ge(prev.cacheRead, cur.cacheRead) &&
		ge(prev.cacheWrite, cur.cacheWrite) &&
		ge(prev.reasoning, cur.reasoning)
}

func applyBreakdown(u *UsageReceipt, b usageBreakdown) {
	u.Input = b.input
	u.Output = b.output
	u.CacheRead = b.cacheRead
	u.CacheWrite = b.cacheWrite
	u.Reasoning = b.reasoning
	u.ProviderTurns = b.providerTurns
}

func describeGrokUsage(u UsageReceipt, output []byte) UsageReceipt {
	var (
		candidate       *usageBreakdown
		conflict        bool
		sawEnd          bool
		sawMissingUsage bool
	)
	ok := scanUsageObjects(output, func(doc map[string]json.RawMessage, line []byte) {
		var kind string
		if json.Unmarshal(doc["type"], &kind) != nil || kind != "end" {
			return
		}
		if isNullOrEmpty(doc["usage"]) {
			sawMissingUsage = true
			return
		}
		sawEnd = true
		b, valid := parseClaudeStyleBreakdown(doc, claudeUsageAliases)
		if !valid {
			conflict = true
			return
		}
		if candidate != nil && !sameBreakdown(*candidate, b) {
			conflict = true
			return
		}
		cp := b
		candidate = &cp
	})
	if !ok || !sawEnd {
		return u
	}
	u.Terminal = true
	if conflict || sawMissingUsage || candidate == nil || candidate.total != *u.Total {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	applyBreakdown(&u, *candidate)
	u.Coverage = breakdownCoverage(u)
	if u.Coverage == UsageCoverageComplete && !candidate.hasTotalField {
		u.InputSemantics = InputSemanticsDisjointFromCache
	}
	return u
}

func describeClaudeUsage(u UsageReceipt, output []byte) UsageReceipt {
	var (
		candidate       *usageBreakdown
		conflict        bool
		sawResult       bool
		sawMissingUsage bool
		count           int
	)
	ok := scanUsageObjects(output, func(doc map[string]json.RawMessage, _ []byte) {
		var kind string
		if json.Unmarshal(doc["type"], &kind) != nil || kind != "result" {
			return
		}
		if isNullOrEmpty(doc["usage"]) {
			sawMissingUsage = true
			return
		}
		sawResult = true
		count++
		b, valid := parseClaudeStyleBreakdown(doc, claudeUsageAliases)
		if !valid {
			conflict = true
			return
		}
		if candidate != nil && !sameBreakdown(*candidate, b) {
			conflict = true
			return
		}
		cp := b
		candidate = &cp
	})
	if !ok || !sawResult {
		return u
	}
	u.Terminal = true
	if conflict || sawMissingUsage || candidate == nil || count > 1 || candidate.total != *u.Total {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	applyBreakdown(&u, *candidate)
	u.Coverage = breakdownCoverage(u)
	if u.Coverage == UsageCoverageComplete && !candidate.hasTotalField {
		u.InputSemantics = InputSemanticsDisjointFromCache
	}
	return u
}

func describeCursorUsage(u UsageReceipt, output []byte) UsageReceipt {
	var (
		candidate       *usageBreakdown
		conflict        bool
		sawResult       bool
		sawMissingUsage bool
	)
	ok := scanUsageObjects(output, func(doc map[string]json.RawMessage, _ []byte) {
		var kind string
		if json.Unmarshal(doc["type"], &kind) != nil || kind != "result" {
			return
		}
		if isNullOrEmpty(doc["usage"]) {
			sawMissingUsage = true
			return
		}
		sawResult = true
		b, valid := parseCursorBreakdown(doc)
		if !valid {
			conflict = true
			return
		}
		if candidate != nil && !sameBreakdown(*candidate, b) {
			conflict = true
			return
		}
		cp := b
		candidate = &cp
	})
	if !ok || !sawResult {
		return u
	}
	u.Terminal = true
	if conflict || sawMissingUsage || candidate == nil || candidate.total != *u.Total {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	applyBreakdown(&u, *candidate)
	u.Coverage = breakdownCoverage(u)
	if u.Coverage == UsageCoverageComplete && !candidate.hasTotalField {
		u.InputSemantics = InputSemanticsDisjointFromCache
	}
	return u
}

func describeCodexUsage(u UsageReceipt, output []byte, parsed model.Usage) UsageReceipt {
	var (
		totalTurns         int64
		missingUsageTurns  int64
		threadStartedCount int
		threadID           string
		sawResumeEvent     bool
		turnStarted        bool
		allTurnsOrdered    = true
		monotonic          = true
		prev               *usageBreakdown
		last               *usageBreakdown
		conflict           bool
		sawLegacyCacheRead bool
	)

	codexKeys := []string{
		"input_tokens", "cached_input_tokens", "output_tokens",
		"cache_read_input_tokens", "cache_write_input_tokens", "cache_creation_input_tokens",
		"reasoning_output_tokens", "reasoning_tokens", "total_tokens",
	}

	ok, cleanJSONL := scanUsageObjectsWithFraming(output, func(doc map[string]json.RawMessage, _ []byte) {
		var kind string
		if json.Unmarshal(doc["type"], &kind) != nil {
			return
		}
		if strings.Contains(kind, "resume") {
			sawResumeEvent = true
		}
		switch kind {
		case "thread.started":
			if totalTurns > 0 || turnStarted {
				allTurnsOrdered = false
			}
			threadStartedCount++
			var tid string
			if json.Unmarshal(doc["thread_id"], &tid) == nil {
				threadID = strings.TrimSpace(tid)
			}
			return
		case "turn.started":
			if threadStartedCount != 1 {
				allTurnsOrdered = false
			}
			turnStarted = true
			return
		case "turn.completed":
			if threadStartedCount != 1 || !turnStarted {
				allTurnsOrdered = false
			}
			turnStarted = false
		default:
			return
		}
		totalTurns++
		if isNullOrEmpty(doc["usage"]) {
			missingUsageTurns++
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(doc["usage"], &fields) != nil || len(fields) == 0 {
			conflict = true
			return
		}
		if hasInvalidTokenField(fields, codexKeys) {
			conflict = true
			return
		}
		turnTotal, valid := tokensFromUsage(doc["usage"], claudeUsageAliases)
		if !valid {
			conflict = true
			return
		}

		if !isNullOrEmpty(fields["cache_read_input_tokens"]) {
			sawLegacyCacheRead = true
		}
		inPtr := exactNonnegInt(fields["input_tokens"])
		outPtr := exactNonnegInt(fields["output_tokens"])
		cacheReadPtr := exactNonnegInt(fields["cached_input_tokens"])
		cacheWritePtr, cwOK := resolveTokenAlias(fields, "cache_write_input_tokens", "cache_creation_input_tokens")
		reasoningPtr, rsOK := resolveTokenAlias(fields, "reasoning_output_tokens", "reasoning_tokens")
		if !cwOK || !rsOK {
			conflict = true
			return
		}
		if inPtr != nil && cacheReadPtr != nil && *cacheReadPtr > *inPtr {
			conflict = true
			return
		}

		// Lower-bound check from known fields; only enforce upper bound when
		// both input and output are present so missing fields are not treated as 0.
		if !isNullOrEmpty(fields["total_tokens"]) {
			explicitTotal := exactNonnegInt(fields["total_tokens"])
			if explicitTotal == nil {
				conflict = true
				return
			}
			minSum, minOK := sumIntPtrs(inPtr, outPtr)
			if !minOK {
				conflict = true
				return
			}
			if (inPtr != nil || outPtr != nil) && *explicitTotal < minSum {
				conflict = true
				return
			}
			if inPtr != nil && outPtr != nil {
				maxSum, maxOK := sumIntPtrs(inPtr, outPtr, cacheWritePtr, reasoningPtr)
				if !maxOK || *explicitTotal > maxSum {
					conflict = true
					return
				}
			}
		}

		b := usageBreakdown{
			total:         turnTotal,
			input:         inPtr,
			output:        outPtr,
			cacheRead:     cacheReadPtr,
			cacheWrite:    cacheWritePtr,
			reasoning:     reasoningPtr,
			hasTotalField: !isNullOrEmpty(fields["total_tokens"]),
		}
		if prev != nil && !isMonotonicCumulative(*prev, b) {
			monotonic = false
		}
		cp := b
		prev = &cp
		last = &cp
	})
	if !ok || totalTurns == 0 {
		return u
	}
	u.Terminal = true
	turns := totalTurns
	u.ProviderTurns = &turns
	if conflict || missingUsageTurns > 0 || last == nil || parsed.Source != "codex" {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	if totalTurns == 1 {
		if last.total != *u.Total {
			u.Disagreement = true
			u.Coverage = UsageCoverageConflict
			return u
		}
		applyBreakdown(&u, *last)
		u.ProviderTurns = &turns
		u.Scope = UsageScopeSingleTurn
		u.Coverage = breakdownCoverage(u)
		if u.Coverage == UsageCoverageComplete && !sawLegacyCacheRead && !last.hasTotalField {
			u.InputSemantics = InputSemanticsIncludesCacheRead
		}
		return u
	}

	// Multiple turn.completed events: only take the last cumulative snapshot when
	// the stream proves a single clean new thread from zero with monotonic
	// cumulative snapshots. Legacy u.Total stays untouched.
	provenSingleNewThread := cleanJSONL &&
		threadStartedCount == 1 &&
		threadID != "" &&
		!sawResumeEvent &&
		allTurnsOrdered &&
		monotonic
	if !provenSingleNewThread {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	applyBreakdown(&u, *last)
	u.ProviderTurns = &turns
	u.Scope = UsageScopeCumulativeThreadLast
	u.Coverage = breakdownCoverage(u)
	if u.Coverage == UsageCoverageComplete && !sawLegacyCacheRead && !last.hasTotalField {
		u.InputSemantics = InputSemanticsIncludesCacheRead
	}
	return u
}

func describeKimiUsage(u UsageReceipt, output []byte) UsageReceipt {
	b, ok := parseKimiUsage(output)
	if !ok || u.Total == nil {
		return u
	}
	u.Terminal = true
	if b.total != *u.Total {
		u.Disagreement = true
		u.Coverage = UsageCoverageConflict
		return u
	}
	applyBreakdown(&u, b)
	u.Coverage = breakdownCoverage(u)
	if u.Coverage == UsageCoverageComplete && kimiDisjointInput(output) {
		u.InputSemantics = InputSemanticsDisjointFromCache
	}
	return u
}

func kimiDisjointInput(output []byte) bool {
	found := false
	native := true
	scanUsageObjects(output, func(doc map[string]json.RawMessage, _ []byte) {
		for _, candidate := range kimiUsageDocs(doc) {
			_, _, _, saw, valid := kimiUsageFromDoc(candidate)
			if !saw || !valid {
				continue
			}
			found = true
			raw := candidate["usage"]
			if isNullOrEmpty(raw) {
				raw = candidate["token_usage"]
			}
			if isNullOrEmpty(raw) && !isNullOrEmpty(candidate["payload"]) {
				var payload map[string]json.RawMessage
				if json.Unmarshal(candidate["payload"], &payload) == nil {
					raw = payload["token_usage"]
					if isNullOrEmpty(raw) {
						raw = payload["usage"]
					}
				}
			}
			if !kimiNativeUsageObject(raw) {
				native = false
			}
		}
	})
	return found && native
}

func parseClaudeStyleBreakdown(doc map[string]json.RawMessage, aliases map[string]string) (usageBreakdown, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(doc["usage"], &fields) != nil || len(fields) == 0 {
		return usageBreakdown{}, false
	}
	keys := []string{
		"input_tokens", "output_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens",
		"reasoning_tokens", "total_tokens",
	}
	if hasInvalidTokenField(fields, keys) {
		return usageBreakdown{}, false
	}
	total, ok := tokensFromUsage(doc["usage"], aliases)
	if !ok {
		return usageBreakdown{}, false
	}
	inPtr := exactNonnegInt(fields["input_tokens"])
	outPtr := exactNonnegInt(fields["output_tokens"])
	crPtr := exactNonnegInt(fields["cache_read_input_tokens"])
	cwPtr := exactNonnegInt(fields["cache_creation_input_tokens"])
	rsPtr := exactNonnegInt(fields["reasoning_tokens"])
	if !isNullOrEmpty(fields["total_tokens"]) {
		explicitTotal := exactNonnegInt(fields["total_tokens"])
		if explicitTotal == nil {
			return usageBreakdown{}, false
		}
		minSum, okMin := sumIntPtrs(inPtr, outPtr)
		if !okMin {
			return usageBreakdown{}, false
		}
		if (inPtr != nil || outPtr != nil) && *explicitTotal < minSum {
			return usageBreakdown{}, false
		}
	}
	return usageBreakdown{
		total:         total,
		input:         inPtr,
		output:        outPtr,
		cacheRead:     crPtr,
		cacheWrite:    cwPtr,
		reasoning:     rsPtr,
		providerTurns: exactNonnegInt(doc["num_turns"]),
		hasTotalField: !isNullOrEmpty(fields["total_tokens"]),
	}, true
}

func parseCursorBreakdown(doc map[string]json.RawMessage) (usageBreakdown, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(doc["usage"], &fields) != nil || len(fields) == 0 {
		return usageBreakdown{}, false
	}
	keys := []string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens", "totalTokens"}
	if hasInvalidTokenField(fields, keys) {
		return usageBreakdown{}, false
	}
	total, ok := tokensFromUsage(doc["usage"], cursorUsageAliases)
	if !ok {
		return usageBreakdown{}, false
	}
	inPtr := exactNonnegInt(fields["inputTokens"])
	outPtr := exactNonnegInt(fields["outputTokens"])
	crPtr := exactNonnegInt(fields["cacheReadTokens"])
	cwPtr := exactNonnegInt(fields["cacheWriteTokens"])
	hasTotal := !isNullOrEmpty(fields["totalTokens"])
	if hasTotal {
		explicitTotal := exactNonnegInt(fields["totalTokens"])
		if explicitTotal == nil {
			return usageBreakdown{}, false
		}
		minSum, okMin := sumIntPtrs(inPtr, outPtr)
		if !okMin {
			return usageBreakdown{}, false
		}
		if (inPtr != nil || outPtr != nil) && *explicitTotal < minSum {
			return usageBreakdown{}, false
		}
		if inPtr != nil && outPtr != nil {
			disjointSum, okSum := sumIntPtrs(inPtr, outPtr, crPtr, cwPtr)
			if !okSum || *explicitTotal != disjointSum {
				return usageBreakdown{}, false
			}
		}
	}
	return usageBreakdown{
		total:         total,
		input:         inPtr,
		output:        outPtr,
		cacheRead:     crPtr,
		cacheWrite:    cwPtr,
		providerTurns: exactNonnegInt(doc["num_turns"]),
		hasTotalField: hasTotal,
	}, true
}
