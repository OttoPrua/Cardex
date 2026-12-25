package quota

import (
	"slices"
	"strings"
	"time"
)

type suspectedExhaustion struct {
	Model     string    `json:"model"`
	Count     int       `json:"count"`
	Last      string    `json:"last,omitempty"`
	Due       time.Time `json:"due,omitempty"`
	Probe     string    `json:"probe,omitempty"`
	Lease     time.Time `json:"lease,omitempty"`
	Confirmed bool      `json:"confirmed,omitempty"`
}

func ObserveModelExhaustionForRecheck(home string, pool ExhaustionPool, model, attempt string, at time.Time, interval time.Duration) error {
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	scope := modelScope(model)
	key := "suspect:" + scope
	prev := records[key]
	runtime := records["runtime:"+scope]
	if !at.After(records["clear"].At) || !at.After(prev.At) || !at.After(runtime.At) ||
		runtime.Empty && runtime.Reset.After(at) {
		return nil
	}
	s := suspectedExhaustion{Model: model, Count: 1, Last: attempt, Due: at.Add(interval), Confirmed: true}
	if prev.Suspect != nil && prev.Suspect.Probe == attempt {
		return nil
	}
	if prev.Suspect != nil && prev.Suspect.Confirmed {
		return nil
	}
	delete(records, "runtime:"+scope)
	records[key] = exhaustionObservation{At: at, Suspect: &s}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

type SuspectedExhaustionStatus struct {
	Model     string     `json:"model"`
	Count     int        `json:"count"`
	RecheckAt *time.Time `json:"recheck_at,omitempty"`
}

func SuspectedExhaustions(home string, pool ExhaustionPool) []SuspectedExhaustionStatus {
	records, _ := readPool(home, pool)
	var out []SuspectedExhaustionStatus
	for _, o := range records {
		if s := o.Suspect; s != nil && s.Count != 0 {
			status := SuspectedExhaustionStatus{Model: s.Model, Count: s.Count}
			if !s.Due.IsZero() {
				status.RecheckAt = &s.Due
			}
			out = append(out, status)
		}
	}
	slices.SortFunc(out, func(a, b SuspectedExhaustionStatus) int { return strings.Compare(a.Model, b.Model) })
	return out
}

func SuspectedExhaustionBlocks(home string, pool ExhaustionPool, now time.Time, allowDue bool) ExhaustionScopes {
	return suspectedExhaustionBlocks(home, pool, now, allowDue, false)
}

func UnconfirmedSuspectedExhaustionBlocks(home string, pool ExhaustionPool, now time.Time, allowDue bool) ExhaustionScopes {
	return suspectedExhaustionBlocks(home, pool, now, allowDue, true)
}

func suspectedExhaustionBlocks(home string, pool ExhaustionPool, now time.Time, allowDue, unconfirmedOnly bool) ExhaustionScopes {
	records, _ := readPool(home, pool)
	out := ExhaustionScopes{}
	for _, o := range records {
		if s := o.Suspect; s != nil && !s.Due.IsZero() && (!unconfirmedOnly || !s.Confirmed) &&
			(!allowDue || now.Before(s.Due) || now.Before(s.Lease)) {
			out[modelScope(s.Model)] = true
		}
	}
	return out
}

// Writers serialize using the same store writer as confirmed exhaustion.
func ObserveSuspectedExhaustion(home string, pool ExhaustionPool, model, attempt string, at time.Time, suspect, passed bool, threshold int, interval time.Duration) error {
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	scope := modelScope(model)
	key := "suspect:" + scope
	if runtime := records["runtime:"+scope]; runtime.Empty && runtime.Reset.After(at) {
		return nil
	}
	prev := records[key]
	if strings.HasPrefix(attempt, "native:") && (prev.Suspect == nil || prev.Suspect.Probe != attempt) {
		return nil
	}
	if !at.After(records["clear"].At) || at.Before(prev.At) {
		return nil
	}
	var s suspectedExhaustion
	if prev.Suspect != nil {
		s = *prev.Suspect
	}
	if attempt == s.Last || (at.Equal(prev.At) && attempt <= s.Last) {
		return nil
	}
	if s.Probe == attempt && attempt != "" {
		if passed {
			s = suspectedExhaustion{}
		} else {
			s.Due, s.Probe, s.Lease = at.Add(interval), "", time.Time{}
		}
	} else if !s.Due.IsZero() {
		if !passed || s.Probe != "" || s.Confirmed {
			return nil
		}
		s = suspectedExhaustion{}
	} else if suspect {
		s.Count++
		if s.Count >= threshold {
			s.Due = at.Add(interval)
		}
	} else if prev.Suspect == nil || s.Count == 0 {
		return nil
	} else {
		s = suspectedExhaustion{}
	}
	s.Model, s.Last = model, attempt
	records[key] = exhaustionObservation{At: at, Suspect: &s}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

func ClaimSuspectedExhaustion(home string, pool ExhaustionPool, model, attempt string, now time.Time, hold time.Duration, allowDue bool) (bool, error) {
	records, err := readPool(home, pool)
	if err != nil {
		return false, err
	}
	key := "suspect:" + modelScope(model)
	o := records[key]
	s := o.Suspect
	if s == nil || s.Due.IsZero() {
		return true, nil
	}
	if s.Probe == attempt && now.Before(s.Lease) {
		return true, nil
	}
	if !allowDue || now.Before(s.Due) || now.Before(s.Lease) {
		return false, nil
	}
	s.Probe, s.Lease = attempt, now.Add(hold)
	return true, writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

func OwnsSuspectedExhaustionRecheck(home string, pool ExhaustionPool, model, attempt string, now time.Time) bool {
	records, _ := readPool(home, pool)
	s := records["suspect:"+modelScope(model)].Suspect
	return s != nil && s.Probe == attempt && now.Before(s.Lease)
}

func ReleaseSuspectedExhaustionRecheck(home string, pool ExhaustionPool, model, attempt string) error {
	records, err := readPool(home, pool)
	if err != nil {
		return err
	}
	s := records["suspect:"+modelScope(model)].Suspect
	if s == nil || s.Probe != attempt {
		return nil
	}
	s.Probe, s.Lease = "", time.Time{}
	return writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}

func ClaimNativeSuspectedExhaustion(home string, pool ExhaustionPool, probe string, now time.Time, hold time.Duration) ([]string, error) {
	records, err := readPool(home, pool)
	if err != nil {
		return nil, err
	}
	var models []string
	for _, o := range records {
		if s := o.Suspect; s != nil && !s.Confirmed && !s.Due.IsZero() && !now.Before(s.Due) && !now.Before(s.Lease) {
			s.Probe, s.Lease = probe, now.Add(hold)
			models = append(models, s.Model)
		}
	}
	if len(models) == 0 {
		return nil, nil
	}
	return models, writeSubscriptionRecord(exhaustionPoolPath(home, pool), ".pool-*", records)
}
