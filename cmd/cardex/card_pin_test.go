package main

import (
	"encoding/json"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestCardAddAcceptsChannelAndModelPins(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	mustHome(t, home, "project", "add", "--id", "p1", "--repo", repo, "--test-cmd", "true")
	mustHome(t, home, "objective", "add", "--id", "o1", "--project", "p1", "--title", "pin cards", "--mode", "manual")

	cases := []struct {
		id      string
		kind    string
		channel string
		model   string
	}{
		{id: "c-dev", kind: "dev", channel: "pin-ch", model: "pin-model"},
		{id: "c-review", kind: "review", channel: "pin-ch"},
		{id: "c-research", kind: "research", model: "pin-model"},
	}
	for _, tc := range cases {
		args := []string{"--json", "card", "add", "--id", tc.id, "--objective", "o1", "--kind", tc.kind, "--title", tc.id}
		if tc.channel != "" {
			args = append(args, "--channel", tc.channel)
		}
		if tc.model != "" {
			args = append(args, "--model", tc.model)
		}
		raw := mustHome(t, home, args...)
		var card model.Card
		if err := json.Unmarshal([]byte(raw), &card); err != nil {
			t.Fatal(err)
		}
		if card.Channel != tc.channel || card.Model != tc.model || card.Kind != model.CardKind(tc.kind) {
			t.Fatalf("%s stored %+v", tc.id, card)
		}
		if card.StrictComparison() {
			t.Fatalf("%s became a strict comparison", tc.id)
		}
	}
}
