package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestOneShotPartialFailureAndHermesAckSurviveRestart(t *testing.T) {
	ctx := t.Context()
	home, root := t.TempDir(), t.TempDir()
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	const sub = "owner-test"
	msg := Message{QuestionID: "stall-batch-test", Objective: "o", Home: home, Once: true, Text: "batch body",
		Origin: "hermes:profile/session", Fallback: "codex:owner",
		Receivers: []Receiver{{ID: sub, Adapter: "hermes", Target: "profile/session", Root: root, Enabled: true}},
	}
	calls := 0
	exec := func(context.Context, []string) error {
		calls++
		if calls == 1 {
			return errors.New("synthetic Codex adapter failure")
		}
		return nil
	}
	newService := func() *Service { return New(exec, func() time.Time { return now }) }
	if err := newService().Deliver(ctx, msg); err == nil || calls != 1 {
		t.Fatalf("expected unacknowledged Hermes and failed Codex: calls=%d err=%v", calls, err)
	}
	body, ids := compactQuestionWake(sub, msg.QuestionID, msg.Objective, 1)
	first, err := os.ReadFile(hermesInboundPath(root, sub, ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if err := newService().Deliver(ctx, msg); !errors.Is(err, ErrDeliveryPending) || calls != 1 {
		t.Fatalf("retry backoff failed: calls=%d err=%v", calls, err)
	}
	writeTestAck(t, root, sub, ids[0], inboundDigest(body), now)
	now = now.Add(time.Minute + time.Second)
	if err := newService().Deliver(ctx, msg); err != nil || calls != 2 {
		t.Fatalf("restart missed ack or failed-hop retry: calls=%d err=%v", calls, err)
	}
	now = now.Add(time.Hour)
	if err := newService().Deliver(ctx, msg); err != nil || calls != 2 {
		t.Fatalf("already successful destinations reminded again: calls=%d err=%v", calls, err)
	}
	got, err := os.ReadFile(hermesInboundPath(root, sub, ids[0]))
	if err != nil || string(got) != string(first) {
		t.Fatalf("the acknowledged wake was rewritten: %s %v", got, err)
	}
	files, err := filepath.Glob(filepath.Join(hermesInboxDir(root, sub), "*.json"))
	if err != nil || len(files) != 2 {
		t.Fatalf("expected just one wake file and its ACK: %v %v", files, err)
	}
}

func TestHermesOriginFingerprintRejectsReusedProfileSubscription(t *testing.T) {
	root := t.TempDir()
	msg := Message{QuestionID: "closed-pin", Home: t.TempDir(), Origin: "hermes:profile/original",
		Receivers: []Receiver{{ID: "same-sub", Adapter: "hermes", Target: "profile/original", Root: root, Enabled: true}}}
	original := DestinationFingerprints(msg)
	msg.Receivers[0].Target = "profile/replacement"
	replacement := DestinationFingerprints(msg)
	// The ordinary resolver can still match this origin by profile and
	// reuse the subscription. The route pin must distinguish the binding.
	hops, _, _ := Resolve(msg)
	if len(hops) != 2 || len(original) != 2 || len(replacement) != 2 || slices.Equal(original, replacement) {
		t.Fatalf("profile fallback must not preserve this identity: original=%v replacement=%v hops=%+v", original, replacement, hops)
	}
	msg.Once, msg.OnceDestinations, msg.OnceAllowed = true, original, replacement
	if err := New(nil, nil).Deliver(t.Context(), msg); !errors.Is(err, ErrPinnedDestinationUnavailable) {
		t.Fatalf("replacement must not get an old wake: %v", err)
	}
	if _, err := os.Stat(hermesInboxDir(root, "same-sub")); !os.IsNotExist(err) {
		t.Fatalf("replacement wake path was touched: %v", err)
	}
}

func TestOneShotRetriesReceiptWriteWithoutResendingTransport(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	brokenPath := reminderPath(home)
	if err := os.MkdirAll(brokenPath, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 21, 0, 0, 0, time.UTC)
	calls := 0
	exec := func(context.Context, []string) error { calls++; return nil }
	service := New(exec, func() time.Time { return now })
	msg := Message{QuestionID: "dirty-receipt", Objective: "o", Origin: "codex:owner", Home: home, Once: true}
	if err := service.Deliver(ctx, msg); err == nil || calls != 1 {
		t.Fatalf("expected failed receipt after one transport: %v calls=%d", err, calls)
	}
	now = now.Add(time.Hour)
	if err := service.Deliver(ctx, msg); err == nil || calls != 1 {
		t.Fatalf("same-process retry must report receipt failure without resending: %v calls=%d", err, calls)
	}
	if err := os.Remove(brokenPath); err != nil {
		t.Fatal(err)
	}
	if err := service.Deliver(ctx, msg); err != nil || calls != 1 {
		t.Fatalf("retry should repair receipt only: %v calls=%d", err, calls)
	}
	if _, found, err := loadReminder(home, msg.QuestionID); err != nil || !found {
		t.Fatalf("successful receipt retry was not durable: found=%v err=%v", found, err)
	}
	if err := New(exec, func() time.Time { return now }).Deliver(ctx, msg); err != nil || calls != 1 {
		t.Fatalf("durable repair must prevent restart replay: %v calls=%d", err, calls)
	}
}

func TestPinnedFallbackSurvivesMatchingReceiverWithoutSendingTwice(t *testing.T) {
	msg := Message{QuestionID: "original-pinned-thread", Home: t.TempDir(), Fallback: "codex:owner", Once: true}
	pins := DestinationFingerprints(msg)
	msg.Receivers = []Receiver{
		{ID: "a-alias", Adapter: "codex", Target: "owner", Enabled: true, Scope: Scope{All: true}},
		{ID: "b-alias", Adapter: "codex", Target: "owner", Enabled: true, Scope: Scope{All: true}},
	}
	hops, _, _ := Resolve(msg)
	if len(hops) != 2 || hops[0].Key != "receiver:a-alias" || slices.Equal(pins, DestinationFingerprints(msg)) {
		t.Fatalf("ordinary resolver precedence changed: %+v", hops)
	}
	matched := MatchingPinnedDestinations(msg, pins)
	slices.Sort(matched)
	if !slices.Equal(pins, matched) {
		t.Fatalf("unchanged original fallback was hidden by aliases: %v != %v", pins, matched)
	}
	calls := 0
	svc := New(func(_ context.Context, argv []string) error {
		calls++
		if !slices.Contains(argv, "owner") {
			t.Fatalf("unexpected target: %v", argv)
		}
		return nil
	}, nil)
	msg.OnceDestinations, msg.OnceAllowed = pins, matched
	for range 2 {
		if err := svc.Deliver(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("physical target delivered %d times", calls)
	}
}
