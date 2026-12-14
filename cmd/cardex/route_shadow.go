package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/quota"
	"github.com/OttoPrua/Cardex/internal/store"
)

type shadowGroup struct {
	Attempts            int                       `json:"attempts"`
	QuotaHits           int                       `json:"quota_hits"`
	QuotaHitRate        float64                   `json:"quota_hit_rate"`
	Redispatches        int                       `json:"redispatches"`
	SoftSwitches        int                       `json:"soft_switches"`
	SoftSwitchQuotaHits int                       `json:"soft_switch_quota_hits"`
	SoftSwitchHitRate   *float64                  `json:"soft_switch_hit_rate"`
	Decisions           int                       `json:"decisions"`
	Diverged            int                       `json:"diverged"`
	DivergedShare       float64                   `json:"diverged_share"`
	BaselineQuotaHit    int                       `json:"baseline_quota_hit"`
	RedispatchAfterHit  int                       `json:"redispatch_after_hit"`
	WouldTargetHit      int                       `json:"would_target_hit"`
	Signals             int                       `json:"signals"`
	Unknown             map[string]int            `json:"unknown_by_reason"`
	UnknownShare        float64                   `json:"unknown_share"`
	MedianAgeSeconds    *float64                  `json:"median_signal_age_seconds"`
	MedianQueueSeconds  *float64                  `json:"median_queue_wait_seconds"`
	RuleHits            map[string]map[string]int `json:"rule_hits,omitempty"`
	ages                []float64
}

type shadowPeriod struct {
	From   time.Time               `json:"from"`
	To     time.Time               `json:"to"`
	Groups map[string]*shadowGroup `json:"groups"`
}

