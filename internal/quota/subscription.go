package quota

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
)

const subscriptionMaxBytes = 1 << 20
const SubscriptionMaxAge = 15 * time.Minute

// Subscription is a credential-free CodexBar measurement, separate from the routing ledger.
type Subscription struct {
	Provider   string               `json:"provider"`
	Source     string               `json:"source"`
	CapturedAt time.Time            `json:"captured_at"`
	State      string               `json:"state"`
	Windows    []SubscriptionWindow `json:"windows"`
	Credits    *float64             `json:"credits,omitempty"`
	CreditsAt  time.Time            `json:"credits_at,omitempty"`
}

type SubscriptionWindow struct {
	ID            string    `json:"id,omitempty"`
	Period        string    `json:"period,omitempty"`
	Name          string    `json:"name"`
	Remaining     *float64  `json:"remaining"`
	ResetAt       time.Time `json:"reset_at"`
	WindowMinutes int       `json:"window_minutes,omitempty"`
}

type codexBarWindow struct {
	UsedPercent *float64  `json:"usedPercent"`
	Title       string    `json:"title"`
	Minutes     int       `json:"windowMinutes"`
	ResetAt     time.Time `json:"resetsAt"`
	Placeholder bool      `json:"isSyntheticPlaceholder"`
}

// ParseCodexBar accepts exactly one explicitly selected provider/account. Identity,
// diagnostics, cost estimates and unrecognized fields are never retained.
func ParseCodexBar(r io.Reader, provider string, now time.Time) (Subscription, error) {
	return ParseCodexBarWithAge(r, provider, now, SubscriptionMaxAge)
}

func ParseCodexBarWithAge(r io.Reader, provider string, now time.Time, maxAge time.Duration) (Subscription, error) {
	var rows []struct {
		Provider string          `json:"provider"`
		Source   string          `json:"source"`
		Error    json.RawMessage `json:"error"`
		Usage    *struct {
			UpdatedAt  time.Time       `json:"updatedAt"`
			Confidence string          `json:"dataConfidence"`
			Primary    *codexBarWindow `json:"primary"`
			Secondary  *codexBarWindow `json:"secondary"`
			Tertiary   *codexBarWindow `json:"tertiary"`
			Extra      []struct {
				ID     string         `json:"id"`
				Title  string         `json:"title"`
				Known  *bool          `json:"usageKnown"`
				Window codexBarWindow `json:"window"`
			} `json:"extraRateWindows"`
		} `json:"usage"`
		Labels struct {
			Primary   string `json:"primary"`
			Secondary string `json:"secondary"`
			Tertiary  string `json:"tertiary"`
		} `json:"rateWindowLabels"`
		Credits *struct {
			Remaining *float64  `json:"remaining"`
			UpdatedAt time.Time `json:"updatedAt"`
			Succeeded *bool     `json:"balanceReadSucceeded"`
		} `json:"credits"`
	}
	b, err := io.ReadAll(io.LimitReader(r, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &rows) != nil {
		return Subscription{}, errors.New("invalid CodexBar usage JSON (maximum 1 MiB)")
	}
	if len(rows) != 1 || rows[0].Provider != provider || !IsSubscriptionProvider(provider) {
		return Subscription{}, errors.New("select exactly one matching CodexBar provider and account")
	}
	row := rows[0]
	s := Subscription{Provider: provider, State: "unavailable", Windows: []SubscriptionWindow{}}
	if !subscriptionSource(provider, row.Source) {
		s.State = "unsupported_source"
		return s, nil
	}
	s.Source = row.Source
	if len(row.Error) != 0 && string(row.Error) != "null" {
		return s, nil
	}
	if u := row.Usage; u != nil {
		s.CapturedAt = u.UpdatedAt
		known := u.Confidence == "" || u.Confidence == "exact" || u.Confidence == "percentOnly"
		add := func(w *codexBarWindow, id, label string, reported bool) {
			if w == nil || len(s.Windows) >= 32 {
				return
			}
			if w.Title != "" {
				label = w.Title
			}
			if label == "" && w.Minutes > 0 {
				label = fmt.Sprintf("%d min", w.Minutes)
			}
			if label == "" {
				label = "quota"
			}
			label = string([]rune(label)[:min(len([]rune(label)), 96)])
			v := SubscriptionWindow{ID: subscriptionWindowID(id), Period: subscriptionWindowPeriod(w.Minutes),
				Name: label, ResetAt: w.ResetAt, WindowMinutes: w.Minutes}
			if known && reported && !w.Placeholder && w.UsedPercent != nil && finite(*w.UsedPercent) && *w.UsedPercent >= 0 && *w.UsedPercent <= 100 {
				left := math.Max(0, 1-*w.UsedPercent/100)
				v.Remaining = &left
			}
			s.Windows = append(s.Windows, v)
		}
		add(u.Primary, "primary", row.Labels.Primary, true)
		add(u.Secondary, "secondary", row.Labels.Secondary, true)
		add(u.Tertiary, "tertiary", row.Labels.Tertiary, true)
		for _, extra := range u.Extra {
			add(&extra.Window, extra.ID, extra.Title, extra.Known == nil || *extra.Known)
		}
	}
	// Codex credits are not dollars or another provider's balance.
	if c := row.Credits; provider == "codex" && c != nil && (c.Succeeded == nil || *c.Succeeded) && c.Remaining != nil && finite(*c.Remaining) && *c.Remaining >= 0 {
		s.Credits, s.CreditsAt = c.Remaining, c.UpdatedAt
	}
	return s.currentWithAge(now, maxAge), nil
}

func subscriptionWindowID(id string) string {
	if len(id) > 128 {
		return ""
	}
	for _, c := range id {
		if c == ' ' && strings.HasPrefix(id, "antigravity-quota-summary-") {
			continue
		}
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return ""
		}
	}
	return id
}

