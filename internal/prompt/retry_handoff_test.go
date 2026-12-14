package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRetryHandoffAppend(t *testing.T) {
	const plain = "task body\n"
	if got := AppendRetryHandoff(plain, nil); got != plain {
		t.Fatalf("nil handoff changed the prompt: %q", got)
	}
	for _, raw := range []string{"", " ", "null", "[]", "{", `{"broken"`} {
		if got := AppendRetryHandoff(plain, json.RawMessage(raw)); got != plain {
			t.Fatalf("raw %q changed the prompt: %q", raw, got)
		}
	}
	if got := AppendRetryHandoff(plain, json.RawMessage(`{"version":1,"note":"<!-- secret -->"}`)); got != plain {
		t.Fatalf("unsafe handoff was appended: %q", got)
	}
	raw := json.RawMessage(`{"version":1,"source_attempt":"a-src","target_card":"c-dev"}`)
	got := AppendRetryHandoff(plain, raw)
	if strings.Count(got, "<!-- cardex-retry-handoff -->") != 1 || strings.Count(got, "<!-- /cardex-retry-handoff -->") != 1 {
		t.Fatalf("handoff count\n%s", got)
	}
	if !strings.HasPrefix(got, plain) || !strings.Contains(got, string(raw)) {
		t.Fatalf("handoff placement\n%s", got)
	}
	again := AppendRetryHandoff(plain, raw)
	if again != got {
		t.Fatal("append was not stable")
	}
}
