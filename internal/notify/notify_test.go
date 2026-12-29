package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestOriginFlagBeatsEnvAndSlashID(t *testing.T) {
	env := func(string) string { return "hermes:profile/session" }
	kind, id, ok := OriginFromArgs([]string{"cardex", "--origin", "codex:thread-1"}, env)
	if !ok || kind != "codex" || id != "thread-1" {
		t.Fatalf("flag origin %s %s %v", kind, id, ok)
	}
	kind, id, ok = OriginFromArgs([]string{"cardex", "--origin=hermes:alt/sess"}, env)
	if !ok || kind != "hermes" || id != "alt/sess" {
		t.Fatalf("equals origin %s %s %v", kind, id, ok)
	}
	kind, id, ok = OriginFromArgs([]string{"cardex", "question", "list"}, env)
	if !ok || kind != "hermes" || id != "profile/session" || !strings.Contains(id, "/") {
		t.Fatalf("env origin %s %s %v", kind, id, ok)
	}
	kind, id, ok = ParseOrigin("codex:org/thread:more")
	if !ok || kind != "codex" || id != "org/thread:more" {
		t.Fatalf("split %s %s %v", kind, id, ok)
	}
}

func TestDeliverOrderInboxWhenOriginFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	var calls [][]string
	exec := func(ctx context.Context, argv []string) error {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		calls = append(calls, append([]string{}, argv...))
		if len(argv) > 0 && argv[0] == "codex" {
			return errors.New("origin down")
		}
		return nil
	}
	svc := New(exec, func() time.Time { return time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC) })
	msg := Message{
		QuestionID: "q-order",
		Objective:  "obj",
		Origin:     "codex:thread-a",
		Fallback:   "lark:chat-b",
		Text:       "need a decision",
	}
	err := svc.Deliver(context.Background(), msg)
	if err == nil {
		t.Fatal("origin error was ignored")
	}
	if len(calls) != 2 {
		t.Fatalf("calls %#v", calls)
	}
	wantCodex := []string{"codex", "queue", "--thread", "thread-a", "--message", "need a decision"}
	if !reflect.DeepEqual(calls[0], wantCodex) {
		t.Fatalf("codex argv %#v", calls[0])
	}
	for _, arg := range calls[0] {
		if strings.Contains(arg, "idempotency") || arg == "--id" || arg == "--dedupe-key" {
			t.Fatalf("unexpected flag %q", arg)
		}
	}
	wantLark := []string{"lark-cli", "im", "+messages-send", "--chat-id", "chat-b", "--text", "need a decision"}
	if !reflect.DeepEqual(calls[1], wantLark) {
		t.Fatalf("lark argv %#v", calls[1])
	}
	inbox := inboxPath(home, "q-order")
	raw, err := os.ReadFile(inbox)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "need a decision") {
		t.Fatalf("inbox %s", raw)
	}
}

func TestQuestionReminderBudget24Hours(t *testing.T) {
	const sub = "manager"
	start := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	cur := start
	msg := Message{
		QuestionID: "q-remind-budget", Objective: "obj", Text: strings.Repeat("full actionable question\n", 100), Home: t.TempDir(),
		Origin: "codex:thread-a", Fallback: "hermes:profile/session", SubscriptionID: sub,
		Receivers: []Receiver{{ID: "chat", Adapter: "lark", Target: "chat-b", Enabled: true, Scope: Scope{All: true}}},
	}
	var delivered []time.Duration
	counts := map[string]int{}
	exec := func(_ context.Context, argv []string) error {
		counts[argv[0]]++
		n := counts[argv[0]]
		want := msg.Text
		if n > 1 {
			want = "[reminder #" + strconv.Itoa(n) + "] question q-remind-budget still awaiting answer (objective=obj); run: cardex --json question show -- q-remind-budget"
		}
		if got := argv[len(argv)-1]; got != want {
			t.Fatalf("%s round %d: unexpected message %q", argv[0], n, got)
		}
		if argv[0] == "codex" {
			delivered = append(delivered, cur.Sub(start))
		}
		return nil
	}
	writes := 0
	write := inboxWrite
	t.Cleanup(func() { inboxWrite = write })
	inboxWrite = func(name string, data []byte, perm os.FileMode) error {
		writes++
		return write(name, data, perm)
	}
	recv := &consumingReceiver{profile: "profile", session: "session", consumed: map[string]bool{}, ackNew: true}
	newService := func() *Service {
		svc := New(exec, func() time.Time { return cur })
		svc.receiveHermes = recv.receive
		return svc
	}
	svc := newService()
	const tick = time.Minute + time.Nanosecond
	for i := 0; i < 24*60; i++ {
		cur = start.Add(time.Duration(i) * tick)
		if i == 225 {
			recv.ackNew = false
		}
		if i == 226 {
			svc = newService() // Reload the last unacked wake and exhausted budget.
		}
		if err := svc.Deliver(t.Context(), msg); i == 225 || i == 226 {
			if err == nil || !strings.Contains(err.Error(), "hermes_ack_missing") {
				t.Fatalf("tick %d: expected pending ack, got %v", i, err)
			}
			if i == 226 {
				recv.ackNew = true
			}
		} else if err != nil {
			t.Fatalf("tick %d: %v", i, err)
		}
	}
	want := []time.Duration{0, 15 * tick, 45 * tick, 105 * tick, 225 * tick}
	if !reflect.DeepEqual(delivered, want) || counts["lark-cli"] != 5 || len(recv.consumed) != 5 || writes != 1 {
		t.Fatalf("deliveries=%v counts=%v wakes=%d inbox writes=%d", delivered, counts, len(recv.consumed), writes)
	}
	ledger, err := readReminders(msg.Home)
	if err != nil {
		t.Fatal(err)
	}
	rec := ledger.Questions[msg.QuestionID]
	for _, addr := range []string{"codex:thread-a", "lark:chat-b", inboxAddress} {
		key := transportKey(Hop{Address: addr})
		n, last := 5, start.Add(225*tick)
		if addr == inboxAddress {
			n, last = 1, start
		}
		if rec.SendCounts[key] != n || rec.LastSentAt[key] != last.UnixMilli() {
			t.Fatalf("%s: count=%d last=%d", addr, rec.SendCounts[key], rec.LastSentAt[key])
		}
	}
}

func TestCodexQueueOutageDoesNotExhaustReminders(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	var failures []int
	successes := 0
	exec := func(context.Context, []string) error {
		if now.Sub(start) < 17*time.Minute {
			failures = append(failures, int(now.Sub(start)/time.Minute))
			return errors.New("queue unavailable")
		}
		successes++
		return nil
	}
	clock := func() time.Time { return now }
	svc := New(exec, clock)
	msg := Message{Home: home, QuestionID: "q-outage", Origin: "codex:thread", Text: "still open"}
	for i := 0; i <= 17+24*60; i++ {
		now = start.Add(time.Duration(i) * (time.Minute + time.Nanosecond))
		if i == 17 || i == 50 {
			svc = New(exec, clock)
		}
		if err := svc.Deliver(context.Background(), msg); i >= 17 && err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("Codex queue outage: failures=%v successful deliveries=%d", failures, successes)
	if !reflect.DeepEqual(failures, []int{0, 1, 3, 7, 15}) {
		t.Fatalf("retry minutes: %v", failures)
	}
	if successes != 5 {
		t.Fatalf("successful deliveries after recovery = %d, want initial + four reminders", successes)
	}
}

func TestLegacyReminderBudgetFollowsQuestion(t *testing.T) {
	for _, tc := range []struct {
		name      string
		gap       time.Duration
		codexGap  time.Duration
		completed string
		origin    string
		want      int
	}{
		{name: "confirmed and unconfirmed destinations", gap: 16 * time.Minute, completed: "origin", origin: "codex:old"},
		{name: "last attempt failed", gap: 16 * time.Minute, origin: "codex:old"},
		{name: "receiver replaced", gap: 16 * time.Minute, completed: "receiver:old", origin: "codex:new"},
		{name: "one remaining round", gap: 8 * time.Minute, origin: "codex:new", want: 1},
		{name: "previously split budgets", gap: 4 * time.Minute, codexGap: 2 * time.Minute, origin: "codex:new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			rec := reminderRecord{
				AtUnixNano: start.UnixNano(), GapNS: tc.gap.Nanoseconds(),
				Completed: map[string]bool{"inbox": true},
			}
			if tc.completed != "" {
				rec.Completed[tc.completed] = true
			}
			if tc.codexGap != 0 {
				rec.CodexBudget = &legacyCodexProgress{At: start, Gap: tc.codexGap}
			}
			msg := Message{Home: home, QuestionID: "q-upgrade", Origin: tc.origin}
			if tc.name == "confirmed and unconfirmed destinations" {
				msg.Fallback = "codex:unconfirmed"
			}
			if err := writeReminders(home, reminderFile{Questions: map[string]reminderRecord{msg.QuestionID: rec}}); err != nil {
				t.Fatal(err)
			}
			now := start
			calls := 0
			svc := New(func(context.Context, []string) error { calls++; return nil }, func() time.Time { return now })
			for minute := 1; minute < 24*60; minute++ {
				now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
				if err := svc.Deliver(context.Background(), msg); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("post-upgrade outbound deliveries: %d", calls)
			if calls != tc.want {
				t.Fatalf("post-upgrade outbound deliveries = %d, want %d", calls, tc.want)
			}
		})
	}
}

