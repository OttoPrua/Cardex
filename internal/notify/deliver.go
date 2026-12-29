package notify

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/runner"
)

// Exec runs one external command. Tests pass a stub; production is not wired here.
type Exec func(ctx context.Context, argv []string) error

const (
	firstReminderGap     = time.Minute
	maxReminderGap       = 6 * time.Hour
	maxQuestionReminders = 4
	firstEscalationGap   = 15 * time.Minute
	regularRoundsSpent   = firstEscalationGap << maxQuestionReminders
)

// escalationGap advances only after a successful round. The value after
// 120 minutes marks the end of regular reminders, not a fifth interval.
func escalationGap(previous time.Duration) time.Duration {
	if previous == 0 {
		return firstEscalationGap
	}
	return min(previous*2, regularRoundsSpent)
}

// ReminderGap doubles the transport retry delay, up to six hours.
func ReminderGap(previous time.Duration) time.Duration {
	if previous >= maxReminderGap/2 {
		return maxReminderGap
	}
	return nextBackoff(previous)
}

func nextBackoff(previous time.Duration) time.Duration {
	if previous <= 0 {
		return firstReminderGap
	}
	return previous * 2
}

// hermesHopWake is one Hermes inbox written for one delivery hop.
// Two hops in the same attempt do not share it: each ack marks only its hop,
// and a missing ack rewrites only that hop's wake.
type hermesHopWake struct {
	Key      string
	Root     string
	Sub      string
	WakeID   string
	Digest   string
	Seq      int
	OriginID string
}

type deliveryState struct {
	receiptDirty bool // in-process one-shot result not yet durable
	at           time.Time
	gap          time.Duration
	retries      map[string]transportRetry
	delivered    map[string]bool
	sendCounts   map[string]int
	lastSentAt   map[string]int64
	legacy       bool            // absent destination receipts may hide legacy successes
	legacyFirst  bool            // loaded a first-round legacy snapshot
	completed    map[string]bool // destination key -> that hop succeeded
	wakeSeq      int             // Hermes wake sequence for this delivery; 0 if none
	wakeID       string
	digest       string
	wakeRoot     string
	wakeSub      string
	wakeKey      string
	wakes        []hermesHopWake
}

type transportRetry struct {
	At    time.Time     `json:"at"`
	Gap   time.Duration `json:"gap_ns"`
	First bool          `json:"first,omitempty"`
}

func transportKey(hop Hop) string {
	if hop.Kind == "hermes" {
		binding := hop.binding
		if strings.HasPrefix(hop.Key, "receiver:") {
			binding = hop.ID
		}
		identity, _ := json.Marshal([]string{hop.Address, hop.ID, binding})
		return fmt.Sprintf("%x", sha256.Sum256(identity))
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(hop.Address)))
}

// Service delivers one question to the origin, then the fallback, then the inbox.
type Service struct {
	exec Exec
	now  func() time.Time
	// receiveHermes runs after a hermes inbound is written and before the ack
	// is read. Production leaves it nil and checks once. Tests install the
	// simulated receiver so the ack lands in the same attempt.
	receiveHermes func(home, subscriptionID string) error

	mu   sync.Mutex
	sent map[string]deliveryState

	// Hermes hops written by the attempt currently inside Deliver.
	hops []hermesHopWake
}

// New returns a deliverer. now may be nil, in which case time.Now is used.
func New(exec Exec, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{exec: exec, now: now, sent: map[string]deliveryState{}}
}

var _ Deliverer = (*Service)(nil)

var errDeliveryStopped = errors.New("question no longer pending")

