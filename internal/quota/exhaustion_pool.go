package quota

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	Scope      string               `json:"scope"`
	At         time.Time            `json:"at"`
	Reset      time.Time            `json:"reset,omitzero"`
	RetryAfter time.Time            `json:"retry_after,omitzero"`
	Empty      bool                 `json:"empty"`
	Suspect    *suspectedExhaustion `json:"suspect,omitempty"`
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
	return ExhaustionPool{channelUsageSource(ch.Runner), SubscriptionKey("", ch.ID), ""}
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

func modelExhaustionScope(_ ExhaustionPool, name string) string {
	if strings.TrimSpace(name) == "" {
		return "*"
	}
	return modelScope(name)
}

func windowExhaustionScope(pool ExhaustionPool, w SubscriptionWindow) (string, bool) {
	if strings.TrimSpace(w.ID) == "" {
		return "", false
	}
	tokens := windowModelTokens(pool.Provider, w)
	if len(tokens) == 0 {
		return "*", true
	}
	return "group:" + strings.Join(tokens, ","), true
}

func modelFamily(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if i := strings.IndexAny(name, "-:/_."); i >= 0 {
		name = name[:i]
	}
	return name
}

func genericWindow(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "primary", "secondary", "tertiary":
		return true
	}
	return false
}

func genericLabelToken(tok string) bool {
	switch tok {
	case "quota", "usage", "limit", "limits", "window", "session", "rate", "plan", "subscription",
		"weekly", "week", "weeks", "daily", "day", "days", "monthly", "month", "months",
		"hourly", "hour", "hours", "hr", "hrs", "minute", "minutes", "min", "mins",
		"second", "seconds", "sec", "secs", "h", "d", "m", "s", "w",
		"primary", "secondary", "tertiary", "extra", "summary", "credits", "credit", "balance",
		"model", "models", "all", "total", "and", "or", "for", "of", "the", "per",
		"five", "seven", "one", "two", "three", "four", "six", "eight", "nine", "ten":
		return true
	}
	return false
}

func numericCadenceToken(tok string) bool {
	if tok == "" || tok[0] < '0' || tok[0] > '9' {
		return false
	}
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	switch tok[i:] {
	case "", "h", "hr", "hrs", "d", "m", "min", "mins", "s", "sec", "secs", "w", "wk", "wks":
		return true
	}
	return false
}

func windowModelTokens(provider string, w SubscriptionWindow) []string {
	var sources []string
	if strings.TrimSpace(w.Name) != "" {
		sources = append(sources, w.Name)
	}
	if !genericWindow(w.ID) && strings.TrimSpace(w.ID) != "" {
		sources = append(sources, w.ID)
	}
	var tokens []string
	for _, value := range sources {
		for _, token := range strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
			return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
		}) {
			if token == "" || genericLabelToken(token) || numericCadenceToken(token) {
				continue
			}
			if !slices.Contains(tokens, token) {
				tokens = append(tokens, token)
			}
		}
	}
	if prov := strings.ToLower(strings.TrimSpace(provider)); prov != "" && len(tokens) > 1 {
		filtered := slices.DeleteFunc(slices.Clone(tokens), func(t string) bool { return t == prov })
		if len(filtered) > 0 {
			tokens = filtered
		}
	}
	slices.Sort(tokens)
	return tokens
}

func isWholePoolWindow(provider string, w SubscriptionWindow) bool {
	return len(windowModelTokens(provider, w)) == 0
}

func windowMatchesModel(provider string, w SubscriptionWindow, name string) bool {
	tokens := windowModelTokens(provider, w)
	if len(tokens) == 0 {
		return true
	}
	trimmed := strings.ToLower(strings.TrimSpace(name))
	family := modelFamily(name)
	if family == "" && trimmed == "" {
		return false
	}
	return (family != "" && slices.Contains(tokens, family)) || (trimmed != "" && slices.Contains(tokens, trimmed))
}

func tokensSubset(sub, sup []string) bool {
	if len(sub) == 0 {
		return false
	}
	for _, tok := range sub {
		if tok == "" {
			continue
		}
		if !slices.Contains(sup, tok) {
			return false
		}
	}
	return true
}

func runtimeMatchesWindow(provider, scope string, w SubscriptionWindow) bool {
	if scope == "*" {
		return isWholePoolWindow(provider, w)
	}
	if scope == "window:"+w.ID {
		return true
	}
	if strings.HasPrefix(scope, "model:") {
		return windowMatchesModel(provider, w, strings.TrimPrefix(scope, "model:"))
	}
	if strings.HasPrefix(scope, "group:") {
		wTokens := windowModelTokens(provider, w)
		if len(wTokens) == 0 {
			return true
		}
		return tokensSubset(strings.Split(strings.TrimPrefix(scope, "group:"), ","), wTokens)
	}
	if strings.HasPrefix(scope, "window:") {
		oldTokens := windowModelTokens(provider, SubscriptionWindow{ID: strings.TrimPrefix(scope, "window:")})
		wTokens := windowModelTokens(provider, w)
		if len(oldTokens) == 0 {
			return len(wTokens) == 0
		}
		if len(wTokens) == 0 {
			return true
		}
		return tokensSubset(oldTokens, wTokens)
	}
	return false
}

func putPoolObservation(records map[string]exhaustionObservation, id string, observation exhaustionObservation) bool {
	if observation.At.IsZero() || !observation.At.After(records["clear"].At) || !observation.At.After(records[id].At) {
		return false
	}
	records[id] = observation
	return true
}