func TestFirstDeliveryDebtSurvivesReminderCapAndRestart(t *testing.T) {
	for _, previouslyDelivered := range []bool{false, true} {
		t.Run("previously delivered="+strconv.FormatBool(previouslyDelivered), func(t *testing.T) {
			start := time.Unix(100, 0)
			now := start
			msg := Message{Home: t.TempDir(), QuestionID: "q-debt", Origin: "codex:lagging", Fallback: "lark:healthy"}
			healthy, recovered := 0, 0
			clock := func() time.Time { return now }
			exec := func(_ context.Context, argv []string) error {
				if argv[0] == "lark-cli" {
					healthy++
					return nil
				}
				if previouslyDelivered && now.Equal(start) {
					return nil
				}
				if now.Sub(start) < 226*time.Minute {
					return errors.New("queue offline")
				}
				recovered++
				return nil
			}
			svc := New(exec, clock)
			for minute := 0; minute < 24*60; minute++ {
				now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
				if minute == 226 {
					svc = New(exec, clock)
				}
				_ = svc.Deliver(context.Background(), msg)
			}
			want := 1
			if previouslyDelivered {
				want = 0
			}
			t.Logf("healthy rounds=%d, restored outstanding first deliveries=%d", healthy, recovered)
			if healthy != 5 || recovered != want {
				t.Fatalf("healthy rounds=%d, recovered deliveries=%d; want 5 and %d", healthy, recovered, want)
			}
		})
	}
}

func TestLegacyExplicitFirstDeliveryDebtResumesWithoutNewRounds(t *testing.T) {
	start := time.Unix(100, 0)
	now := start
	msg := Message{Home: t.TempDir(), QuestionID: "q-old-debt", Origin: "codex:lagging"}
	hops, _, _ := Resolve(msg)
	rec := reminderRecord{
		AtUnixNano: start.UnixNano(), GapNS: int64(16 * time.Minute),
		CodexBudget: &legacyCodexProgress{},
		Codex: map[string]legacyCodexProgress{
			transportKey(hops[0]): {AttemptedAt: start, RetryGap: 16 * time.Minute},
		},
	}
	if err := writeReminders(msg.Home, reminderFile{Questions: map[string]reminderRecord{msg.QuestionID: rec}}); err != nil {
		t.Fatal(err)
	}
	var minutes []int
	svc := New(func(context.Context, []string) error {
		minutes = append(minutes, int(now.Sub(start)/time.Minute))
		return nil
	}, func() time.Time { return now })
	for minute := 1; minute < 24*60; minute++ {
		now = start.Add(time.Duration(minute) * time.Minute)
		if err := svc.Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("resumed legacy debt at minutes %v", minutes)
	if !reflect.DeepEqual(minutes, []int{17}) {
		t.Fatalf("resumed at %v, want one delivery after the saved backoff", minutes)
	}
}

func TestLegacyFirstRoundCanProveNoExternalDelivery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		completed map[string]bool
		want      int
	}{
		{"all failed", nil, 1},
		{"inbox only", map[string]bool{"inbox": true}, 1},
		{"external success", map[string]bool{"inbox": true, "origin": true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Unix(100, 0)
			now := start
			msg := Message{Home: t.TempDir(), QuestionID: "q-old-first", Origin: "codex:lagging", Fallback: "lark:healthy"}
			rec := reminderRecord{
				AtUnixNano: start.UnixNano(), GapNS: firstReminderGap.Nanoseconds(),
				Completed: tc.completed,
			}
			if err := writeReminders(msg.Home, reminderFile{Questions: map[string]reminderRecord{msg.QuestionID: rec}}); err != nil {
				t.Fatal(err)
			}
			healthy, recovered := 0, 0
			exec := func(_ context.Context, argv []string) error {
				if argv[0] == "lark-cli" {
					healthy++
					return nil
				}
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
			t.Logf("remaining healthy rounds=%d, first deliveries after recovery=%d", healthy, recovered)
			if healthy != 4 || recovered != tc.want {
				t.Fatalf("remaining rounds=%d, recovered deliveries=%d; want 4 and %d", healthy, recovered, tc.want)
			}
		})
	}
}

func TestLegacySuccessEvidenceIsDestinationSpecific(t *testing.T) {
	msg := Message{Home: t.TempDir(), Origin: "codex:old", Fallback: "codex:other",
		Receivers: []Receiver{{ID: "manager", Adapter: "hermes", Target: "profile/session",
			Enabled: true, Scope: Scope{All: true}}}}
	hops, _, _ := Resolve(msg)
	keys := map[string]string{}
	for _, hop := range hops {
		keys[hop.Key] = transportKey(hop)
	}
	for _, tc := range []struct {
		name string
		rec  reminderRecord
		want map[string]bool
	}{
		{"unaddressed Codex success leaves only non-Hermes routes ambiguous",
			reminderRecord{GapNS: int64(time.Minute), Completed: map[string]bool{"origin": true, "inbox": true}},
			map[string]bool{keys["receiver:manager"]: false, keys["inbox"]: true}},
		{"addressed Codex success and failed first retry in a multi-round ledger",
			reminderRecord{GapNS: int64(16 * time.Minute), Codex: map[string]legacyCodexProgress{
				keys["origin"]:   {Delivered: true, RetryGap: time.Minute},
				keys["fallback"]: {RetryGap: time.Minute},
			}},
			map[string]bool{keys["origin"]: true}},
		{"last snapshot cannot rule out earlier success",
			reminderRecord{GapNS: int64(2 * time.Minute), Completed: map[string]bool{"inbox": true}},
			nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := stateFromRecord(tc.rec)
			st.inheritFirstRoundDestinations(msg, hops)
			st = stateFromRecord(recordFromState(st))
			if !reflect.DeepEqual(st.delivered, tc.want) {
				t.Fatalf("destination receipts = %v, want %v", st.delivered, tc.want)
			}
			if tc.rec.Codex != nil && (st.retries[keys["origin"]].First || !st.retries[keys["fallback"]].First) {
				t.Fatalf("expected only the failed Codex destination to retain debt: %v", st.retries)
			}
		})
	}
}

func TestOpeningRoundAdmitsAnAlreadyBackingOffFirstDelivery(t *testing.T) {
	start := time.Unix(100, 0)
	now := start
	msg := Message{Home: t.TempDir(), QuestionID: "q-admitted-debt", Origin: "codex:lagging"}
	healthy, recovered := 0, 0
	svc := New(func(_ context.Context, argv []string) error {
		if argv[0] == "lark-cli" {
			healthy++
			return nil
		}
		if now.Sub(start) < 260*time.Minute {
			return errors.New("queue offline")
		}
		recovered++
		return nil
	}, func() time.Time { return now })
	for minute := 0; minute < 24*60; minute++ {
		now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
		if minute == 32 {
			msg.Fallback = "lark:healthy"
		}
		_ = svc.Deliver(context.Background(), msg)
	}
	if healthy != 5 || recovered != 1 {
		t.Fatalf("healthy rounds=%d, recovered deliveries=%d; want 5 and 1", healthy, recovered)
	}
}

