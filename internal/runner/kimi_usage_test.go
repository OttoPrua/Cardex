package runner_test

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
)

func TestKimiParseUsageReadsKnownPayloads(t *testing.T) {
	k := runner.Kimi{}
	cases := []struct {
		name   string
		raw    []byte
		tokens int64
	}{
		{
			name:   "usage_record_jsonl",
			raw:    readFixture(t, "kimi_usage_record.jsonl"),
			tokens: 17,
		},
		{
			name: "stream_json_message_usage",
			raw: []byte(`{"role":"assistant","content":"ok","usage":{"input_tokens":8,"output_tokens":3}}` + "\n" +
				`{"role":"meta","type":"session.resume_hint","session_id":"s"}` + "\n"),
			tokens: 11,
		},
		{
			name:   "wire_status_update",
			raw:    []byte(`{"message":{"type":"StatusUpdate","payload":{"message_id":"m1","token_usage":{"input_other":5,"output":2,"input_cache_read":1,"input_cache_creation":0}}}}` + "\n"),
			tokens: 8,
		},
		{
			name:   "explicit_zero",
			raw:    []byte(`{"type":"usage.record","usage":{"inputOther":0,"output":0,"inputCacheRead":0,"inputCacheCreation":0}}` + "\n"),
			tokens: 0,
		},
		{
			name: "sum_usage_records",
			raw: []byte(`{"type":"usage.record","usage":{"inputOther":3,"output":1,"inputCacheRead":0,"inputCacheCreation":0}}` + "\n" +
				`{"type":"usage.record","usage":{"inputOther":4,"output":2,"inputCacheRead":1,"inputCacheCreation":0}}` + "\n"),
			tokens: 11,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := k.ParseUsage(tc.raw)
			if got.Tokens != tc.tokens || got.Source != "kimi" || got.Confidence != 1 {
				t.Fatalf("usage %+v, want tokens=%d source=kimi", got, tc.tokens)
			}
		})
	}
}

func TestKimiParseUsageUnknownWhenMissingOrMalformed(t *testing.T) {
	k := runner.Kimi{}
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "stream_json_without_usage", raw: readFixture(t, "kimi_stream_no_usage.jsonl")},
		{name: "quota_error", raw: readFixture(t, "kimi_quota.jsonl")},
		{name: "plain_text", raw: []byte("kimi: connection reset by peer\n")},
		{name: "malformed_usage_record", raw: []byte(`{"type":"usage.record","usage":{"inputOther":"nope","output":4}}` + "\n")},
		{name: "negative_tokens", raw: []byte(`{"type":"usage.record","usage":{"inputOther":-1,"output":4}}` + "\n")},
		{name: "null_usage", raw: []byte(`{"type":"usage.record","usage":null}` + "\n")},
		{name: "grok_document_is_not_kimi", raw: readFixture(t, "grok_usage_end.json")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := k.ParseUsage(tc.raw)
			if got != (model.Usage{}) {
				t.Fatalf("unknown usage reported as %+v", got)
			}
			receipt := runner.DescribeUsage(k, tc.raw, got)
			if receipt.Total != nil || receipt.Coverage != runner.UsageCoverageUnknown {
				t.Fatalf("receipt must stay unknown, not known zero: %+v", receipt)
			}
		})
	}

	zero := k.ParseUsage([]byte(`{"type":"usage.record","usage":{"inputOther":0,"output":0,"inputCacheRead":0,"inputCacheCreation":0}}` + "\n"))
	if zero.Source == "" || zero.Confidence <= 0 || zero.Tokens != 0 {
		t.Fatalf("explicit zero must be known: %+v", zero)
	}
	receipt := runner.DescribeUsage(k, []byte(`{"type":"usage.record","usage":{"inputOther":0,"output":0,"inputCacheRead":0,"inputCacheCreation":0}}`+"\n"), zero)
	if receipt.Total == nil || *receipt.Total != 0 {
		t.Fatalf("explicit zero receipt %+v", receipt)
	}
}

func TestKimiUsageReceiptBreakdown(t *testing.T) {
	k := runner.Kimi{}
	raw := readFixture(t, "kimi_usage_record.jsonl")
	parsed := k.ParseUsage(raw)
	u := runner.DescribeUsage(k, raw, parsed)
	if u.Total == nil || *u.Total != 17 || u.Coverage != runner.UsageCoverageComplete {
		t.Fatalf("receipt %+v", u)
	}
	if u.Input == nil || *u.Input != 10 || u.Output == nil || *u.Output != 4 {
		t.Fatalf("breakdown %+v", u)
	}
	if u.CacheRead == nil || *u.CacheRead != 2 || u.CacheWrite == nil || *u.CacheWrite != 1 {
		t.Fatalf("cache %+v", u)
	}
	if u.InputSemantics != runner.InputSemanticsDisjointFromCache {
		t.Fatalf("semantics %q", u.InputSemantics)
	}
}
