package quota

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

type SubscriptionRuleHold struct {
	Key         string    `json:"key"`
	Fingerprint string    `json:"fingerprint"`
	Source      string    `json:"source"`
	Window      string    `json:"window"`
	Period      string    `json:"period,omitempty"`
	Remaining   float64   `json:"remaining"`
	CapturedAt  time.Time `json:"captured_at"`
	ResetAt     time.Time `json:"reset_at"`
}

func subscriptionRuleHoldPath(home, key string) string {
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("rule-hold-%x.json", sha256.Sum256([]byte(key))))
}

func ReadSubscriptionRuleHold(home, key string) *SubscriptionRuleHold {
	f, err := os.Open(subscriptionRuleHoldPath(home, key))
	if err != nil {
		return nil
	}
	defer f.Close()
	var hold SubscriptionRuleHold
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &hold) != nil || hold.Key != key ||
		hold.Remaining < 0 || hold.Remaining > 1 || hold.CapturedAt.IsZero() {
		return nil
	}
	return &hold
}

func WriteSubscriptionRuleHold(home, key string, hold *SubscriptionRuleHold) error {
	path := subscriptionRuleHoldPath(home, key)
	if hold != nil {
		return writeSubscriptionRecord(path, ".rule-hold-*", hold)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