func TestRotationKeepsQuestionReminderBudgetAcrossAdapters(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	calls := map[string]int{}
	exec := func(_ context.Context, argv []string) error {
		if argv[0] == "lark-cli" {
			calls[argv[4]]++
		} else {
			calls[argv[3]]++
		}
		return nil
	}
	clock := func() time.Time { return now }
	msg := Message{Home: t.TempDir(), QuestionID: "q-rotation", Objective: "obj",
		Receivers: []Receiver{{ID: "old", Adapter: "lark", Target: "old-chat",
			Scope: Scope{Objectives: []string{"obj"}}, Enabled: true}}}
	svc := New(exec, clock)
	for minute := 0; minute < 24*60; minute++ {
		now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
		switch minute {
		case 46:
			msg.Receivers[0].ID, msg.Receivers[0].Adapter, msg.Receivers[0].Target = "new", "codex", "new-thread"
			svc = New(exec, clock)
		case 226:
			msg.Receivers[0].ID, msg.Receivers[0].Target = "third", "third-thread"
			svc = New(exec, clock)
		}
		if err := svc.Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("cross-adapter rotation: %v", calls)
	if calls["old-chat"] != 3 || calls["new-thread"] != 2 || calls["third-thread"] != 0 {
		t.Fatalf("rotated deliveries = %v, want the remaining two reminders only", calls)
	}
}

func TestExternalTransportRetriesPreserveReminderBudgetAcrossRestart(t *testing.T) {
	for _, adapter := range []string{"hermes", "lark"} {
		t.Run(adapter, func(t *testing.T) {
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			now := start
			root := filepath.Join(t.TempDir(), "receiver")
			if err := os.WriteFile(root, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			msg := rootMessage(t.TempDir(), root)
			msg.Kind = "custom"
			if adapter == "lark" {
				msg.Origin, msg.Receivers = "lark:chat", nil
			}
			minute, sent := 0, 0
			first := -1
			clock := func() time.Time { return now }
			exec := func(context.Context, []string) error {
				if minute < 17 {
					return errors.New("lark unavailable")
				}
				sent++
				return nil
			}
			svc := New(exec, clock)
			for minute = 0; minute < 24*60; minute++ {
				now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
				if minute == 17 {
					if state, found, err := loadReminder(msg.Home, msg.QuestionID); err != nil || !found || state.gap != 0 {
						t.Fatalf("failures spent a round: state=%+v found=%v err=%v", state, found, err)
					}
					if err := os.Remove(root); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(root, 0o700); err != nil {
						t.Fatal(err)
					}
					svc = New(exec, clock)
				}
				_ = svc.Deliver(context.Background(), msg)
				if first == -1 && (sent != 0 || svc.sent[msg.QuestionID].wakeSeq != 0) {
					first = minute
				}
			}
			if adapter == "hermes" {
				sent = len(hermesInboundFiles(t, root, svc.sent[msg.QuestionID].wakeSub))
			}
			t.Logf("%s recovery: first delivery at minute %d, %d distinct deliveries", adapter, first, sent)
			if first != 31 || sent != 5 {
				t.Fatalf("first delivery at %d, total %d; want minute 31 then at most four reminders", first, sent)
			}
		})
	}
}

func TestCodexOutageRetryBackoffCapsAtSixHours(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	minute := 0
	var attempts []int
	unavailable := errors.New("queue unavailable")
	exec := func(context.Context, []string) error {
		attempts = append(attempts, minute)
		return unavailable
	}
	clock := func() time.Time { return now }
	svc := New(exec, clock)
	msg := Message{Home: t.TempDir(), QuestionID: "q-backoff", Origin: "codex:manager"}
	for minute = 0; minute < 24*60; minute++ {
		now = start.Add(time.Duration(minute) * (time.Minute + time.Nanosecond))
		if minute == 17 || minute == 600 {
			svc = New(exec, clock)
		}
		if err := svc.Deliver(context.Background(), msg); err != nil && !errors.Is(err, unavailable) {
			t.Fatal(err)
		}
	}
	want := []int{0, 1, 3, 7, 15, 31, 63, 127, 255, 511, 871, 1231}
	t.Logf("24h persistent Codex outage: %d attempts", len(attempts))
	if len(attempts) != len(want) {
		t.Fatalf("want %d attempts with capped backoff", len(want))
	}
	if !reflect.DeepEqual(attempts, want) {
		t.Fatalf("attempt minutes = %v, want %v", attempts, want)
	}
}

func TestReminderGapCeiling(t *testing.T) {
	if got := ReminderGap(4 * time.Hour); got != 6*time.Hour {
		t.Errorf("ReminderGap(4h) = %s, want 6h", got)
	}
	if got := ReminderGap(6 * time.Hour); got != 6*time.Hour {
		t.Errorf("ReminderGap(6h) = %s, want 6h", got)
	}
}

func TestDeliverDedupeAndIncreasingBackoff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	cur := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	var calls int
	exec := func(context.Context, []string) error {
		calls++
		return nil
	}
	svc := New(exec, func() time.Time { return cur })
	msg := Message{QuestionID: "q-remind", Origin: "codex:thread-a", Text: "still open"}
	ctx := context.Background()
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("duplicate delivery calls=%d", calls)
	}

	g1 := escalationGap(0)
	if g1 <= 0 {
		t.Fatal(g1)
	}
	cur = cur.Add(g1)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("gap not yet past, calls=%d", calls)
	}
	cur = cur.Add(time.Nanosecond)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("first reminder calls=%d", calls)
	}

	g2 := escalationGap(g1)
	if g2 <= g1 {
		t.Fatalf("backoff did not increase: %s then %s", g1, g2)
	}
	reminderAt := cur
	cur = reminderAt.Add(g1)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("second gap must be longer than %s, calls=%d", g1, calls)
	}
	cur = reminderAt.Add(g2 + time.Nanosecond)
	if err := svc.Deliver(ctx, msg); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("second reminder calls=%d", calls)
	}
}

func TestPartialFailureKeepsDedupeAndBackoff(t *testing.T) {
	cases := []struct {
		name         string
		failOrigin   bool
		failFallback bool
		failInbox    bool
	}{
		{name: "origin fails fallback and file succeed", failOrigin: true},
		{name: "origin succeeds fallback fails", failFallback: true},
		{name: "external succeeds inbox fails", failInbox: true},
		{name: "full success dedupes until gap"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CARDEX_HOME", home)
			var trace []string
			origWrite := inboxWrite
			t.Cleanup(func() { inboxWrite = origWrite })
			inboxWrite = func(name string, data []byte, perm os.FileMode) error {
				trace = append(trace, "inbox")
				if tc.failInbox {
					return errors.New("inbox down")
				}
				return origWrite(name, data, perm)
			}
			exec := func(_ context.Context, argv []string) error {
				if len(argv) == 0 {
					t.Fatal("empty argv")
				}
				if argv[0] == "lark-cli" && (tc.failFallback || len(trace) == 1) {
					want := []string{"lark-cli", "im", "+messages-send", "--chat-id", "chat-b", "--text", "still open"}
					if !reflect.DeepEqual(argv, want) {
						t.Fatalf("lark argv %#v", argv)
					}
				}
				trace = append(trace, argv[0])
				if tc.failOrigin && argv[0] == "codex" {
					return errors.New("origin down")
				}
				if tc.failFallback && argv[0] == "lark-cli" {
					return errors.New("fallback down")
				}
				return nil
			}
			cur := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
			start := cur
			svc := New(exec, func() time.Time { return cur })
			msg := Message{
				QuestionID: "q-partial",
				Objective:  "obj",
				Origin:     "codex:thread-a",
				Fallback:   "lark:chat-b",
				Text:       "still open",
				Home:       home,
			}
			err := svc.Deliver(context.Background(), msg)
			partial := tc.failOrigin || tc.failFallback || tc.failInbox
			if partial && err == nil {
				t.Fatal("partial failure was ignored")
			}
			if !partial && err != nil {
				t.Fatal(err)
			}
			wantFirst := []string{"codex", "lark-cli", "inbox"}
			if !reflect.DeepEqual(trace, wantFirst) {
				t.Fatalf("order %v", trace)
			}
			st := svc.sent[msg.QuestionID]
			if st.completed["origin"] != !tc.failOrigin || st.completed["fallback"] != !tc.failFallback || st.completed["inbox"] != !tc.failInbox {
				t.Fatalf("completed %+v", st.completed)
			}
			if st.gap != escalationGap(0) {
				t.Fatalf("gap %s", st.gap)
			}
			first := append([]string{}, trace...)
			g1 := st.gap
			cur = start.Add(time.Minute)
			if err := svc.Deliver(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(trace, first) {
				t.Fatalf("pre-gap retried successes or failures: %v", trace)
			}
			if !reflect.DeepEqual(svc.sent[msg.QuestionID].completed, st.completed) {
				t.Fatalf("pre-gap dropped completed %+v", svc.sent[msg.QuestionID].completed)
			}

			cur = start.Add(g1 + time.Nanosecond)
			remindErr := svc.Deliver(context.Background(), msg)
			if partial && remindErr == nil {
				t.Fatal("reminder lost the failing destination")
			}
			if !partial && remindErr != nil {
				t.Fatal(remindErr)
			}
			if len(trace) <= len(first) {
				t.Fatalf("reminder did not send %v", trace)
			}
			reminderAt := cur
			after := len(trace)
			g2 := svc.sent[msg.QuestionID].gap
			if g2 <= g1 {
				t.Fatalf("following gap %s is not longer than %s", g2, g1)
			}
			cur = reminderAt.Add(2 * time.Minute)
			err = svc.Deliver(context.Background(), msg)
			if err != nil {
				t.Fatal(err)
			}
			if len(trace) != after {
				t.Fatalf("following gap was not longer, trace %v", trace)
			}
			cur = reminderAt.Add(g2 + time.Nanosecond)
			laterErr := svc.Deliver(context.Background(), msg)
			if partial && laterErr == nil {
				t.Fatal("later reminder lost the failing destination")
			}
			if !partial && laterErr != nil {
				t.Fatal(laterErr)
			}
			if len(trace) <= after {
				t.Fatalf("longer gap did not send %v", trace)
			}
		})
	}
}

