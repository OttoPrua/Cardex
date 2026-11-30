package host

import (
	"testing"
	"time"
)

func TestSingleShotCancelVersusDelayedCutoffObservation(t *testing.T) {
	gate := time.Now()
	cutoff := gate.Add(time.Second)
	cancel := gate.Add(950 * time.Millisecond)
	lateReceipt := gate.Add(2 * time.Second)
	earlyReceipt := gate.Add(900 * time.Millisecond)
	lateCancel := gate.Add(time.Second + time.Millisecond)
	if !singleShotCancelPrecedes(&cancel, cutoff, time.Time{}) ||
		!singleShotCancelPrecedes(&cancel, cutoff, lateReceipt) ||
		singleShotCancelPrecedes(&cancel, cutoff, earlyReceipt) ||
		singleShotCancelPrecedes(&lateCancel, cutoff, lateReceipt) ||
		singleShotCancelPrecedes(nil, cutoff, lateReceipt) {
		t.Fatal("first observed cancellation was lost or incorrectly applied to earlier terminal evidence")
	}
}

func TestSingleShotQueuedAuthenticReceiptPrecedesStopFallback(t *testing.T) {
	now := time.Now()
	cancel, cutoff := now.Add(time.Second), now.Add(2*time.Second)
	code := 0
	receipts := make(chan singleShotAnswer, 1)
	receipts <- singleShotAnswer{at: now, report: singleShotReport{Started: true, GroupGone: true, Exit: &code}}
	answer, ok := queuedSingleShotAnswer(receipts)
	if !ok || answer.report.Exit == nil || *answer.report.Exit != 0 ||
		singleShotCancelPrecedes(&cancel, cutoff, answer.at) || !answer.at.Before(cutoff) {
		t.Fatalf("earlier queued authentic result was discarded: %+v %t", answer, ok)
	}
	if _, ok := queuedSingleShotAnswer(receipts); ok {
		t.Fatal("receipt was consumed more than once")
	}
}

func TestSingleShotWorkerDecisionPrecedesLaterHostCancellation(t *testing.T) {
	r := singleShotReport{Stop: singleShotDeadline, StopTick: 200}
	if singleShotCancelOverridesWorker(201, r) || singleShotCancelOverridesWorker(200, r) ||
		!singleShotCancelOverridesWorker(199, r) || singleShotCancelOverridesWorker(0, r) {
		t.Fatal("cancellation was ordered by receipt delivery instead of the supervisor stop")
	}
	if !singleShotCancelOverridesWorker(199, singleShotReport{}) {
		t.Fatal("earlier cancellation was lost on a natural terminal")
	}
}
