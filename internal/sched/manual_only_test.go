package sched

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/route"
)

func TestClassifyModelSkipsManualOnly(t *testing.T) {
	ch := model.Channel{ID: "cls", Health: model.HealthOK, Models: []string{"scarce-high", "workhorse"}}
	got, err := classifyModel(ch, nil)
	if err != nil || got != "scarce-high" {
		t.Fatalf("baseline classify model %q %v", got, err)
	}
	got, err = classifyModel(ch, &route.SubscriptionPolicy{ManualOnlyModels: []string{"scarce-*"}})
	if err != nil || got != "workhorse" {
		t.Fatalf("filtered classify model %q %v", got, err)
	}
	_, err = classifyModel(model.Channel{ID: "cls", Health: model.HealthOK, Models: []string{"scarce-high"}},
		&route.SubscriptionPolicy{ManualOnlyModels: []string{"scarce-high"}})
	if err == nil {
		t.Fatal("expected explicit error when every model is manual-only")
	}
}

func TestPinnedAutomaticModelBaseline(t *testing.T) {
	channels := []model.Channel{{ID: "ch", Models: []string{"first", "second"}}}
	if got := pinnedAutomaticModel(channels, "ch", "", nil); got != "first" {
		t.Fatalf("baseline pinned model %q", got)
	}
	if got := pinnedAutomaticModel(channels, "ch", "", &route.SubscriptionPolicy{ManualOnlyModels: []string{"first"}}); got != "second" {
		t.Fatalf("manual-only fallback %q", got)
	}
}
