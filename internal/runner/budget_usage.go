package runner

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"

	"github.com/OttoPrua/Cardex/internal/model"
)

const budgetCursorPrintSource = "cursor_print_stream_json_result"

// DescribeBudgetUsage receives completed structured runner stdout. It never
// examines authored message content, aggregates terminal snapshots, or uses
// legacy estimated/billed tokens to infer non-cache usage. Callers without
// structured stdout should pass nil rather than search an archived log.
func DescribeBudgetUsage(r Runner, output []byte) *model.BudgetUsage {
	evidence := model.BudgetUsage{
		Version: model.BudgetUsageVersion,
		Status:  model.BudgetUsageUnknown,
	}
	switch c := r.(type) {
	case Cursor:
		if c.GoalMode {
			return &evidence
		}
	case *Cursor:
		if c == nil || c.GoalMode {
			return &evidence
		}
	default:
		return &evidence
	}
	evidence.Source = budgetCursorPrintSource

	var terminal *model.BudgetUsage
	var terminalSession string
	conflict := false
	observe := func(line []byte) {
		var shape struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(line, &shape) != nil || shape.Type != "result" {
			return
		}
		candidate := evidence
		candidate.Terminal = true
		session := ""
		if doc, ok := providerIdentityFields(line); ok && jsonString(doc["type"]) == "result" {
			session = jsonString(doc["session_id"])
			fillCursorBudgetNumbers(doc["usage"], &candidate)
		} else {
			candidate.Status = model.BudgetUsageInvalid
		}
		if terminal == nil {
			terminal, terminalSession = &candidate, session
		} else if terminalSession != session || !sameBudgetSnapshot(terminal, &candidate) {
			conflict = true
		}
	}
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) {
		observe(trimmed)
	} else {
		for line := range bytes.SplitSeq(trimmed, []byte("\n")) {
			if line = bytes.TrimSpace(line); len(line) > 0 && line[0] == '{' {
				observe(line)
			}
		}
	}
	if terminal == nil {
		return &evidence
	}
	if conflict {
		evidence.Terminal = true
		evidence.Status = model.BudgetUsageConflict
		return &evidence
	}
	// The installed 2026.11.22-e9042b2 print CLI schema has not been
	// established. Neither SDK fields nor another provider's CLI can
	// establish whether these cache/reasoning fields overlap the others.
	normalized := normalizeBudgetUsage(*terminal, budgetSchema{})
	return &normalized
}

func fillCursorBudgetNumbers(raw json.RawMessage, out *model.BudgetUsage) {
	if nullMeter(raw) {
		return
	}
	u, ok := providerIdentityFields(raw)
	if !ok {
		out.Status = model.BudgetUsageInvalid
		return
	}
	for _, f := range []struct {
		key string
		to  **int64
	}{
		{"inputTokens", &out.Input},
		{"outputTokens", &out.Output},
		{"cacheReadTokens", &out.CacheRead},
		{"cacheWriteTokens", &out.CacheWrite},
		{"reasoningTokens", &out.Reasoning},
		{"totalTokens", &out.Total},
	} {
		if nullMeter(u[f.key]) {
			continue
		}
		trimmed := bytes.TrimSpace(u[f.key])
		if bytes.IndexFunc(trimmed, func(ch rune) bool { return ch < '0' || ch > '9' }) >= 0 {
			out.Status = model.BudgetUsageInvalid
			continue
		}
		if n, err := strconv.ParseInt(string(trimmed), 10, 64); err == nil {
			*f.to = &n
		} else if out.Status != model.BudgetUsageInvalid {
			out.Status = model.BudgetUsageOverflow
		}
	}
}

func sameBudgetSnapshot(a, b *model.BudgetUsage) bool {
	if a.Status != b.Status {
		return false
	}
	for _, pair := range [][2]*int64{
		{a.Total, b.Total}, {a.Input, b.Input}, {a.Output, b.Output},
		{a.CacheRead, b.CacheRead}, {a.CacheWrite, b.CacheWrite}, {a.Reasoning, b.Reasoning},
	} {
		if (pair[0] == nil) != (pair[1] == nil) || (pair[0] != nil && *pair[0] != *pair[1]) {
			return false
		}
	}
	return true
}