// Deliver opens up to five regular rounds and a six-hour tail for decisions.
// A failed round backs off without spending a reminder. An authorized unacked
// Hermes wake can be rewritten without opening a new round.
func (s *Service) Deliver(ctx context.Context, msg Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := s.now()
	home := homeOf(msg)
	s.mu.Lock()
	defer s.mu.Unlock()
	// A recoverable ledger fault is a diagnostic. It does not return before the hops.
	diag := s.hydrateLocked(home, msg.QuestionID)
	state := s.sent[msg.QuestionID]
	if msg.Once {
		return errors.Join(diag, s.deliverOneShotLocked(ctx, msg, home, now, state))
	}
	// Older ordinary ledgers encoded the same five rounds as 1/2/4/8/16m.
	// One-shot ledgers above use the gap for retry and must be left alone.
	if state.gap > 0 && state.gap <= legacyRoundsSpent && state.gap != firstEscalationGap {
		state.gap = state.gap / firstReminderGap * firstEscalationGap
	}
	s.hops = nil
	roundDue := state.roundDue(msg, now)
	next := state
	completed, opened, attempted, err := s.deliverRound(ctx, msg, now, max(1, state.wakeSeq+1), roundDue, &next)
	freshWakes := s.hops
	stopped := errors.Is(err, errDeliveryStopped)
	if stopped {
		diag, err = nil, nil
	}
	if opened {
		next.at = now
		if state.gap < regularRoundsSpent {
			next.gap = escalationGap(state.gap)
		}
		next.completed = completed
		next.wakes, next.wakeRoot, next.wakeSub, next.wakeKey = nil, "", "", ""
		next.wakeID, next.digest = "", ""
	} else {
		if !stopped && !errors.Is(err, ErrDeliveryCheck) {
			settled, settleErr := s.settleHermes(ctx, home, msg, now, &next)
			attempted = attempted || settled
			if errors.Is(settleErr, errDeliveryStopped) {
				diag, err = nil, nil
			} else {
				diag = errors.Join(diag, settleErr)
			}
		}
		for key := range completed {
			next.complete(key)
		}
	}
	if !attempted {
		return errors.Join(diag, err)
	}
	if len(freshWakes) > 0 {
		if len(next.wakes) == 0 && next.wakeID != "" {
			next.wakes = next.hermesWakes()
		}
		next.wakes = append(next.wakes, freshWakes...)
		last := freshWakes[len(freshWakes)-1]
		next.wakeSeq, next.wakeID, next.digest = last.Seq, last.WakeID, last.Digest
		next.wakeSub, next.wakeKey, next.wakeRoot = last.Sub, last.Key, ""
		if last.Root != home {
			next.wakeRoot = last.Root
		}
	}
	s.sent[msg.QuestionID] = next
	if saveErr := saveReminder(home, msg.QuestionID, next); saveErr != nil {
		return errors.Join(diag, err, saveErr)
	}
	return errors.Join(diag, err)
}

func (state deliveryState) roundDue(msg Message, now time.Time) bool {
	if state.gap < regularRoundsSpent {
		return state.gap == 0 || now.Sub(state.at) > state.gap
	}
	if msg.StopLongTail {
		return false
	}
	switch model.QuestionKind(msg.Kind) {
	case model.QuestionFreeze, model.QuestionReopen, model.QuestionBreaker, model.QuestionBudget,
		model.QuestionManualIntegration, model.QuestionDone:
		return now.Sub(state.at) >= maxReminderGap
	default:
		return false
	}
}

// hydrateLocked loads this question's reminder bookkeeping from home when
// this process has not seen it yet. A missing file means there was no delivery.
// A format fault still installs any record that parsed.
func (s *Service) hydrateLocked(home, id string) error {
	if _, ok := s.sent[id]; ok {
		return nil
	}
	loaded, found, err := loadReminder(home, id)
	if found {
		s.sent[id] = loaded
	}
	return err
}

func (state deliveryState) hermesWakes() []hermesHopWake {
	if len(state.wakes) == 0 && state.wakeSeq > 0 && state.wakeID != "" {
		return []hermesHopWake{{
			Key:    state.wakeKey,
			Root:   state.wakeRoot,
			Sub:    state.wakeSub,
			WakeID: state.wakeID,
			Digest: state.digest,
			Seq:    state.wakeSeq,
		}}
	}
	return state.wakes
}

