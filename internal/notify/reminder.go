package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// reminderReadError is an I/O failure reading an existing ledger.
// A missing file is an empty book. A format fault is not this error.
type reminderReadError struct{ err error }

func (e *reminderReadError) Error() string { return e.err.Error() }
func (e *reminderReadError) Unwrap() error { return e.err }

// reminderFile is the per-home bookkeeping a new process reloads.
type reminderFile struct {
	Questions map[string]reminderRecord `json:"questions"`
}

type reminderRecord struct {
	AtUnixNano  int64                          `json:"at_unix_nano"`
	GapNS       int64                          `json:"gap_ns"`
	WakeSeq     int                            `json:"wake_seq"`
	WakeID      string                         `json:"wake_id"`
	Digest      string                         `json:"digest"`
	WakeRoot    string                         `json:"wake_root,omitempty"`
	WakeSub     string                         `json:"wake_sub,omitempty"`
	WakeKey     string                         `json:"wake_key,omitempty"`
	Hops        []hermesHopRecord              `json:"hermes_hops,omitempty"`
	Completed   map[string]bool                `json:"completed,omitempty"`
	Retries     map[string]transportRetry      `json:"retries,omitempty"`
	Delivered   map[string]bool                `json:"delivered,omitempty"`
	SendCounts  map[string]int                 `json:"send_counts,omitempty"`
	LastSentAt  map[string]int64               `json:"last_sent_at,omitempty"`
	Legacy      bool                           `json:"legacy_history,omitempty"`
	Codex       map[string]legacyCodexProgress `json:"codex,omitempty"`
	CodexBudget *legacyCodexProgress           `json:"codex_budget,omitempty"`
}

type legacyCodexProgress struct {
	At          time.Time     `json:"at,omitzero"`
	AttemptedAt time.Time     `json:"attempted_at,omitzero"`
	Gap         time.Duration `json:"gap_ns,omitempty"`
	RetryGap    time.Duration `json:"retry_gap_ns,omitempty"`
	Delivered   bool          `json:"delivered,omitempty"`
}

type hermesHopRecord struct {
	Key      string `json:"key"`
	Root     string `json:"root,omitempty"`
	Sub      string `json:"sub,omitempty"`
	WakeID   string `json:"wake_id"`
	Digest   string `json:"digest"`
	Seq      int    `json:"seq"`
	OriginID string `json:"origin_id,omitempty"`
}

func reminderPath(home string) string {
	return filepath.Join(home, "notify", "reminders.json")
}

func StartedQuestionDeliveries(home string) (map[string]bool, error) {
	all, err := readReminders(home)
	started := make(map[string]bool, len(all.Questions))
	for id := range all.Questions {
		started[id] = true
	}
	return started, err
}

func loadReminder(home, id string) (deliveryState, bool, error) {
	if strings.TrimSpace(home) == "" {
		return deliveryState{}, false, nil
	}
	all, err := readReminders(home)
	rec, ok := all.Questions[id]
	if !ok {
		return deliveryState{}, false, err
	}
	return stateFromRecord(rec), true, err
}

func saveReminder(home, id string, st deliveryState) error {
	if strings.TrimSpace(home) == "" {
		return nil
	}
	all, err := readReminders(home)
	// A failed read is not an empty book. Leave the existing file in place.
	if err != nil {
		var readErr *reminderReadError
		if errors.As(err, &readErr) {
			return err
		}
	}
	if all.Questions == nil {
		all.Questions = map[string]reminderRecord{}
	}
	all.Questions[id] = recordFromState(st)
	return writeReminders(home, all)
}

// readReminders loads the ledger. A missing file is an empty book.
// An I/O error reading an existing file is not an empty book: callers must
// not replace that file. A format fault returns the records that still
// parsed, plus a diagnostic. Callers deliver anyway and merge new records
// onto the ones that parsed.
func readReminders(home string) (reminderFile, error) {
	raw, err := os.ReadFile(reminderPath(home))
	if err != nil {
		if os.IsNotExist(err) {
			return reminderFile{}, nil
		}
		return reminderFile{}, &reminderReadError{err: fmt.Errorf("notify: reminders.json: %w", err)}
	}
	return decodeReminders(raw)
}

func decodeReminders(raw []byte) (reminderFile, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return reminderFile{}, fmt.Errorf("notify: reminders.json is empty")
	}
	var doc struct {
		Questions json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return reminderFile{}, fmt.Errorf("notify: reminders.json: %w", err)
	}
	qs := bytes.TrimSpace(doc.Questions)
	if len(qs) == 0 || bytes.Equal(qs, []byte("null")) {
		return reminderFile{}, nil
	}
	var rawQuestions map[string]json.RawMessage
	if err := json.Unmarshal(qs, &rawQuestions); err != nil {
		return reminderFile{}, fmt.Errorf("notify: reminders.json questions: %w", err)
	}
	all := reminderFile{Questions: make(map[string]reminderRecord, len(rawQuestions))}
	ids := make([]string, 0, len(rawQuestions))
	for id := range rawQuestions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var bad []string
	for _, id := range ids {
		var rec reminderRecord
		if err := json.Unmarshal(rawQuestions[id], &rec); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", id, err))
			continue
		}
		all.Questions[id] = rec
	}
	if len(bad) == 0 {
		return all, nil
	}
	return all, fmt.Errorf("notify: reminders.json: %s", strings.Join(bad, "; "))
}

func writeReminders(home string, all reminderFile) error {
	dir := filepath.Join(home, "notify")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".reminders-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, reminderPath(home)); err != nil {
		return err
	}
	ok = true
	return nil
}

