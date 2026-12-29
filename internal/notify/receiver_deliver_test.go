package notify

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHermesRewriteFailureBackoffSurvivesRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "receiver")
	msg := rootMessage(t.TempDir(), root)
	start := time.Unix(100, 0)
	now := start
	clock := func() time.Time { return now }
	svc := New(nil, clock)
	ctx := context.Background()
	if err := svc.Deliver(ctx, msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("initial unacked write: %v", err)
	}
	wake := svc.sent[msg.QuestionID].wakes[0]
	saved := root + "-saved"
	if err := os.Rename(root, saved); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now = start.Add(time.Second)
	var pathErr *os.PathError
	if err := svc.Deliver(ctx, msg); !errors.As(err, &pathErr) {
		t.Fatalf("expected first rewrite filesystem failure; got %v", err)
	}
	svc = New(nil, clock)
	now = start.Add(2 * time.Second)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatalf("retried inside backoff after restart: %v", err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(saved, root); err != nil {
		t.Fatal(err)
	}
	// An unacked rewrite respects the destination retry timer.
	now = start.Add(time.Minute + time.Nanosecond)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatalf("opened a round while the destination was still backing off: %v", err)
	}
	now = start.Add(time.Minute + 2*time.Second)
	if err := svc.Deliver(ctx, msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("expected the original wake after recovery: %v", err)
	}
	if got := svc.sent[msg.QuestionID].wakes[0]; got.WakeID != wake.WakeID {
		t.Fatalf("retry advanced the round: %+v", got)
	}
	now = start.Add(15*time.Minute + time.Nanosecond)
	if err := svc.Deliver(ctx, msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("expected a new wake after the round deadline: %v", err)
	}
	got := svc.sent[msg.QuestionID].wakes[0]
	if got.Seq != wake.Seq+1 || got.WakeID == wake.WakeID {
		t.Fatalf("next due round did not create a distinct wake: old=%+v new=%+v", wake, got)
	}
}

func TestLegacyHermesWakeDoesNotHideFailedCodexFirstDelivery(t *testing.T) {
	home := t.TempDir()
	msg := rootMessage(home, filepath.Join(home, "hermes-root"))
	msg.Kind = "custom"
	msg.Fallback = "codex:lagging"
	start := time.Unix(100, 0)
	now := start
	hops, _, _ := Resolve(msg)
	hop := hops[0]
	wakeMsg := msg
	wakeMsg.SubscriptionID = hop.Sub
	id, digest, err := writeHermesInbound(hop.Root, hop.ID, wakeMsg, start, 1)
	if err != nil {
		t.Fatal(err)
	}
	rec := reminderRecord{
		AtUnixNano: start.UnixNano(), GapNS: firstReminderGap.Nanoseconds(),
		WakeSeq: 1, WakeID: id, Digest: digest,
		Hops: []hermesHopRecord{{Key: hop.Key, Root: hop.Root, Sub: hop.Sub,
			WakeID: id, Digest: digest, Seq: 1, OriginID: hop.ID}},
		Completed: map[string]bool{"inbox": true},
	}
	if err := writeReminders(home, reminderFile{Questions: map[string]reminderRecord{msg.QuestionID: rec}}); err != nil {
		t.Fatal(err)
	}
	recovered := 0
	exec := func(context.Context, []string) error {
		if now.Sub(start) < 226*time.Minute {
			return errors.New("queue offline")
		}
		recovered++
		return nil
	}
	clock := func() time.Time { return now }
	svc := New(exec, clock)
	for minute := 1; minute < 24*60; minute++ {
		now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
		if minute == 226 {
			svc = New(exec, clock)
		}
		_ = svc.Deliver(context.Background(), msg)
	}
	wakes := len(hermesInboundFiles(t, hop.Root, hop.Sub))
	t.Logf("Hermes wakes=%d, recovered first deliveries=%d", wakes, recovered)
	if wakes != 5 || recovered != 1 {
		t.Fatalf("Hermes wakes=%d, recovered first deliveries=%d; want 5 and 1", wakes, recovered)
	}
}

