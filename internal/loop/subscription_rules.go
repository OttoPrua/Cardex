package loop

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

type SubscriptionRuleConfig struct {
	ID    string `json:"id"`
	Mode  string `json:"mode"`
	Match struct {
		Channel  string   `json:"channel"`
		Models   []string `json:"models"`
		Provider string   `json:"provider"`
		Source   string   `json:"source"`
		Window   struct {
			ID     string `json:"id"`
			Period string `json:"period"`
		} `json:"window"`
	} `json:"match"`
	DemoteBelow   *float64 `json:"demote_below"`
	ExcludeBelow  *float64 `json:"exclude_below"`
	ReleaseWithin string   `json:"release_within"`
	Boost         []struct {
		ResetWithin      string   `json:"reset_within"`
		RemainingAtLeast *float64 `json:"remaining_at_least"`
		within           time.Duration
	} `json:"boost"`
	fingerprint string
	release     time.Duration
}

func parseSubscriptionRules(raw []json.RawMessage, warnings *[]string) []SubscriptionRuleConfig {
	var rules []SubscriptionRuleConfig
	ids := map[string]int{}
	for i, value := range raw {
		var r SubscriptionRuleConfig
		if err := json.Unmarshal(value, &r); err != nil || !r.valid() {
			*warnings = append(*warnings, fmt.Sprintf("invalid subscription_routing.rules[%d]", i))
			continue
		}
		data, _ := json.Marshal(r)
		r.fingerprint = fmt.Sprintf("%x", sha256.Sum256(data))
		rules = append(rules, r)
		ids[r.ID]++
	}
	return slices.DeleteFunc(rules, func(r SubscriptionRuleConfig) bool {
		if ids[r.ID] > 1 {
			*warnings = append(*warnings, "duplicate subscription_routing rule ID")
			return true
		}
		return r.Mode == "off"
	})
}

func (r *SubscriptionRuleConfig) valid() bool {
	if strings.TrimSpace(r.ID) == "" || !slices.Contains([]string{"off", "shadow", "on"}, r.Mode) {
		return false
	}
	if r.Mode == "off" {
		return true
	}
	w := r.Match.Window
	if !quota.IsSubscriptionProvider(r.Match.Provider) || (w.ID == "" && w.Period == "") ||
		!slices.Contains([]string{"", "5h", "daily", "weekly", "monthly"}, w.Period) ||
		(r.DemoteBelow == nil && r.ExcludeBelow == nil && len(r.Boost) == 0) {
		return false
	}
	for _, m := range r.Match.Models {
		if _, err := path.Match(m, ""); m == "" || err != nil {
			return false
		}
	}
	if !validRemaining(r.DemoteBelow) || !validRemaining(r.ExcludeBelow) ||
		(r.DemoteBelow != nil && r.ExcludeBelow != nil && *r.ExcludeBelow > *r.DemoteBelow) {
		return false
	}
	if r.ReleaseWithin != "" {
		d, err := time.ParseDuration(r.ReleaseWithin)
		if err != nil || d <= 0 {
			return false
		}
		r.release = d
	}
	for i := range r.Boost {
		b := &r.Boost[i]
		d, err := time.ParseDuration(b.ResetWithin)
		if err != nil || d <= 0 || b.RemainingAtLeast == nil || !validRemaining(b.RemainingAtLeast) ||
			(r.DemoteBelow != nil && (r.release == 0 || d > r.release) && *b.RemainingAtLeast <= *r.DemoteBelow) {
			return false
		}
		b.within = d
	}
	return true
}

func validRemaining(v *float64) bool { return v == nil || (*v >= 0 && *v <= 1) }

func (r SubscriptionRuleConfig) matchesModel(m string) bool {
	return len(r.Match.Models) == 0 || slices.ContainsFunc(r.Match.Models, func(pattern string) bool {
		match, _ := path.Match(pattern, m)
		return match
	})
}

func (r SubscriptionRuleConfig) window(s quota.SubscriptionSignal, now time.Time) (quota.SubscriptionWindow, bool) {
	w := r.Match.Window
	if s.State != quota.SignalUsable || s.Provider != r.Match.Provider || (r.Match.Source != "" && r.Match.Source != s.Source) {
		return quota.SubscriptionWindow{}, false
	}
	var match quota.SubscriptionWindow
	found := false
	for _, window := range s.Windows {
		if (w.ID != "" && w.ID != window.ID) || (w.Period != "" && w.Period != window.Period) {
			continue
		}
		if found {
			return quota.SubscriptionWindow{}, false
		}
		match, found = window, true
	}
	return match, found && match.Remaining != nil && validRemaining(match.Remaining) &&
		(match.ResetAt.IsZero() || match.ResetAt.After(now))
}

