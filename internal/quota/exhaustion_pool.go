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
	Probe      string               `json:"probe,omitempty"`
	Lease      time.Time            `json:"lease,omitzero"`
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
	return readPoolFile(exhaustionPoolPath(home, pool))
}

func readPoolFile(path string) (map[string]exhaustionObservation, error) {
	records := map[string]exhaustionObservation{}
	f, err := os.Open(path)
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
	clauses := windowModelClauses(pool.Provider, w)
	if len(clauses) == 0 {
		return "*", true
	}
	return "group:" + strings.Join(clauses, ","), true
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

func numericCadenceToken(tok, next string) bool {
	i := 0
	for i < len(tok) && tok[i] >= '0' && tok[i] <= '9' {
		i++
	}
	if i == 0 {
		return false
	}
	unit := tok[i:]
	if unit == "" {
		unit = next
	}
	switch unit {
	case "h", "hr", "hrs", "hour", "hours", "d", "day", "days",
		"m", "min", "mins", "minute", "minutes", "s", "sec", "secs", "second", "seconds",
		"w", "wk", "wks", "week", "weeks", "month", "months":
		return true
	}
	return false
}

func modelTokenSeparator(r rune) bool {
	return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
}

func modelTokens(value string) []string {
	return strings.FieldsFunc(strings.ToLower(value), modelTokenSeparator)
}

// Commas separate alternatives in stored group scopes, as in older records.
// A plus joins terms that must all be present in a single model name.
func labelModelClauses(label string) []string {
	var clauses []string
	var terms []string
	emit := func() {
		if len(terms) == 0 {
			return
		}
		slices.Sort(terms)
		clauses = append(clauses, strings.Join(slices.Compact(terms), "+"))
		terms = terms[:0]
	}
	for _, part := range strings.FieldsFunc(label, func(r rune) bool {
		return strings.ContainsRune("/,&|", r)
	}) {
		tokens := modelTokens(part)
		for i, tok := range tokens {
			if tok == "and" || tok == "or" {
				emit()
				continue
			}
			var next string
			if i+1 < len(tokens) {
				next = tokens[i+1]
			}
			if !genericLabelToken(tok) && !numericCadenceToken(tok, next) {
				terms = append(terms, tok)
			}
		}
		emit()
	}
	slices.Sort(clauses)
	return slices.Compact(clauses)
}

func windowModelClauses(provider string, w SubscriptionWindow) []string {
	// Titles describe the model group. A provider-prefixed ID can also carry
	// collector-specific identifiers that are not part of the model name.
	if clauses := labelModelClauses(w.Name); len(clauses) > 0 {
		return clauses
	}
	id := strings.ToLower(strings.TrimSpace(w.ID))
	provider = strings.ToLower(strings.TrimSpace(provider))
	if rest, ok := strings.CutPrefix(id, provider); ok && (rest == "" || strings.IndexFunc(rest, modelTokenSeparator) == 0) {
		id = rest
	}
	return labelModelClauses(id)
}

func groupMatchesTokens(clauses, tokens []string) bool {
	for _, clause := range clauses {
		if clause == "" {
			continue
		}
		matches := true
		for _, term := range strings.Split(clause, "+") {
			if !slices.Contains(tokens, term) {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func runtimeMatchesWindow(provider, scope string, w SubscriptionWindow) bool {
	window := windowModelClauses(provider, w)
	if scope == "*" {
		return len(window) == 0
	}
	if scope == "window:"+w.ID {
		return true
	}
	if name, ok := strings.CutPrefix(scope, "model:"); ok {
		return len(window) == 0 || groupMatchesTokens(window, modelTokens(name))
	}
	var requested []string
	if group, ok := strings.CutPrefix(scope, "group:"); ok {
		requested = strings.Split(group, ",")
	} else if id, ok := strings.CutPrefix(scope, "window:"); ok {
		requested = windowModelClauses(provider, SubscriptionWindow{ID: id})
		if len(requested) == 0 {
			return len(window) == 0
		}
	} else {
		// Older runtime records stored the family directly.
		requested = []string{scope}
	}
	if len(window) == 0 {
		return scope != ""
	}
	for _, clause := range requested {
		if !groupMatchesTokens(window, strings.Split(clause, "+")) {
			return false
		}
	}
	return true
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
	return observeRuntimeExhaustion(home, pool, modelExhaustionScope(pool, name), at, reset, false, "", time.Time{})
}

// ObserveAttemptExhaustion distinguishes a returning probe from delayed
// billing evidence. Only its owner can re-arm a pool despite clock skew.
func ObserveAttemptExhaustion(home string, pool ExhaustionPool, attempt string, at, reset, now time.Time) error {
	return observeRuntimeExhaustion(home, pool, "*", at, reset, false, attempt, now)
}

func ObserveModelExhaustion(home string, pool ExhaustionPool, name string, at, reset time.Time) error {
	return observeRuntimeExhaustion(home, pool, modelScope(name), at, reset, !reset.IsZero(), "", time.Time{})
}

func modelScope(name string) string {
	return "model:" + strings.ToLower(strings.TrimSpace(name))
}

func observeRuntimeExhaustion(home string, pool ExhaustionPool, scope string, at, reset time.Time, replaceRecheck bool, attempt string, now time.Time) error {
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
	id := "runtime:" + scope
	ref := now
	if ref.IsZero() {
		ref = at
	}
	// A window probe can report pool-wide exhaustion. Release its leases
	// in the same write that re-arms the runtime hold.
	returningProbe := false
	if attempt != "" && !at.IsZero() {
		for key, record := range records {
			if record.Probe == attempt {
				returningProbe = true
				record.Probe, record.Lease = "", time.Time{}
				records[key] = record
			}
		}
	}
	prev := records[id]
	keepPrev := prev.Empty && prev.Reset.After(ref) &&
		(reset.IsZero() || (prev.At.After(at) && prev.Reset.After(reset)))
	if returningProbe {
		if !keepPrev {
			if prev.At.After(at) {
				observation.At = prev.At
			}
			if reset.IsZero() {
				if now.After(at) {
					observation.RetryAfter = now.Add(ExhaustionRecheckCooldown)
				}
				if prev.Empty && prev.Reset.IsZero() {
					if prevRetry := prev.retryAt(); prevRetry.After(observation.RetryAfter) {
						observation.RetryAfter = prevRetry
					}
				}
			}
			records[id] = observation
		}
	} else if keepPrev || !putPoolObservation(records, id, observation) {
		return nil
	}
	if effective := records[id]; effective.inCooldown(ref) {
		for key, record := range records {
			if !strings.HasPrefix(key, "window:") || record.Scope != scope || !record.Empty || !record.Reset.IsZero() {
				continue
			}
			if !record.due(ref) && (effective.Reset.IsZero() || record.At.After(effective.At)) {
				continue
			}
			if effective.At.After(record.At) {
				record.At = effective.At
			}
			record.Empty, record.RetryAfter, record.Probe, record.Lease = false, time.Time{}, "", time.Time{}
			records[key] = record
		}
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

const PoolProbeLeaseTTL = 15 * time.Minute

func (o exhaustionObservation) retryAt() time.Time {
	if !o.RetryAfter.IsZero() || o.At.IsZero() {
		return o.RetryAfter
	}
	return o.At.Add(ExhaustionRecheckCooldown)
}

func (o exhaustionObservation) due(now time.Time) bool {
	return o.Empty && o.Reset.IsZero() && !o.retryAt().After(now)
}

func (o exhaustionObservation) inCooldown(now time.Time) bool {
	return o.Empty && (o.Reset.After(now) || o.Reset.IsZero() && o.retryAt().After(now))
}

func activePoolScopes(records map[string]exhaustionObservation, now time.Time) ExhaustionScopes {
	return blockedScopes(records, now, "")
}

func blockedScopes(records map[string]exhaustionObservation, now time.Time, owner string) ExhaustionScopes {
	var scopes ExhaustionScopes
	for _, o := range records {
		if o.inCooldown(now) || (o.due(now) && o.Probe != "" && o.Probe != owner && o.Lease.After(now)) {
			if scopes == nil {
				scopes = ExhaustionScopes{}
			}
			scopes[o.Scope] = true
		}
	}
	return scopes
}

// ActiveExhaustionForAttempt exempts only the caller's own probe records.
// Other overlapping scopes (including newer evidence) still apply.
func ActiveExhaustionForAttempt(home string, pool ExhaustionPool, attempt string, now time.Time) ExhaustionScopes {
	records, _ := readPool(home, pool)
	return blockedScopes(records, now, attempt)
}

// ClaimPoolProbe requires the store write transaction, like other pool writers.
// Match the routed model against every scope before publishing a single rename.
func ClaimPoolProbe(home string, pool ExhaustionPool, name, attempt string, now time.Time) (claimed, held bool, err error) {
	records, err := readPool(home, pool)
	if err != nil {
		return false, false, err
	}
	// Even an explicit pin must not take a due lease while a matching
	// runtime or window hold still prevents automatic probes.
	for _, o := range records {
		if o.inCooldown(now) && (ExhaustionScopes{o.Scope: true}).Blocks(pool, name) {
			return false, false, nil
		}
	}
	for id, o := range records {
		if !o.due(now) || !(ExhaustionScopes{o.Scope: true}).Blocks(pool, name) {
			continue
		}
		if o.Probe != "" && o.Probe != attempt && o.Lease.After(now) {
			return false, true, nil
		}
		if attempt == "" {
			return false, false, errors.New("pool probe requires attempt ID")
		}
		o.Probe, o.Lease = attempt, now.Add(PoolProbeLeaseTTL)
		records[id] = o
		claimed = true
	}
	if !claimed {
		return false, false, nil
	}
	err = writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
	return err == nil, false, err
}

func OwnsPoolProbe(home string, pool ExhaustionPool, attempt string, now time.Time) bool {
	records, _ := readPool(home, pool)
	for _, o := range records {
		if attempt != "" && o.Probe == attempt && o.Lease.After(now) {
			return true
		}
	}
	return false
}

func ReleasePoolProbe(home string, pool ExhaustionPool, attempt string) error {
	return ObservePoolProbeResult(home, pool, attempt, false, time.Time{})
}

func ObservePoolProbeResult(home string, pool ExhaustionPool, attempt string, succeeded bool, now time.Time) error {
	records, err := readPool(home, pool)
	if err != nil || attempt == "" {
		return err
	}
	changed := false
	for id, o := range records {
		if o.Probe != attempt {
			continue
		}
		o.Probe, o.Lease = "", time.Time{}
		if succeeded {
			// Keep a tombstone so an older snapshot cannot resurrect exhaustion.
			if now.After(o.At) {
				o.At = now
			}
			o.Empty, o.RetryAfter = false, time.Time{}
		}
		records[id] = o
		changed = true
	}
	if !changed {
		return nil
	}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

// ReleasePoolProbeAll also covers canceled attempts whose channel was removed
// or remapped after admission. Caller holds the store write transaction.
func ReleasePoolProbeAll(home, attempt string) error {
	if attempt == "" || home == "" {
		return nil
	}
	dir := filepath.Join(home, "subscription-usage")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "pool-") || !strings.HasSuffix(entry.Name(), ".json") || !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		records, err := readPoolFile(path)
		if err != nil {
			result = errors.Join(result, err)
			continue
		}
		changed := false
		for id, o := range records {
			if o.Probe == attempt {
				o.Probe, o.Lease = "", time.Time{}
				records[id] = o
				changed = true
			}
			if s := o.Suspect; s != nil && s.Probe == attempt {
				s.Probe, s.Lease = "", time.Time{}
				changed = true
			}
		}
		if changed {
			result = errors.Join(result, writeSubscriptionRecord(path, ".pool-*", records))
		}
	}
	return result
}

func (s ExhaustionScopes) Blocks(pool ExhaustionPool, modelName string) bool {
	if s["*"] || s[modelExhaustionScope(pool, modelName)] {
		return true
	}
	family := modelFamily(modelName)
	if family != "" && s[family] {
		return true
	}
	tokens := modelTokens(modelName)
	for scope := range s {
		if group, ok := strings.CutPrefix(scope, "group:"); ok {
			if groupMatchesTokens(strings.Split(group, ","), tokens) {
				return true
			}
		} else if id, ok := strings.CutPrefix(scope, "window:"); ok {
			clauses := windowModelClauses(pool.Provider, SubscriptionWindow{ID: id})
			if len(clauses) == 0 || groupMatchesTokens(clauses, tokens) {
				return true
			}
		}
	}
	return false
}
