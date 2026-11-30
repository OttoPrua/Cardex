package runner

import (
	"strings"
	"testing"
)

func TestBudgetFakeStrictReceiptFrame(t *testing.T) {
	for _, input := range []string{
		`{"sequence":1,"tokens":2}`,
		"{\"sequence\":1,\"tokens\":2}\r\n",
		"{\"sequence\":1,\"tokens\":2,\"tokens\":2}\n",
		"{\"sequence\":0,\"tokens\":2}\n",
	} {
		if err := BudgetFakeReadReceipt(BudgetFakeScanner(strings.NewReader(input)), 1, 2); err == nil {
			t.Fatalf("malformed frame accepted: %q", input)
		}
	}
	if err := BudgetFakeReadReceipt(BudgetFakeScanner(strings.NewReader("{\"sequence\":1,\"tokens\":2}\n")), 1, 2); err != nil {
		t.Fatalf("valid receipt rejected: %v", err)
	}
}
