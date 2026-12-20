package runner

import (
	"encoding/json"
	"math"
	"strings"
)

const usageSourceKimi = "kimi"

// parseKimiUsage collects billed tokens from Kimi output. usage.record lines
// are per-call increments and are summed. StatusUpdate token_usage is a
// per-step snapshot: the last sample for each message_id is kept. Stream-json
// messages contribute usage only when a message actually carries a usage
// object. A terminal summary replaces samples when the totals agree.
func parseKimiUsage(output []byte) (usageBreakdown, bool) {
	var (
		records     []usageBreakdown
		statusByID  = map[string]usageBreakdown{}
		statusOrder []string
		lastStatus  *usageBreakdown
		streams     []usageBreakdown
		summary     *usageBreakdown
		invalid     bool
		sawUsage    bool
	)
	scanUsageObjects(output, func(doc map[string]json.RawMessage, _ []byte) {
		for _, candidate := range kimiUsageDocs(doc) {
			sample, kind, key, found, valid := kimiUsageFromDoc(candidate)
			if !found {
				continue
			}
			sawUsage = true
			if !valid {
				invalid = true
				return
			}
			switch kind {
			case "summary":
				if summary != nil && !sameBreakdown(*summary, sample) {
					invalid = true
					return
				}
				cp := sample
				summary = &cp
			case "record":
				records = append(records, sample)
			case "status":
				if key != "" {
					if _, seen := statusByID[key]; !seen {
						statusOrder = append(statusOrder, key)
					}
					statusByID[key] = sample
					continue
				}
				cp := sample
				lastStatus = &cp
			default:
				streams = append(streams, sample)
			}
		}
	})
	if invalid || !sawUsage {
		return usageBreakdown{}, false
	}

	var samples []usageBreakdown
	switch {
	case len(records) > 0:
		samples = records
	case len(statusByID) > 0:
		for _, id := range statusOrder {
			samples = append(samples, statusByID[id])
		}
	case lastStatus != nil:
		samples = []usageBreakdown{*lastStatus}
	case len(streams) > 0:
		samples = streams
	}

	if summary != nil {
		if len(samples) > 0 {
			summed, ok := sumKimiBreakdowns(samples)
			if !ok || summed.total != summary.total {
				return usageBreakdown{}, false
			}
		}
		return *summary, true
	}
	if len(samples) == 0 {
		return usageBreakdown{}, false
	}
	return sumKimiBreakdowns(samples)
}

func kimiUsageDocs(doc map[string]json.RawMessage) []map[string]json.RawMessage {
	out := []map[string]json.RawMessage{doc}
	for _, key := range []string{"params", "message", "payload"} {
		raw, ok := doc[key]
		if !ok || isNullOrEmpty(raw) {
			continue
		}
		var inner map[string]json.RawMessage
		if json.Unmarshal(raw, &inner) != nil || len(inner) == 0 {
			continue
		}
		out = append(out, inner)
		if nested, ok := inner["payload"]; ok && !isNullOrEmpty(nested) {
			var payload map[string]json.RawMessage
			if json.Unmarshal(nested, &payload) == nil && len(payload) > 0 {
				out = append(out, payload)
			}
		}
	}
	return out
}

func kimiUsageFromDoc(doc map[string]json.RawMessage) (usageBreakdown, string, string, bool, bool) {
	kind := jsonString(doc["type"])
	role := jsonString(doc["role"])
	switch kind {
	case "usage.record":
		b, ok := parseKimiUsageObject(doc["usage"])
		return b, "record", "", true, ok
	case "usage", "usage.summary", "session.usage", "turn.usage":
		raw := doc["usage"]
		if isNullOrEmpty(raw) {
			raw = marshalKimiUsageFields(doc)
		}
		b, ok := parseKimiUsageObject(raw)
		return b, "summary", "", true, ok
	case "StatusUpdate":
		raw := doc["token_usage"]
		key := jsonString(doc["message_id"])
		if isNullOrEmpty(raw) && !isNullOrEmpty(doc["payload"]) {
			var payload map[string]json.RawMessage
			if json.Unmarshal(doc["payload"], &payload) == nil {
				raw = payload["token_usage"]
				if key == "" {
					key = jsonString(payload["message_id"])
				}
			}
		}
		if isNullOrEmpty(raw) {
			return usageBreakdown{}, "", "", false, false
		}
		b, ok := parseKimiUsageObject(raw)
		return b, "status", key, true, ok
	}
	if !isNullOrEmpty(doc["token_usage"]) && kind == "" && role == "" {
		b, ok := parseKimiUsageObject(doc["token_usage"])
		return b, "status", jsonString(doc["message_id"]), true, ok
	}
	if role == "meta" && (kind == "usage" || strings.HasSuffix(kind, ".usage") || kind == "usage.record") {
		b, ok := parseKimiUsageObject(doc["usage"])
		return b, "summary", "", true, ok
	}
	if role == "assistant" || role == "tool" || role == "user" || role == "meta" {
		if isNullOrEmpty(doc["usage"]) {
			return usageBreakdown{}, "", "", false, false
		}
		b, ok := parseKimiUsageObject(doc["usage"])
		return b, "stream", "", true, ok
	}
	if kimiNativeUsageObject(doc["usage"]) {
		b, ok := parseKimiUsageObject(doc["usage"])
		return b, "stream", "", true, ok
	}
	return usageBreakdown{}, "", "", false, false
}

