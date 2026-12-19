package runner_test

import (
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
)

func TestS1ErrorsGrokNested402AndNegatives(t *testing.T) {
	const liveNested = `{"type":"error","message":"Internal error: {\n  \"message\": \"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\n  \"http_status\": 402\n}","cwd":"/tmp/work"}`
	g := runner.Grok{}

	if got := g.Classify(1, []byte(liveNested)); got != model.ErrorSubscriptionExhausted {
		t.Fatalf("nested 402 classified as %q, want %q", got, model.ErrorSubscriptionExhausted)
	}
	if got := g.Classify(0, []byte(liveNested)); got == model.ErrorSubscriptionExhausted {
		t.Fatalf("exit 0 must not classify as subscription_exhausted")
	}
	if got := (runner.Grok{Prompt: liveNested}).Classify(1, []byte(liveNested)); got == model.ErrorSubscriptionExhausted {
		t.Fatalf("prompt echo must not classify as subscription_exhausted")
	}

	negatives := []struct {
		name string
		out  string
	}{
		{"update_payment_402", `{"type":"error","message":"Internal error: {\n  \"message\": \"API error (status 402 Payment Required): update payment details\",\n  \"http_status\": 402\n}"}`},
		{"non_402_status", `{"type":"error","message":"Internal error: {\n  \"message\": \"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\n  \"http_status\": 500\n}"}`},
		{"assistant_record", `{"type":"assistant","text":"Internal error: {\"message\":\"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\"http_status\":402}"}`},
		{"truncated_json", `{"type":"error","message":"Internal error: {\"message\":\"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\"http_status\":402`},
	}
	for _, tc := range negatives {
		if got := g.Classify(1, []byte(tc.out)); got == model.ErrorSubscriptionExhausted {
			t.Errorf("%s: false positive subscription_exhausted", tc.name)
		}
	}

	// Other runners must not treat Grok 402 as subscription_exhausted.
	otherRunners := []struct {
		name string
		r    runner.Runner
	}{
		{"cursor", runner.Cursor{}},
		{"agy", runner.AGY{}},
		{"claude", runner.Claude{}},
		{"codex", runner.Codex{}},
		{"kimi", runner.Kimi{}},
	}
	for _, tc := range otherRunners {
		if got := tc.r.Classify(1, []byte(liveNested)); got == model.ErrorSubscriptionExhausted {
			t.Errorf("runner %s false positive subscription_exhausted on Grok 402", tc.name)
		}
		if got := tc.r.Classify(1, []byte("API error (status 402 Payment Required): Grok Build usage balance exhausted")); got == model.ErrorSubscriptionExhausted {
			t.Errorf("runner %s false positive subscription_exhausted on plain Grok 402", tc.name)
		}
	}
}

func TestS1ErrorsQuotaAndAuthClassifiers(t *testing.T) {
	if got := runner.ClassifyOutput("quota reached for this account"); got != model.ErrorQuotaHit {
		t.Fatalf("quota reached => %q, want quota_hit", got)
	}
	if got := (runner.AGY{}).Classify(1, []byte(`{"type":"error","message":"quota reached"}`)); got != model.ErrorQuotaHit {
		t.Fatalf("AGY quota reached => %q, want quota_hit", got)
	}
	for _, msg := range []string{
		"Error: not signed in",
		"authorization grant is invalid",
		"no credential configured for provider",
	} {
		if got := runner.ClassifyOutput(msg); got != model.ErrorAuthFailed {
			t.Errorf("ClassifyOutput(%q) = %q, want auth_failed", msg, got)
		}
		if runner.ConfirmedSubscriptionExhaustion(model.ErrorAuthFailed, msg, []byte(msg)) {
			t.Errorf("auth failure %q must not confirm subscription exhaustion", msg)
		}
	}
	if runner.ConfirmedSubscriptionExhaustion(model.ErrorTransport, "HTTP 429 Too Many Requests", []byte("HTTP 429 Too Many Requests")) {
		t.Fatalf("bare 429 must not confirm subscription exhaustion")
	}
}

func TestS1ErrorsCursorUsageWithoutSwitchToAuto(t *testing.T) {
	lines := []string{
		"ActionRequiredError: Increase limits for faster responses You're out of usage.",
		"ActionRequiredError: You're out of usage.",
		"ActionRequiredError: Increase limits for faster responses You're out of usage. Switch to Auto to continue.",
	}
	for _, line := range lines {
		if got := runner.CursorUsageExhaustion([]byte(line), ""); got == "" {
			t.Errorf("CursorUsageExhaustion missed %q", line)
		}
		if got := (runner.Cursor{}).Classify(1, []byte(line)); got != model.ErrorQuotaHit {
			t.Errorf("Cursor.Classify(%q) = %q, want quota_hit", line, got)
		}
	}
}

func TestS1ErrorsLastErrorDiagnosticOverLongInit(t *testing.T) {
	longInit := `{"type":"init","tools":["` + strings.Repeat("tool_name_padding_", 200) + `"]}`
	liveNested := `{"type":"error","message":"Internal error: {\n  \"message\": \"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\n  \"http_status\": 402\n}","cwd":"/tmp/work"}`
	out := []byte(longInit + "\n" + liveNested + "\n")
	diag := runner.LastErrorDiagnostic(out)
	if !strings.Contains(diag, "402") || !strings.Contains(diag, "Grok Build usage balance exhausted") {
		t.Fatalf("LastErrorDiagnostic = %q, want 402 balance exhausted message", diag)
	}
}