const ExhaustionRecheckCooldown = 5 * time.Minute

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
	observation := exhaustionObservation{Scope: scope, At: at, Reset: reset, Empty: true}
	if reset.IsZero() && !at.IsZero() {
		observation.RetryAfter = at.Add(ExhaustionRecheckCooldown)
	}
	if !putPoolObservation(records, "runtime:"+scope, observation) {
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

func ObserveBillingExhaustion(home string, ch model.Channel, snapshot Subscription, now time.Time, maxAge time.Duration) error {
	pool := PoolForChannel(home, ch)
	if pool.Mapping == "" || snapshot.Provider != pool.Provider ||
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
	healthyRuntime := map[string]bool{}
	datedEmptyRuntime := map[string]bool{}
	updatedWindows := map[string]bool{}
	var appliedWindows []SubscriptionWindow
	for _, w := range snapshot.Windows {
		scope, ok := windowExhaustionScope(pool, w)
		if !ok || !knownWindow(w, now) {
			continue
		}
		stale := false
		for id, observation := range records {
			if !strings.HasPrefix(id, "runtime:") || !runtimeMatchesWindow(pool.Provider, observation.Scope, w) {
				continue
			}
			if !snapshot.CapturedAt.After(observation.At) {
				stale = true
				break
			}
		}
		if stale {
			continue
		}
		winKey := "window:" + w.ID
		updatedWindows[winKey] = true
		empty := *w.Remaining == 0
		observation := exhaustionObservation{Scope: scope, At: snapshot.CapturedAt, Reset: w.ResetAt, Empty: empty}
		if empty && w.ResetAt.IsZero() {
			observation.RetryAfter = snapshot.CapturedAt.Add(ExhaustionRecheckCooldown)
		}
		if putPoolObservation(records, winKey, observation) {
			changed = true
			appliedWindows = append(appliedWindows, w)
		}
		for id, runtime := range records {
			if !strings.HasPrefix(id, "runtime:") || !runtimeMatchesWindow(pool.Provider, runtime.Scope, w) ||
				!snapshot.CapturedAt.After(runtime.At) {
				continue
			}
			if prior, seen := healthyRuntime[runtime.Scope]; !seen || prior {
				healthyRuntime[runtime.Scope] = !empty
			}
			if empty && !w.ResetAt.IsZero() {
				datedEmptyRuntime[runtime.Scope] = true
			}
		}
	}
	for scope, positive := range healthyRuntime {
		id := "runtime:" + scope
		if positive || (datedEmptyRuntime[scope] && records[id].Empty && records[id].Reset.IsZero()) {
			changed = putPoolObservation(records, id, exhaustionObservation{Scope: scope, At: snapshot.CapturedAt}) || changed
		}
	}
	for id, observation := range records {
		// A named window can replace a summary slot only with evidence they
		// describe the same model group and reset cycle.
		if !strings.HasPrefix(id, "window:") || !genericWindow(strings.TrimPrefix(id, "window:")) ||
			updatedWindows[id] || !observation.Empty || observation.Reset.IsZero() ||
			!strings.HasPrefix(observation.Scope, "group:") || !snapshot.CapturedAt.After(observation.At) {
			continue
		}
		matched, healthy := false, true
		for _, w := range appliedWindows {
			scope, _ := windowExhaustionScope(pool, w)
			if genericWindow(w.ID) || scope != observation.Scope || !w.ResetAt.Equal(observation.Reset) {
				continue
			}
			matched = true
			healthy = healthy && *w.Remaining > 0
		}
		if matched && healthy {
			changed = putPoolObservation(records, id, exhaustionObservation{Scope: observation.Scope, At: snapshot.CapturedAt}) || changed
		}
	}
	for id, observation := range records {
		s := observation.Suspect
		if s == nil || s.Confirmed || !snapshot.CapturedAt.After(observation.At) {
			continue
		}
		matched, healthy := false, true
		for _, w := range snapshot.Windows {
			if !knownWindow(w, now) || !runtimeMatchesWindow(pool.Provider, modelScope(s.Model), w) {
				continue
			}
			matched = true
			healthy = healthy && *w.Remaining > 0
		}
		if matched && healthy {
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
		if !o.Empty {
			continue
		}
		active := o.Reset.After(now)
		if o.Reset.IsZero() {
			retryAfter := o.RetryAfter
			if retryAfter.IsZero() && !o.At.IsZero() {
				retryAfter = o.At.Add(ExhaustionRecheckCooldown)
			}
			active = retryAfter.After(now)
		}
		if active {
			if scopes == nil {
				scopes = ExhaustionScopes{}
			}
			scopes[o.Scope] = true
		}
	}
	return scopes
}

func (s ExhaustionScopes) Blocks(pool ExhaustionPool, modelName string) bool {
	if s["*"] || s[modelExhaustionScope(pool, modelName)] {
		return true
	}
	trimmed := strings.ToLower(strings.TrimSpace(modelName))
	family := modelFamily(modelName)
	if family != "" && s[family] {
		return true
	}
	for scope := range s {
		if strings.HasPrefix(scope, "group:") {
			if family == "" && trimmed == "" {
				continue
			}
			for _, token := range strings.Split(strings.TrimPrefix(scope, "group:"), ",") {
				if token != "" && (token == family || token == trimmed) {
					return true
				}
			}
			continue
		}
		if !strings.HasPrefix(scope, "window:") {
			continue
		}
		w := SubscriptionWindow{ID: strings.TrimPrefix(scope, "window:")}
		if isWholePoolWindow(pool.Provider, w) || (trimmed != "" && windowMatchesModel(pool.Provider, w, modelName)) {
			return true
		}
	}
	return false
}