func TestHermesReceiverAckInAttempt(t *testing.T) {
	const (
		sub     = "mgr-r3d"
		profile = "profile"
		session = "session"
		rawText = "RAW-QUESTION-NOT-COMPACT"
	)
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	cur := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	svc := New(func(context.Context, []string) error {
		t.Fatal("hermes executed a command")
		return nil
	}, func() time.Time { return cur })
	msg := Message{
		QuestionID:     "q-hermes",
		Objective:      "obj",
		Origin:         "hermes:" + profile + "/" + session,
		Text:           rawText,
		Home:           home,
		SubscriptionID: sub,
	}

	t.Run("no-ack-fails", func(t *testing.T) {
		isolated := t.TempDir()
		t.Setenv("CARDEX_HOME", isolated)
		bare := New(svc.exec, svc.now)
		bareMsg := msg
		bareMsg.Home = isolated
		bareMsg.QuestionID = "q-no-ack"
		if err := bare.Deliver(context.Background(), bareMsg); err == nil {
			t.Fatal("hermes without ack succeeded")
		}
		if acks := ackPaths(isolated); len(acks) != 0 {
			t.Fatalf("unexpected ack %v", acks)
		}
	})

	svc.receiveHermes = func(home, subscriptionID string) error {
		return simulateHermesReceive(home, subscriptionID, profile, session)
	}
	if err := svc.Deliver(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	inboundPath, raw := readOnlyInbound(t, hermesInboxDir(home, sub))
	var inbound hermesInboundFile
	if err := json.Unmarshal(raw, &inbound); err != nil {
		t.Fatal(err)
	}
	if inbound.Schema != hermesInboundSchemaV1 || inbound.SubscriptionID != sub || inbound.Provider != "hermes" {
		t.Fatalf("inbound %+v", inbound)
	}
	if inbound.Profile != profile || inbound.SessionID != session {
		t.Fatalf("identity %+v", inbound)
	}
	if inbound.SessionType != "hermes" && inbound.SessionType != "hermes_session" {
		t.Fatalf("session_type %s", inbound.SessionType)
	}
	if inbound.Message == rawText || strings.Contains(inbound.Message, rawText) {
		t.Fatalf("message is raw question text %q", inbound.Message)
	}
	if inbound.InboundDigest != inboundDigest(inbound.Message) {
		t.Fatalf("digest %s", inbound.InboundDigest)
	}
	headerSub, highWater, rows := mustParseCompact(t, inbound.Message)
	if headerSub != sub || highWater < 0 {
		t.Fatalf("header sub %s high_water %d", headerSub, highWater)
	}
	wakes := make([]string, len(rows))
	for i, row := range rows {
		wakes[i] = row.wake
		if !strings.HasPrefix(row.wake, row.task+":") {
			t.Fatalf("wake %s task %s", row.wake, row.task)
		}
	}
	if !reflect.DeepEqual(inbound.WakeEventIDs, wakes) {
		t.Fatalf("wake ids %+v rows %+v", inbound.WakeEventIDs, wakes)
	}
	stem := strings.TrimSuffix(filepath.Base(inboundPath), ".json")
	if strings.Contains(stem, "/") || strings.Contains(stem, "..") || !containsString(wakes, unWakeFileStem(stem)) {
		t.Fatalf("stem %s wakes %v", stem, wakes)
	}
	if filepath.Dir(inboundPath) != hermesInboxDir(home, sub) {
		t.Fatalf("dir %s", inboundPath)
	}
	oldDir := filepath.Join(home, "hermes-inbox", profile, session)
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old inbox %v", err)
	}
	ackRaw, err := os.ReadFile(hermesAckPath(home, sub, stem))
	if err != nil {
		t.Fatal(err)
	}
	var ack hermesAckFile
	if err := json.Unmarshal(ackRaw, &ack); err != nil {
		t.Fatal(err)
	}
	if ack.Schema != hermesAckSchemaV1 || ack.InboundDigest != inbound.InboundDigest || !reflect.DeepEqual(ack.WakeEventIDs, wakes) {
		t.Fatalf("ack %+v", ack)
	}
	inboxRaw, err := os.ReadFile(inboxPath(home, "q-hermes"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(inboxRaw), rawText) {
		t.Fatalf("inbox lost question text %s", inboxRaw)
	}

	t.Run("missing-subscription", func(t *testing.T) {
		h := t.TempDir()
		t.Setenv("CARDEX_HOME", h)
		miss := New(func(context.Context, []string) error { return nil }, func() time.Time { return cur })
		miss.receiveHermes = svc.receiveHermes
		bad := msg
		bad.Home = h
		bad.QuestionID = "q-missing-sub"
		bad.SubscriptionID = ""
		if err := miss.Deliver(context.Background(), bad); err == nil {
			t.Fatal("missing subscription succeeded")
		}
		if acks := ackPaths(h); len(acks) != 0 {
			t.Fatalf("ack %v", acks)
		}
		if _, err := os.Stat(filepath.Join(h, "control", "manager-wake", "hermes-inbox")); !os.IsNotExist(err) {
			t.Fatalf("wrote receiver dir without subscription: %v", err)
		}
	})

	variants := []struct {
		name   string
		mutate func(home, sub string)
	}{
		{name: "missing-subscription-field", mutate: func(home, sub string) {
			rewriteInbound(t, home, sub, func(body map[string]any) { delete(body, "subscription_id") })
		}},
		{name: "raw-message", mutate: func(home, sub string) {
			rewriteInbound(t, home, sub, func(body map[string]any) {
				body["message"] = rawText
				body["inbound_digest"] = inboundDigest(rawText)
			})
		}},
		{name: "digest-mismatch", mutate: func(home, sub string) {
			rewriteInbound(t, home, sub, func(body map[string]any) {
				body["inbound_digest"] = strings.Repeat("ab", 32)
			})
		}},
		{name: "outside-directory", mutate: func(home, sub string) {
			dir := hermesInboxDir(home, sub)
			old := filepath.Join(home, "hermes-inbox", profile, session)
			if err := os.MkdirAll(old, 0o755); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".ack.json") {
					continue
				}
				if err := os.Rename(filepath.Join(dir, entry.Name()), filepath.Join(old, entry.Name())); err != nil {
					t.Fatal(err)
				}
			}
		}},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			h := t.TempDir()
			t.Setenv("CARDEX_HOME", h)
			attempt := New(func(context.Context, []string) error { return nil }, func() time.Time { return cur })
			attempt.receiveHermes = func(home, subscriptionID string) error {
				tc.mutate(home, subscriptionID)
				return simulateHermesReceive(home, subscriptionID, profile, session)
			}
			variant := msg
			variant.Home = h
			variant.QuestionID = "q-" + tc.name
			if err := attempt.Deliver(context.Background(), variant); err == nil {
				t.Fatal("invalid inbound succeeded")
			}
			if acks := ackPaths(h); len(acks) != 0 {
				t.Fatalf("ack %v", acks)
			}
		})
	}
}

// consumingReceiver acks a wake id once. A later file with that id is skipped,
// the same way the real receiver leaves a settled inbound alone.
type consumingReceiver struct {
	profile  string
	session  string
	consumed map[string]bool
	skips    int
	ackNew   bool
}