type budgetFieldRelation uint8

const (
	budgetRelationUnverified budgetFieldRelation = iota
	budgetFieldIncluded
	budgetFieldDisjoint
)

// budgetSchema can only be selected by the adapter when its exact schema is
// known, never by an output document or inferred from an arithmetic match.
// The cache buckets must be mutually exclusive by contract. When specified,
// totalCoversAll means the total is the sum of all distinct token categories.
type budgetSchema struct {
	cacheRead, cacheWrite, reasoning budgetFieldRelation
	totalCoversAll                   bool
	cacheWriteIsFresh                bool
}

func normalizeBudgetUsage(u model.BudgetUsage, schema budgetSchema) model.BudgetUsage {
	u.NonCache = nil
	if u.Status == model.BudgetUsageInvalid || u.Status == model.BudgetUsageConflict || u.Status == model.BudgetUsageOverflow {
		return u
	}
	u.Status = model.BudgetUsageUnknown
	for _, n := range []*int64{u.Input, u.Output, u.CacheRead, u.CacheWrite, u.Reasoning, u.Total} {
		if n != nil && *n < 0 {
			u.Status = model.BudgetUsageInvalid
			return u
		}
	}
	if !u.Terminal || u.Input == nil || u.Output == nil ||
		schema.cacheRead == budgetRelationUnverified || schema.cacheRead > budgetFieldDisjoint ||
		schema.cacheWrite == budgetRelationUnverified || schema.cacheWrite > budgetFieldDisjoint ||
		schema.reasoning == budgetRelationUnverified || schema.reasoning > budgetFieldDisjoint {
		return u
	}
	input := *u.Input
	included := input
	for _, cache := range []struct {
		count    *int64
		relation budgetFieldRelation
	}{{u.CacheRead, schema.cacheRead}, {u.CacheWrite, schema.cacheWrite}} {
		if cache.relation != budgetFieldIncluded {
			continue
		}
		if cache.count == nil {
			return u
		}
		if *cache.count > included {
			u.Status = model.BudgetUsageConflict
			return u
		}
		included -= *cache.count
	}
	if schema.cacheRead == budgetFieldIncluded {
		input -= *u.CacheRead
	}
	if schema.cacheWrite == budgetFieldIncluded && !schema.cacheWriteIsFresh {
		input -= *u.CacheWrite
	}
	if schema.cacheWrite == budgetFieldDisjoint && schema.cacheWriteIsFresh {
		if u.CacheWrite == nil {
			return u
		}
		if *u.CacheWrite > math.MaxInt64-input {
			u.Status = model.BudgetUsageOverflow
			return u
		}
		input += *u.CacheWrite
	}
	extraReasoning := int64(0)
	if schema.reasoning == budgetFieldDisjoint {
		if u.Reasoning == nil {
			return u
		}
		extraReasoning = *u.Reasoning
	} else if u.Reasoning != nil && *u.Reasoning > *u.Output {
		u.Status = model.BudgetUsageConflict
		return u
	}
	if *u.Output > math.MaxInt64-input || extraReasoning > math.MaxInt64-input-*u.Output {
		u.Status = model.BudgetUsageOverflow
		return u
	}
	n := input + *u.Output + extraReasoning
	if schema.totalCoversAll && u.Total != nil {
		// Solve against remaining space rather than overflowing a sum.
		remaining := *u.Total - n
		if remaining < 0 {
			u.Status = model.BudgetUsageConflict
			return u
		}
		other := []*int64{u.CacheRead}
		if !schema.cacheWriteIsFresh {
			other = append(other, u.CacheWrite)
		}
		for _, cache := range other {
			if cache != nil {
				remaining -= *cache
				if remaining < 0 {
					u.Status = model.BudgetUsageConflict
					return u
				}
			}
		}
		if remaining != 0 && u.CacheRead != nil && u.CacheWrite != nil {
			u.Status = model.BudgetUsageConflict
			return u
		}
	}
	u.Status, u.NonCache = model.BudgetUsageKnown, &n
	return u
}
