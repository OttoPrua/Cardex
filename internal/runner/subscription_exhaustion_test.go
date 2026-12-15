package runner

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestConfirmedSubscriptionExhaustionIsNotBare429(t *testing.T) {
	for _, tt := range []struct {
		text string
		want bool
	}{
		{"HTTP 429: Too Many Requests", false},
		{"HTTP 429: usage limit reached", true},
		{"HTTP 429: rate limit exceeded", false},
	} {
		if got := ConfirmedSubscriptionExhaustion(model.ErrorQuotaHit, tt.text, nil); got != tt.want {
			t.Errorf("%q: got %v want %v", tt.text, got, tt.want)
		}
	}
}
