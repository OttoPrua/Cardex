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
	Fingerprint string               `json:"fingerprint"`
	ObservedAt  time.Time            `json:"observed_at"`
	Collected   *collectedExhaustion `json:"collected,omitempty"`
}

type collectedExhaustion struct {
	ConfirmedAt time.Time `json:"confirmed_at"`
	ObservedAt  time.Time `json:"observed_at"`
}

func exhaustionPath(home, channel string) string {
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("exhaustion-%x.json", sha256.Sum256([]byte(channel))))
}

func readExhaustion(home, channel string) exhaustionHold {
	f, err := os.Open(exhaustionPath(home, channel))
	if err != nil {
		return exhaustionHold{}
	}
	defer f.Close()
	var h exhaustionHold
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &h) != nil {
		return exhaustionHold{}
	}
	return h
}

func SaveGrokExhaustion(home string, ch model.Channel, at time.Time) error {
	return saveGrokExhaustion(home, ch, at, nil)
}

func SaveCollectedGrokExhaustion(home string, ch model.Channel, at time.Time, mapping MappingConfirmation) error {
	if mappingDecision(&mapping, SubscriptionKey(ch.SourceGroup, ch.ID), "grok", ch) != "" {
		return nil
	}
	return saveGrokExhaustion(home, ch, at, &mapping)
}

func saveGrokExhaustion(home string, ch model.Channel, at time.Time, mapping *MappingConfirmation) error {
	if ch.Runner != model.RunnerGrok || at.IsZero() {
		return nil
	}
	fp := MappingFingerprint(ch, "grok")
	h := readExhaustion(home, ch.ID)
	if h.Fingerprint != fp {
		h = exhaustionHold{Fingerprint: fp}
	}
	if mapping != nil {
		if h.Collected != nil && h.Collected.ConfirmedAt.Equal(mapping.ConfirmedAt) && !at.After(h.Collected.ObservedAt) {
			return nil
		}
		h.Collected = &collectedExhaustion{ConfirmedAt: mapping.ConfirmedAt, ObservedAt: at}
	} else {
		if !at.After(h.ObservedAt) {
			return nil
		}
		h.ObservedAt = at
	}
	return writeSubscriptionRecord(exhaustionPath(home, ch.ID), ".exhaustion-*", h)
}

func GrokExhaustion(home string, ch model.Channel, s SubscriptionSignal) (active, recovered bool) {
	if ch.Runner != model.RunnerGrok {
		return false, false
	}
	h := readExhaustion(home, ch.ID)
	if h.Fingerprint != MappingFingerprint(ch, "grok") {
		return false, false
	}
	at := h.ObservedAt
	if h.Collected != nil && h.Collected.ObservedAt.After(at) {
		key := SubscriptionKey(ch.SourceGroup, ch.ID)
		m, err := readMappingConfirmation(home, key)
		if err == nil && mappingDecision(m, key, "grok", ch) == "" && m.ConfirmedAt.Equal(h.Collected.ConfirmedAt) {
			at = h.Collected.ObservedAt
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
	if err := os.Remove(exhaustionPath(home, channel)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