func TestHermesFirstDeliveryDebtIsBoundToSession(t *testing.T) {
	for _, tc := range []struct {
		name          string
		session       string
		resolveOrigin bool
	}{
		{"original", "original", false},
		{"replacement", "replacement", false},
		{"same receiver after ambiguous origin", "original", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "receiver")
			if err := os.WriteFile(root, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			const sub = "manager"
			start := time.Unix(100, 0)
			now := start
			msg := Message{Home: t.TempDir(), QuestionID: "q-hermes-debt", Origin: "codex:healthy",
				Receivers: []Receiver{{ID: sub, Adapter: "hermes", Target: "profile/original", Root: root,
					Enabled: true, Scope: Scope{All: true}}}}
			if tc.resolveOrigin {
				msg.Origin, msg.Fallback = "hermes:profile/original", msg.Origin
				msg.Objective = "current"
				msg.Receivers[0].Scope = Scope{Objectives: []string{msg.Objective}}
				if hops, _, _ := Resolve(msg); hops[0].Key != "origin" {
					t.Fatalf("expected origin before adding subscription: %v", hops)
				}
			}
			healthy := 0
			exec := func(context.Context, []string) error { healthy++; return nil }
			clock := func() time.Time { return now }
			svc := New(exec, clock)
			for minute := 0; minute < 300; minute++ {
				now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
				if minute == 226 {
					msg.Receivers[0].Target = "profile/" + tc.session
					if tc.resolveOrigin {
						other := msg.Receivers[0]
						other.ID = "other"
						other.Scope = Scope{Objectives: []string{"different"}}
						msg.Receivers = append(msg.Receivers, other)
						if hops, _, _ := Resolve(msg); hops[0].Key != "receiver:"+sub {
							t.Fatalf("expected same receiver after adding subscription: %v", hops)
						}
					}
					if err := os.Remove(root); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(hermesInboxDir(root, sub), 0o700); err != nil {
						t.Fatal(err)
					}
					svc = New(exec, clock)
				}
				_ = svc.Deliver(context.Background(), msg)
			}
			want := 0
			if tc.session == "original" {
				want = 1
			}
			files := hermesInboundFiles(t, root, sub)
			t.Logf("healthy rounds=%d, Hermes wakes after cap=%d", healthy, len(files))
			if healthy != 5 || len(files) != want {
				t.Fatalf("healthy rounds=%d, Hermes wakes=%d; want 5 and %d", healthy, len(files), want)
			}
			for _, wake := range files {
				if wake.SessionID != "original" {
					t.Fatalf("debt delivered to session %q", wake.SessionID)
				}
			}
		})
	}
}