func marshalKimiUsageFields(doc map[string]json.RawMessage) json.RawMessage {
	fields := map[string]json.RawMessage{}
	for _, key := range kimiUsageFieldNames {
		if raw, ok := doc[key]; ok {
			fields[key] = raw
		}
	}
	if len(fields) == 0 {
		return nil
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return raw
}

func kimiNativeUsageObject(raw json.RawMessage) bool {
	if isNullOrEmpty(raw) {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for _, key := range []string{"inputOther", "input_other", "inputCacheRead", "input_cache_read", "inputCacheCreation", "input_cache_creation"} {
		if _, ok := fields[key]; ok {
			return true
		}
	}
	return false
}

var kimiUsageFieldNames = []string{
	"inputOther", "input_other", "input_tokens", "prompt_tokens", "inputTokens",
	"output", "output_tokens", "completion_tokens", "outputTokens",
	"inputCacheRead", "input_cache_read", "cache_read_input_tokens", "cacheReadTokens", "cached_tokens",
	"inputCacheCreation", "input_cache_creation", "cache_creation_input_tokens", "cacheWriteTokens",
	"reasoning_tokens", "thinking_tokens",
	"total_tokens", "totalTokens", "total",
}

func parseKimiUsageObject(raw json.RawMessage) (usageBreakdown, bool) {
	if isNullOrEmpty(raw) {
		return usageBreakdown{}, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return usageBreakdown{}, false
	}
	if hasInvalidTokenField(fields, kimiUsageFieldNames) {
		return usageBreakdown{}, false
	}
	inPtr, inOK := resolveKimiAlias(fields, "inputOther", "input_other", "input_tokens", "prompt_tokens", "inputTokens")
	outPtr, outOK := resolveKimiAlias(fields, "output", "output_tokens", "completion_tokens", "outputTokens")
	crPtr, crOK := resolveKimiAlias(fields, "inputCacheRead", "input_cache_read", "cache_read_input_tokens", "cacheReadTokens", "cached_tokens")
	cwPtr, cwOK := resolveKimiAlias(fields, "inputCacheCreation", "input_cache_creation", "cache_creation_input_tokens", "cacheWriteTokens")
	rsPtr, rsOK := resolveKimiAlias(fields, "reasoning_tokens", "thinking_tokens")
	totalPtr, totalOK := resolveKimiAlias(fields, "total_tokens", "totalTokens", "total")
	if !inOK || !outOK || !crOK || !cwOK || !rsOK || !totalOK {
		return usageBreakdown{}, false
	}
	if inPtr == nil && outPtr == nil && crPtr == nil && cwPtr == nil && rsPtr == nil && totalPtr == nil {
		return usageBreakdown{}, false
	}
	sum, ok := sumIntPtrs(inPtr, outPtr, crPtr, cwPtr, rsPtr)
	if !ok {
		return usageBreakdown{}, false
	}
	total := sum
	hasTotal := totalPtr != nil
	if hasTotal {
		if (inPtr != nil || outPtr != nil || crPtr != nil || cwPtr != nil || rsPtr != nil) && *totalPtr < sum {
			return usageBreakdown{}, false
		}
		total = *totalPtr
	} else if inPtr == nil && outPtr == nil && crPtr == nil && cwPtr == nil && rsPtr == nil {
		return usageBreakdown{}, false
	}
	return usageBreakdown{
		total:         total,
		input:         inPtr,
		output:        outPtr,
		cacheRead:     crPtr,
		cacheWrite:    cwPtr,
		reasoning:     rsPtr,
		hasTotalField: hasTotal,
	}, true
}

func resolveKimiAlias(fields map[string]json.RawMessage, keys ...string) (*int64, bool) {
	var got *int64
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok || isNullOrEmpty(raw) {
			continue
		}
		n, valid := nonnegJSONInt(raw)
		if !valid {
			return nil, false
		}
		if got != nil && *got != n {
			return nil, false
		}
		cp := n
		got = &cp
	}
	return got, true
}

func sumKimiBreakdowns(samples []usageBreakdown) (usageBreakdown, bool) {
	if len(samples) == 0 {
		return usageBreakdown{}, false
	}
	var (
		total      int64
		input      *int64
		output     *int64
		cacheRead  *int64
		cacheWrite *int64
		reasoning  *int64
		turns      = int64(len(samples))
		allInput   = true
		allOutput  = true
		allCacheR  = true
		allCacheW  = true
		allReason  = true
		hasTotal   = true
	)
	add := func(dst **int64, src *int64, all *bool) bool {
		if src == nil {
			*all = false
			return true
		}
		if *dst == nil {
			zero := int64(0)
			*dst = &zero
		}
		if *src > math.MaxInt64-**dst {
			return false
		}
		**dst += *src
		return true
	}
	for _, sample := range samples {
		if sample.total > math.MaxInt64-total {
			return usageBreakdown{}, false
		}
		total += sample.total
		if !add(&input, sample.input, &allInput) ||
			!add(&output, sample.output, &allOutput) ||
			!add(&cacheRead, sample.cacheRead, &allCacheR) ||
			!add(&cacheWrite, sample.cacheWrite, &allCacheW) ||
			!add(&reasoning, sample.reasoning, &allReason) {
			return usageBreakdown{}, false
		}
		if !sample.hasTotalField {
			hasTotal = false
		}
	}
	if !allInput {
		input = nil
	}
	if !allOutput {
		output = nil
	}
	if !allCacheR {
		cacheRead = nil
	}
	if !allCacheW {
		cacheWrite = nil
	}
	if !allReason {
		reasoning = nil
	}
	return usageBreakdown{
		total:         total,
		input:         input,
		output:        output,
		cacheRead:     cacheRead,
		cacheWrite:    cacheWrite,
		reasoning:     reasoning,
		providerTurns: &turns,
		hasTotalField: hasTotal,
	}, true
}
