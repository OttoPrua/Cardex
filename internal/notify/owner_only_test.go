package notify

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestOwnerOnlyTextDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		ownerOnly    bool
	}{
		{name: "default"},
		{name: "owner-only", ownerOnly: true, prefix: "owner-only\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "receiver.txt")
			msg := Message{Home: root, QuestionID: "q", Objective: "obj", Origin: "codex:thread", Fallback: "lark:chat",
				Text: "question body\noptions", OwnerOnly: tc.ownerOnly,
				Receivers: []Receiver{{ID: "receiver", Adapter: "file", Target: target, Enabled: true, Scope: Scope{All: true}}}}
			var got [][]string
			svc := New(func(_ context.Context, argv []string) error { got = append(got, argv); return nil }, nil)
			if err := svc.Deliver(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			want := [][]string{
				{"codex", "queue", "--thread", "thread", "--message", tc.prefix + msg.Text},
				{"lark-cli", "im", "+messages-send", "--chat-id", "chat", "--text", tc.prefix + msg.Text},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("commands %q, want %q", got, want)
			}
			for _, path := range []string{inboxPath(root, msg.QuestionID), target} {
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if want := tc.prefix + "question_id: q\nobjective: obj\norigin: codex:thread\n\nquestion body\noptions\n"; string(body) != want {
					t.Fatalf("%s contains %q, want %q", path, body, want)
				}
			}
		})
	}
}

func TestOwnerOnlyHermesDeliveryPreservesPendingWake(t *testing.T) {
	const sub = "manager"
	ctx := context.Background()
	now := time.Unix(100, 0)
	clock := func() time.Time { return now }
	msg := Message{Home: t.TempDir(), QuestionID: "q", Objective: "obj", Origin: "hermes:profile/session", SubscriptionID: sub}
	legacyBody, legacyIDs := compactQuestionWake(sub, msg.QuestionID, msg.Objective, 1)
	svc := New(nil, clock)
	if err := svc.Deliver(ctx, msg); err == nil || err.Error() != "hermes_ack_missing" {
		t.Fatalf("legacy wake: %v", err)
	}
	receiver := &consumingReceiver{profile: "profile", session: "session", consumed: map[string]bool{}, ackNew: true}
	svc = New(nil, clock)
	svc.receiveHermes = receiver.receive
	msg.OwnerOnly = true
	now = now.Add(time.Second)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if got := hermesInboundFiles(t, msg.Home, sub)[legacyIDs[0]]; got.Message != legacyBody || !receiver.consumed[legacyIDs[0]] {
		t.Fatalf("in-flight unmarked wake was not preserved: %+v", got)
	}
	now = now.Add(15 * time.Minute)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	body, ids := compactQuestionWake(sub, msg.QuestionID, msg.Objective, 2)
	header, rows, _ := strings.Cut(body, "\n")
	got := hermesInboundFiles(t, msg.Home, sub)[ids[0]]
	if got.Message != header+" owner-only=true\n"+rows || !receiver.consumed[ids[0]] {
		t.Fatalf("marked wake was not consumed: %+v", got)
	}
}