func routeShadowReport(home string, asJSON bool, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("route shadow-report", "report recorded subscription shadow decisions", "[--since 7d] [--compare <from>..<to>] [--json]", stdout, stderr)
	since := fs.String("since", "7d", "lookback duration (days or Go duration)")
	compare := fs.String("compare", "", "compare a UTC date/time range with the preceding equal-length period")
	if code, ok := parseSet(fs, args); !ok {
		return code
	}
	now := time.Now().UTC()
	age, err := shadowDuration(*since)
	if fs.NArg() != 0 || err != nil || age <= 0 || (*compare != "" && flagSeen(fs, "since")) {
		fmt.Fprintln(stderr, "use --since with a positive duration or --compare <from>..<to>")
		return 2
	}
	from, to := now.Add(-age), now
	if *compare != "" {
		a, b, _ := strings.Cut(*compare, "..")
		from, to = shadowDate(a), shadowDate(b)
		if from.IsZero() || !to.After(from) {
			fmt.Fprintln(stderr, "--compare requires an ascending range of YYYY-MM-DD or RFC3339 timestamps")
			return 2
		}
	}
	out := struct {
		Periods []shadowPeriod `json:"periods"`
		Note    string         `json:"note"`
	}{Note: "影子目标未实际运行，无法证明其不会撞线；没有可靠 ready 时间戳时排队等待为 null。"}
	err = inspectRoutes(home, func(_ string, db *store.Store) error {
		ctx := context.Background()
		attempts, err := db.ListAttempts(ctx, "")
		if err != nil {
			return err
		}
		channels, err := db.ListChannels(ctx)
		if err != nil {
			return err
		}
		if *compare != "" {
			out.Periods = append(out.Periods, summarizeShadow(attempts, channels, from.Add(-to.Sub(from)), from))
		}
		out.Periods = append(out.Periods, summarizeShadow(attempts, channels, from, to))
		return nil
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if asJSON {
		return writeJSON(stdout, out)
	}
	if *compare == "" {
		fmt.Fprintln(stdout, "订阅影子统计 · 按组选路")
		return writeJSON(stdout, out)
	}
	table := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(table, "UTC period\tGroup\tAttempts\tQuota hit rate\tRedispatches\tSoft switch hit rate\tMedian queue (s)")
	for _, period := range out.Periods {
		for _, key := range slices.Sorted(maps.Keys(period.Groups)) {
			g := period.Groups[key]
			fmt.Fprintf(table, "%s..%s\t%s\t%d\t%.1f%%\t%d\t%s\t%s\n", period.From.Format(time.RFC3339), period.To.Format(time.RFC3339),
				key, g.Attempts, 100*g.QuotaHitRate, g.Redispatches, percentOrUnknown(g.SoftSwitchHitRate), numberOrUnknown(g.MedianQueueSeconds))
		}
	}
	if err := table.Flush(); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, period := range out.Periods {
		for _, key := range slices.Sorted(maps.Keys(period.Groups)) {
			for _, rule := range slices.Sorted(maps.Keys(period.Groups[key].RuleHits)) {
				counts := period.Groups[key].RuleHits[rule]
				for _, action := range slices.Sorted(maps.Keys(counts)) {
					fmt.Fprintf(stdout, "%s..%s %s %s %s %d\n", period.From.Format(time.RFC3339), period.To.Format(time.RFC3339), key, rule, action, counts[action])
				}
			}
		}
	}
	fmt.Fprintln(stdout, out.Note)
	return 0
}

func percentOrUnknown(n *float64) string {
	if n == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%%", *n*100)
}

func numberOrUnknown(n *float64) string {
	if n == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f", *n)
}

func shadowDuration(raw string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(raw, "d"); ok {
		days, err := strconv.ParseInt(n, 10, 32)
		if err != nil || days <= 0 || days > int64((1<<63-1)/(24*time.Hour)) {
			return 0, fmt.Errorf("invalid days: %q", raw)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	return time.ParseDuration(raw)
}

func shadowDate(raw string) time.Time {
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t
	}
	t, _ := time.Parse(time.DateOnly, raw)
	return t
}

func summarizeShadow(attempts []model.Attempt, channels []model.Channel, from, to time.Time) shadowPeriod {
	out := shadowPeriod{from, to, map[string]*shadowGroup{}}
	group := func(key string) *shadowGroup {
		if out.Groups[key] == nil {
			out.Groups[key] = &shadowGroup{Unknown: map[string]int{}}
		}
		return out.Groups[key]
	}
	keys := map[string]string{}
	for _, ch := range channels {
		keys[ch.ID] = quota.SubscriptionKey(ch.SourceGroup, ch.ID)
	}
	byCard, hits := map[string][]model.Attempt{}, map[string][]time.Time{}
	for _, a := range attempts {
		if !a.StartedAt.IsZero() {
			byCard[a.Card] = append(byCard[a.Card], a)
		}
		if a.Outcome == model.OutcomeQuotaHit && !a.EndedAt.IsZero() {
			hits[a.Route.Channel] = append(hits[a.Route.Channel], a.EndedAt)
		}
	}
	for _, a := range attempts {
		if a.StartedAt.Before(from) || !a.StartedAt.Before(to) || a.Route.Channel == "" || a.Outcome == model.OutcomeLaunchFailed {
			continue
		}
		m := group(shadowGroupKey(a.Route.Channel, a.RouteReason.Subscription, keys))
		m.Attempts++
		hit := a.Outcome == model.OutcomeQuotaHit
		switched := hit && shadowRedispatched(a, byCard[a.Card])
		if hit {
			m.QuotaHits++
		}
		if switched {
			m.Redispatches++
		}
		if soft := a.RouteReason.Soft; soft != nil && soft.Applied && soft.Chosen != soft.Baseline &&
			soft.Chosen == a.Route.Channel+"/"+a.Route.Model {
			baselineChannel, _, _ := strings.Cut(soft.Baseline, "/")
			trial := group(shadowGroupKey(baselineChannel, a.RouteReason.Subscription, keys))
			trial.SoftSwitches++
			if hit {
				trial.SoftSwitchQuotaHits++
			}
		}
		for _, rule := range a.RouteReason.SubscriptionRules {
			g := group(rule.Key)
			if g.RuleHits == nil {
				g.RuleHits = make(map[string]map[string]int)
			}
			if g.RuleHits[rule.Rule] == nil {
				g.RuleHits[rule.Rule] = make(map[string]int)
			}
			g.RuleHits[rule.Rule][rule.Mode+":"+rule.Action]++
		}
		s := a.RouteReason.Shadow
		if s == nil {
			continue
		}
		m.Decisions++
		for _, s := range a.RouteReason.Subscription {
			key := s.Key
			if key == "" {
				key = shadowGroupKey(s.Channel, nil, keys)
			}
			candidate := group(key)
			candidate.Signals++
			if s.State == string(quota.SignalUsable) {
				if s.CapturedAt != nil {
					candidate.ages = append(candidate.ages, max(0, a.StartedAt.Sub(*s.CapturedAt).Seconds()))
				}
			} else {
				reason := s.UnknownWhy
				if reason == "" {
					reason = "unknown"
				}
				candidate.Unknown[reason]++
			}
		}
		if s.Chosen == "" || s.Chosen == a.Route.Channel+"/"+a.Route.Model {
			continue
		}
		m.Diverged++
		if hit {
			m.BaselineQuotaHit++
		}
		if switched {
			m.RedispatchAfterHit++
		}
		channel, _, _ := strings.Cut(s.Chosen, "/")
		if slices.ContainsFunc(hits[channel], func(at time.Time) bool {
			return !at.Before(a.StartedAt) && !at.After(a.EndedAt)
		}) {
			m.WouldTargetHit++
		}
	}
	for _, m := range out.Groups {
		if m.Attempts > 0 {
			m.QuotaHitRate = float64(m.QuotaHits) / float64(m.Attempts)
		}
		if m.SoftSwitches > 0 {
			rate := float64(m.SoftSwitchQuotaHits) / float64(m.SoftSwitches)
			m.SoftSwitchHitRate = &rate
		}
		if m.Decisions > 0 {
			m.DivergedShare = float64(m.Diverged) / float64(m.Decisions)
		}
		if m.Signals > 0 {
			for _, n := range m.Unknown {
				m.UnknownShare += float64(n) / float64(m.Signals)
			}
		}
		if n := len(m.ages); n > 0 {
			slices.Sort(m.ages)
			median := (m.ages[n/2] + m.ages[(n-1)/2]) / 2
			m.MedianAgeSeconds = &median
		}
	}
	return out
}

func shadowGroupKey(channel string, evidence []model.SubscriptionEvidence, keys map[string]string) string {
	for _, s := range evidence {
		if s.Channel == channel && s.Key != "" {
			return s.Key
		}
	}
	if key := keys[channel]; key != "" {
		return key
	}
	return quota.SubscriptionKey("", channel)
}

func shadowRedispatched(a model.Attempt, attempts []model.Attempt) bool {
	if a.EndedAt.IsZero() {
		return false
	}
	var next *model.Attempt
	for i := range attempts {
		b := &attempts[i]
		if b.Index > a.Index && b.Route.Channel != "" && b.Outcome != model.OutcomeLaunchFailed &&
			!b.StartedAt.Before(a.EndedAt) && (next == nil || b.Index < next.Index) {
			next = b
		}
	}
	return next != nil && next.Route.Channel != a.Route.Channel
}