func (r *consumingReceiver) receive(home, subscriptionID string) error {
	dir := hermesInboxDir(home, subscriptionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".ack.json") || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name)
		ack, ok := validateHermesInbound(path, subscriptionID, r.profile, r.session)
		if !ok {
			continue
		}
		raw, err := json.MarshalIndent(ack, "", "  ")
		if err != nil {
			return err
		}
		for _, id := range ack.WakeEventIDs {
			if r.consumed[id] {
				r.skips++
				continue
			}
			if !r.ackNew {
				continue
			}
			r.consumed[id] = true
			if err := os.WriteFile(hermesAckPath(home, subscriptionID, id), append(raw, '\n'), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func hermesInboundFiles(t *testing.T, home, sub string) map[string]hermesInboundFile {
	t.Helper()
	dir := hermesInboxDir(home, sub)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]hermesInboundFile{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".ack.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var body hermesInboundFile
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		// Keyed by wake id, not by file stem (they differ on Windows).
		out[unWakeFileStem(strings.TrimSuffix(name, ".json"))] = body
	}
	return out
}

func TestDueHermesReminderIsConsumableAgain(t *testing.T) {
	const (
		profile = "profile"
		session = "session"
		sub     = "mgr-r3d"
	)
	hermesID := "hermes:" + profile + "/" + session
	cases := []struct {
		name     string
		origin   string
		fallback string
	}{
		{name: "hermes-origin", origin: hermesID},
		{name: "hermes-fallback", origin: "codex:thread-a", fallback: hermesID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CARDEX_HOME", home)
			cur := time.Date(2026, 10, 31, 3, 0, 0, 0, time.UTC)
			var execs int
			svc := New(func(_ context.Context, argv []string) error {
				execs++
				if len(argv) == 0 || argv[0] == "hermes" {
					t.Fatalf("argv %v", argv)
				}
				return nil
			}, func() time.Time { return cur })
			recv := &consumingReceiver{
				profile: profile, session: session,
				consumed: map[string]bool{},
				ackNew:   true,
			}
			svc.receiveHermes = recv.receive
			msg := Message{
				QuestionID:     "q-" + tc.name,
				Objective:      "obj",
				Origin:         tc.origin,
				Fallback:       tc.fallback,
				Text:           "still open",
				Home:           home,
				SubscriptionID: sub,
			}
			if err := svc.Deliver(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			first := hermesInboundFiles(t, home, sub)
			if len(first) != 1 || len(recv.consumed) != 1 {
				t.Fatalf("first files %d consumed %d", len(first), len(recv.consumed))
			}
			var wake1 string
			var body1 hermesInboundFile
			for id, body := range first {
				wake1, body1 = id, body
			}
			headerSub, highWater, rows := mustParseCompact(t, body1.Message)
			if headerSub != sub || highWater != 1 || len(rows) != 1 || rows[0].wake != rows[0].task+":1" || wake1 != rows[0].wake {
				t.Fatalf("first wake %s high %d rows %+v", wake1, highWater, rows)
			}
			digest1 := inboundDigest(body1.Message)
			if body1.InboundDigest != digest1 || !recv.consumed[wake1] || !strings.HasPrefix(body1.Message, "cardex-wake v1 ") {
				t.Fatalf("first body digest %s", body1.InboundDigest)
			}
			task := rows[0].task

			ackPath := hermesAckPath(home, sub, wake1)
			ackRaw, err := os.ReadFile(ackPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(ackPath); err != nil {
				t.Fatal(err)
			}
			before := svc.sent[msg.QuestionID]
			skipsBefore := recv.skips
			execsBefore := execs
			if !cur.Before(before.at.Add(before.gap + time.Nanosecond)) {
				t.Fatal("clock already opened the next reminder")
			}
			if err := svc.Deliver(context.Background(), msg); err == nil {
				t.Fatal("same-delivery retry succeeded without its ack")
			}
			after := svc.sent[msg.QuestionID]
			if after.wakeSeq != before.wakeSeq || after.gap != before.gap || !after.at.Equal(before.at) || !reflect.DeepEqual(after.completed, before.completed) {
				t.Fatalf("retry opened a new reminder")
			}
			if execs != execsBefore || recv.skips <= skipsBefore || len(recv.consumed) != 1 {
				t.Fatalf("retry execs %d skips %d consumed %+v", execs, recv.skips, recv.consumed)
			}
			retryFiles := hermesInboundFiles(t, home, sub)
			retry, ok := retryFiles[wake1]
			if !ok || len(retryFiles) != 1 || retry.Message != body1.Message || retry.InboundDigest != digest1 {
				t.Fatalf("retry wake changed: %v", retryFiles)
			}
			if err := os.WriteFile(ackPath, ackRaw, 0o644); err != nil {
				t.Fatal(err)
			}

			cur = before.at.Add(before.gap + time.Nanosecond)
			if err := svc.Deliver(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			files := hermesInboundFiles(t, home, sub)
			if len(files) != 2 {
				t.Fatalf("reminder files %d", len(files))
			}
			var wake2 string
			var body2 hermesInboundFile
			for id, body := range files {
				if id == wake1 {
					continue
				}
				wake2, body2 = id, body
			}
			headerSub, highWater, rows = mustParseCompact(t, body2.Message)
			digest2 := inboundDigest(body2.Message)
			if headerSub != sub || highWater != 2 || wake2 != task+":2" || rows[0].wake != wake2 || digest2 == digest1 || body2.InboundDigest != digest2 {
				t.Fatalf("second wake %s digest %s rows %+v", wake2, digest2, rows)
			}
			if !strings.HasPrefix(body2.Message, "cardex-wake v1 ") || !recv.consumed[wake1] || !recv.consumed[wake2] {
				t.Fatalf("consumed %+v", recv.consumed)
			}
			if tc.fallback == "" && execs != 0 {
				t.Fatalf("origin row execs %d", execs)
			}
			if tc.fallback != "" && execs != 2 {
				t.Fatalf("fallback row execs %d", execs)
			}

			homeD := t.TempDir()
			t.Setenv("CARDEX_HOME", homeD)
			curD := time.Date(2026, 10, 31, 5, 0, 0, 0, time.UTC)
			recvD := &consumingReceiver{
				profile: profile, session: session,
				consumed: map[string]bool{},
				ackNew:   true,
			}
			svcD := New(func(context.Context, []string) error { return nil }, func() time.Time { return curD })
			svcD.receiveHermes = recvD.receive
			msgD := msg
			msgD.Home = homeD
			msgD.QuestionID = msg.QuestionID + "-ack"
			if err := svcD.Deliver(context.Background(), msgD); err != nil {
				t.Fatal(err)
			}
			planted := hermesInboundFiles(t, homeD, sub)
			if len(planted) != 1 {
				t.Fatalf("planted %d", len(planted))
			}
			var oldWake string
			var oldBody hermesInboundFile
			for id, body := range planted {
				oldWake, oldBody = id, body
			}
			if !hermesAckCovers(homeD, sub, oldWake, oldBody.InboundDigest) {
				t.Fatal("first ack missing")
			}
			st := svcD.sent[msgD.QuestionID]
			curD = st.at.Add(st.gap + time.Nanosecond)
			recvD.ackNew = false
			if err := svcD.Deliver(context.Background(), msgD); err == nil {
				t.Fatal("previous ack confirmed the later reminder")
			}
			later := hermesInboundFiles(t, homeD, sub)
			var newWake string
			var newBody hermesInboundFile
			for id, body := range later {
				if id == oldWake {
					continue
				}
				newWake, newBody = id, body
			}
			if newWake == "" || newWake == oldWake || newBody.InboundDigest == oldBody.InboundDigest {
				t.Fatalf("later wake %s", newWake)
			}
			if !hermesAckCovers(homeD, sub, oldWake, oldBody.InboundDigest) || hermesAckCovers(homeD, sub, newWake, newBody.InboundDigest) {
				t.Fatal("ack coverage does not follow the delivery")
			}
			recvD.ackNew = true
			if err := svcD.Deliver(context.Background(), msgD); err != nil {
				t.Fatal(err)
			}
			confirmed := hermesInboundFiles(t, homeD, sub)[newWake]
			if !recvD.consumed[newWake] || confirmed.WakeEventIDs[0] != newWake || confirmed.InboundDigest != newBody.InboundDigest {
				t.Fatalf("new reminder confirmed as %v", confirmed.WakeEventIDs)
			}
			if svcD.sent[msgD.QuestionID].wakeSeq != 2 || !hermesAckCovers(homeD, sub, newWake, newBody.InboundDigest) {
				t.Fatalf("seq %d", svcD.sent[msgD.QuestionID].wakeSeq)
			}
		})
	}
}

func TestLarkArgvIsNotAProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	cur := time.Date(2026, 10, 31, 1, 0, 0, 0, time.UTC)
	var calls [][]string
	svc := New(func(_ context.Context, argv []string) error {
		calls = append(calls, append([]string{}, argv...))
		return nil
	}, func() time.Time { return cur })
	lark := Message{QuestionID: "q-lark", Origin: "lark:oc_chat", Text: "ping", Home: home}
	if err := svc.Deliver(context.Background(), lark); err != nil {
		t.Fatal(err)
	}
	want := []string{"lark-cli", "im", "+messages-send", "--chat-id", "oc_chat", "--text", "ping"}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], want) {
		t.Fatalf("lark calls %#v", calls)
	}
}