func (state *deliveryState) complete(key string) {
	if state.completed == nil {
		state.completed = map[string]bool{}
	}
	state.completed[key] = true
}

// A missing ack rewrites the stored wake without opening a reminder round.
func (s *Service) settleHermes(ctx context.Context, home string, msg Message, now time.Time, state *deliveryState) (bool, error) {
	wakes := state.hermesWakes()
	if len(wakes) == 0 {
		return false, nil
	}
	var errs []error
	changed := false
	authorized, _, _ := resolveHops(msg, false)
	for _, wake := range wakes {
		if wake.WakeID == "" {
			continue
		}
		root, sub := wake.Root, wake.Sub
		if strings.TrimSpace(root) == "" {
			root = home
		}
		if strings.TrimSpace(sub) == "" {
			sub = msg.SubscriptionID
		}
		hop, ok := matchingHermesWake(authorized, wake, home, root, sub)
		if !ok {
			continue
		}
		if hermesAckCovers(root, sub, wake.WakeID, wake.Digest) {
			if wake.Key != "" && !state.completed[wake.Key] {
				state.complete(wake.Key)
				changed = true
			}
			continue
		}
		key := transportKey(hop)
		seq := max(1, wake.Seq)
		retryMsg := msg
		if msg.OwnerOnly {
			legacyBody, _ := compactQuestionWake(sub, msg.QuestionID, msg.Objective, seq)
			if wake.Digest == inboundDigest(legacyBody) {
				retryMsg.OwnerOnly = false
			}
		}
		updated, _, err := s.tryHop(ctx, retryMsg, hop, now, seq, key, state, true)
		if errors.Is(err, errDeliveryStopped) || errors.Is(err, ErrDeliveryCheck) {
			return changed, err
		}
		changed = changed || updated
		if err != nil {
			errs = append(errs, err)
		}
	}
	return changed, errors.Join(errs...)
}

func matchingHermesWake(hops []Hop, wake hermesHopWake, home, root, sub string) (Hop, bool) {
	for _, hop := range hops {
		if hop.Kind != "hermes" || hop.Key != wake.Key || hop.Sub != sub {
			continue
		}
		hopRoot := hop.Root
		if strings.TrimSpace(hopRoot) == "" {
			hopRoot = home
		}
		if hopRoot == root && (wake.OriginID == "" || hop.ID == wake.OriginID) {
			return hop, true
		}
	}
	return Hop{}, false
}

func homeOf(msg Message) string {
	if msg.Home != "" {
		return msg.Home
	}
	return os.Getenv("CARDEX_HOME")
}

func (s *Service) dueLocked(id string, now time.Time) bool {
	state, ok := s.sent[id]
	if !ok {
		return true
	}
	return now.Sub(state.at) > state.gap
}

func (s *Service) deliverRound(ctx context.Context, msg Message, now time.Time, seq int, roundDue bool, state *deliveryState) (map[string]bool, bool, bool, error) {
	var errs []error
	completed := map[string]bool{}
	hops, skips, problems := Resolve(msg)
	state.inheritFirstRoundDestinations(msg, hops)
	if roundDue {
		for _, reason := range skips {
			errs = append(errs, &SkipError{Reason: reason})
		}
		errs = append(errs, problems...)
	}
	var external, sent, inboxSent, attempted bool
	var firstFailures []string
	for _, hop := range hops {
		key := transportKey(hop)
		debt := state.gap != 0 && state.retries[key].First && !state.delivered[key]
		if !roundDue && !debt {
			continue
		}
		local := hop.Address == inboxAddress
		// A file origin/fallback aliases the explicit home inbox hop.
		if local && hop.Key != "inbox" {
			continue
		}
		if local && (state.delivered[key] || state.completed["inbox"]) {
			completed["inbox"] = true
			continue
		}
		external = external || !local
		tried, written, err := s.tryHop(ctx, msg, hop, now, seq, key, state, false)
		if errors.Is(err, errDeliveryStopped) || errors.Is(err, ErrDeliveryCheck) {
			return completed, roundDue && sent, attempted, err
		}
		delivered, known := state.delivered[key]
		if !debt && !written && !delivered && (known || !state.legacy) && state.retries[key].Gap != 0 {
			firstFailures = append(firstFailures, key)
		}
		if !tried {
			continue
		}
		attempted = true
		if err != nil {
			errs = append(errs, err)
		} else {
			completed[hop.Key] = true
		}
		if !debt && written {
			sent = sent || !local
			inboxSent = inboxSent || hop.Key == "inbox"
		}
	}
	opened := roundDue && (sent || (!external && inboxSent))
	if opened {
		for _, key := range firstFailures {
			if retry, ok := state.retries[key]; ok {
				retry.First = true
				state.retries[key] = retry
			}
		}
	}
	return completed, opened, attempted, errors.Join(errs...)
}