func recordFromState(st deliveryState) reminderRecord {
	rec := reminderRecord{
		AtUnixNano: st.at.UnixNano(),
		GapNS:      int64(st.gap),
		WakeSeq:    st.wakeSeq,
		WakeID:     st.wakeID,
		Digest:     st.digest,
		WakeRoot:   st.wakeRoot,
		WakeSub:    st.wakeSub,
		WakeKey:    st.wakeKey,
		Completed:  st.completed,
		Retries:    st.retries,
		Delivered:  st.delivered,
		SendCounts: st.sendCounts,
		LastSentAt: st.lastSentAt,
		Legacy:     st.legacy,
	}
	for _, hop := range st.wakes {
		rec.Hops = append(rec.Hops, hermesHopRecord{
			Key: hop.Key, Root: hop.Root, Sub: hop.Sub,
			WakeID: hop.WakeID, Digest: hop.Digest, Seq: hop.Seq, OriginID: hop.OriginID,
		})
	}
	return rec
}

const legacyRoundsSpent = firstReminderGap << maxQuestionReminders

func stateFromRecord(rec reminderRecord) deliveryState {
	st := deliveryState{
		at:         time.Unix(0, rec.AtUnixNano).UTC(),
		gap:        time.Duration(rec.GapNS),
		wakeSeq:    rec.WakeSeq,
		wakeID:     rec.WakeID,
		digest:     rec.Digest,
		wakeRoot:   rec.WakeRoot,
		wakeSub:    rec.WakeSub,
		wakeKey:    rec.WakeKey,
		completed:  rec.Completed,
		retries:    rec.Retries,
		delivered:  rec.Delivered,
		sendCounts: rec.SendCounts,
		lastSentAt: rec.LastSentAt,
		legacy:     rec.Legacy,
	}
	// Earlier counters could cover different rounds. Without route history,
	// count them conservatively rather than assuming they all overlapped.
	inherit := func(gap time.Duration, at time.Time) {
		if gap > 0 {
			for spent := firstReminderGap; spent <= gap && st.gap < legacyRoundsSpent; spent <<= 1 {
				st.gap = nextBackoff(st.gap)
			}
			if at.After(st.at) {
				st.at = at
			}
		}
	}
	if rec.CodexBudget != nil {
		inherit(rec.CodexBudget.Gap, rec.CodexBudget.At)
	}
	for key, receipt := range rec.Codex {
		inherit(receipt.Gap, receipt.AttemptedAt)
		delivered := receipt.Delivered || receipt.Gap > 0 || st.delivered[key]
		if delivered {
			if st.delivered == nil {
				st.delivered = map[string]bool{}
			}
			st.delivered[key] = true
		}
		if retry := receipt.RetryGap; retry != 0 || (receipt.Gap == 0 && !receipt.AttemptedAt.IsZero()) {
			if st.retries == nil {
				st.retries = map[string]transportRetry{}
			}
			st.retries[key] = transportRetry{
				At: receipt.AttemptedAt, Gap: max(retry, firstReminderGap),
				First: !delivered,
			}
		}
	}
	st.legacy = st.legacy || (st.gap != 0 && rec.Delivered == nil)
	st.legacyFirst = st.legacy && !rec.Legacy &&
		rec.GapNS == firstReminderGap.Nanoseconds() && st.gap == firstReminderGap
	for _, hop := range rec.Hops {
		st.wakes = append(st.wakes, hermesHopWake{
			Key: hop.Key, Root: hop.Root, Sub: hop.Sub,
			WakeID: hop.WakeID, Digest: hop.Digest, Seq: hop.Seq, OriginID: hop.OriginID,
		})
	}
	return st
}

func (st *deliveryState) inheritFirstRoundDestinations(msg Message, hops []Hop) {
	if !st.legacyFirst {
		return
	}
	st.legacyFirst = false
	wakes := st.hermesWakes()
	hermesKeys := map[string]bool{}
	for _, wake := range wakes {
		hermesKeys[wake.Key] = true
	}
	unboundSuccess := false
	for key, completed := range st.completed {
		if completed && key != "inbox" && !hermesKeys[key] {
			unboundSuccess = true
			break
		}
	}
	incompleteWakes := len(wakes) == 0 && (st.wakeSeq != 0 || st.wakeID != "")
	if st.completed["inbox"] {
		if st.delivered == nil {
			st.delivered = map[string]bool{}
		}
		st.delivered[transportKey(Hop{Address: inboxAddress})] = true
	}
	if !unboundSuccess && !incompleteWakes && len(wakes) == 0 {
		st.legacy = false
		return
	}
	for _, hop := range hops {
		key := transportKey(hop)
		if _, known := st.delivered[key]; known {
			continue
		}
		// Non-Hermes completion keys don't contain addresses. Hermes writes
		// leave wakes even without an ack, so those can be ruled out by landing.
		maybeDelivered := unboundSuccess
		if hop.Kind == "hermes" {
			maybeDelivered = incompleteWakes || legacyWakeCouldMatch(msg, hop, wakes)
		}
		if !maybeDelivered {
			if st.delivered == nil {
				st.delivered = map[string]bool{}
			}
			st.delivered[key] = false
		}
	}
}

func legacyWakeCouldMatch(msg Message, hop Hop, wakes []hermesHopWake) bool {
	root := hop.Root
	if strings.TrimSpace(root) == "" {
		root = homeOf(msg)
	}
	profile, session := splitHermesID(hop.ID)
	for _, wake := range wakes {
		if strings.TrimSpace(wake.Root) != "" && wake.Root != root ||
			strings.TrimSpace(wake.Sub) != "" && wake.Sub != hop.Sub {
			continue
		}
		oldProfile, oldSession := splitHermesID(wake.OriginID)
		if wake.OriginID == "" || (oldProfile == profile && oldSession == session) {
			return true
		}
	}
	return false
}
