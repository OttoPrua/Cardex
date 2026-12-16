package quota

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

type ExhaustionPool struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Mapping  string `json:"mapping,omitempty"`
}

type exhaustionObservation struct {
	Scope   string               `json:"scope"`
	At      time.Time            `json:"at"`
	Reset   time.Time            `json:"reset,omitempty"`
	Empty   bool                 `json:"empty"`
	Suspect *suspectedExhaustion `json:"suspect,omitempty"`
}

func PoolForChannel(home string, ch model.Channel) ExhaustionPool {
	key := SubscriptionKey(ch.SourceGroup, ch.ID)
	m, err := readMappingConfirmation(home, key)
	if err == nil && m != nil && mappingDecision(m, key, m.Provider, ch) == "" {
		return ExhaustionPool{m.Provider, key, m.poolIdentity()}
	}
	return ChannelExhaustionPool(ch)
}

func ChannelExhaustionPool(ch model.Channel) ExhaustionPool {
	provider := string(ch.Runner)
	if ch.Runner == model.RunnerAGY {
		provider = "antigravity"
	}
	return ExhaustionPool{provider, SubscriptionKey("", ch.ID), ""}
}

func (p ExhaustionPool) Identity() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(p.Provider+"\x00"+p.Key+"\x00"+p.Mapping)))
}

func exhaustionPoolPath(home string, pool ExhaustionPool) string {
	return filepath.Join(home, "subscription-usage", "pool-"+pool.Identity()+".json")
}

func readPool(home string, pool ExhaustionPool) (map[string]exhaustionObservation, error) {
	records := map[string]exhaustionObservation{}
	f, err := os.Open(exhaustionPoolPath(home, pool))
	if errors.Is(err, os.ErrNotExist) {
		return records, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	err = json.NewDecoder(io.LimitReader(f, subscriptionMaxBytes)).Decode(&records)
	if err != nil {
		return nil, err
	}
	if records == nil {
		return nil, errors.New("invalid exhaustion pool")
	}
	return records, nil
}

func modelExhaustionScope(pool ExhaustionPool, name string) string {
	if pool.Provider != "antigravity" {
		return "*"
	}
	name = strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasPrefix(name, "gemini"):
		return "gemini"
	case strings.HasPrefix(name, "claude"), strings.HasPrefix(name, "gpt"):
		return "3p"
	default:
		return "model:" + name
	}
}

func windowExhaustionScope(pool ExhaustionPool, id string) (string, bool) {
	if pool.Provider != "antigravity" {
		return "*", true
	}
	switch id {
	case "antigravity-quota-summary-gemini-weekly", "antigravity-quota-summary-gemini-5h limit", "antigravity-quota-summary-gemini-5h", "primary":
		return "gemini", true
	case "antigravity-quota-summary-3p-weekly", "antigravity-quota-summary-3p-5h", "secondary":
		return "3p", true
	default:
		return "", false
	}
}

func agyWindowPoolKey(scope string, w SubscriptionWindow) string {
	if w.Period == "5h" || w.WindowMinutes == 300 || strings.Contains(w.ID, "-5h") {
		return scope + ":5h"
	}
	return scope
}

func putPoolObservation(records map[string]exhaustionObservation, id string, observation exhaustionObservation) bool {
	if observation.At.IsZero() || !observation.At.After(records["clear"].At) || !observation.At.After(records[id].At) {
		return false
	}
	records[id] = observation
	return true
}

// Pool writers must hold the store's write transaction across read and rename.
func ObserveRuntimeExhaustion(home string, pool ExhaustionPool, name string, at, reset time.Time) error {
	return observeRuntimeExhaustion(home, pool, modelExhaustionScope(pool, name), at, reset, false)
}

func ObserveModelExhaustion(home string, pool ExhaustionPool, name string, at, reset time.Time) error {
	return observeRuntimeExhaustion(home, pool, modelScope(name), at, reset, !reset.IsZero())
}

func modelScope(name string) string {
	return "model:" + strings.ToLower(strings.TrimSpace(name))
}

