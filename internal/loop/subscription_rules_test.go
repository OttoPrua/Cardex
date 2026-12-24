package loop

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/route"
)

const agyRule = `{"id":"agy-week","mode":"on","match":{"channel":"agy","models":["gemini-*"],"provider":"antigravity","source":"cli","window":{"id":"gemini-weekly","period":"weekly"}},"demote_below":0.25,"exclude_below":0.05}`
const cursorRule = `{"id":"cursor-month","mode":"on","match":{"channel":"cursor","provider":"cursor","source":"web","window":{"period":"monthly"}},"boost":[{"reset_within":"168h","remaining_at_least":0.50},{"reset_within":"72h","remaining_at_least":0.25}]}`

func subscriptionFixturePolicy(t *testing.T, home, definition string, channels []model.Channel, now time.Time) *route.SubscriptionPolicy {
	t.Helper()
	var cfg Config
	applySubscriptionRouting(&cfg, json.RawMessage(`{"rules":[`+definition+`]}`))
	if len(cfg.Warnings) != 0 {
		t.Fatal(cfg.Warnings)
	}
	return SubscriptionPolicyFor(home, channels, now, cfg.SubscriptionRouting)
}

func TestSubscriptionRuleRoutingThresholds(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	ch := model.Channel{ID: "agy", SourceGroup: "agy", Health: model.HealthOK, Models: []string{"gemini-4-neon-xhigh", "claude-opus-5-5-high"}}
	channels := []model.Channel{ch}
	rows := []model.Positioning{
		{Model: ch.Models[0], Preference: 1, Tiers: []model.Tier{model.TierT1}},
		{Model: ch.Models[1], Preference: 50, Tiers: []model.Tier{model.TierT1}},
	}
	for _, tc := range []struct {
		name, mode, action string
		remaining          float64
		first              int
	}{
		{"exactly 25", "on", "", .25, 0},
		{"below 25", "on", route.RuleDemote, .24, 1},
		{"exactly 5", "on", route.RuleDemote, .05, 1},
		{"below 5", "on", route.RuleExclude, .04, 1},
		{"shadow", "shadow", route.RuleExclude, .04, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			s := quota.Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now, Windows: []quota.SubscriptionWindow{
				{ID: "gemini-weekly", Period: "weekly", Remaining: &tc.remaining, ResetAt: now.Add(time.Hour)},
				{ID: "gemini-5h", Period: "5h", Remaining: new(float64), ResetAt: now.Add(time.Hour)},
			}}
			if err := quota.SaveSubscription(home, ch.SourceGroup, ch.ID, s); err != nil {
				t.Fatal(err)
			}
			if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
				t.Fatal(err)
			}
			p := subscriptionFixturePolicy(t, home, strings.Replace(agyRule, `"mode":"on"`, `"mode":"`+tc.mode+`"`, 1), channels, now)
			req := route.Request{Card: model.Card{Kind: model.KindDev, Tier: model.TierT1}, Channels: channels, Positioning: rows, Now: now, SubscriptionPolicy: p}
			got, why, err := route.Select(t.Context(), req)
			if err != nil || got.Model != ch.Models[tc.first] {
				t.Fatalf("route %+v reason %+v: %v", got, why, err)
			}
			if tc.action == "" {
				if len(why.SubscriptionRules) != 0 {
					t.Fatalf("unexpected hits %#v", why.SubscriptionRules)
				}
			} else if len(why.SubscriptionRules) != 1 || why.SubscriptionRules[0].Model != ch.Models[0] ||
				why.SubscriptionRules[0].Action != tc.action || why.SubscriptionRules[0].Mode != tc.mode {
				t.Fatalf("wrong hit %#v", why.SubscriptionRules)
			}
			if blocked := len(why.Filtered) > 0; blocked != (tc.mode == "on" && tc.action == route.RuleExclude) {
				t.Fatalf("wrong filtering %+v", why.Filtered)
			}
			req.Card.Channel, req.Card.Model = ch.ID, ch.Models[0]
			pinned, why, err := route.Select(t.Context(), req)
			if err != nil || pinned.Model != ch.Models[0] || len(why.SubscriptionRules) != 0 {
				t.Fatalf("rule rewrote pin %+v %+v %v", pinned, why, err)
			}
		})
	}
}

