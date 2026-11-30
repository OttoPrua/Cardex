package runner

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDescribeBudgetUsageCursorPrintUnverified(t *testing.T) {
	result := `{"type":"result","usage":{"inputTokens":200,"outputTokens":0,"cacheReadTokens":150,"cacheWriteTokens":10,"reasoningTokens":25,"totalTokens":225}}`
	grok := `{"type":"end","usage":{"input_tokens":40,"output_tokens":50}}`
	anthropic := `{"type":"message","usage":{"input_tokens":120,"output_tokens":30,"cache_read_input_tokens":20,"cache_creation_input_tokens":40}}`
	authored := `{"type":"assistant","message":{"content":[{"text":"claim","usage":{"inputTokens":700}}]}}`
	sample := `{"type":"usage","usage":{"inputTokens":999}}`
	for _, tc := range []struct {
		name, stream string
		runner       Runner
		terminal     bool
	}{
		{"print", result, Cursor{}, true},
		{"out-of-order", sample + "\n" + result + "\n" + authored + "\n" + sample + "\n" + result, Cursor{}, true},
		{"authored", authored, Cursor{}, false},
		{"sample", sample, Cursor{}, false},
		{"other-cli", grok, Cursor{}, false},
		{"other-provider", anthropic, Cursor{}, false},
		{"other-adapter", grok, Grok{}, false},
		{"interactive", result, Cursor{GoalMode: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := DescribeBudgetUsage(tc.runner, []byte(tc.stream))
			if u.Version != 1 || u.Status != model.BudgetUsageUnknown || u.NonCache != nil || u.Terminal != tc.terminal {
				t.Fatalf("unexpected evidence: %+v", u)
			}
			if tc.terminal && (u.Source != budgetCursorPrintSource || u.Input == nil || *u.Input != 200 ||
				u.Output == nil || *u.Output != 0 || u.CacheRead == nil || *u.CacheRead != 150 ||
				u.CacheWrite == nil || *u.CacheWrite != 10 || u.Reasoning == nil || *u.Reasoning != 25 ||
				u.Total == nil || *u.Total != 225) {
				t.Fatalf("lost exact raw fields: %+v", u)
			}
		})
	}
}

func TestDescribeBudgetUsageBadAndIncompleteEvidence(t *testing.T) {
	result := `{"type":"result","usage":{"inputTokens":200}}`
	for _, tc := range []struct {
		name, raw string
		status    model.BudgetUsageStatus
	}{
		{"total only", "{\n\"type\":\"result\",\n\"usage\":{\"totalTokens\":0}\n}", model.BudgetUsageUnknown},
		{"missing", `{"type":"result"}`, model.BudgetUsageUnknown},
		{"conflict", result + "\n" + strings.ReplaceAll(result, "200", "201"), model.BudgetUsageConflict},
		{"different terminal sessions", strings.Replace(result, `"usage":`, `"session_id":"a","usage":`, 1) + "\n" + strings.Replace(result, `"usage":`, `"session_id":"b","usage":`, 1), model.BudgetUsageConflict},
		{"duplicate field", `{"type":"result","usage":{"inputTokens":200,"inputTokens":5}}`, model.BudgetUsageInvalid},
		{"duplicate usage", `{"type":"result","usage":{"inputTokens":200},"usage":{"inputTokens":5}}`, model.BudgetUsageInvalid},
		{"overflow", `{"type":"result","usage":{"inputTokens":9223372036854775808}}`, model.BudgetUsageOverflow},
		{"negative", `{"type":"result","usage":{"inputTokens":-1}}`, model.BudgetUsageInvalid},
		{"fraction", `{"type":"result","usage":{"inputTokens":1.0}}`, model.BudgetUsageInvalid},
		{"exponent", `{"type":"result","usage":{"inputTokens":1e0}}`, model.BudgetUsageInvalid},
		{"string", `{"type":"result","usage":{"inputTokens":"7"}}`, model.BudgetUsageInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := DescribeBudgetUsage(Cursor{}, []byte(tc.raw))
			if u.Status != tc.status || !u.Terminal || u.NonCache != nil {
				t.Fatalf("unexpected evidence: %+v", u)
			}
			b, err := json.Marshal(u)
			if err != nil || !strings.Contains(string(b), `"non_cache":null`) {
				t.Fatalf("unknown not null: %s, %v", b, err)
			}
		})
	}
}

