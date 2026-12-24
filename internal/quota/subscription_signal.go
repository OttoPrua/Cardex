package quota

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

// SignalState is usable only when a fresh, confirmed snapshot has a known window.
type SignalState string

const (
	SignalUsable  SignalState = "usable"
	SignalUnknown SignalState = "unknown"
)

// Unknown reasons. Routing must treat every one of these as no subscription signal.
const (
	ReasonMissing           = "missing"
	ReasonStale             = "stale"
	ReasonUnavailable       = "unavailable"
	ReasonUnsupportedSource = "unsupported_source"
	ReasonReadFailed        = "read_failed"
	ReasonUnconfirmed       = "unconfirmed"
	ReasonMappingChanged    = "mapping_changed"
	ReasonNoKnownWindow     = "no_known_window"
	ReasonProviderMismatch  = "provider_mismatch"
)

// SubscriptionSignal is a read-only view of one channel's imported subscription snapshot.
// Floor is nil when the signal is unknown, including when remaining is merely absent.
// Cycle* is the longest known window that has a future reset. It stays empty unless
// the signal is usable and such a window exists.
type SubscriptionSignal struct {
	Key            string
	Provider       string
	Source         string
	CapturedAt     time.Time
	Age            time.Duration
	State          SignalState
	UnknownWhy     string
	Floor          *float64
	FloorWindow    string
	FloorReset     time.Time
	Windows        []SubscriptionWindow
	CycleWindow    string
	CycleRemaining *float64
	CycleReset     time.Time
	CycleMinutes   int
}

// MappingConfirmation is the confirmed-mapping input for Signal.
type MappingConfirmation struct {
	Key         string    `json:"key"`
	Provider    string    `json:"provider"`
	Fingerprint string    `json:"fingerprint"` // sha256(runner|engine_profile|source_group|provider)
	ConfirmedAt time.Time `json:"confirmed_at"`
	GrokHoldID  string    `json:"grok_hold_id,omitempty"`
	PoolID      string    `json:"pool_id,omitempty"`
}

// readSubscription and readMappingConfirm are the readers LoadSignals uses.
// Tests replace them to count one read per shared key.
var (
	readSubscription   = ReadSubscriptionWithAge
	readMappingConfirm = readMappingConfirmation
)

// Signal derives a subscription signal. It does not read files or infer from credits.
// Precedence: read error, missing snapshot, snapshot state, age, mapping, then known windows.
// maxAge defaults to SubscriptionMaxAge when it is not positive.
// A window is known only when remaining is inside 0..1 and reset is zero or after now.
// Equal remaining uses the earliest reset. Exactly-now and earlier resets do not count.
func Signal(s *Subscription, readErr error, m *MappingConfirmation, ch model.Channel, now time.Time, maxAge time.Duration) SubscriptionSignal {
	sig := SubscriptionSignal{
		Key:   SubscriptionKey(ch.SourceGroup, ch.ID),
		State: SignalUnknown,
	}
	if s != nil {
		sig.Provider = s.Provider
		sig.Source = s.Source
		sig.Windows = cloneWindows(s.Windows)
		if !s.CapturedAt.IsZero() {
			sig.CapturedAt = s.CapturedAt
			sig.Age = now.Sub(s.CapturedAt)
		}
	}
	if readErr != nil {
		sig.UnknownWhy = ReasonReadFailed
		return sig
	}
	if s == nil {
		sig.UnknownWhy = ReasonMissing
		return sig
	}
	if s.State != "known" {
		sig.UnknownWhy = snapshotStateReason(s.State)
		return sig
	}
	maxAge = effectiveSignalMaxAge(maxAge)
	if s.CapturedAt.IsZero() {
		sig.UnknownWhy = ReasonUnavailable
		return sig
	}
	if s.CapturedAt.After(now.Add(time.Minute)) || now.Sub(s.CapturedAt) > maxAge {
		sig.UnknownWhy = ReasonStale
		return sig
	}
	if why := mappingDecision(m, sig.Key, s.Provider, ch); why != "" {
		sig.UnknownWhy = why
		return sig
	}
	best, ok := floorWindow(s.Windows, now)
	if !ok {
		sig.UnknownWhy = ReasonNoKnownWindow
		return sig
	}
	floor := *best.Remaining
	sig.State = SignalUsable
	sig.Floor = &floor
	sig.FloorWindow = best.Name
	sig.FloorReset = best.ResetAt
	if cycle, ok := cycleWindow(s.Windows, now); ok {
		left := *cycle.Remaining
		sig.CycleWindow = cycle.Name
		sig.CycleRemaining = &left
		sig.CycleReset = cycle.ResetAt
		sig.CycleMinutes = cycle.WindowMinutes
	}
	return sig
}

// LoadSignals returns one signal per channel ID. Channels that share a snapshot key
// share one snapshot read and, when that snapshot exists, one confirmation read.
// It creates nothing and does not touch the database.
func LoadSignals(home string, chans []model.Channel, now time.Time, maxAge time.Duration) map[string]SubscriptionSignal {
	signals, _ := loadSignals(home, chans, now, maxAge, false)
	return signals
}