func TestReceiverRootAckMarksDeliveredWithoutNewGap(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	cur := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	svc := New(func(context.Context, []string) error {
		t.Fatal("hermes ran a command")
		return nil
	}, func() time.Time { return cur })
	msg := rootMessage(home, root)
	if err := svc.Deliver(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("first %v", err)
	}
	if _, err := os.Stat(hermesInboxDir(home, "example-manager")); !os.IsNotExist(err) {
		t.Fatalf("wake written under home: %v", err)
	}
	before, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found || before.completed["origin"] || before.wakeRoot != root || before.wakeKey != "origin" || before.wakeSub != "example-manager" {
		t.Fatalf("reminder %+v found %v err %v", before, found, err)
	}
	wakePath := hermesInboundPath(root, "example-manager", before.wakeID)
	if _, err := os.Stat(wakePath); err != nil {
		t.Fatal(err)
	}
	writeTestAck(t, root, "example-manager", before.wakeID, before.digest, cur)
	if err := svc.Deliver(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	after, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found || !after.completed["origin"] {
		t.Fatalf("delivered %+v found %v err %v", after, found, err)
	}
	if after.wakeSeq != before.wakeSeq || after.gap != before.gap || !after.at.Equal(before.at) {
		t.Fatalf("gap moved before %+v after %+v", before, after)
	}
}

func TestReceiverRootNoAckKeepsReminder(t *testing.T) {
	home := t.TempDir()
	root := t.TempDir()
	cur := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	svc := New(func(context.Context, []string) error {
		t.Fatal("hermes ran a command")
		return nil
	}, func() time.Time { return cur })
	msg := rootMessage(home, root)
	if err := svc.Deliver(context.Background(), msg); err == nil {
		t.Fatal("missing ack succeeded")
	}
	before, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found {
		t.Fatal(err)
	}
	if err := svc.Deliver(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("rewrite %v", err)
	}
	after, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found {
		t.Fatal(err)
	}
	if after.wakeSeq != before.wakeSeq || after.gap != before.gap || !after.at.Equal(before.at) || after.completed["origin"] {
		t.Fatalf("reminder changed before %+v after %+v", before, after)
	}
	entries, err := os.ReadDir(hermesInboxDir(root, "example-manager"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") && !strings.HasSuffix(entry.Name(), ".ack.json") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("wake files %d", n)
	}
}

func TestRemovedHermesSubscriptionDoesNotRewriteLastReminder(t *testing.T) {
	home, root := t.TempDir(), t.TempDir()
	msg := rootMessage(home, root)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	clock := func() time.Time { return now }
	svc := New(nil, clock)
	for i, minutes := range []int{0, 15, 45, 105, 225} {
		now = start.Add(time.Duration(minutes) * (time.Minute + time.Nanosecond))
		if err := svc.Deliver(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
			t.Fatalf("delivery %d did not write an unacked wake: %v", i, err)
		}
	}
	state, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found || state.wakeSeq != 5 {
		t.Fatalf("last unacked wake: seq=%d found=%v err=%v", state.wakeSeq, found, err)
	}
	path := hermesInboundPath(root, "example-manager", state.wakeID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	msg.Receivers = nil
	now = now.Add(24 * time.Hour)
	_ = New(nil, clock).Deliver(context.Background(), msg)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("removed subscription's wake recreated: stat error = %v", err)
	}
	t.Log("removed subscription's wake was not recreated")
}

func TestAmbiguousHermesSkipsWithoutInboxDir(t *testing.T) {
	home := t.TempDir()
	cur := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	var argv []string
	svc := New(func(_ context.Context, got []string) error {
		argv = append(argv, strings.Join(got, " "))
		return nil
	}, func() time.Time { return cur })
	msg := Message{
		QuestionID: "q-skip",
		Objective:  "obj",
		Origin:     "hermes:profile-a/example-manager",
		Fallback:   "codex:thread-0001",
		Text:       "need a decision",
		Home:       home,
		Kind:       "freeze",
		Receivers: []Receiver{
			{ID: "one", Adapter: "hermes", Target: "profile-a", Enabled: true},
			{ID: "two", Adapter: "hermes", Target: "profile-a", Enabled: true},
		},
	}
	err := svc.Deliver(context.Background(), msg)
	if err == nil || SkipReason(err) != SkipProfileAmbiguous {
		t.Fatalf("err %v reason %q", err, SkipReason(err))
	}
	if _, statErr := os.Stat(filepath.Join(home, "control", "manager-wake")); !os.IsNotExist(statErr) {
		t.Fatalf("hermes dir %v", statErr)
	}
	if _, statErr := os.Stat(inboxPath(home, msg.QuestionID)); statErr != nil {
		t.Fatal(statErr)
	}
	if len(argv) != 1 || !strings.Contains(argv[0], "thread-0001") {
		t.Fatalf("fallback argv %v", argv)
	}
}

func TestEventsFilterDoesNotDropOriginCommand(t *testing.T) {
	home := t.TempDir()
	cur := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	var argv [][]string
	svc := New(func(_ context.Context, got []string) error {
		argv = append(argv, append([]string(nil), got...))
		return nil
	}, func() time.Time { return cur })
	msg := Message{
		QuestionID: "q-filter",
		Objective:  "obj",
		Origin:     "codex:thread-0001",
		Text:       "need a decision",
		Home:       home,
		Kind:       "freeze",
		Receivers: []Receiver{{
			ID: "done-only", Adapter: "codex", Target: "thread-9", Enabled: true,
			Scope: Scope{All: true}, Events: []string{"done"},
		}},
	}
	if err := svc.Deliver(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(argv) != 1 || !containsString(argv[0], "thread-0001") || containsString(argv[0], "thread-9") {
		t.Fatalf("argv %v", argv)
	}
}

func TestTwoHermesHopsAckIndependently(t *testing.T) {
	home := t.TempDir()
	earlierRoot := t.TempDir()
	laterRoot := t.TempDir()
	cur := time.Date(2026, 11, 8, 1, 0, 0, 0, time.UTC)
	var execs int
	svc := New(func(context.Context, []string) error {
		execs++
		return nil
	}, func() time.Time { return cur })
	msg := Message{
		QuestionID: "q-two",
		Objective:  "obj",
		Origin:     "codex:thread-0001",
		Text:       "need a decision",
		Home:       home,
		Kind:       "freeze",
		Project:    "p",
		Receivers: []Receiver{
			{ID: "thread-0001", Adapter: "hermes", Target: "profile-a/thread-0001", Root: laterRoot, Enabled: true, Scope: Scope{All: true}},
			{ID: "example-manager", Adapter: "hermes", Target: "profile-a/example-manager", Root: earlierRoot, Enabled: true, Scope: Scope{All: true}},
		},
	}
	if err := svc.Deliver(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("first %v", err)
	}
	if execs != 1 {
		t.Fatalf("origin execs %d", execs)
	}
	before, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found {
		t.Fatal(err)
	}
	earlier, ok := hopByKey(before, "receiver:example-manager")
	later, okLater := hopByKey(before, "receiver:thread-0001")
	if !ok || !okLater {
		t.Fatalf("wakes %+v", before.wakes)
	}
	if earlier.Root != earlierRoot || later.Root != laterRoot || earlier.Sub == later.Sub || earlier.Digest == "" || later.Digest == "" {
		t.Fatalf("earlier %+v later %+v", earlier, later)
	}
	earlierPath := hermesInboundPath(earlier.Root, earlier.Sub, earlier.WakeID)
	laterPath := hermesInboundPath(later.Root, later.Sub, later.WakeID)
	if earlierPath == laterPath {
		t.Fatal("hops share one wake file")
	}
	earlierBytes := mustReadFile(t, earlierPath)
	laterBytes := mustReadFile(t, laterPath)
	if _, err := os.Stat(hermesAckPath(earlier.Root, earlier.Sub, earlier.WakeID)); !os.IsNotExist(err) {
		t.Fatal("earlier ack already present")
	}
	writeTestAck(t, earlier.Root, earlier.Sub, earlier.WakeID, earlier.Digest, cur)
	if err := svc.Deliver(context.Background(), msg); err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
		t.Fatalf("second %v", err)
	}
	if execs != 1 {
		t.Fatalf("origin resent %d", execs)
	}
	after := svc.sent[msg.QuestionID]
	if after.wakeSeq != before.wakeSeq || after.gap != before.gap || !after.at.Equal(before.at) {
		t.Fatalf("gap moved before %+v after %+v", before, after)
	}
	if !after.completed["receiver:example-manager"] || after.completed["receiver:thread-0001"] {
		t.Fatalf("completed %+v", after.completed)
	}
	if got := mustReadFile(t, earlierPath); string(got) != string(earlierBytes) {
		t.Fatal("acked hop was rewritten")
	}
	if got := mustReadFile(t, laterPath); string(got) != string(laterBytes) {
		t.Fatal("unacked hop left its wake")
	}
	if wakes := nonAckJSON(t, later.Root, later.Sub); len(wakes) != 1 || wakes[0] != wakeFileStem(later.WakeID) {
		t.Fatalf("later wakes %v", wakes)
	}
	if _, err := os.Stat(hermesAckPath(later.Root, later.Sub, later.WakeID)); !os.IsNotExist(err) {
		t.Fatal("later hop was acked")
	}
	reloaded, found, err := loadReminder(home, msg.QuestionID)
	if err != nil || !found || !reloaded.completed["receiver:example-manager"] || reloaded.completed["receiver:thread-0001"] {
		t.Fatalf("reloaded %+v found %v err %v", reloaded, found, err)
	}
	if _, ok := hopByKey(reloaded, "receiver:example-manager"); !ok {
		t.Fatal("reloaded dropped the earlier hop")
	}
	if _, ok := hopByKey(reloaded, "receiver:thread-0001"); !ok {
		t.Fatal("reloaded dropped the later hop")
	}
}

func hopByKey(st deliveryState, key string) (hermesHopWake, bool) {
	for _, hop := range st.wakes {
		if hop.Key == key {
			return hop, true
		}
	}
	return hermesHopWake{}, false
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func nonAckJSON(t *testing.T, root, sub string) []string {
	t.Helper()
	entries, err := os.ReadDir(hermesInboxDir(root, sub))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") && !strings.HasSuffix(entry.Name(), ".ack.json") {
			names = append(names, strings.TrimSuffix(entry.Name(), ".json"))
		}
	}
	return names
}

func rootMessage(home, root string) Message {
	return Message{
		QuestionID: "q-root",
		Objective:  "obj",
		Origin:     "hermes:profile-a/example-manager",
		Text:       "need a decision",
		Home:       home,
		Kind:       "freeze",
		Project:    "p",
		Receivers: []Receiver{{
			ID:      "example-manager",
			Adapter: "hermes",
			Target:  "profile-a/example-manager",
			Root:    root,
			Enabled: true,
		}},
	}
}

func writeTestAck(t *testing.T, root, sub, wakeID, digest string, now time.Time) {
	t.Helper()
	body, err := json.Marshal(hermesAckFile{
		Schema:        hermesAckSchemaV1,
		WakeEventIDs:  []string{wakeID},
		InboundDigest: digest,
		ReceivedAt:    now.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hermesAckPath(root, sub, wakeID), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