func TestFileAdapterWritesInbox(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CARDEX_HOME", home)
	svc := New(func(context.Context, []string) error {
		t.Fatal("file adapter executed a command")
		return nil
	}, func() time.Time { return time.Unix(0, 0).UTC() })
	err := svc.Deliver(context.Background(), Message{
		QuestionID: "q-file",
		Origin:     "file:inbox",
		Text:       "on disk",
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(inboxPath(home, "q-file"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "on disk") {
		t.Fatalf("inbox %s", raw)
	}
}

func TestReminderStateSurvivesNewDeliverer(t *testing.T) {
	t.Run("partial", func(t *testing.T) {
		home := t.TempDir()
		cur := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
		var calls int
		exec := func(_ context.Context, argv []string) error {
			calls++
			if len(argv) > 0 && argv[0] == "codex" {
				return errors.New("origin down")
			}
			return nil
		}
		now := func() time.Time { return cur }
		msg := Message{
			QuestionID: "q-restart",
			Objective:  "obj",
			Origin:     "codex:thread-a",
			Fallback:   "lark:chat-b",
			Text:       "still open",
			Home:       home,
		}
		other := msg
		other.QuestionID = "q-other"
		svc := New(exec, now)
		if err := svc.Deliver(context.Background(), msg); err == nil {
			t.Fatal("partial failure was ignored")
		}
		if err := svc.Deliver(context.Background(), other); err == nil {
			t.Fatal("second partial failure was ignored")
		}
		if calls != 4 {
			t.Fatalf("calls %d", calls)
		}
		st := svc.sent[msg.QuestionID]
		held := calls
		again := New(exec, now)
		if err := again.Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if err := again.Deliver(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		if calls != held {
			t.Fatalf("restart resent before the gap, calls %d", calls)
		}
		got := again.sent[msg.QuestionID]
		if !got.at.Equal(st.at) || got.gap != st.gap || !reflect.DeepEqual(got.completed, st.completed) {
			t.Fatalf("restored %+v want %+v", got, st)
		}
		cur = st.at.Add(time.Minute)
		if err := New(exec, now).Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if calls != held {
			t.Fatalf("gap boundary resent, calls %d", calls)
		}
		cur = cur.Add(time.Nanosecond)
		if err := New(exec, now).Deliver(context.Background(), msg); err == nil || calls != held+1 {
			t.Fatalf("expected only the failed origin at +1m: calls=%d err=%v", calls, err)
		}
		cur = st.at.Add(st.gap + time.Nanosecond)
		if err := New(exec, now).Deliver(context.Background(), msg); err == nil {
			t.Fatal("reminder lost the failing origin")
		}
		if calls != held+3 {
			t.Fatal("restored gap did not open the next reminder")
		}
	})

	t.Run("unacked-hermes", func(t *testing.T) {
		const (
			profile = "profile"
			session = "session"
			sub     = "mgr-r3d"
		)
		home := t.TempDir()
		cur := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
		var inboxN int
		origWrite := inboxWrite
		t.Cleanup(func() { inboxWrite = origWrite })
		inboxWrite = func(name string, data []byte, perm os.FileMode) error {
			inboxN++
			return origWrite(name, data, perm)
		}
		now := func() time.Time { return cur }
		ack := func(home, subscriptionID string) error {
			return simulateHermesReceive(home, subscriptionID, profile, session)
		}
		msg := Message{
			QuestionID:     "q-hermes-restart",
			Objective:      "obj",
			Origin:         "hermes:" + profile + "/" + session,
			Text:           "still open",
			Home:           home,
			SubscriptionID: sub,
		}
		svc := New(func(context.Context, []string) error { return nil }, now)
		svc.receiveHermes = ack
		if err := svc.Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		first := svc.sent[msg.QuestionID]
		svc.receiveHermes = nil
		cur = first.at.Add(first.gap + time.Nanosecond)
		if err := svc.Deliver(context.Background(), msg); err == nil {
			t.Fatal("second delivery acked itself")
		}
		second := svc.sent[msg.QuestionID]
		if second.wakeSeq != 2 || second.wakeID == "" || second.wakeID == first.wakeID || second.gap <= first.gap || second.digest == "" {
			t.Fatalf("second identity %+v first %+v", second, first)
		}
		if len(hermesInboundFiles(t, home, sub)) != 2 {
			t.Fatal("second delivery did not open a wake")
		}
		inboxAfter := inboxN
		restart := New(func(context.Context, []string) error { return nil }, now)
		if err := restart.Deliver(context.Background(), msg); err == nil {
			t.Fatal("unacked restart started a clean delivery")
		}
		if inboxN != inboxAfter {
			t.Fatal("unacked restart wrote the inbox again")
		}
		got := restart.sent[msg.QuestionID]
		if !got.at.Equal(second.at) || got.gap != second.gap || got.wakeSeq != second.wakeSeq || got.wakeID != second.wakeID || got.digest != second.digest {
			t.Fatalf("restored %+v want %+v", got, second)
		}
		if len(hermesInboundFiles(t, home, sub)) != 2 {
			t.Fatal("unacked restart opened a new sequence")
		}
		cur = second.at.Add(first.gap + time.Nanosecond)
		if err := New(func(context.Context, []string) error { return nil }, now).Deliver(context.Background(), msg); err == nil {
			t.Fatal("shorter previous gap reopened the reminder")
		}
		if len(hermesInboundFiles(t, home, sub)) != 2 || inboxN != inboxAfter {
			t.Fatal("reminder fired inside the restored gap")
		}
		cur = second.at.Add(second.gap + time.Nanosecond)
		opened := New(func(context.Context, []string) error { return nil }, now)
		opened.receiveHermes = ack
		if err := opened.Deliver(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if opened.sent[msg.QuestionID].wakeSeq != 3 || opened.sent[msg.QuestionID].wakeID == second.wakeID {
			t.Fatalf("seq after restored gap %+v", opened.sent[msg.QuestionID])
		}
		if len(hermesInboundFiles(t, home, sub)) != 3 {
			t.Fatal("restored gap did not open a new wake")
		}
	})
}

func TestQuestionIdentityStaysDistinct(t *testing.T) {
	longPrefix := strings.Repeat("a", 80)
	cases := []struct {
		name  string
		left  string
		right string
		reuse bool
	}{
		{name: "literal-encoded-pair", left: "q/a", right: "qa-42941269d5381f8c"},
		{name: "produced-token-reused", left: "q/a", reuse: true},
		{name: "slash-strip", left: "q/a", right: "qa"},
		{name: "truncation", left: longPrefix + "xxx", right: longPrefix + "yyy"},
		{name: "slash-vs-underscore", left: "q/a", right: "q_a"},
		{name: "dir-vs-base", left: "dir/item", right: "item"},
		{name: "dotdot", left: "a..b", right: "a.b"},
		{name: "symbols", left: "!!!", right: "@@@"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			left := deliverQuestionIdentity(t, home, tc.left)
			rightID := tc.right
			if tc.reuse {
				rightID = left.task
				if rightID == tc.left {
					t.Fatalf("token %q passed the raw id through", rightID)
				}
			}
			right := deliverQuestionIdentity(t, home, rightID)
			again := deliverQuestionIdentity(t, t.TempDir(), tc.left)
			if left.task != again.task || left.wake != again.wake || left.inbox != again.inbox {
				t.Fatalf("unstable %q %+v %+v", tc.left, left, again)
			}
			if left.task == right.task || left.wake == right.wake || left.ack == right.ack || left.inbox == right.inbox {
				t.Fatalf("collision %+v %+v", left, right)
			}
			if left.wake != left.task+":1" || right.wake != right.task+":1" {
				t.Fatalf("first wake %+v %+v", left, right)
			}
			checkQuestionIdentity(t, tc.left, left)
			checkQuestionIdentity(t, rightID, right)
			if inboxStemForQuestion(t, home, tc.left) != left.inbox || inboxStemForQuestion(t, home, rightID) != right.inbox {
				t.Fatal("one delivery overwrote the other inbox body")
			}
			if _, err := os.Stat(hermesInboundPath(home, questionIdentitySub, left.wake)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(hermesInboundPath(home, questionIdentitySub, right.wake)); err != nil {
				t.Fatal(err)
			}
			if !hermesAckCovers(home, questionIdentitySub, left.wake, left.digest) || !hermesAckCovers(home, questionIdentitySub, right.wake, right.digest) {
				t.Fatal("both wakes should have been acked")
			}
			if err := os.Remove(right.ack); err != nil {
				t.Fatal(err)
			}
			if !hermesAckCovers(home, questionIdentitySub, left.wake, left.digest) || hermesAckCovers(home, questionIdentitySub, right.wake, right.digest) {
				t.Fatal("ack of one wake covered the other")
			}
		})
	}
}

const questionIdentitySub = "mgr-r3d"

type questionIdentity struct {
	task, wake, ack, inbox, digest string
}

func deliverQuestionIdentity(t *testing.T, home, id string) questionIdentity {
	t.Helper()
	cur := time.Date(2026, 11, 1, 11, 0, 0, 0, time.UTC)
	svc := New(func(context.Context, []string) error { return nil }, func() time.Time { return cur })
	svc.receiveHermes = func(home, subscriptionID string) error {
		return simulateHermesReceive(home, subscriptionID, "profile", "session")
	}
	if err := svc.Deliver(context.Background(), Message{
		QuestionID:     id,
		Objective:      "obj",
		Origin:         "hermes:profile/session",
		Text:           "body",
		Home:           home,
		SubscriptionID: questionIdentitySub,
	}); err != nil {
		t.Fatal(err)
	}
	inbox := inboxStemForQuestion(t, home, id)
	wake := inbox + ":1"
	raw, err := os.ReadFile(hermesInboundPath(home, questionIdentitySub, wake))
	if err != nil {
		t.Fatal(err)
	}
	var inbound hermesInboundFile
	if err := json.Unmarshal(raw, &inbound); err != nil {
		t.Fatal(err)
	}
	_, _, rows := mustParseCompact(t, inbound.Message)
	if len(rows) != 1 || rows[0].task != inbox || rows[0].wake != wake || inbound.WakeEventIDs[0] != wake {
		t.Fatalf("wake %+v ids %+v inbox %s", rows, inbound.WakeEventIDs, inbox)
	}
	return questionIdentity{
		task:   rows[0].task,
		wake:   rows[0].wake,
		ack:    hermesAckPath(home, questionIdentitySub, wake),
		inbox:  inbox,
		digest: inbound.InboundDigest,
	}
}

func inboxStemForQuestion(t *testing.T, home, id string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(home, "inbox"))
	if err != nil {
		t.Fatal(err)
	}
	needle := "question_id: " + id + "\n"
	var stem string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".txt") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(home, "inbox", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), needle) {
			continue
		}
		if stem != "" {
			t.Fatalf("two inbox files for %q", id)
		}
		stem = strings.TrimSuffix(entry.Name(), ".txt")
	}
	if stem == "" {
		t.Fatalf("no inbox for %q", id)
	}
	return stem
}

func checkQuestionIdentity(t *testing.T, id string, got questionIdentity) {
	t.Helper()
	assertReceiverToken(t, got.task)
	assertReceiverToken(t, got.inbox)
	if got.wake != got.task+":1" {
		t.Fatalf("wake %q task %q", got.wake, got.task)
	}
	assertReceiverToken(t, strings.TrimSuffix(got.wake, ":1"))
	if strings.Contains(got.wake, "/") || strings.Contains(got.wake, "..") {
		t.Fatalf("wake %q", got.wake)
	}
	for i, r := range got.wake {
		if i == 0 && !receiverAlnum(r) {
			t.Fatalf("wake %q", got.wake)
		}
		if !isCompactRune(r) {
			t.Fatalf("wake rune %q", r)
		}
	}
	sum := sha256.Sum256([]byte(id))
	digest := hex.EncodeToString(sum[:])[:16]
	if deliveryIDOK(id) && (got.task == id || got.inbox == id) {
		t.Fatalf("legal id %q passed through as %q", id, got.task)
	}
	if got.task != id && !strings.Contains(got.task, digest) {
		t.Fatalf("task %q lost digest of %q", got.task, id)
	}
	if got.inbox != id && !strings.Contains(got.inbox, digest) {
		t.Fatalf("inbox %q lost digest of %q", got.inbox, id)
	}
	if got.task != got.inbox {
		t.Fatalf("hermes %q inbox %q", got.task, got.inbox)
	}
}

func assertReceiverToken(t *testing.T, id string) {
	t.Helper()
	if id == "" || utf8.RuneCountInString(id) > 80 {
		t.Fatalf("len %d %q", utf8.RuneCountInString(id), id)
	}
	if strings.Contains(id, "/") || strings.Contains(id, "..") {
		t.Fatalf("separators %q", id)
	}
	for i, r := range id {
		if i == 0 && !receiverAlnum(r) {
			t.Fatalf("start %q", id)
		}
		if !isCompactRune(r) {
			t.Fatalf("rune %q in %q", r, id)
		}
	}
}

func receiverAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

type compactRow struct {
	task, typ, project, status, reason, transition, wake string
}

func mustParseCompact(t *testing.T, message string) (string, int, []compactRow) {
	t.Helper()
	sub, highWater, rows, ok := parseCompactWake(message)
	if !ok {
		t.Fatalf("not compact %q", message)
	}
	return sub, highWater, rows
}

func parseCompactWake(message string) (sub string, highWater int, rows []compactRow, ok bool) {
	lines := strings.Split(strings.TrimRight(message, "\n"), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "cardex-wake v1 ") {
		return "", 0, nil, false
	}
	fields := map[string]string{}
	for _, token := range strings.Fields(lines[0][len("cardex-wake v1 "):]) {
		key, val, found := strings.Cut(token, "=")
		if !found {
			return "", 0, nil, false
		}
		fields[key] = val
	}
	nRaw, hasN := fields["n"]
	hwRaw, hasHW := fields["high_water"]
	sub, hasSub := fields["sub"]
	if !hasN || !hasHW || !hasSub {
		return "", 0, nil, false
	}
	n, errN := strconv.Atoi(nRaw)
	hw, errH := strconv.Atoi(hwRaw)
	if errN != nil || errH != nil || n < 0 || hw < 0 || strings.ContainsAny(nRaw, "+-.") || strings.ContainsAny(hwRaw, "+-.") {
		return "", 0, nil, false
	}
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		row, rowOK := parseWakeRow(line)
		if !rowOK {
			return "", 0, nil, false
		}
		rows = append(rows, row)
	}
	if n != len(rows) || len(rows) == 0 {
		return "", 0, nil, false
	}
	return sub, hw, rows, true
}

