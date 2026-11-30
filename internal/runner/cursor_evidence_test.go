package runner

import "testing"

func TestCursorSingleShotEvidence(t *testing.T) {
	const result = `{"type":"result","subtype":"success","is_error":false,"usage":{"inputTokens":10,"outputTokens":4,"cacheReadTokens":3,"cacheWriteTokens":2}}`
	const nonterminal = `{"type":"partial","usage":{"inputTokens":19}}`
	const failure = `{"type":"error","error":"unrecognized code"}`
	for _, tc := range []struct {
		name, output     string
		terminal, failed bool
	}{
		{"terminal", result, true, false},
		{"later nonterminal prevents false breakdown", result + "\n" + nonterminal, false, false},
		{"fault cannot be hidden by clean output", failure + "\n" + result, true, true},
		{"ordinary response body does not signal fault", `{"type":"assistant","message":{"is_error":true}}` + "\n" + result, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.output)
			parsed := Cursor{}.ParseUsage(raw)
			u, failed := CursorSingleShotEvidence(raw, parsed)
			if u.Total == nil || *u.Total != 19 || parsed.Tokens != 19 || u.Terminal != tc.terminal || failed != tc.failed {
				t.Fatalf("legacy=%+v observation=%+v failed=%t", parsed, u, failed)
			}
			if tc.terminal {
				if u.CacheRead == nil || *u.CacheRead != 3 || u.CacheWrite == nil || *u.CacheWrite != 2 || u.Reasoning != nil {
					t.Fatalf("observation=%+v; wanted known cache read/write and unknown reasoning", u)
				}
			} else if u.CacheRead != nil {
				t.Fatalf("unexpected cache accounting from nonterminal evidence: %+v", u)
			}
		})
	}
}