func TestSubscriptionRuleReleaseWindow(t *testing.T) {
	now := time.Now().UTC()
	ch := model.Channel{ID: "agy", Models: []string{"gemini-4-carbon-high"}}
	channels := []model.Channel{ch}
	home := t.TempDir()
	definition := strings.TrimSuffix(agyRule, "}") + `,"release_within":"24h","boost":[{"reset_within":"72h","remaining_at_least":0.3}]}`
	remaining := .04
	s := quota.Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now, Windows: []quota.SubscriptionWindow{
		{ID: "gemini-weekly", Period: "weekly", Remaining: &remaining, ResetAt: now.Add(25 * time.Hour)},
	}}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
	save := func() {
		t.Helper()
		if err := quota.SaveSubscription(home, "", ch.ID, s); err != nil {
			t.Fatal(err)
		}
	}
	save()
	p := subscriptionFixturePolicy(t, home, definition, channels, now)
	for key, hold := range p.RuleHoldChanges {
		if err := quota.WriteSubscriptionRuleHold(home, key, hold); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Time, action string, latched bool) {
		t.Helper()
		p := subscriptionFixturePolicy(t, home, definition, channels, at)
		got := p.RuleHits[ch.ID][ch.Models[0]]
		if len(got) != 1 || got[0].Action != action || got[0].Latched != latched {
			t.Fatalf("got %+v, want %s latched=%v", got, action, latched)
		}
	}
	check(now.Add(time.Hour-time.Second), route.RuleExclude, true)
	check(now.Add(time.Hour), route.RuleReleased, true)
	reset := s.Windows[0].ResetAt
	s.CapturedAt = now.Add(time.Minute)
	s.Windows[0].ResetAt = time.Time{}
	save()
	p = subscriptionFixturePolicy(t, home, definition, channels, s.CapturedAt)
	if len(p.RuleHoldChanges) != 0 {
		t.Fatalf("missing reset removed the existing hold: %+v", p.RuleHoldChanges)
	}
	check(now.Add(20*time.Minute), route.RuleExclude, true)
	check(now.Add(time.Hour), route.RuleReleased, true)
	s.CapturedAt = now.Add(time.Hour)
	save()
	check(s.CapturedAt, route.RuleReleased, false)
	s.Windows[0].ResetAt = reset
	s.CapturedAt = now.Add(time.Hour)
	save()
	check(s.CapturedAt, route.RuleReleased, false)
	remaining = .24
	save()
	check(s.CapturedAt, route.RuleReleased, false)
	remaining = .40
	save()
	check(s.CapturedAt, route.RuleBoost, false)
	p = subscriptionFixturePolicy(t, home, definition, channels, s.CapturedAt)
	for key, hold := range p.RuleHoldChanges {
		if err := quota.WriteSubscriptionRuleHold(home, key, hold); err != nil {
			t.Fatal(err)
		}
	}
	remaining = .04
	s.Windows[0].ResetAt = time.Time{}
	save()
	check(s.CapturedAt, route.RuleExclude, false)

	for _, invalid := range []string{
		strings.Replace(definition, "24h", "0h", 1),
		strings.Replace(definition, "0.3", "0.25", 1),
	} {
		var cfg Config
		applySubscriptionRouting(&cfg, json.RawMessage(`{"rules":[`+invalid+`]}`))
		if len(cfg.Warnings) != 1 || len(cfg.SubscriptionRouting.Rules) != 0 {
			t.Fatalf("invalid rule accepted: %+v", cfg.SubscriptionRouting.Rules)
		}
	}
}

func TestSubscriptionRuleImportedThresholdEquality(t *testing.T) {
	now := time.Now().UTC()
	raw := `[{"provider":"antigravity","source":"cli","usage":{"updatedAt":"` + now.Format(time.RFC3339Nano) +
		`","primary":{"usedPercent":80,"windowMinutes":10080,"resetsAt":"` + now.Add(time.Hour).Format(time.RFC3339Nano) + `"}}}]`
	s, err := quota.ParseCodexBar(strings.NewReader(raw), "antigravity", now)
	if err != nil || len(s.Windows) != 1 || s.Windows[0].Remaining == nil {
		t.Fatalf("invalid import: %+v %v", s, err)
	}
	threshold := .2
	window := s.Windows[0]
	exclude := SubscriptionRuleConfig{ExcludeBelow: &threshold}
	demote := SubscriptionRuleConfig{DemoteBelow: &threshold}
	boost := SubscriptionRuleConfig{}
	definition := `{"id":"boost","mode":"on","match":{"provider":"antigravity","window":{"period":"weekly"}},"boost":[{"reset_within":"2h","remaining_at_least":0.2}]}`
	var cfg Config
	applySubscriptionRouting(&cfg, json.RawMessage(`{"rules":[`+definition+`]}`))
	if len(cfg.SubscriptionRouting.Rules) != 1 {
		t.Fatal(cfg.Warnings)
	}
	boost = cfg.SubscriptionRouting.Rules[0]
	ch := model.Channel{ID: "agy"}
	if len(exclude.hits(ch, "gemini", window, now)) != 0 || len(demote.hits(ch, "gemini", window, now)) != 0 {
		t.Fatal("80% used incorrectly crossed 20% remaining")
	}
	if hits := boost.hits(ch, "gemini", window, now); len(hits) != 1 || hits[0].Action != route.RuleBoost {
		t.Fatalf("inclusive boost missed at equality: %+v", hits)
	}
}

