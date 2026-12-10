package quota

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

type RedlineHold struct {
	Key         string    `json:"key"`
	Provider    string    `json:"provider"`
	Fingerprint string    `json:"fingerprint"`
	Window      string    `json:"window"`
	Floor       float64   `json:"floor"`
	Redline     float64   `json:"redline"`
	ResetAt     time.Time `json:"reset_at"`
	CapturedAt  time.Time `json:"captured_at"`
	HeldAt      time.Time `json:"held_at"`
}

type RedlineEval struct {
	Active            bool
	Source            string
	ShouldPersistHold bool
	ShouldClearHold   bool
	Until             time.Time
}

func EvaluateRedline(sig SubscriptionSignal, hold *RedlineHold, confirm *MappingConfirmation, ch model.Channel, effRedline float64, now time.Time) RedlineEval {
	if effRedline <= 0 {
		return RedlineEval{}
	}
	if sig.State == SignalUsable && sig.Floor != nil {
		if *sig.Floor <= effRedline {
			return RedlineEval{Active: true, Source: "live", ShouldPersistHold: !sig.FloorReset.IsZero() && sig.FloorReset.After(now), Until: sig.FloorReset}
		}
		return RedlineEval{ShouldClearHold: hold != nil && sig.CapturedAt.After(hold.CapturedAt)}
	}
	if hold == nil {
		return RedlineEval{}
	}
	if !hold.ResetAt.After(now) {
		return RedlineEval{ShouldClearHold: true}
	}
	key := SubscriptionKey(ch.SourceGroup, ch.ID)
	if hold.Key == key && IsSubscriptionProvider(hold.Provider) &&
		mappingDecision(confirm, key, hold.Provider, ch) == "" && hold.Fingerprint == confirm.Fingerprint &&
		hold.Floor >= 0 && hold.Floor <= 1 && hold.Floor <= effRedline {
		return RedlineEval{Active: true, Source: "persisted_hold", Until: hold.ResetAt}
	}
	return RedlineEval{}
}

func redlineHoldPath(home, key string) string {
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("redline-hold-%x.json", sha256.Sum256([]byte(key))))
}

func SaveRedlineHold(home string, hold RedlineHold) error {
	return writeSubscriptionRecord(redlineHoldPath(home, hold.Key), ".redline-hold-*", hold)
}

func ReadRedlineHold(home, key string) (*RedlineHold, error) {
	f, err := os.Open(redlineHoldPath(home, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	var hold RedlineHold
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &hold) != nil || hold.Key != key || key == "" {
		return nil, errors.New("invalid subscription redline hold")
	}
	return &hold, nil
}

func DeleteRedlineHold(home, key string) error {
	err := os.Remove(redlineHoldPath(home, key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
