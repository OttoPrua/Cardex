package loop

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestS1AcceptParseCardListRejectsMixedInvalidBatch(t *testing.T) {
	raw := `[
		{"key":"ok-1","kind":"dev","title":"good card","acceptance":["go test ./..."]},
		{"key":"bad-2","kind":"dev","title":"bad card","acceptance":["go test ./...","验证所有接口正常返回"]}
	]`
	got := ParseCardList(raw, "", nil)
	if !got.Bad {
		t.Fatalf("expected whole batch Bad=true, got %+v", got)
	}
	if len(got.Cards) != 0 {
		t.Fatalf("mixed invalid batch must not emit partial cards, got %d", len(got.Cards))
	}
	found := false
	for _, ev := range got.Events {
		if ev.Type == "invalid_acceptance" && ev.Card == "bad-2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected invalid_acceptance event naming bad-2, got %+v", got.Events)
	}
}

func TestS1AcceptDecideTurnsInvalidAcceptanceToNeedsInputWithoutRework(t *testing.T) {
	card := model.Card{ID: "c-1", Kind: model.KindDev, ReworkCount: 0}
	dec := Decide(card, model.OutcomeTestsFailed, model.InvalidAcceptanceMarker+": acceptance[0]: bad", 3, 2, true, History{})
	if !dec.NeedsInput || dec.Action != ActionQuestion {
		t.Fatalf("expected NeedsInput ActionQuestion, got %+v", dec)
	}
	if dec.ReworkCount != 0 {
		t.Fatalf("invalid acceptance must not consume rework, got ReworkCount=%d", dec.ReworkCount)
	}
}
