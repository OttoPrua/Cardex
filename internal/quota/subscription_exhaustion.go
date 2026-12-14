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
	Fingerprint string    `json:"fingerprint"`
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
	if ch.Runner != model.RunnerGrok || at.IsZero() {
		return nil
	}
	fp := MappingFingerprint(ch, "grok")
	old := readExhaustion(home, ch.ID)
	if old.Fingerprint == fp && !at.After(old.ObservedAt) {
		return nil
	}
	return writeSubscriptionRecord(exhaustionPath(home, ch.ID), ".exhaustion-*", exhaustionHold{fp, at})
}

func GrokExhaustion(home string, ch model.Channel, s SubscriptionSignal) (active, recovered bool) {
	if ch.Runner != model.RunnerGrok {
		return false, false
	}
	h := readExhaustion(home, ch.ID)
	if h.ObservedAt.IsZero() || h.Fingerprint != MappingFingerprint(ch, "grok") {
		return false, false
	}
	if s.State == SignalUsable && s.Provider == "grok" && s.CapturedAt.After(h.ObservedAt) && s.Floor != nil && *s.Floor > 0 {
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