func subscriptionWindowPeriod(minutes int) string {
	const day = 24 * 60
	switch minutes {
	case 5 * 60:
		return "5h"
	case day:
		return "daily"
	case 7 * day:
		return "weekly"
	case 28 * day, 29 * day, 30 * day, 31 * day:
		return "monthly"
	default:
		return ""
	}
}

func IsSubscriptionProvider(provider string) bool {
	switch provider {
	case "codex", "claude", "cursor", "grok", "gemini", "kimi", "antigravity", "minimax":
		return true
	}
	return false
}

// Usage source aliases preserve the provider namespace of channel-local pools.
// Confirmed mappings supply their own provider and bypass these defaults.
var channelUsageSourceAliases = map[model.RunnerName]string{
	model.RunnerAGY: "antigravity",
}

func channelUsageSource(runner model.RunnerName) string {
	if source := channelUsageSourceAliases[runner]; source != "" {
		return source
	}
	return string(runner)
}

func subscriptionSource(provider, source string) bool {
	switch provider {
	case "codex":
		return source == "codex-cli" || source == "oauth"
	case "claude":
		return source == "oauth"
	case "cursor":
		return source == "web"
	case "grok":
		return source == "grok-cli" || source == "grok-cli-proxy"
	case "gemini":
		return source == "oauth-api"
	case "kimi":
		return source == "Kimi Code API key" || source == "Kimi Code CLI"
	case "antigravity":
		return source == "cli"
	case "minimax":
		return source == "api"
	}
	return false
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func subscriptionFresh(at, now time.Time, maxAge time.Duration) bool {
	return !at.IsZero() && !at.After(now.Add(time.Minute)) && now.Sub(at) <= maxAge
}

func (s Subscription) current(now time.Time) Subscription {
	return s.currentWithAge(now, SubscriptionMaxAge)
}

func (s Subscription) currentWithAge(now time.Time, maxAge time.Duration) Subscription {
	if !subscriptionSource(s.Provider, s.Source) || s.State == "unsupported_source" {
		return Subscription{Provider: s.Provider, State: "unsupported_source"}
	}
	s.State = "unavailable"
	fresh := subscriptionFresh(s.CapturedAt, now, maxAge)
	if !s.CapturedAt.IsZero() && !fresh {
		s.State = "stale"
	}
	for i := range s.Windows {
		w := &s.Windows[i]
		if !fresh || w.Remaining == nil || !finite(*w.Remaining) || *w.Remaining < 0 || *w.Remaining > 1 || (!w.ResetAt.IsZero() && !w.ResetAt.After(now)) {
			w.Remaining = nil
		} else {
			s.State = "known"
		}
	}
	if s.Credits != nil && (s.Provider != "codex" || !finite(*s.Credits) || *s.Credits < 0 || !subscriptionFresh(s.CreditsAt, now, maxAge)) {
		s.Credits = nil
	}
	return s
}

func subscriptionPath(home, group, channel string) string {
	key := SubscriptionKey(group, channel)
	return filepath.Join(home, "subscription-usage", fmt.Sprintf("%x.json", sha256.Sum256([]byte(key))))
}

func SaveSubscription(home, group, channel string, s Subscription) error {
	path := subscriptionPath(home, group, channel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(s); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func ReadSubscription(home, group, channel string, now time.Time) (*Subscription, error) {
	return ReadSubscriptionWithAge(home, group, channel, now, SubscriptionMaxAge)
}

func ReadSubscriptionWithAge(home, group, channel string, now time.Time, maxAge time.Duration) (*Subscription, error) {
	s, err := readStoredSubscription(home, group, channel)
	if s != nil {
		*s = s.currentWithAge(now, maxAge)
	}
	return s, err
}

func SaveCollectedSubscription(home, group, channel string, s Subscription, now time.Time, maxAge time.Duration) (bool, error) {
	old, err := readStoredSubscription(home, group, channel)
	if err != nil {
		return false, err
	}
	s = s.currentWithAge(now, maxAge)
	if old != nil && old.Provider == s.Provider && (!s.CapturedAt.IsZero() || s.Credits != nil) {
		*old = old.currentWithAge(now, maxAge)
		creditsOnly := s.CapturedAt.IsZero() && s.Credits != nil
		keepWindows := (creditsOnly && len(old.Windows) > 0) ||
			(old.Source == s.Source && olderSubscriptionWindows(s, *old))
		newCredits := s.Credits != nil && (old.Credits == nil || !s.CreditsAt.Before(old.CreditsAt))
		if (keepWindows || creditsOnly) && !newCredits {
			return false, nil
		}
		if keepWindows {
			s.Source, s.CapturedAt, s.Windows = old.Source, old.CapturedAt, old.Windows
		}
		if !newCredits {
			s.Credits, s.CreditsAt = old.Credits, old.CreditsAt
		}
		s = s.currentWithAge(now, maxAge)
	}
	err = SaveSubscription(home, group, channel, s)
	return err == nil, err
}

func olderSubscriptionWindows(incoming, stored Subscription) bool {
	if incoming.CapturedAt.IsZero() || !incoming.CapturedAt.Before(stored.CapturedAt) {
		return false
	}
	for _, previous := range stored.Windows {
		if previous.ID == "" || previous.Remaining == nil {
			continue
		}
		for _, next := range incoming.Windows {
			if next.ID == previous.ID {
				return true
			}
		}
	}
	return false
}

func readStoredSubscription(home, group, channel string) (*Subscription, error) {
	f, err := os.Open(subscriptionPath(home, group, channel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var s Subscription
	b, err := io.ReadAll(io.LimitReader(f, subscriptionMaxBytes+1))
	if err != nil || len(b) > subscriptionMaxBytes || json.Unmarshal(b, &s) != nil {
		return nil, errors.New("invalid subscription snapshot")
	}
	return &s, nil
}
