package notify

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// deliverOneShotLocked keeps per-destination progress in the existing
// reminder ledger. The wake sequence is fixed: a retry must not create a
// new Hermes wake. Unlike ordinary reminders, a successful hop stays done.
func (s *Service) deliverOneShotLocked(ctx context.Context, msg Message, home string, now time.Time, state deliveryState) error {
	if state.receiptDirty {
		// Transport already ran. Until its result becomes durable, retry
		// only the receipt write, not any successful outbound transport.
		if err := s.persistOneShotReceipt(home, msg.QuestionID, state); err != nil {
			return err
		}
		state.receiptDirty = false
	}
	pinned := len(msg.OnceDestinations) != 0
	// For a historical pin, authorize the original route before dropping
	// duplicate addresses. A newly configured alias must not hide that route.
	hops, skips, problems := resolveHops(msg, !pinned)
	errs := append([]error(nil), problems...)
	for _, reason := range skips {
		errs = append(errs, &SkipError{Reason: reason})
	}
	missing := false
	if pinned {
		// Current resolver failures may describe unrelated new targets. No
		// such target joins an old batch, nor may it delay a verified hop.
		errs = nil
		hops, missing = selectPinnedHops(home, msg, hops, state.completed)
	}
	waiting := len(errs) != 0
	for _, hop := range hops {
		if !state.completed[oneShotHopKey(home, hop)] {
			waiting = true
		}
	}
	if !waiting {
		if missing {
			return ErrPinnedDestinationUnavailable
		}
		return nil
	}
	if !s.dueLocked(msg.QuestionID, now) {
		if missing {
			return errors.Join(ErrDeliveryPending, ErrPinnedDestinationUnavailable)
		}
		return ErrDeliveryPending
	}
	if state.completed == nil {
		state.completed = map[string]bool{}
	}
	const seq = 1
	s.hops = nil
	for _, hop := range hops {
		key := oneShotHopKey(home, hop)
		if state.completed[key] {
			continue
		}
		if !oneShotHermesAck(home, msg, hop, seq) {
			if err := s.deliverHop(ctx, msg, hop, now, seq); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		state.completed[key] = true
	}
	s.hops = nil
	state.at = now
	state.gap = nextBackoff(state.gap)
	state.receiptDirty = true
	s.sent[msg.QuestionID] = state
	if missing {
		errs = append(errs, ErrPinnedDestinationUnavailable)
	}
	return errors.Join(append(errs, s.persistOneShotReceipt(home, msg.QuestionID, state))...)
}

func (s *Service) persistOneShotReceipt(home, id string, state deliveryState) error {
	if err := saveReminder(home, id, state); err != nil {
		return err
	}
	state.receiptDirty = false
	s.sent[id] = state
	return nil
}

// OneShotCompleted checks a delivery pinned to one hop before replacing its manifest.
func (s *Service) OneShotCompleted(home, id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.hydrateLocked(home, id)
	state := s.sent[id]
	if len(state.completed) == 0 {
		var readErr *reminderReadError
		if errors.As(err, &readErr) {
			return false, err
		}
		return false, nil
	}
	if state.receiptDirty {
		return true, s.persistOneShotReceipt(home, id, state)
	}
	return true, nil
}

// ConfiguredDestinationFingerprints pins initial routing from one config read.
// The local inbox is the only safe route if that configuration is unverifiable.
func ConfiguredDestinationFingerprints(msg Message) []string {
	local := msg
	local.Origin, local.Fallback, local.Receivers = "", "", nil
	doc, _, err := readConfigDoc(homeOf(msg))
	if err != nil {
		return DestinationFingerprints(local)
	}
	raw, warning, err := receiversRaw(doc)
	if err != nil || warning != "" {
		return DestinationFingerprints(local)
	}
	receivers, _, err := decodeReceivers(raw)
	if err != nil {
		return DestinationFingerprints(local)
	}
	msg.Receivers = receivers
	msg.Fallback = ""
	var cfg struct {
		Fallback string `json:"fallback"`
	}
	if json.Unmarshal(doc["notify"], &cfg) == nil {
		if _, _, ok := ParseOrigin(cfg.Fallback); ok {
			msg.Fallback = strings.TrimSpace(cfg.Fallback)
		}
	}
	return DestinationFingerprints(msg)
}

// DestinationFingerprints resolves the real routes, then discards all
// plaintext targets. It pins the local home as well, so copying a queue to a
// different HOME cannot retrospectively grant that inbox access.
func DestinationFingerprints(msg Message) []string {
	hops, _, _ := Resolve(msg)
	home := homeOf(msg)
	ids := make([]string, 0, len(hops))
	seen := map[string]bool{}
	for _, hop := range hops {
		id := oneShotHopKey(home, hop)
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

func CodexDestinationFingerprints(msg Message) map[string]string {
	hops, _, _ := Resolve(msg)
	pins := map[string]string{}
	for _, hop := range hops {
		if hop.Kind == "codex" {
			address := fmt.Sprintf("%x", sha256.Sum256([]byte(hop.Address)))
			pins[address] = oneShotHopKey(homeOf(msg), hop)
		}
	}
	return pins
}

// MatchingPinnedDestinations intersects existing pins with currently
// authorized route identities, including an original route shadowed by an
// address alias. Initial pins still come from the ordinary deduped resolver.
func MatchingPinnedDestinations(msg Message, pins []string) []string {
	msg.OnceDestinations, msg.OnceAllowed = pins, pins
	hops, _, _ := resolveHops(msg, false)
	home := homeOf(msg)
	selected, _ := selectPinnedHops(home, msg, hops, nil)
	matches := make([]string, 0, len(selected))
	for _, hop := range selected {
		matches = append(matches, oneShotHopKey(home, hop))
	}
	return matches
}

func selectPinnedHops(home string, msg Message, in []Hop, completed map[string]bool) ([]Hop, bool) {
	allowed := map[string]bool{}
	for _, id := range msg.OnceAllowed {
		allowed[id] = true
	}
	pending := map[string]bool{}
	for _, id := range msg.OnceDestinations {
		if !completed[id] {
			pending[id] = true
		}
	}
	// Ordinary pins contain at most one route identity per address. Keep
	// physical dedup here too, even if a caller supplies a noncanonical set.
	sentAddresses := map[string]bool{}
	for _, hop := range in {
		id := oneShotHopKey(home, hop)
		if completed[id] {
			sentAddresses[hop.Address] = true
		}
	}
	var selected []Hop
	for _, hop := range in {
		id := oneShotHopKey(home, hop)
		if pending[id] && allowed[id] && !sentAddresses[hop.Address] {
			sentAddresses[hop.Address] = true
			selected = append(selected, hop)
			delete(pending, id)
		}
	}
	missing := len(pending) != 0
	return selected, missing
}

func oneShotHopKey(home string, hop Hop) string {
	identity := []string{hop.Key, hop.Kind, hop.ID, hop.Root, hop.Sub, hop.Address, hop.binding}
	// The origin/fallback file route and the built-in inbox write the same
	// physical file. The root also distinguishes Hermes' implicit HOME.
	if hop.Address == inboxAddress {
		identity = []string{inboxAddress, home}
	} else if hop.Kind == "hermes" && hop.Root == "" {
		identity[3] = home
	}
	raw, _ := json.Marshal(identity)
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func oneShotHermesAck(home string, msg Message, hop Hop, seq int) bool {
	if hop.Kind != "hermes" {
		return false
	}
	root := hop.Root
	if root == "" {
		root = home
	}
	body, ids := compactQuestionWake(hop.Sub, msg.QuestionID, msg.Objective, seq)
	return hermesAckCovers(root, hop.Sub, ids[0], inboundDigest(body))
}
