package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func readUsageFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func assertIntPtr(t *testing.T, label string, got *int64, want int64) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %d", label, got, want)
	}
}

func assertNilPtr(t *testing.T, label string, got *int64) {
	t.Helper()
	if got != nil {
		t.Fatalf("%s = %d, want nil", label, *got)
	}
}

func TestGrokUsageSamplesAreNotAddedToTerminalUsage(t *testing.T) {
	raw := []byte(`{"type":"progress","usage":{"total_tokens":40}}
{"type":"progress","usage":{"total_tokens":85}}
{"type":"end","usage":{"total_tokens":100,"input_tokens":60,"output_tokens":40}}
{"type":"end","usage":{"total_tokens":100,"input_tokens":60,"output_tokens":40}}`)
	u := (Grok{}).ParseUsage(raw)
	if u.Tokens != 100 || u.Source == "" {
		t.Fatalf("terminal snapshot was not used once: %+v", u)
	}
}

func TestGrokUsageMissingVersusExplicitZero(t *testing.T) {
	missing := (Grok{}).ParseUsage([]byte(`{"type":"end","message":"no metering"}`))
	zero := (Grok{}).ParseUsage([]byte(`{"type":"end","usage":{"total_tokens":0}}`))
	if missing.Tokens != 0 || missing.Source != "" || zero.Tokens != 0 || zero.Source == "" {
		t.Fatalf("missing %+v explicit zero %+v", missing, zero)
	}
}

func TestUsageComponentsCannotOverflowToNegative(t *testing.T) {
	u := (Grok{}).ParseUsage([]byte(`{"type":"end","usage":{"input_tokens":9223372036854775807,"output_tokens":1}}`))
	if u.Tokens != 0 || u.Source != "" {
		t.Fatalf("invalid overflow was reported as real usage: %+v", u)
	}
}

func TestGrokUsageReceiptSeparatesUnknownAndTurns(t *testing.T) {
	g := Grok{}
	raw := []byte(`{"type":"progress","usage":{"total_tokens":35}}
{"type":"end","num_turns":4,"usage":{"total_tokens":55,"input_tokens":0,"output_tokens":5}}
{"type":"end","num_turns":4,"usage":{"total_tokens":55,"input_tokens":0,"output_tokens":5}}`)
	u := DescribeUsage(g, raw, g.ParseUsage(raw))
	if !u.Terminal || u.Disagreement || u.Total == nil || *u.Total != 55 || u.Input == nil || *u.Input != 0 || u.Output == nil || *u.Output != 5 || u.CacheRead != nil || u.ToolCalls != nil || u.ProviderTurns == nil || *u.ProviderTurns != 4 {
		t.Fatalf("unexpected receipt: %+v", u)
	}
	raw = append(raw, []byte("\n{\"type\":\"progress\",\"usage\":{\"total_tokens\":56}}")...)
	u = DescribeUsage(g, raw, g.ParseUsage(raw))
	if !u.Terminal || !u.Disagreement || u.Input != nil || *u.Total != 56 {
		t.Fatalf("mixed samples passed off as a terminal breakdown: %+v", u)
	}
}

