package sched

import (
	"errors"
	"fmt"
	"testing"

	"github.com/OttoPrua/Cardex/internal/notify"
)

func TestDeliveryErrorPartsTypedSeparation(t *testing.T) {
	tests := []struct {
		name       string
		cause      error
		wantSkip   bool
		wantFailed bool
	}{
		{name: "skip", cause: &notify.SkipError{Reason: notify.SkipNoSubscription}, wantSkip: true},
		{name: "wrapped skip", cause: fmt.Errorf("hermes: %w", &notify.SkipError{}), wantSkip: true},
		{name: "unknown adapter", cause: &notify.UnknownAdapterError{Key: "origin", Kind: "cutover"}},
		{name: "wrapped unknown adapter", cause: fmt.Errorf("resolve: %w", &notify.UnknownAdapterError{Key: "origin", Kind: "cutover"})},
		{name: "real error", cause: errors.New("transport failed"), wantFailed: true},
		{name: "skip and unknown", cause: errors.Join(&notify.SkipError{}, &notify.UnknownAdapterError{}), wantSkip: true},
		{name: "unknown and real error", cause: errors.Join(&notify.UnknownAdapterError{}, errors.New("transport failed")), wantFailed: true},
		{name: "legacy subscription error", cause: errors.New("invalid_subscription_id"), wantSkip: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			skip, failed := deliveryErrorParts(test.cause)
			if skip != test.wantSkip || failed != test.wantFailed {
				t.Fatalf("skip=%v failed=%v, want skip=%v failed=%v", skip, failed, test.wantSkip, test.wantFailed)
			}
		})
	}
}

func TestDeliveryErrorPartsUnknownAdapterIsNotFailure(t *testing.T) {
	cause := errors.Join(&notify.UnknownAdapterError{Key: "origin", Kind: "cutover"})
	if skip, failed := deliveryErrorParts(cause); skip || failed {
		t.Fatalf("skip %v failed %v", skip, failed)
	}
	cause = errors.Join(&notify.UnknownAdapterError{Key: "origin", Kind: "cutover"}, errors.New("exec: lark failed"))
	if _, failed := deliveryErrorParts(cause); !failed {
		t.Fatal("real hop failure was hidden")
	}
}
