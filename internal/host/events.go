package host

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/store"
	"github.com/OttoPrua/Cardex/internal/textclip"
)

// Progress reports from a running executor are ordinary attempt events.
// The host supplies card, attempt, and candidate. These kinds do not write
// cards, open a successor, or change scheduler status. blocked and
// decision_required also queue one lifecycle notice; progress does not.
const (
	progressEventProgress         = "progress"
	progressEventBlocked          = "blocked"
	progressEventDecisionRequired = "decision_required"
)

func appendEvent(ctx context.Context, db *store.Store, attemptID, kind string, data any) {
	_ = insertEvent(ctx, db, attemptID, kind, data)
}

func insertEvent(ctx context.Context, db *store.Store, attemptID, kind string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return db.AppendEvent(ctx, &model.Event{
		Entity: "attempt:" + attemptID,
		Type:   kind,
		Data:   raw,
	})
}

func excerpt(output []byte, class model.ErrorClass) string {
	lines := strings.Split(string(output), "\n")
	picked := ""
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "not permitted") || strings.Contains(lower, "denied") || strings.Contains(lower, "deny file-write") || strings.Contains(lower, "error:") {
			picked = line
			break
		}
	}
	if picked == "" && class != "" {
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line != "" {
				picked = line
				break
			}
		}
	}
	return textclip.TruncateHead(picked, 400)
}
