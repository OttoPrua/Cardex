package loop

import (
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestQuotaBlockRequiresResetAssociatedTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		excerpt string
		want    time.Time
	}{
		{"2026-12-15T09:59:00Z usage limit reached", now.Add(time.Hour)},
		{"2026-12-15T09:59:00Z usage limit reached; reset at: 2026-12-15T12:00:00Z", now.Add(2 * time.Hour)},
	} {
		if got := resetTime(tt.excerpt, model.Channel{}, now); !got.Equal(tt.want) {
			t.Errorf("resetTime(%q) = %v, want %v", tt.excerpt, got, tt.want)
		}
	}
}