func LoadSignalsWithConfirmations(home string, chans []model.Channel, now time.Time, maxAge time.Duration) (map[string]SubscriptionSignal, map[string]*MappingConfirmation) {
	return loadSignals(home, chans, now, maxAge, true)
}

func loadSignals(home string, chans []model.Channel, now time.Time, maxAge time.Duration, includeMappings bool) (map[string]SubscriptionSignal, map[string]*MappingConfirmation) {
	out := make(map[string]SubscriptionSignal, len(chans))
	mappings := make(map[string]*MappingConfirmation)
	cache := make(map[string]loadedSnapshot, len(chans))
	for _, ch := range chans {
		key := SubscriptionKey(ch.SourceGroup, ch.ID)
		loaded, ok := cache[key]
		if !ok {
			loaded.sub, loaded.err = readSubscription(home, ch.SourceGroup, ch.ID, now, effectiveSignalMaxAge(maxAge))
			if includeMappings || (loaded.err == nil && loaded.sub != nil) {
				loaded.mapping, loaded.mapErr = readMappingConfirm(home, key)
			}
			if loaded.mapErr == nil && loaded.mapping != nil {
				mappings[key] = loaded.mapping
			}
			cache[key] = loaded
		}
		err := loaded.err
		mapping := loaded.mapping
		if err == nil && loaded.sub != nil && loaded.mapErr != nil {
			err = loaded.mapErr
			mapping = nil
		}
		out[ch.ID] = Signal(loaded.sub, err, mapping, ch, now, maxAge)
	}
	return out, mappings
}

type loadedSnapshot struct {
	sub     *Subscription
	err     error
	mapping *MappingConfirmation
	mapErr  error
}

func effectiveSignalMaxAge(maxAge time.Duration) time.Duration {
	if maxAge <= 0 {
		return SubscriptionMaxAge
	}
	return maxAge
}

func snapshotStateReason(state string) string {
	switch state {
	case ReasonMissing, ReasonStale, ReasonUnavailable, ReasonUnsupportedSource, ReasonReadFailed,
		ReasonUnconfirmed, ReasonMappingChanged, ReasonNoKnownWindow, ReasonProviderMismatch:
		return state
	default:
		return ReasonUnavailable
	}
}

// ValidMappingConfirmation reports whether m is a complete confirmation
// matching ch's subscription key, provider (when non-empty, otherwise
// m.Provider), and mapping fingerprint.
func ValidMappingConfirmation(m *MappingConfirmation, ch model.Channel, provider string) bool {
	if m == nil {
		return false
	}
	if provider == "" {
		provider = m.Provider
	}
	return mappingDecision(m, SubscriptionKey(ch.SourceGroup, ch.ID), provider, ch) == ""
}

func mappingDecision(m *MappingConfirmation, key, provider string, ch model.Channel) string {
	if m == nil || m.Key == "" || m.Provider == "" || m.Fingerprint == "" {
		return ReasonUnconfirmed
	}
	if m.Key != key {
		return ReasonMappingChanged
	}
	if provider != m.Provider {
		return ReasonProviderMismatch
	}
	if m.Fingerprint != MappingFingerprint(ch, m.Provider) {
		return ReasonMappingChanged
	}
	return ""
}

func SubscriptionKey(group, channel string) string {
	if strings.TrimSpace(group) != "" {
		return "group:" + group
	}
	return "channel:" + channel
}

func knownWindow(w SubscriptionWindow, now time.Time) bool {
	if w.Remaining == nil || !finite(*w.Remaining) || *w.Remaining < 0 || *w.Remaining > 1 {
		return false
	}
	return w.ResetAt.IsZero() || w.ResetAt.After(now)
}

func floorWindow(windows []SubscriptionWindow, now time.Time) (SubscriptionWindow, bool) {
	found := false
	var best SubscriptionWindow
	for i := range windows {
		w := windows[i]
		if !knownWindow(w, now) {
			continue
		}
		if !found || *w.Remaining < *best.Remaining || (*w.Remaining == *best.Remaining && w.ResetAt.Before(best.ResetAt)) {
			best = w
			found = true
		}
	}
	return best, found
}

// cycleWindow selects the window reset-soon ordering should watch.
// A candidate must be known and have a non-zero reset.
func cycleWindow(windows []SubscriptionWindow, now time.Time) (SubscriptionWindow, bool) {
	var best SubscriptionWindow
	found := false
	for i := range windows {
		w := windows[i]
		if !knownWindow(w, now) || w.ResetAt.IsZero() {
			continue
		}
		if !found || w.WindowMinutes > best.WindowMinutes ||
			(w.WindowMinutes == best.WindowMinutes && w.ResetAt.After(best.ResetAt)) {
			best = w
			found = true
		}
	}
	return best, found
}

func cloneWindows(in []SubscriptionWindow) []SubscriptionWindow {
	if in == nil {
		return nil
	}
	out := make([]SubscriptionWindow, len(in))
	for i, w := range in {
		out[i] = w
		if w.Remaining != nil {
			v := *w.Remaining
			out[i].Remaining = &v
		}
	}
	return out
}

func mappingPath(home, key string) string {
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("confirm-%x.json", sum))
}

func readMappingConfirmation(home, key string) (*MappingConfirmation, error) {
	return readConfirmFile(mappingPath(home, key))
}