// tryHop reports whether delivery state changed and whether transport wrote.
func (s *Service) tryHop(ctx context.Context, msg Message, hop Hop, now time.Time, seq int, key string, state *deliveryState, rewrite bool) (bool, bool, error) {
	retry := state.retries[key]
	if retry.Gap != 0 && now.Sub(retry.At) <= retry.Gap {
		return false, false, nil
	}
	round, mode := 1, "initial"
	if state.delivered[key] {
		// Older ledgers have a round delay and no per-hop counts. Continue
		// their numbering, including when a destination missed a round.
		for gap := firstEscalationGap; gap <= state.gap && gap <= regularRoundsSpent; gap *= 2 {
			round++
		}
		round, mode = max(round, state.sendCounts[key]+1), "escalation"
		if hop.Kind == "codex" || hop.Kind == "lark" {
			msg.Text = reminderText(msg, round)
		}
	}
	if hop.Kind == "hermes" {
		round = seq
	}
	if retry.Gap != 0 || rewrite {
		mode = "retry"
	}
	if ok, err := msg.CheckDelivery(ctx); err != nil {
		return false, false, err
	} else if !ok {
		return false, false, errDeliveryStopped
	}
	before := len(s.hops)
	err := s.deliverHop(ctx, msg, hop, now, seq)
	// A written Hermes wake counts even if its ack is pending.
	written := err == nil || len(s.hops) > before
	if rewrite && written && retry.Gap == 0 {
		// Polling refreshes the same wake. Only persist a newly observed ACK.
		if err == nil && !state.completed[hop.Key] {
			state.complete(hop.Key)
			return true, true, nil
		}
		return false, true, err
	}
	if written {
		delete(state.retries, key)
		if state.delivered == nil {
			state.delivered = map[string]bool{}
		}
		state.delivered[key] = true
		if state.sendCounts == nil {
			state.sendCounts = map[string]int{}
		}
		if state.lastSentAt == nil {
			state.lastSentAt = map[string]int64{}
		}
		state.sendCounts[key]++
		state.lastSentAt[key] = now.UnixMilli()
	} else {
		if state.retries == nil {
			state.retries = map[string]transportRetry{}
		}
		retry.At, retry.Gap = now, ReminderGap(retry.Gap)
		state.retries[key] = retry
	}
	if msg.RecordEvent != nil {
		err = errors.Join(err, msg.recordDelivery(ctx, hop, round, mode, err == nil, now))
	}
	return true, written, err
}

func (msg Message) recordDelivery(ctx context.Context, hop Hop, round int, mode string, ok bool, now time.Time) error {
	raw, err := json.Marshal(map[string]any{
		"round": round, "mode": mode, "hop": hop.Key, "address": hop.Address,
		"ok": ok, "at_ms": now.UnixMilli(),
	})
	if err != nil {
		return err
	}
	return msg.RecordEvent(ctx, &model.Event{
		Entity: "question:" + msg.QuestionID, Type: "question_delivery", TS: now.UTC(), Data: raw,
	})
}