func TestCodexUsageReceiptCachedSubsetAndMultiTurn(t *testing.T) {
	c := Codex{}
	t.Run("single_turn_cached_subset_complete", func(t *testing.T) {
		raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":80,"output_tokens":10}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 130 || parsed.Source != "codex" || parsed.Confidence != 1 {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if u.Version != UsageReceiptVersion || u.Source != "codex" || u.InputSemantics != InputSemanticsIncludesCacheRead || u.Coverage != UsageCoverageComplete || !u.Terminal || u.Disagreement {
			t.Fatalf("unexpected codex receipt metadata: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 130)
		assertIntPtr(t, "input", u.Input, 120)
		assertIntPtr(t, "cache_read", u.CacheRead, 80)
		assertIntPtr(t, "output", u.Output, 10)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 1)
		assertNilPtr(t, "cache_write", u.CacheWrite)
		assertNilPtr(t, "reasoning", u.Reasoning)
		assertNilPtr(t, "tool_calls", u.ToolCalls)
	})
	t.Run("multi_turn_cumulative_snapshots_downgrade_not_sum", func(t *testing.T) {
		raw := []byte("{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":100,\"cached_input_tokens\":80,\"output_tokens\":10}}\n" +
			"{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":140,\"cached_input_tokens\":100,\"output_tokens\":15}}\n")
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 265 || parsed.Source != "codex" || parsed.Confidence != 1 {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("multi-turn codex snapshots must downgrade to conflict: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 265)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 2)
		assertNilPtr(t, "input", u.Input)
		assertNilPtr(t, "cache_read", u.CacheRead)
		assertNilPtr(t, "output", u.Output)
	})
	t.Run("fixture_multi_turn_also_downgrades", func(t *testing.T) {
		raw := readUsageFixture(t, "codex_usage_cached_turns.jsonl")
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 185 || parsed.Source != "codex" || parsed.Confidence != 1 {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil || u.CacheRead != nil || u.Output != nil {
			t.Fatalf("multi-turn codex fixture must not sum snapshots: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 185)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 2)
	})
}

func TestCodexUsageReceiptNullVsExplicitZero(t *testing.T) {
	c := Codex{}
	raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":null,"output_tokens":0}}`)
	parsed := c.ParseUsage(raw)
	if parsed.Tokens != 50 || parsed.Source != "codex" {
		t.Fatalf("unexpected parsed usage: %+v", parsed)
	}
	u := DescribeUsage(c, raw, parsed)
	if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageComplete {
		t.Fatalf("unexpected receipt: %+v", u)
	}
	assertIntPtr(t, "total", u.Total, 50)
	assertIntPtr(t, "input", u.Input, 50)
	assertIntPtr(t, "output", u.Output, 0)
	assertNilPtr(t, "cache_read", u.CacheRead)
	assertIntPtr(t, "provider_turns", u.ProviderTurns, 1)
}

func TestCodexUsageReceiptColdReviewRegressions(t *testing.T) {
	c := Codex{}
	t.Run("missing_usage_on_second_turn_downgrades_coverage", func(t *testing.T) {
		raw := []byte("{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":100,\"cached_input_tokens\":80,\"output_tokens\":10}}\n" +
			"{\"type\":\"turn.completed\",\"usage\":null}\n")
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 110 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage == UsageCoverageComplete || u.Input != nil || u.CacheRead != nil || u.Output != nil {
			t.Fatalf("missing usage turn must downgrade coverage and nil breakdown: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 110)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 2)
	})
	t.Run("explicit_total_contradicts_breakdown", func(t *testing.T) {
		raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10,"total_tokens":5}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 5 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.InputSemantics != InputSemanticsUnknown || u.Input != nil || u.Output != nil {
			t.Fatalf("contradictory explicit total must conflict: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 5)
	})
	t.Run("cache_write_input_tokens_and_reasoning_output_tokens", func(t *testing.T) {
		raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":50,"cache_write_input_tokens":7,"output_tokens":20,"reasoning_output_tokens":9}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 120 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageComplete || u.InputSemantics != InputSemanticsIncludesCacheRead {
			t.Fatalf("unexpected codex receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 120)
		assertIntPtr(t, "input", u.Input, 100)
		assertIntPtr(t, "cache_read", u.CacheRead, 50)
		assertIntPtr(t, "cache_write", u.CacheWrite, 7)
		assertIntPtr(t, "output", u.Output, 20)
		assertIntPtr(t, "reasoning", u.Reasoning, 9)
	})
}

func TestCodexUsageReceiptRejectsConflictsNegativesOverflowAndForgedText(t *testing.T) {
	c := Codex{}
	t.Run("cached_exceeds_input", func(t *testing.T) {
		raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":50,"cached_input_tokens":80,"output_tokens":10}}`)
		u := DescribeUsage(c, raw, c.ParseUsage(raw))
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil || u.CacheRead != nil {
			t.Fatalf("cached > input must conflict: %+v", u)
		}
	})
	t.Run("negative_component", func(t *testing.T) {
		raw := []byte(`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":-1,"output_tokens":10}}`)
		u := DescribeUsage(c, raw, c.ParseUsage(raw))
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil || u.CacheRead != nil {
			t.Fatalf("negative component must conflict: %+v", u)
		}
	})
	t.Run("overflow_across_turns", func(t *testing.T) {
		raw := []byte("{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":9223372036854775800,\"output_tokens\":1}}\n" +
			"{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1}}\n")
		u := DescribeUsage(c, raw, model.Usage{Tokens: 100, Source: "codex", Confidence: 1})
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil {
			t.Fatalf("overflow must conflict: %+v", u)
		}
	})
	t.Run("forged_prose_ignored", func(t *testing.T) {
		raw := []byte("assistant: {\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":999,\"cached_input_tokens\":500,\"output_tokens\":10}}\n")
		u := DescribeUsage(c, raw, c.ParseUsage(raw))
		if u.Total != nil || u.Terminal || u.Input != nil || u.Coverage != UsageCoverageUnknown {
			t.Fatalf("forged prose must stay unknown: %+v", u)
		}
	})
	t.Run("untyped_line_not_trusted_for_breakdown", func(t *testing.T) {
		raw := []byte(`{"usage":{"input_tokens":10,"output_tokens":5}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 15 {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if u.Terminal || u.Input != nil || u.Coverage != UsageCoverageTotal {
			t.Fatalf("untyped line must not produce trusted breakdown: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 15)
	})
}

func TestClaudeUsageReceiptResultAndConflicts(t *testing.T) {
	cl := Claude{}
	t.Run("completed_result", func(t *testing.T) {
		raw := readUsageFixture(t, "claude_usage_result.json")
		parsed := cl.ParseUsage(raw)
		if parsed.Tokens != 575 || parsed.Source != "claude_result" || parsed.Confidence != 1 {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cl, raw, parsed)
		if u.Version != UsageReceiptVersion || u.Source != "claude_result" || u.InputSemantics != InputSemanticsDisjointFromCache || u.Coverage != UsageCoverageComplete || !u.Terminal || u.Disagreement {
			t.Fatalf("unexpected claude receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 575)
		assertIntPtr(t, "input", u.Input, 100)
		assertIntPtr(t, "cache_read", u.CacheRead, 400)
		assertIntPtr(t, "cache_write", u.CacheWrite, 50)
		assertIntPtr(t, "output", u.Output, 25)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 3)
		assertNilPtr(t, "reasoning", u.Reasoning)
		assertNilPtr(t, "tool_calls", u.ToolCalls)
	})
	t.Run("duplicate_cumulative_result_conflicts", func(t *testing.T) {
		raw := readUsageFixture(t, "claude_usage_duplicate_result.jsonl")
		parsed := cl.ParseUsage(raw)
		if parsed.Tokens != 340 || parsed.Source != "claude_result" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cl, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil || u.CacheRead != nil {
			t.Fatalf("duplicate cumulative claude result must conflict: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 340)
	})
	t.Run("assistant_snapshot_ignored_in_favor_of_result", func(t *testing.T) {
		raw := []byte("{\"type\":\"assistant\",\"message\":{\"usage\":{\"input_tokens\":50,\"output_tokens\":10}}}\n" +
			"{\"type\":\"result\",\"subtype\":\"success\",\"num_turns\":1,\"usage\":{\"input_tokens\":60,\"cache_read_input_tokens\":0,\"output_tokens\":12}}\n")
		u := DescribeUsage(cl, raw, cl.ParseUsage(raw))
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageComplete {
			t.Fatalf("unexpected receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 72)
		assertIntPtr(t, "input", u.Input, 60)
		assertIntPtr(t, "cache_read", u.CacheRead, 0)
		assertIntPtr(t, "output", u.Output, 12)
		assertNilPtr(t, "cache_write", u.CacheWrite)
	})
	t.Run("explicit_total_keeps_input_semantics_unknown", func(t *testing.T) {
		raw := []byte(`{"type":"result","subtype":"success","usage":{"total_tokens":100,"input_tokens":80,"cache_read_input_tokens":40,"output_tokens":20}}`)
		u := DescribeUsage(cl, raw, cl.ParseUsage(raw))
		if !u.Terminal || u.Disagreement || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("explicit total_tokens must not assume disjoint cache semantics: %+v", u)
		}
	})
	t.Run("nested_result_inside_multiline_assistant_is_not_terminal", func(t *testing.T) {
		raw := []byte("CLI diagnostic\n{\n \"type\":\"assistant\",\n \"message\":{\"content\":[{\"type\":\"tool_use\",\"name\":\"example\",\"input\":\n {\"type\":\"result\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}\n }]}\n}\n")
		parsed := cl.ParseUsage(raw)
		if parsed.Tokens != 15 {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cl, raw, parsed)
		if u.Terminal || u.Input != nil || u.Output != nil || u.Coverage != UsageCoverageTotal || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("nested non-top-level result must not be certified as terminal breakdown: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 15)
	})
}

func TestCursorUsageReceiptDistinguishesSnapshotTerminalAndConflict(t *testing.T) {
	cu := Cursor{}
	t.Run("terminal_result_fixture", func(t *testing.T) {
		raw := readUsageFixture(t, "cursor_usage_result.json")
		parsed := cu.ParseUsage(raw)
		if parsed.Tokens != 19 || parsed.Source != "cursor_result" || parsed.Confidence != 1 {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cu, raw, parsed)
		if u.Version != UsageReceiptVersion || u.Source != "cursor_result" || u.InputSemantics != InputSemanticsDisjointFromCache || u.Coverage != UsageCoverageComplete || !u.Terminal || u.Disagreement {
			t.Fatalf("unexpected cursor receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 19)
		assertIntPtr(t, "input", u.Input, 10)
		assertIntPtr(t, "output", u.Output, 4)
		assertIntPtr(t, "cache_read", u.CacheRead, 3)
		assertIntPtr(t, "cache_write", u.CacheWrite, 2)
		assertNilPtr(t, "reasoning", u.Reasoning)
		assertNilPtr(t, "tool_calls", u.ToolCalls)
	})
	t.Run("snapshot_only_is_not_terminal", func(t *testing.T) {
		raw := []byte("{\"type\":\"progress\",\"usage\":{\"inputTokens\":5,\"outputTokens\":2}}\n")
		parsed := cu.ParseUsage(raw)
		if parsed.Tokens != 7 || parsed.Source != "cursor_result" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cu, raw, parsed)
		if u.Terminal || u.Disagreement || u.Coverage != UsageCoverageTotal || u.Input != nil || u.Output != nil {
			t.Fatalf("snapshot-only cursor output must not be marked terminal breakdown: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 7)
	})
	t.Run("progress_then_terminal_result", func(t *testing.T) {
		raw := []byte("{\"type\":\"progress\",\"usage\":{\"inputTokens\":5,\"outputTokens\":2}}\n" +
			"{\"type\":\"result\",\"subtype\":\"success\",\"usage\":{\"inputTokens\":10,\"outputTokens\":4,\"cacheReadTokens\":0,\"cacheWriteTokens\":2}}\n")
		u := DescribeUsage(cu, raw, cu.ParseUsage(raw))
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageComplete {
			t.Fatalf("unexpected cursor receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 16)
		assertIntPtr(t, "cache_read", u.CacheRead, 0)
	})
	t.Run("conflicting_terminal_results", func(t *testing.T) {
		raw := readUsageFixture(t, "cursor_usage_snapshot_and_conflict.jsonl")
		u := DescribeUsage(cu, raw, cu.ParseUsage(raw))
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil || u.CacheRead != nil {
			t.Fatalf("conflicting cursor results must mark disagreement: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 21)
	})
	t.Run("explicit_total_contradicts_disjoint_cache_semantics", func(t *testing.T) {
		raw := []byte(`{"type":"result","usage":{"inputTokens":100,"cacheReadTokens":80,"outputTokens":10,"totalTokens":110}}`)
		parsed := cu.ParseUsage(raw)
		if parsed.Tokens != 190 || parsed.Source != "cursor_result" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cu, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.InputSemantics != InputSemanticsUnknown || u.Input != nil || u.CacheRead != nil {
			t.Fatalf("contradictory cursor totalTokens must conflict and stay unknown semantics: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 190)
	})
	t.Run("goal_mode_stays_unknown", func(t *testing.T) {
		raw := readUsageFixture(t, "cursor_usage_result.json")
		g := Cursor{GoalMode: true}
		u := DescribeUsage(g, raw, g.ParseUsage(raw))
		if u.Terminal || u.Input != nil || u.Coverage != UsageCoverageTotal {
			t.Fatalf("goal mode must stay unknown breakdown: %+v", u)
		}
	})
}

func TestGrokConflictAndUnsupportedRunnersStayUnknown(t *testing.T) {
	t.Run("grok_conflicting_end_events", func(t *testing.T) {
		g := Grok{}
		raw := []byte("{\"type\":\"end\",\"usage\":{\"total_tokens\":50,\"input_tokens\":30,\"output_tokens\":20}}\n" +
			"{\"type\":\"end\",\"usage\":{\"total_tokens\":60,\"input_tokens\":40,\"output_tokens\":20}}\n")
		u := DescribeUsage(g, raw, g.ParseUsage(raw))
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil {
			t.Fatalf("conflicting grok end events must mark disagreement: %+v", u)
		}
	})
	t.Run("grok_goal_mode_stays_unknown", func(t *testing.T) {
		g := Grok{GoalMode: true}
		raw := readUsageFixture(t, "grok_usage_end.json")
		u := DescribeUsage(g, raw, g.ParseUsage(raw))
		if u.Terminal || u.Input != nil || u.Coverage != UsageCoverageTotal {
			t.Fatalf("grok goal mode must stay unknown breakdown: %+v", u)
		}
	})
	t.Run("kimi_stays_unknown", func(t *testing.T) {
		k := Kimi{}
		raw := readUsageFixture(t, "grok_usage_end.json")
		u := DescribeUsage(k, raw, k.ParseUsage(raw))
		if u.Total != nil || u.Terminal || u.Input != nil || u.Coverage != UsageCoverageUnknown {
			t.Fatalf("kimi must stay unknown: %+v", u)
		}
	})
	t.Run("opencode_and_agy_not_expanded", func(t *testing.T) {
		oc := OpenCode{}
		ocRaw := []byte(`{"type":"step_finish","part":{"tokens":{"input":7,"output":5}}}`)
		u := DescribeUsage(oc, ocRaw, oc.ParseUsage(ocRaw))
		if u.Terminal || u.Input != nil || u.Coverage != UsageCoverageTotal || u.Total == nil || *u.Total != 12 {
			t.Fatalf("opencode should remain total_only: %+v", u)
		}
		agy := AGY{}
		agyRaw := readUsageFixture(t, "agy_usage.json")
		u2 := DescribeUsage(agy, agyRaw, agy.ParseUsage(agyRaw))
		if u2.Terminal || u2.Input != nil || u2.Coverage != UsageCoverageTotal || u2.Total == nil {
			t.Fatalf("agy should remain total_only: %+v", u2)
		}
	})
}

func TestScanUsageObjectsIgnoresTopLevelArrays(t *testing.T) {
	t.Run("object_vs_array_callbacks", func(t *testing.T) {
		objCalls := 0
		scanUsageObjects([]byte(`{"sample":1}`), func(_ map[string]json.RawMessage, _ []byte) { objCalls++ })
		if objCalls != 1 {
			t.Fatalf("top-level object callbacks = %d, want 1", objCalls)
		}
		arrCalls := 0
		scanUsageObjects([]byte("[\n{\"sample\":1}\n]"), func(_ map[string]json.RawMessage, _ []byte) { arrCalls++ })
		if arrCalls != 0 {
			t.Fatalf("top-level array callbacks = %d, want 0", arrCalls)
		}
	})
	t.Run("diagnostic_then_multiline_array_not_terminal_for_claude", func(t *testing.T) {
		cl := Claude{}
		raw := []byte("CLI diagnostic\n[\n{\"type\":\"result\",\"usage\":{\"input_tokens\":12,\"output_tokens\":3}}\n]\n")
		parsed := cl.ParseUsage(raw)
		if parsed.Tokens != 15 {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cl, raw, parsed)
		if u.Terminal || u.Input != nil || u.Output != nil || u.Coverage != UsageCoverageTotal {
			t.Fatalf("array element must not be certified as terminal receipt: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 15)
	})
}

func TestUsageReceiptPartialExplicitTotalAndTotalOnlyCoverage(t *testing.T) {
	t.Run("codex_partial_explicit_total_keeps_input_not_conflict", func(t *testing.T) {
		c := Codex{}
		raw := []byte(`{"type":"turn.completed","usage":{"total_tokens":110,"input_tokens":100}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 110 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageTotal || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("partial explicit total should not conflict or claim complete: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 110)
		assertIntPtr(t, "input", u.Input, 100)
		assertNilPtr(t, "output", u.Output)
	})
	t.Run("cursor_partial_explicit_total_keeps_input_not_conflict", func(t *testing.T) {
		cu := Cursor{}
		raw := []byte(`{"type":"result","usage":{"totalTokens":110,"inputTokens":100}}`)
		parsed := cu.ParseUsage(raw)
		if parsed.Tokens != 100 || parsed.Source != "cursor_result" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(cu, raw, parsed)
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageTotal || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("partial cursor explicit total should not conflict or claim complete: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 100)
		assertIntPtr(t, "input", u.Input, 100)
		assertNilPtr(t, "output", u.Output)
	})
	t.Run("codex_terminal_total_only_not_complete", func(t *testing.T) {
		c := Codex{}
		raw := []byte(`{"type":"turn.completed","usage":{"total_tokens":110}}`)
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 110 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage compat changed: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageTotal || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("total-only terminal event must be total_only, not complete: %+v", u)
		}
		assertIntPtr(t, "total", u.Total, 110)
		assertNilPtr(t, "input", u.Input)
		assertNilPtr(t, "output", u.Output)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 1)
	})
}

func TestCodexUsageReceiptCumulativeThreadScope(t *testing.T) {
	c := Codex{}
	const (
		threadA = `{"type":"thread.started","thread_id":"fixture-A"}`
		threadB = `{"type":"thread.started","thread_id":"fixture-B"}`
		start   = `{"type":"turn.started"}`
		first   = `{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":80,"output_tokens":10}}`
		last    = `{"type":"turn.completed","usage":{"input_tokens":140,"cached_input_tokens":100,"output_tokens":15}}`
	)

	t.Run("ordered_one_new_thread_takes_last_cumulative_snapshot", func(t *testing.T) {
		raw := []byte(strings.Join([]string{threadA, start, first, start, last}, "\n"))
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 265 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || u.Disagreement || u.Coverage != UsageCoverageComplete ||
			u.InputSemantics != InputSemanticsIncludesCacheRead || u.Scope != UsageScopeCumulativeThreadLast {
			t.Fatalf("proven single new thread must take last cumulative snapshot: %+v", u)
		}
		assertIntPtr(t, "legacy_total", u.Total, 265)
		assertIntPtr(t, "input", u.Input, 140)
		assertIntPtr(t, "cache_read", u.CacheRead, 100)
		assertIntPtr(t, "output", u.Output, 15)
		assertIntPtr(t, "provider_turns", u.ProviderTurns, 2)
		if *u.Input-*u.CacheRead != 40 {
			t.Fatalf("uncached input = %d, want 40", *u.Input-*u.CacheRead)
		}
	})

	t.Run("two_threads_downgrade_to_conflict", func(t *testing.T) {
		raw := []byte(strings.Join([]string{threadA, start, first, threadB, start, last}, "\n"))
		parsed := c.ParseUsage(raw)
		if parsed.Tokens != 265 || parsed.Source != "codex" {
			t.Fatalf("ParseUsage must stay compatible: %+v", parsed)
		}
		u := DescribeUsage(c, raw, parsed)
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.InputSemantics != InputSemanticsUnknown {
			t.Fatalf("two threads must downgrade to conflict: %+v", u)
		}
		assertIntPtr(t, "legacy_total", u.Total, 265)
		assertNilPtr(t, "input", u.Input)
		assertNilPtr(t, "cache_read", u.CacheRead)
		assertNilPtr(t, "output", u.Output)
	})

	t.Run("non_monotonic_reset_downgrades_to_conflict", func(t *testing.T) {
		raw := []byte(strings.Join([]string{threadA, start, last, start, first}, "\n"))
		u := DescribeUsage(c, raw, c.ParseUsage(raw))
		if !u.Terminal || !u.Disagreement || u.Coverage != UsageCoverageConflict || u.Input != nil {
			t.Fatalf("regressed cumulative snapshot must downgrade: %+v", u)
		}
	})
}
