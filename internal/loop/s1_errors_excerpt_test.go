package loop

import (
	"strings"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1ErrorsNoOutputDetailPreserves402OverLongInit(t *testing.T) {
	longInit := `{"type":"init","tools":["` + strings.Repeat("tool_name_padding_", 200) + `"]}`
	liveNested := `{"type":"error","message":"Internal error: {\n  \"message\": \"API error (status 402 Payment Required): Grok Build usage balance exhausted\",\n  \"http_status\": 402\n}","cwd":"/tmp/work"}`
	cur := model.Attempt{
		ID:           "a-402",
		Index:        1,
		Outcome:      model.OutcomeNoOutput,
		ErrorClass:   model.ErrorSubscriptionExhausted,
		ErrorExcerpt: longInit + "\n" + liveNested,
		Route:        model.Route{Channel: "grok", Model: "grok-4.7-high"},
	}
	got := noOutputDetail(nil, cur)
	if !strings.Contains(got, "402") || !strings.Contains(got, "Grok Build usage balance exhausted") {
		t.Fatalf("noOutputDetail lost 402 cause:\n%s", got)
	}
	if strings.Contains(got, "tool_name_padding_") {
		t.Fatalf("noOutputDetail still contains init blob:\n%s", got)
	}
}
