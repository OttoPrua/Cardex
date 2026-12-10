package store

import "testing"

func TestLifecycleNextCommandQuotesOnlyUnsafeIDs(t *testing.T) {
	for _, tc := range []struct{ card, question, want string }{
		{"card-1.rv_2", "", "cardex --json card show --brief -- card-1.rv_2"},
		{"card", "-question", "cardex --json question show -- -question"},
		{"card with spaces", "", "cardex --json card show --brief -- 'card with spaces'"},
		{"card", "q'2", "cardex --json question show -- 'q'\"'\"'2'"},
	} {
		if got := lifecycleNextCommand(tc.card, tc.question); got != tc.want {
			t.Errorf("command = %q, want %q", got, tc.want)
		}
	}
}