func TestSubscriptionRuleReportsReleaseAndBoostTogether(t *testing.T) {
	now := time.Now().UTC()
	ch := model.Channel{ID: "agy", Models: []string{"gemini-4-carbon-high"}}
	home := t.TempDir()
	remaining := .04
	s := quota.Subscription{Provider: "antigravity", Source: "cli", CapturedAt: now, Windows: []quota.SubscriptionWindow{
		{ID: "gemini-weekly", Period: "weekly", Remaining: &remaining, ResetAt: now.Add(time.Hour)},
	}}
	if err := quota.SaveSubscription(home, "", ch.ID, s); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
		t.Fatal(err)
	}
	definition := strings.Replace(agyRule, `"demote_below":0.25,`, "", 1)
	definition = strings.TrimSuffix(definition, "}") + `,"release_within":"24h","boost":[{"reset_within":"24h","remaining_at_least":0.03}]}`
	p := subscriptionFixturePolicy(t, home, definition, []model.Channel{ch}, now)
	hits := p.RuleHits[ch.ID][ch.Models[0]]
	if len(hits) != 2 || hits[0].Action != route.RuleReleased || hits[1].Action != route.RuleBoost {
		t.Fatalf("want release and boost evidence, got %+v", hits)
	}
}

func TestSubscriptionRuleMonthlyBoost(t *testing.T) {
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, period string
		ttl          time.Duration
		remaining    float64
		want         bool
	}{
		{"seven days", "monthly", 168 * time.Hour, .50, true},
		{"just outside seven days", "monthly", 168*time.Hour + time.Second, .90, false},
		{"first threshold not met", "monthly", 96 * time.Hour, .49, false},
		{"three days", "monthly", 72 * time.Hour, .25, true},
		{"just outside three days", "monthly", 72*time.Hour + time.Second, .25, false},
		{"second threshold not met", "monthly", time.Hour, .24, false},
		{"other period", "weekly", time.Hour, .99, false},
		{"expired", "monthly", 0, .99, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ch := model.Channel{ID: "cursor", Health: model.HealthOK, Models: []string{"grok-4.7-high"}}
			otherObserved := now
			other := model.Channel{
				ID: "codex", Health: model.HealthOK, Models: []string{"fixture"},
				QuotaWindows: []model.QuotaWindow{{Name: "5h", ResetRule: "rolling", LimitTokens: 100, UsedTokens: 0, Remaining: 1, ObservedAt: &otherObserved, ResetAt: now.Add(time.Hour)}},
			}
			channels := []model.Channel{ch, other}
			s := quota.Subscription{Provider: "cursor", Source: "web", CapturedAt: now, Windows: []quota.SubscriptionWindow{
				{ID: "primary", Period: tc.period, Remaining: &tc.remaining, ResetAt: now.Add(tc.ttl)},
			}}
			if err := quota.SaveSubscription(home, "", ch.ID, s); err != nil {
				t.Fatal(err)
			}
			if _, err := quota.SaveMappingConfirmation(home, ch, s.Provider, now); err != nil {
				t.Fatal(err)
			}
			p := subscriptionFixturePolicy(t, home, cursorRule, channels, now)
			rows := []model.Positioning{
				{Model: ch.Models[0], Preference: 50, Tiers: []model.Tier{model.TierT2}},
				{Model: other.Models[0], Preference: 1, Tiers: []model.Tier{model.TierT2}},
			}
			led := quota.New()
			led.SetClock(func() time.Time { return now })
			led.Configure(other)
			got, why, err := route.Select(t.Context(), route.Request{Card: model.Card{Kind: model.KindDev, Tier: model.TierT2}, Channels: channels, Positioning: rows, Quota: led, Now: now, SubscriptionPolicy: p})
			if err != nil || (got.Channel == ch.ID) != tc.want || (len(why.SubscriptionRules) == 1) != tc.want {
				t.Fatalf("route %+v reason %+v: %v", got, why, err)
			}
		})
	}
}