func observeRuntimeExhaustion(home string, pool ExhaustionPool, scope string, at, reset time.Time, replaceRecheck bool) error {
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	recheckKey := "suspect:" + scope
	if prev := records[recheckKey]; replaceRecheck && at.Before(prev.At) {
		if prev.Suspect == nil || !prev.Suspect.Confirmed || !reset.After(prev.At) {
			return nil
		}
	}
	if !putPoolObservation(records, "runtime:"+scope, exhaustionObservation{Scope: scope, At: at, Reset: reset, Empty: true}) {
		return nil
	}
	if replaceRecheck {
		delete(records, recheckKey)
	}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

func ObserveSnapshotExhaustion(home string, ch model.Channel, snapshot Subscription, now time.Time, maxAge time.Duration) error {
	pool := PoolForChannel(home, ch)
	snapshot = snapshot.currentWithAge(now, effectiveSignalMaxAge(maxAge))
	if pool.Mapping == "" || pool.Provider != snapshot.Provider || snapshot.State != "known" {
		return nil
	}
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	if !applyPoolSnapshot(records, pool, snapshot, now) {
		return nil
	}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

func ObserveGrokBillingExhaustion(home string, ch model.Channel, snapshot Subscription, now time.Time, maxAge time.Duration) error {
	pool := PoolForChannel(home, ch)
	if pool.Mapping == "" || pool.Provider != "grok" || snapshot.Provider != pool.Provider ||
		!subscriptionSource(snapshot.Provider, snapshot.Source) ||
		!subscriptionFresh(snapshot.CapturedAt, now, effectiveSignalMaxAge(maxAge)) {
		return nil
	}
	var reset time.Time
	for _, w := range snapshot.Windows {
		if w.ID == "primary" && knownWindow(w, now) {
			reset = w.ResetAt
		}
	}
	return ObserveRuntimeExhaustion(home, pool, "", snapshot.CapturedAt, reset)
}

func applyPoolSnapshot(records map[string]exhaustionObservation, pool ExhaustionPool, snapshot Subscription, now time.Time) bool {
	changed := false
	healthy := map[string]bool{}
	datedEmpty := map[string]bool{}
	canonical := map[string]bool{}
	if pool.Provider == "antigravity" {
		for _, w := range snapshot.Windows {
			scope, ok := windowExhaustionScope(pool, w.ID)
			if ok && strings.HasPrefix(w.ID, "antigravity-quota-summary-") && knownWindow(w, now) {
				canonical[agyWindowPoolKey(scope, w)] = true
			}
		}
	}
	for _, w := range snapshot.Windows {
		scope, ok := windowExhaustionScope(pool, w.ID)
		if !ok || w.ID == "" || !knownWindow(w, now) {
			continue
		}
		id := w.ID
		if pool.Provider == "antigravity" {
			id = agyWindowPoolKey(scope, w)
			if canonical[id] && !strings.HasPrefix(w.ID, "antigravity-quota-summary-") {
				continue
			}
		}
		if !snapshot.CapturedAt.After(records["runtime:"+scope].At) {
			continue
		}
		empty := *w.Remaining == 0
		if prior, seen := healthy[scope]; !seen || prior {
			healthy[scope] = !empty
		}
		if putPoolObservation(records, "window:"+id, exhaustionObservation{Scope: scope, At: snapshot.CapturedAt, Reset: w.ResetAt, Empty: empty}) {
			changed = true
			if empty && !w.ResetAt.IsZero() {
				datedEmpty[scope] = true
			}
		}
	}
	for scope, positive := range healthy {
		id := "runtime:" + scope
		if positive || (datedEmpty[scope] && records[id].Empty && records[id].Reset.IsZero()) {
			changed = putPoolObservation(records, id, exhaustionObservation{Scope: scope, At: snapshot.CapturedAt}) || changed
		}
	}
	for id, observation := range records {
		s := observation.Suspect
		if s != nil && !s.Confirmed && healthy[modelExhaustionScope(pool, s.Model)] && snapshot.CapturedAt.After(observation.At) {
			records[id] = exhaustionObservation{At: snapshot.CapturedAt}
			changed = true
		}
	}
	return changed
}

func ClearExhaustionPool(home string, pool ExhaustionPool, now time.Time) error {
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	for _, observation := range records {
		if observation.At.After(now) {
			now = observation.At
		}
	}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", map[string]exhaustionObservation{"clear": {At: now}})
}

type ExhaustionScopes map[string]bool

func ActiveExhaustion(home string, pool ExhaustionPool, now time.Time) ExhaustionScopes {
	records, _ := readPool(home, pool)
	return activePoolScopes(records, now)
}

func activePoolScopes(records map[string]exhaustionObservation, now time.Time) ExhaustionScopes {
	var scopes ExhaustionScopes
	for _, o := range records {
		if o.Empty && (o.Reset.IsZero() || o.Reset.After(now)) {
			if scopes == nil {
				scopes = ExhaustionScopes{}
			}
			scopes[o.Scope] = true
		}
	}
	return scopes
}

func (s ExhaustionScopes) Blocks(pool ExhaustionPool, modelName string) bool {
	return s[modelScope(modelName)] || s[modelExhaustionScope(pool, modelName)]
}