func parseWakeRow(line string) (compactRow, bool) {
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return compactRow{}, false
	}
	row := compactRow{task: parts[0]}
	got := map[string]bool{}
	for _, token := range parts[1:] {
		key, val, found := strings.Cut(token, "=")
		if !found {
			return compactRow{}, false
		}
		got[key] = true
		switch key {
		case "type":
			row.typ = val
		case "project":
			row.project = val
		case "status":
			row.status = val
		case "reason":
			row.reason = val
		case "transition":
			row.transition = val
		case "wake":
			row.wake = val
		}
	}
	for _, key := range []string{"type", "project", "status", "reason", "transition", "wake"} {
		if !got[key] {
			return compactRow{}, false
		}
	}
	if row.task == "" || row.wake == "" || !strings.HasPrefix(row.wake, row.task+":") {
		return compactRow{}, false
	}
	if strings.Contains(row.wake, "/") || strings.Contains(row.wake, "..") {
		return compactRow{}, false
	}
	return row, true
}

func simulateHermesReceive(home, subscriptionID, profile, sessionID string) error {
	if !validSubscriptionID(subscriptionID) {
		return nil
	}
	dir := hermesInboxDir(home, subscriptionID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".ack.json") || strings.HasPrefix(name, ".") {
			continue
		}
		if strings.Contains(name, "/") || strings.Contains(name, "..") {
			continue
		}
		path := filepath.Join(dir, name)
		if filepath.Dir(path) != dir {
			continue
		}
		ack, ok := validateHermesInbound(path, subscriptionID, profile, sessionID)
		if !ok {
			continue
		}
		raw, err := json.MarshalIndent(ack, "", "  ")
		if err != nil {
			return err
		}
		for _, id := range ack.WakeEventIDs {
			if id == "" || strings.Contains(id, "/") || strings.Contains(id, "..") {
				continue
			}
			if err := os.WriteFile(hermesAckPath(home, subscriptionID, id), append(raw, '\n'), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateHermesInbound(path, subscriptionID, profile, sessionID string) (hermesAckFile, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return hermesAckFile{}, false
	}
	var body hermesInboundFile
	if json.Unmarshal(raw, &body) != nil || body.Schema != hermesInboundSchemaV1 {
		return hermesAckFile{}, false
	}
	if body.SubscriptionID == "" || body.SubscriptionID != subscriptionID || body.Provider != "hermes" {
		return hermesAckFile{}, false
	}
	if body.Profile != profile || body.SessionID != sessionID {
		return hermesAckFile{}, false
	}
	if body.SessionType != "hermes" && body.SessionType != "hermes_session" {
		return hermesAckFile{}, false
	}
	sub, _, rows, ok := parseCompactWake(body.Message)
	if !ok || sub != subscriptionID {
		return hermesAckFile{}, false
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		if row.typ == "" || row.project == "" || row.status == "" || row.reason == "" || row.transition == "" || row.wake == "" {
			return hermesAckFile{}, false
		}
		ids[i] = row.wake
	}
	if !reflect.DeepEqual(body.WakeEventIDs, ids) {
		return hermesAckFile{}, false
	}
	stem := strings.TrimSuffix(filepath.Base(path), ".json")
	stems := make([]string, len(ids))
	for i, id := range ids {
		stems[i] = wakeFileStem(id)
	}
	if stem == "" || strings.Contains(stem, "/") || strings.Contains(stem, "..") || !containsString(stems, stem) {
		return hermesAckFile{}, false
	}
	if body.InboundDigest != inboundDigest(body.Message) || len(body.InboundDigest) != 64 {
		return hermesAckFile{}, false
	}
	return hermesAckFile{
		Schema:        hermesAckSchemaV1,
		WakeEventIDs:  append([]string{}, ids...),
		InboundDigest: body.InboundDigest,
		ReceivedAt:    "2026-10-31T00:00:00Z",
	}, true
}

func rewriteInbound(t *testing.T, home, sub string, mutate func(map[string]any)) {
	t.Helper()
	dir := hermesInboxDir(home, sub)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".ack.json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		mutate(body)
		rewritten, err := json.MarshalIndent(body, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(rewritten, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("no inbound to rewrite")
	}
}

func readOnlyInbound(t *testing.T, dir string) (string, []byte) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var path string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasSuffix(entry.Name(), ".ack.json") {
			continue
		}
		if path != "" {
			t.Fatalf("extra inbound %s", entry.Name())
		}
		path = filepath.Join(dir, entry.Name())
	}
	if path == "" {
		t.Fatal("no inbound")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func ackPaths(home string) []string {
	var out []string
	_ = filepath.Walk(home, func(path string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() && strings.HasSuffix(path, ".ack.json") {
			out = append(out, path)
		}
		return nil
	})
	return out
}

func containsString(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestReminderLedgerFormatFaultStillDelivers(t *testing.T) {
	cur := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	good, err := json.Marshal(reminderRecord{
		AtUnixNano: cur.UnixNano(),
		GapNS:      int64(time.Minute),
		Completed:  map[string]bool{"origin": true, "fallback": true, "inbox": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name       string
		body       string
		bad        string
		missing    bool
		sibling    bool
		unreadable bool
		prior      string // already recorded; a read failure must keep its backoff
		want       string
	}{
		{name: "missing", missing: true},
		{name: "empty", want: "empty"},
		{name: "blank", body: " \n\t", want: "empty"},
		{name: "truncated-json", body: "{", want: "unexpected end of JSON input"},
		{name: "invalid-json", body: "not-json", want: "invalid character"},
		{name: "not-valid-json", body: "{not valid JSON", want: "invalid character"},
		{name: "top-level-array", body: "[]", want: "cannot unmarshal array"},
		{name: "top-level-string", body: `"x"`, want: "cannot unmarshal string"},
		{name: "top-level-number", body: "1", want: "cannot unmarshal number"},
		{name: "top-level-bool", body: "true", want: "cannot unmarshal bool"},
		{name: "questions-null", body: `{"questions":null}`},
		{name: "questions-string", body: `{"questions":"nope"}`, want: "reminders.json questions"},
		{name: "questions-array", body: `{"questions":[1]}`, want: "reminders.json questions"},
		{name: "questions-number", body: `{"questions":1}`, want: "reminders.json questions"},
		{name: "questions-bool", body: `{"questions":true}`, want: "reminders.json questions"},
		{name: "gap_ns string", bad: `{"at_unix_nano":1,"gap_ns":"60000000000"}`, sibling: true, want: "gap_ns"},
		{name: "gap_ns bool", bad: `{"at_unix_nano":1,"gap_ns":true}`, sibling: true, want: "gap_ns"},
		{name: "gap_ns array", bad: `{"at_unix_nano":1,"gap_ns":[1]}`, sibling: true, want: "gap_ns"},
		{name: "gap_ns object", bad: `{"at_unix_nano":1,"gap_ns":{"ns":1}}`, sibling: true, want: "gap_ns"},
		{name: "gap_ns fraction", bad: `{"at_unix_nano":1,"gap_ns":1.5}`, sibling: true, want: "gap_ns"},
		{name: "gap_ns overflow", bad: `{"at_unix_nano":1,"gap_ns":9223372036854775808}`, sibling: true, want: "gap_ns"},
		{name: "at_unix_nano string", bad: `{"at_unix_nano":"1","gap_ns":1}`, sibling: true, want: "at_unix_nano"},
		{name: "wake_seq string", bad: `{"at_unix_nano":1,"gap_ns":1,"wake_seq":"1"}`, sibling: true, want: "wake_seq"},
		{name: "wake_id number", bad: `{"at_unix_nano":1,"gap_ns":1,"wake_id":1}`, sibling: true, want: "wake_id"},
		{name: "digest bool", bad: `{"at_unix_nano":1,"gap_ns":1,"digest":true}`, sibling: true, want: "digest"},
		{name: "completed string", bad: `{"at_unix_nano":1,"gap_ns":1,"completed":"yes"}`, sibling: true, want: "completed"},
		{name: "completed value", bad: `{"at_unix_nano":1,"gap_ns":1,"completed":{"origin":"yes"}}`, sibling: true, want: "completed"},
		{name: "record string", bad: `"nope"`, sibling: true, want: "q-bad"},
		{name: "record array", bad: `[1]`, sibling: true, want: "q-bad"},
		{name: "unreadable", body: `{"questions":{}}`, unreadable: true, want: "permission denied"},
		{name: "unreadable-keeps-prior", prior: "q-old", unreadable: true, want: "permission denied"},
	}
	origWrite := inboxWrite
	t.Cleanup(func() { inboxWrite = origWrite })
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			var trace []string
			var calls [][]string
			inboxWrite = func(name string, data []byte, perm os.FileMode) error {
				trace = append(trace, "inbox")
				return origWrite(name, data, perm)
			}
			exec := func(_ context.Context, argv []string) error {
				calls = append(calls, append([]string{}, argv...))
				if len(argv) == 0 {
					t.Fatal("empty argv")
				}
				trace = append(trace, argv[0])
				return nil
			}
			clock := cur
			now := func() time.Time { return clock }
			var path string
			var original []byte
			if !tc.missing {
				body := []byte(tc.body)
				if tc.bad != "" {
					body = ledgerWithSibling(t, good, tc.bad)
				}
				if tc.prior != "" {
					body = ledgerWithQuestion(t, tc.prior, good)
				}
				original = append([]byte(nil), body...)
				path = reminderPath(home)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, body, 0o644); err != nil {
					t.Fatal(err)
				}
				if tc.unreadable {
					if runtime.GOOS == "windows" {
						t.Skip("mode 000 does not block reads on Windows")
					}
					if err := os.Chmod(path, 0); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(path, 0o644) })
					probe, probeErr := os.CreateTemp(filepath.Dir(path), ".parent-writable-*")
					if probeErr != nil {
						t.Fatalf("parent not writable: %v", probeErr)
					}
					_ = probe.Close()
					if err := os.Remove(probe.Name()); err != nil {
						t.Fatal(err)
					}
					if _, err := os.ReadFile(path); err == nil {
						t.Fatal("mode 000 still readable; row does not prove a read failure")
					}
				}
			}
			keepText := "keep " + tc.name
			newText := "new " + tc.name
			if tc.sibling {
				before := len(trace)
				svc := New(exec, now)
				err := deliverLedgerQuestion(svc, home, "q-keep", keepText)
				if len(trace) != before {
					t.Fatalf("sibling resent before gap: %v err %v", trace[before:], err)
				}
				if _, statErr := os.Stat(inboxPath(home, "q-keep")); !os.IsNotExist(statErr) {
					t.Fatalf("sibling inbox %v", statErr)
				}
				got := svc.sent["q-keep"]
				if got.gap != time.Minute || !got.at.Equal(cur) {
					t.Fatalf("sibling state %+v err %v", got, err)
				}
			}
			before := len(trace)
			err := deliverLedgerQuestion(New(exec, now), home, "q-new", newText)
			gotTrace := trace[before:]
			if len(gotTrace) != 3 || gotTrace[0] != "codex" || gotTrace[1] != "lark-cli" || gotTrace[2] != "inbox" {
				t.Fatalf("delivery returned before hops: %v err %v", gotTrace, err)
			}
			wantCodex := []string{"codex", "queue", "--thread", "thread-a", "--message", newText}
			wantLark := []string{"lark-cli", "im", "+messages-send", "--chat-id", "chat-b", "--text", newText}
			gotCalls := calls[len(calls)-2:]
			if !reflect.DeepEqual(gotCalls[0], wantCodex) || !reflect.DeepEqual(gotCalls[1], wantLark) {
				t.Fatalf("argv %#v", gotCalls)
			}
			inboxRaw, readErr := os.ReadFile(inboxPath(home, "q-new"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.Contains(string(inboxRaw), newText) || !strings.Contains(string(inboxRaw), "question_id: q-new\n") {
				t.Fatalf("inbox %s", inboxRaw)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("diagnostic %v, want %q", err, tc.want)
			}
			if tc.unreadable {
				info, statErr := os.Stat(path)
				if statErr != nil {
					t.Fatal(statErr)
				}
				if info.Mode().Perm() != 0 {
					t.Fatalf("ledger mode = %o, want 000", info.Mode().Perm())
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if !bytes.Equal(got, original) {
					t.Fatalf("unreadable ledger was replaced:\n got %s\nwant %s", got, original)
				}
				if tc.prior != "" {
					held := len(trace)
					againErr := deliverLedgerQuestion(New(exec, now), home, tc.prior, "again "+tc.prior)
					if againErr != nil {
						t.Fatalf("prior question after restore: %v", againErr)
					}
					if len(trace) != held {
						t.Fatalf("recorded question resent before gap: %v", trace[held:])
					}
					if _, statErr := os.Stat(inboxPath(home, tc.prior)); !os.IsNotExist(statErr) {
						t.Fatalf("prior inbox %v", statErr)
					}
				}
				return
			}
			held := len(trace)
			if againErr := deliverLedgerQuestion(New(exec, now), home, "q-new", newText); len(trace) != held {
				t.Fatalf("new question was not recorded: %v err %v", trace[held:], againErr)
			}
			if tc.sibling {
				if gap := savedQuestionGap(t, home, "q-keep"); gap != int64(time.Minute) {
					t.Fatalf("sibling gap %d", gap)
				}
				if againErr := deliverLedgerQuestion(New(exec, now), home, "q-keep", keepText); len(trace) != held {
					t.Fatalf("saved sibling resent before gap: %v err %v", trace[held:], againErr)
				}
				clock = clock.Add(15*time.Minute + time.Nanosecond)
				opened := len(trace)
				openErr := deliverLedgerQuestion(New(exec, now), home, "q-keep", keepText)
				if len(trace) != opened+2 || trace[opened] != "codex" || trace[opened+1] != "lark-cli" {
					t.Fatalf("sibling did not deliver after its gap: %v err %v", trace[opened:], openErr)
				}
			}
		})
	}
}

func deliverLedgerQuestion(svc *Service, home, id, text string) error {
	return svc.Deliver(context.Background(), Message{
		QuestionID: id,
		Objective:  "obj",
		Origin:     "codex:thread-a",
		Fallback:   "lark:chat-b",
		Text:       text,
		Home:       home,
	})
}

func ledgerWithSibling(t *testing.T, good []byte, bad string) []byte {
	t.Helper()
	return ledgerQuestions(t, map[string]json.RawMessage{
		"q-keep": good,
		"q-bad":  json.RawMessage(bad),
	})
}

func ledgerWithQuestion(t *testing.T, id string, rec []byte) []byte {
	t.Helper()
	return ledgerQuestions(t, map[string]json.RawMessage{id: rec})
}

func ledgerQuestions(t *testing.T, questions map[string]json.RawMessage) []byte {
	t.Helper()
	doc := struct {
		Questions map[string]json.RawMessage `json:"questions"`
	}{Questions: questions}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func savedQuestionGap(t *testing.T, home, id string) int64 {
	t.Helper()
	raw, err := os.ReadFile(reminderPath(home))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Questions map[string]json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("saved ledger: %v\n%s", err, raw)
	}
	rec, ok := doc.Questions[id]
	if !ok {
		t.Fatalf("saved ledger dropped %s: %s", id, raw)
	}
	var fields struct {
		GapNS json.RawMessage `json:"gap_ns"`
	}
	if err := json.Unmarshal(rec, &fields); err != nil {
		t.Fatal(err)
	}
	var gap int64
	if err := json.Unmarshal(fields.GapNS, &gap); err != nil {
		t.Fatalf("gap_ns for %s: %s", id, fields.GapNS)
	}
	return gap
}

// unWakeFileStem undoes wakeFileStem.
func unWakeFileStem(stem string) string { return strings.ReplaceAll(stem, "%3A", ":") }