func TestNormalizeBudgetUsageSchemas(t *testing.T) {
	n := func(i int64) *int64 { return &i }
	included := budgetSchema{budgetFieldIncluded, budgetFieldIncluded, budgetFieldIncluded, true, false}
	disjoint := budgetSchema{budgetFieldDisjoint, budgetFieldDisjoint, budgetFieldDisjoint, true, false}
	mixed := budgetSchema{budgetFieldIncluded, budgetFieldDisjoint, budgetFieldIncluded, true, false}
	freshIncluded := budgetSchema{budgetFieldIncluded, budgetFieldIncluded, budgetFieldIncluded, true, true}
	freshDisjoint := budgetSchema{budgetFieldDisjoint, budgetFieldDisjoint, budgetFieldIncluded, true, true}
	base := model.BudgetUsage{Terminal: true, Input: n(100), Output: n(30), CacheRead: n(10), CacheWrite: n(20), Reasoning: n(5)}
	for _, tc := range []struct {
		name   string
		schema budgetSchema
		mutate func(*model.BudgetUsage)
		want   *int64
		status model.BudgetUsageStatus
	}{
		{"cache inclusive, reasoning overlaps output", included, func(u *model.BudgetUsage) { u.Total = n(130) }, n(100), model.BudgetUsageKnown},
		{"cache disjoint, reasoning separate", disjoint, func(u *model.BudgetUsage) { u.Total = n(165) }, n(135), model.BudgetUsageKnown},
		{"cache read included and write disjoint", mixed, func(u *model.BudgetUsage) { u.Total = n(150) }, n(120), model.BudgetUsageKnown},
		{"verified fresh cache write included once", freshIncluded, func(u *model.BudgetUsage) { u.Total = n(130) }, n(120), model.BudgetUsageKnown},
		{"verified separate fresh cache write added once", freshDisjoint, func(u *model.BudgetUsage) { u.Total = n(160) }, n(150), model.BudgetUsageKnown},
		{"verified separate fresh cache write missing", freshDisjoint, func(u *model.BudgetUsage) { u.CacheWrite = nil }, nil, model.BudgetUsageUnknown},
		{"reasoning subset may be absent", included, func(u *model.BudgetUsage) { u.Reasoning = nil }, n(100), model.BudgetUsageKnown},
		{"non-cache zero", included, func(u *model.BudgetUsage) { u.Input = n(30); u.Output = n(0); u.Reasoning = n(0) }, n(0), model.BudgetUsageKnown},
		{"missing included cache", included, func(u *model.BudgetUsage) { u.CacheRead = nil }, nil, model.BudgetUsageUnknown},
		{"missing separate reasoning", disjoint, func(u *model.BudgetUsage) { u.Reasoning = nil }, nil, model.BudgetUsageUnknown},
		{"missing output", included, func(u *model.BudgetUsage) { u.Output = nil }, nil, model.BudgetUsageUnknown},
		{"total only", included, func(u *model.BudgetUsage) { u.Input = nil; u.Output = nil; u.Total = n(130) }, nil, model.BudgetUsageUnknown},
		{"coincidental total", budgetSchema{}, func(u *model.BudgetUsage) { u.Total = n(130) }, nil, model.BudgetUsageUnknown},
		{"overlapping reasoning impossible", included, func(u *model.BudgetUsage) { u.Reasoning = n(31) }, nil, model.BudgetUsageConflict},
		{"overlapping cache impossible", included, func(u *model.BudgetUsage) { u.CacheRead = n(95) }, nil, model.BudgetUsageConflict},
		{"contradictory total", included, func(u *model.BudgetUsage) { u.Total = n(131) }, nil, model.BudgetUsageConflict},
		{"overflow", disjoint, func(u *model.BudgetUsage) { u.Input = n(math.MaxInt64) }, nil, model.BudgetUsageOverflow},
		{"negative", included, func(u *model.BudgetUsage) { u.Input = n(-1) }, nil, model.BudgetUsageInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := base
			tc.mutate(&u)
			got := normalizeBudgetUsage(u, tc.schema)
			if got.Status != tc.status || (got.NonCache == nil) != (tc.want == nil) || (got.NonCache != nil && *got.NonCache != *tc.want) {
				t.Fatalf("got %+v, wanted count=%v and status=%v", got, tc.want, tc.status)
			}
		})
	}
}

func TestCursorFixtureLegacyTotalAndStrictUnknown(t *testing.T) {
	c := Cursor{}
	// Synthetic values; no production stream, prompt, credential, or account data.
	output := []byte("{\"type\":\"result\",\"usage\":{\"inputTokens\":23,\"outputTokens\":14,\"cacheReadTokens\":260,\"cacheWriteTokens\":0,\"reasoningTokens\":9}}\n")
	old := c.ParseUsage(output)
	if old.Tokens != 297 {
		t.Fatalf("legacy usage changed: %+v", old)
	}
	raw := DescribeBudgetUsage(c, output)
	if raw.NonCache != nil || raw.Status != model.BudgetUsageUnknown || raw.CacheRead == nil || *raw.CacheRead != 260 {
		t.Fatalf("unverified Cursor usage %+v", raw)
	}
	synthetic := normalizeBudgetUsage(*raw, budgetSchema{cacheRead: budgetFieldDisjoint, cacheWrite: budgetFieldDisjoint, reasoning: budgetFieldIncluded, cacheWriteIsFresh: true})
	if synthetic.NonCache == nil || *synthetic.NonCache != 37 {
		t.Fatalf("verified synthetic schema should not charge cache reads: %+v", synthetic)
	}
}
