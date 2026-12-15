package route

import (
	"context"
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestDegradedChannelKeepsOtherModels(t *testing.T) {
	channels := []model.Channel{{
		ID:          "agy",
		Runner:      model.RunnerAGY,
		Family:      "gemini",
		Models:      []string{"gemini-4-carbon-high", "gemini-4-neon-high"},
		Concurrency: 6,
		Health:      model.HealthDegraded,
		LastError:   "unavailable: model gemini-4-carbon-high: error: invalid model selection",
	}}
	pos := []model.Positioning{
		{ID: "carbon", Model: "gemini-4-carbon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 1},
		{ID: "neon", Model: "gemini-4-neon-high", Family: "gemini", Tiers: []model.Tier{model.TierT2}, Preference: 2},
	}
	rt, reason, err := Select(context.Background(), Request{
		Card:        model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:    channels,
		Positioning: pos,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rt.Channel != "agy" || rt.Model != "gemini-4-neon-high" {
		t.Fatalf("route %s/%s, want agy/gemini-4-neon-high; filtered=%+v", rt.Channel, rt.Model, reason.Filtered)
	}
	found := false
	for _, f := range reason.Filtered {
		if f.Model == "gemini-4-carbon-high" && f.Reason == ReasonHealth {
			found = true
		}
		if f.Model == "gemini-4-neon-high" && f.Reason == ReasonHealth {
			t.Fatalf("healthy model filtered by health: %+v", reason.Filtered)
		}
	}
	if !found {
		t.Fatalf("failed model was not filtered by health: %+v", reason.Filtered)
	}

	channels[0].LastError = ""
	_, reason, err = Select(context.Background(), Request{
		Card:        model.Card{Kind: model.KindDev, Tier: model.TierT2},
		Channels:    channels,
		Positioning: pos,
	})
	if err == nil {
		t.Fatal("manual degraded channel should still exclude every model")
	}
	for _, modelName := range []string{"gemini-4-carbon-high", "gemini-4-neon-high"} {
		ok := false
		for _, f := range reason.Filtered {
			if f.Model == modelName && f.Reason == ReasonHealth {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s not filtered on manual degradation: %+v", modelName, reason.Filtered)
		}
	}
}