func reminderText(msg Message, round int) string {
	qid := strings.Join(strings.Fields(msg.QuestionID), " ")
	objective := strings.Join(strings.Fields(msg.Objective), " ")
	arg := qid
	if !isTaskID(arg) {
		arg = "'" + strings.ReplaceAll(arg, "'", `'"'"'`) + "'"
	}
	return fmt.Sprintf("[reminder #%d] question %s still awaiting answer (objective=%s); run: cardex --json question show -- %s", round, qid, objective, arg)
}

func (s *Service) deliverHop(ctx context.Context, msg Message, hop Hop, now time.Time, seq int) error {
	home := homeOf(msg)
	switch hop.Kind {
	case "inbox":
		return writeInbox(home, msg)
	case "hermes":
		hopMsg := msg
		hopMsg.SubscriptionID = hop.Sub
		return s.deliverHermes(hop.Root, hop.ID, hopMsg, now, seq, hop.Key)
	case "codex", "lark":
		return s.deliverAdapter(ctx, home, hop.Kind, hop.ID, msg, now, seq)
	case "file":
		if strings.HasPrefix(hop.Key, "receiver:") {
			return writeReceiverFile(hop.ID, msg)
		}
		return s.deliverAdapter(ctx, home, hop.Kind, hop.ID, msg, now, seq)
	default:
		return fmt.Errorf("notify: adapter %q", hop.Kind)
	}
}

func (s *Service) deliverAdapter(ctx context.Context, home, kind, id string, msg Message, now time.Time, seq int) error {
	switch kind {
	case "codex":
		return s.execArgv(runner.WithCompatibleCredentialEnv(ctx, msg.Home), codexArgv(id, msg.withOwnerMarker(msg.Text)))
	case "hermes":
		return s.deliverHermes(home, id, msg, now, seq, "hermes")
	case "lark":
		return s.execArgv(runner.WithCompatibleCredentialEnv(ctx, msg.Home), larkArgv(id, msg.withOwnerMarker(msg.Text)))
	case "file":
		return writeInbox(home, msg)
	default:
		return fmt.Errorf("notify: adapter %q", kind)
	}
}

func (s *Service) execArgv(ctx context.Context, argv []string) error {
	if s.exec == nil {
		return errors.New("notify: exec is nil")
	}
	return s.exec(ctx, argv)
}

func codexArgv(thread, message string) []string {
	return []string{"codex", "queue", "--thread", thread, "--message", message}
}

func larkArgv(chatID, message string) []string {
	return []string{"lark-cli", "im", "+messages-send", "--chat-id", chatID, "--text", message}
}

func safeQuestionName(id string) string {
	return deliveryIdentity(id)
}

func inboxPath(home, questionID string) string {
	return filepath.Join(home, "inbox", safeQuestionName(questionID)+".txt")
}

// inboxWrite persists one inbox file. Tests replace it to count attempts.
var inboxWrite = os.WriteFile

func writeInbox(home string, msg Message) error {
	if strings.TrimSpace(home) == "" {
		return errors.New("notify: CARDEX_HOME is empty")
	}
	path := inboxPath(home, msg.QuestionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return inboxWrite(path, []byte(noticeBody(msg)), 0o644)
}

func noticeBody(msg Message) string {
	return msg.withOwnerMarker(fmt.Sprintf("question_id: %s\nobjective: %s\norigin: %s\n\n%s\n",
		msg.QuestionID, msg.Objective, msg.Origin, msg.Text))
}

func (msg Message) withOwnerMarker(body string) string {
	if msg.OwnerOnly {
		return "owner-only\n" + body
	}
	return body
}

// writeReceiverFile writes one file-receiver notice to its configured path.
// Origin and fallback file hops stay on the home inbox.
func writeReceiverFile(target string, msg Message) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return errors.New("notify: file target is empty")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, []byte(noticeBody(msg)), 0o644)
}
