package quota

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const GrokBalanceExhausted = "grok_build_balance_exhausted"

type exhaustionHold struct {
	Fingerprint     string    `json:"fingerprint"`
	ObservedAt      time.Time `json:"observed_at"`
	LegacyCollected *struct {
		ConfirmedAt time.Time `json:"confirmed_at"`
		ObservedAt  time.Time `json:"observed_at"`
	} `json:"collected,omitempty"`
}

type collectedExhaustion struct {
	MappingID  string    `json:"mapping_id"`
	ObservedAt time.Time `json:"observed_at"`
}

func exhaustionPath(home, channel string) string {
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("exhaustion-%x.json", sha256.Sum256([]byte(channel))))
}

func collectedExhaustionPath(home, channel string) string {
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("collected-exhaustion-%x.json", sha256.Sum256([]byte(channel))))
}

func readExhaustion[T any](path string) T {
	var h T
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &h) != nil {
		var zero T
		return zero
	}
	return h
}

func ObserveGrokBillingExhaustion(home string, ch model.Channel, snapshot Subscription, now time.Time, maxAge time.Duration) error {
	return ObserveBillingExhaustion(home, ch, snapshot, now, maxAge)
}

func SaveGrokExhaustion(home string, ch model.Channel, at time.Time) error {
	if ch.Runner != model.RunnerGrok || at.IsZero() {
		return nil
	}
	path := exhaustionPath(home, ch.ID)
	fp := MappingFingerprint(ch, "grok")
	h := readExhaustion[exhaustionHold](path)
	if h.Fingerprint != fp {
		h = exhaustionHold{Fingerprint: fp}
	}
	if !at.After(h.ObservedAt) {
		return nil
	}
	h.ObservedAt = at
	return writeSubscriptionRecord(path, ".exhaustion-*", h)
}

func SaveCollectedGrokExhaustion(home string, ch model.Channel, at time.Time, mapping MappingConfirmation) error {
	if ch.Runner != model.RunnerGrok || at.IsZero() || mappingDecision(&mapping, SubscriptionKey(ch.SourceGroup, ch.ID), "grok", ch) != "" {
		return nil
	}
	path := collectedExhaustionPath(home, ch.ID)
	id := mapping.grokHoldIdentity()
	if old := readExhaustion[collectedExhaustion](path); old.MappingID == id && !at.After(old.ObservedAt) {
		return nil
	}
	return writeSubscriptionRecord(path, ".exhaustion-*", collectedExhaustion{MappingID: id, ObservedAt: at})
}

func GrokExhaustion(home string, ch model.Channel, s SubscriptionSignal) (active, recovered bool) {
	if ch.Runner != model.RunnerGrok {
		return false, false
	}
	h := readExhaustion[exhaustionHold](exhaustionPath(home, ch.ID))
	if h.Fingerprint != MappingFingerprint(ch, "grok") {
		h = exhaustionHold{}
	}
	at := h.ObservedAt
	collected := readExhaustion[collectedExhaustion](collectedExhaustionPath(home, ch.ID))
	if collected.ObservedAt.After(at) || h.LegacyCollected != nil && h.LegacyCollected.ObservedAt.After(at) {
		key := SubscriptionKey(ch.SourceGroup, ch.ID)
		m, err := readMappingConfirmation(home, key)
		if err == nil && mappingDecision(m, key, "grok", ch) == "" {
			id := m.grokHoldIdentity()
			if collected.MappingID == id && collected.ObservedAt.After(at) {
				at = collected.ObservedAt
			}
			if old := h.LegacyCollected; old != nil && old.ConfirmedAt.UTC().Format(time.RFC3339Nano) == id && old.ObservedAt.After(at) {
				at = old.ObservedAt
			}
		}
	}
	if at.IsZero() {
		return false, false
	}
	if s.State == SignalUsable && s.Provider == "grok" && s.CapturedAt.After(at) && s.Floor != nil && *s.Floor > 0 {
		return false, true
	}
	return true, false
}

func ClearGrokExhaustion(home, channel string) error {
	for _, path := range []string{exhaustionPath(home, channel), collectedExhaustionPath(home, channel)} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