func (r SubscriptionRuleConfig) hits(ch model.Channel, name string, w quota.SubscriptionWindow, now time.Time) []model.SubscriptionRuleHit {
	h := model.SubscriptionRuleHit{Rule: r.ID, Mode: r.Mode, Channel: ch.ID, Key: quota.SubscriptionKey(ch.SourceGroup, ch.ID), Model: name,
		Window: w.ID, Period: w.Period, Remaining: *w.Remaining}
	if !w.ResetAt.IsZero() {
		h.ResetAt = &w.ResetAt
	}
	switch {
	case r.ExcludeBelow != nil && remainingBelow(h.Remaining, *r.ExcludeBelow):
		h.Action = route.RuleExclude
	case r.DemoteBelow != nil && remainingBelow(h.Remaining, *r.DemoteBelow):
		h.Action = route.RuleDemote
	}
	if h.Action != "" && r.releases(w.ResetAt, now) {
		h.Action = route.RuleReleased
	}
	var hits []model.SubscriptionRuleHit
	if h.Action != "" {
		hits = append(hits, h)
	}
	if ttl := w.ResetAt.Sub(now); ttl > 0 && (h.Action == "" || h.Action == route.RuleReleased) {
		for _, b := range r.Boost {
			if ttl <= b.within && !remainingBelow(h.Remaining, *b.RemainingAtLeast) {
				h.Action = route.RuleBoost
				hits = append(hits, h)
				break
			}
		}
	}
	return hits
}

func remainingBelow(remaining, threshold float64) bool {
	return remaining < threshold && (remaining == 0 || threshold-remaining > math.Nextafter(1, 2)-1)
}

func (r SubscriptionRuleConfig) releases(reset, now time.Time) bool {
	return reset.After(now) && reset.Sub(now) <= r.release
}

func buildSubscriptionRules(home string, channels []model.Channel, rules []SubscriptionRuleConfig, p *route.SubscriptionPolicy, now time.Time) {
	if len(rules) == 0 {
		return
	}
	p.RuleHits = make(map[string]map[string][]model.SubscriptionRuleHit)
	p.RuleHoldChanges = make(map[string]*quota.SubscriptionRuleHold)
	for _, ch := range channels {
		sig := p.Signals[ch.ID]
		for _, rule := range rules {
			if rule.Match.Channel != "" && rule.Match.Channel != ch.ID {
				continue
			}
			window, known := rule.window(sig, now)
			for _, rawName := range ch.Models {
				name := route.SubscriptionModelName(rawName, ch.ID)
				if !rule.matchesModel(name) {
					continue
				}
				hits := rule.eval(home, ch, name, sig, p, window, known, now)
				if len(hits) != 0 {
					if p.RuleHits[ch.ID] == nil {
						p.RuleHits[ch.ID] = make(map[string][]model.SubscriptionRuleHit)
					}
					p.RuleHits[ch.ID][name] = append(p.RuleHits[ch.ID][name], hits...)
				}
			}
		}
	}
}

func (r SubscriptionRuleConfig) eval(home string, ch model.Channel, name string, s quota.SubscriptionSignal,
	p *route.SubscriptionPolicy, w quota.SubscriptionWindow, known bool, now time.Time) []model.SubscriptionRuleHit {
	var hits []model.SubscriptionRuleHit
	if known {
		hits = r.hits(ch, name, w, now)
	}
	if r.Mode != "on" || r.ExcludeBelow == nil {
		return hits
	}
	subKey := quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	mapping := p.Confirmations[subKey]
	fp := quota.MappingFingerprint(ch, r.Match.Provider)
	keyBytes, _ := json.Marshal([]string{r.ID, ch.ID, name})
	key := string(keyBytes)
	fingerprint := r.fingerprint + ":" + fp
	old := quota.ReadSubscriptionRuleHold(home, key)
	valid := old != nil && old.ResetAt.After(now) && old.Fingerprint == fingerprint &&
		mapping != nil && mapping.Fingerprint == fp && mapping.Provider == r.Match.Provider &&
		(s.Provider == "" || s.Provider == r.Match.Provider) &&
		(s.Source == "" || s.Source == old.Source)

	if known && (!valid || !s.CapturedAt.Before(old.CapturedAt)) {
		if valid && w.ID == old.Window && w.ResetAt.IsZero() &&
			len(hits) > 0 && hits[0].Action == route.RuleExclude {
			w.ResetAt = old.ResetAt
			return r.hits(ch, name, w, now)
		}
		if len(hits) > 0 && hits[0].Action == route.RuleExclude && w.ID != "" && w.ResetAt.After(now) {
			next := quota.SubscriptionRuleHold{Key: key, Fingerprint: fingerprint, Source: s.Source, Window: w.ID, Period: w.Period,
				Remaining: *w.Remaining, CapturedAt: s.CapturedAt, ResetAt: w.ResetAt}
			if old == nil || next != *old {
				p.RuleHoldChanges[key] = &next
			}
		} else if old != nil {
			p.RuleHoldChanges[key] = nil
		}
		return hits
	}
	if valid {
		action := route.RuleExclude
		if r.releases(old.ResetAt, now) {
			action = route.RuleReleased
		}
		return []model.SubscriptionRuleHit{{Rule: r.ID, Mode: r.Mode, Channel: ch.ID, Key: subKey, Model: name, Window: old.Window,
			Period: old.Period, Remaining: old.Remaining, ResetAt: &old.ResetAt, Action: action, Latched: true}}
	}
	if old != nil {
		p.RuleHoldChanges[key] = nil
	}
	return hits
}
