package harvest

import (
	"testing"

	"github.com/OttoPrua/Cardex/internal/model"
)

func TestPR3HarvestLaunchFailed(t *testing.T) {
	if got := decide(facts{
		ProducesCode: true,
		HasChanges:   false,
		Acceptance:   acceptFailed,
		Class:        model.ErrorLaunchFailed,
		Exit:         127,
	}); got != model.OutcomeLaunchFailed {
		t.Fatalf("got %q want %q", got, model.OutcomeLaunchFailed)
	}
	if got, ok := runnerOutcome(model.ErrorLaunchFailed); !ok || got != model.OutcomeLaunchFailed {
		t.Fatalf("runnerOutcome=(%q,%v)", got, ok)
	}
}
